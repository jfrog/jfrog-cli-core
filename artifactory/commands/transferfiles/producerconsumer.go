package transferfiles

import (
	"errors"
	"strconv"
	"sync"
	"sync/atomic"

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
	// Bounds the folders waiting in the chunk-builder queue, so that adding a folder to it never blocks.
	// A pointer, because the wrapper is copied by value and the limiter holds atomics.
	folderQueue *folderQueueLimiter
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
