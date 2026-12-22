package transferfiles

import (
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jfrog/gofrog/parallel"
	clientUtils "github.com/jfrog/jfrog-client-go/utils"
	"github.com/jfrog/jfrog-client-go/utils/log"
)

type producerConsumerWrapper struct {
	chunkUploaderProducerConsumer parallel.Runner
	chunkBuilderProducerConsumer  parallel.Runner
	errorsQueue                   *clientUtils.ErrorsQueue
	// Set when the phase is stopped gracefully, see stopAwareRunner. Shared by the two runners.
	stopped *atomic.Bool
	// Set when the transfer action, which adds tasks outside the chunk-builder queue (include-files AQL pagination, delayed
	// artifacts), returned an error. That error does not go through errorsQueue.
	actionFailed *atomic.Bool
	// Bounds the folders waiting in the chunk-builder queue, so that adding a folder to it never blocks.
	// A pointer, because the wrapper is copied by value and the limiter holds atomics.
	folderQueue *folderQueueLimiter
	// Bounds the upload tasks waiting in the uploader queue, so that adding a task to it never blocks (JFMIG-159).
	// A pointer for the same reason as folderQueue.
	uploadQueue *uploadQueueLimiter
}

// Reports whether the phase ended early, so it cannot claim that all its files were found: the transfer action returned
// an error, which does not go through errorsQueue, or the phase was stopped gracefully, which leaves nothing in it either.
// Safe on a wrapper built without the flags.
func (pcWrapper *producerConsumerWrapper) endedEarly() bool {
	return (pcWrapper.actionFailed != nil && pcWrapper.actionFailed.Load()) || (pcWrapper.stopped != nil && pcWrapper.stopped.Load())
}

// folderQueueLimiter keeps the chunk-builder queue from filling up with discovered folders.
//
// The chunk builder threads are both the producers and the only consumers of the folder tasks in that queue. When the
// queue is full, a builder thread blocked on adding a folder can never be released, because releasing it requires a
// builder thread to take a task out of the queue (JFMIG-158).
// So a folder is queued only after reserving a place with tryReserve, and the reservation is given back when the folder's
// task starts running (when it leaves the queue). A reservation guarantees there is room in the queue, so the add never blocks.
// A folder that finds no room is explored directly by the thread that found it (see handleFoundChildFolder).
type folderQueueLimiter struct {
	// Maximum number of folder tasks that are queued and have not started yet. Must not exceed the queue's capacity.
	limit int64
	// Number of folder tasks that are queued and have not started yet.
	pending atomic.Int64
	// Makes sure the fallback is reported once per phase run.
	fallbackLogOnce sync.Once
}

func newFolderQueueLimiter(limit uint) *folderQueueLimiter {
	// A runner's queue holds at least one task.
	return &folderQueueLimiter{limit: max(int64(limit), 1)} // #nosec G115 -- queue capacity is far below MaxInt64
}

// tryReserve reserves a place in the queue for one folder task. If it returns true, the caller must either add the task
// to the queue and have the task call release when it starts, or call release if adding the task failed.
// A nil limiter does not limit.
func (l *folderQueueLimiter) tryReserve() bool {
	if l == nil {
		return true
	}
	for {
		pending := l.pending.Load()
		if pending >= l.limit {
			return false
		}
		if l.pending.CompareAndSwap(pending, pending+1) {
			return true
		}
	}
}

func (l *folderQueueLimiter) release() {
	if l != nil {
		l.pending.Add(-1)
	}
}

// logFallbackOnce reports, once per phase run, that folders are being explored without the queue.
func (l *folderQueueLimiter) logFallbackOnce(repoKey string) {
	l.fallbackLogOnce.Do(func() {
		log.Info("The chunk-builder queue of repository '" + repoKey + "' is saturated (limit of " + strconv.FormatInt(l.limit, 10) +
			" folders waiting to be explored). Folders that do not fit in the queue are explored depth-first by the thread that found them. " +
			"This message is shown once per run of this phase.")
	})
}

// skipQueuedTasks makes the tasks that have not started yet return at once, instead of doing their work.
// It is the graceful stop of a phase, see stopAwareRunner.
func (w *producerConsumerWrapper) skipQueuedTasks() {
	if w.stopped != nil {
		w.stopped.Store(true)
	}
}

// errRunnerStopped is returned when a task is added to a runner of a phase that was stopped gracefully (see stopAwareRunner).
// Its text is that of gofrog's own error for a cancelled runner, so a producer sees the same message either way.
var errRunnerStopped = errors.New("runner stopped")

// stopAwareRunner is a Runner whose tasks do nothing once the phase is stopped gracefully, and that accepts no new task then.
//
// A graceful stop must not cancel the runners. A cancel empties the queue while the runner's threads are still taking
// tasks from it, and gofrog's empty-the-queue loop can block forever on a queue that its competitors just emptied.
// A cancel also reports the runner as finished at once, and the runner is closed when it is reported as finished,
// so a task that is still running and adds a task to it panics with 'send on closed channel'.
// Instead, nothing is cancelled: a stop leaves each runner to be emptied by its own threads, whose queued tasks
// now take no time, and to finish by itself once the tasks that were running have returned. No task is running when
// the runner is closed, so no task is left to add to a closed queue. A producer blocked on a full queue is released
// by the threads that empty it. Nothing waits for a timeout.
// The tasks that did not run leave their folders and files unfinished in the repository snapshot, so a resumed run
// transfers them.
//
// A producer that is not a task of the runner (the Phase 1 delayed-artifacts pass and the --include-files mode add files to the
// uploader from the action goroutine) is not waited for: the uploader is closed once it is idle, and after a stop it is idle at once.
// So once the stop is set, adding a task returns errRunnerStopped, like adding to a cancelled runner does, and the producer
// treats it as a stop (see transferFiles). The one add that is already blocked on a full queue when the stop comes is still
// released by the threads that empty the queue.
type stopAwareRunner struct {
	parallel.Runner
	stopped *atomic.Bool
}

func (r *stopAwareRunner) AddTask(task parallel.TaskFunc) (int, error) {
	if r.stopped.Load() {
		return -1, errRunnerStopped
	}
	return r.Runner.AddTask(r.skipWhenStopped(task))
}

func (r *stopAwareRunner) AddTaskWithError(task parallel.TaskFunc, onError parallel.OnErrorFunc) (int, error) {
	if r.stopped.Load() {
		return -1, errRunnerStopped
	}
	return r.Runner.AddTaskWithError(r.skipWhenStopped(task), onError)
}

func (r *stopAwareRunner) skipWhenStopped(task parallel.TaskFunc) parallel.TaskFunc {
	return func(threadId int) error {
		if r.stopped.Load() {
			return nil
		}
		return task(threadId)
	}
}

// How many upload tasks may wait in the uploader queue per uploader thread (JFMIG-159).
// It is large enough to keep every uploader thread busy while the builders are slowed down by a single AQL call, and small
// enough to hold the queue (the memory of the waiting tasks and of the repository snapshot nodes they keep unfinished)
// to a few thousand tasks, instead of the 5,000,000 slots of the queue.
const uploadBacklogPerThread = 1000

// uploadQueueLimitOverride, if positive, replaces the limit of the upload queue (which is still capped by the queue's capacity).
// A variable only so that tests can use a small limit. Not configurable by users.
var uploadQueueLimitOverride int64

// How often a builder waiting for room in the upload queue checks again. A variable only so that tests can shorten it.
//
// The waiting is a poll on purpose, and not a sync.Cond or a semaphore that the uploaders signal when a place is freed:
//   - A builder must also notice that the phase is stopping, and that is only available as a func to call (see reserve), not
//     as something to wait on. A signal on release would not wake a builder for a stop, so the poll would stay anyway.
//   - A builder waits only while the uploads are the bottleneck, and handing over one file takes far longer than this interval
//     (a chunk upload takes seconds), so the delay between a place being freed and a builder taking it does not limit the
//     walk or leave the uploaders idle: they have uploadBacklogPerThread tasks queued per thread.
//   - Which waiting builder gets a freed place does not matter: they are equal, none can starve for long since every place
//     freed is taken by one of them within an interval, and the order of the files does not affect the result.
var uploadQueueWaitInterval = 10 * time.Millisecond

// uploadQueueLimiter keeps the uploader queue from filling up with the upload tasks that the builders hand over.
//
// Once the folder walk can no longer deadlock (JFMIG-158) it runs far ahead of the uploads, and without a bound the queue
// grows to its 5,000,000 slots, in the memory of the CLI process. So a task is queued only after reserving a place with
// reserve, which waits while there is no room. The reservation is given back when the task starts running (when it leaves the
// queue), or at once if the task could not be added. A reservation guarantees there is room in the queue, so adding the task
// never blocks. The wait has no timeout: slow uploads must not turn into errors or skipped files.
type uploadQueueLimiter struct {
	// Maximum number of upload tasks that are queued and have not started yet. Called each time a place is asked for, since
	// the number of uploader threads changes while the phase runs. Must not exceed the queue's capacity.
	limit func() int64
	// Number of upload tasks that are queued and have not started yet.
	pending atomic.Int64
	// Makes sure the engagement of the limit is reported once per phase run.
	engagedLogOnce sync.Once
}

func newUploadQueueLimiter(limit func() int64) *uploadQueueLimiter {
	return &uploadQueueLimiter{limit: limit}
}

// defaultUploadQueueLimit is the limit of an upload queue of the given capacity: uploadBacklogPerThread tasks per uploader
// thread, at least one and at most the capacity. The threads are read at each call.
func defaultUploadQueueLimit(capacity uint) func() int64 {
	return func() int64 {
		limit := int64(max(GetChunkUploaderThreads(), 1)) * uploadBacklogPerThread
		if uploadQueueLimitOverride > 0 {
			limit = uploadQueueLimitOverride
		}
		limit = min(limit, int64(capacity)) // #nosec G115 -- queue capacity is far below MaxInt64
		return max(limit, 1)
	}
}

// tryReserve reserves a place in the queue for one upload task if there is room. A nil limiter does not limit.
func (l *uploadQueueLimiter) tryReserve() bool {
	if l == nil {
		return true
	}
	for {
		pending := l.pending.Load()
		if pending >= l.limit() {
			return false
		}
		if l.pending.CompareAndSwap(pending, pending+1) {
			return true
		}
	}
}

// reserve waits until a place in the queue is free and reserves it. It returns stopped=true, without a reservation, as soon as
// stop reports that the phase is stopping. If it returns false, the caller must either add the task to the queue and have the
// task call release when it starts, or call release if adding the task failed.
func (l *uploadQueueLimiter) reserve(stop func() bool) (stopped bool) {
	if l == nil {
		return false
	}
	if l.tryReserve() {
		return false
	}
	for {
		time.Sleep(uploadQueueWaitInterval)
		if stop() {
			return true
		}
		if l.tryReserve() {
			return false
		}
	}
}

// logEngagedOnce reports, once per phase run, that the walk now follows the speed of the uploads.
func (l *uploadQueueLimiter) logEngagedOnce(repoKey string) {
	l.engagedLogOnce.Do(func() {
		log.Info("The upload queue of repository '" + repoKey + "' reached its limit of " + strconv.FormatInt(l.limit(), 10) +
			" files waiting to be uploaded. Files are handed to the uploader as it takes tasks, so the folder walk now follows the speed " +
			"of the uploads. This message is shown once per run of this phase.")
	})
}

func (l *uploadQueueLimiter) release() {
	if l != nil {
		l.pending.Add(-1)
	}
}

func (l *uploadQueueLimiter) pendingCount() int64 {
	if l == nil {
		return 0
	}
	return l.pending.Load()
}

// addUploadTask hands an upload task to the uploader runner, after reserving its place in the queue.
// It is the only way the builders hand files to the uploader, so that no hand-off point can skip the limit.
// If the phase stops while waiting for room, or the runner refuses the task because of the stop, it returns errRunnerStopped,
// which the producers treat as a quiet stop: the files that were not handed over stay unfinished in the repository snapshot,
// and a resumed run transfers them. The stop function reports the phase's own stop conditions (an interruption, or an error in
// the errors or delayed-artifacts writers); the graceful stop of the wrapper is always checked too.
func (w *producerConsumerWrapper) addUploadTask(task parallel.TaskFunc, repoKey string, stop func() bool) error {
	stopRequested := func() bool { return (w.stopped != nil && w.stopped.Load()) || stop() }
	if !w.uploadQueue.tryReserve() {
		w.uploadQueue.logEngagedOnce(repoKey)
		if w.uploadQueue.reserve(stopRequested) {
			return errRunnerStopped
		}
	}
	_, err := w.chunkUploaderProducerConsumer.AddTaskWithError(w.releaseUploadQueueReservationOnStart(task), w.errorsQueue.AddError)
	if err != nil {
		w.uploadQueue.release()
	}
	return err
}

// releaseUploadQueueReservationOnStart wraps a queued upload task, so that its place in the uploader queue is given back
// as soon as the task leaves the queue and starts running.
// A task that is skipped because of a graceful stop (see stopAwareRunner) does not run, so it gives nothing back. That is
// harmless: nothing waits for a place once the phase is stopped, and the limiter lives for one phase run.
func (w *producerConsumerWrapper) releaseUploadQueueReservationOnStart(task parallel.TaskFunc) parallel.TaskFunc {
	return func(threadId int) error {
		w.uploadQueue.release()
		return task(threadId)
	}
}
