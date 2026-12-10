package transferfiles

// JFMIG-159: once the Phase 1 folder walk can no longer deadlock (JFMIG-158), it runs far ahead of the uploads. These tests
// check that the number of upload tasks waiting in the uploader queue stays bounded however slow the uploads are, that the
// walk resumes when the uploads drain, that a graceful stop releases the builders that wait for room, and that the bound
// changes nothing about what is transferred.
//
// The backlog is measured independently of the limiter, by a runner wrapper that counts the tasks added and started.

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jfrog/gofrog/parallel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testUploadQueueLimit = 10

// backlogCountingRunner counts the tasks that were added to the uploader runner and have not started yet.
type backlogCountingRunner struct {
	parallel.Runner
	added      atomic.Int64
	started    atomic.Int64
	maxBacklog atomic.Int64
}

func (r *backlogCountingRunner) backlog() int64 { return r.added.Load() - r.started.Load() }

func (r *backlogCountingRunner) AddTask(task parallel.TaskFunc) (int, error) {
	return r.AddTaskWithError(task, nil)
}

func (r *backlogCountingRunner) AddTaskWithError(task parallel.TaskFunc, onError parallel.OnErrorFunc) (int, error) {
	r.added.Add(1)
	id, err := r.Runner.AddTaskWithError(func(threadId int) error {
		r.started.Add(1)
		return task(threadId)
	}, onError)
	if err != nil {
		r.added.Add(-1)
		return id, err
	}
	for backlog := r.backlog(); ; {
		previous := r.maxBacklog.Load()
		if backlog <= previous || r.maxBacklog.CompareAndSwap(previous, backlog) {
			break
		}
	}
	return id, nil
}

func setUploadQueueLimitOverride(t *testing.T, limit int64) {
	previous := uploadQueueLimitOverride
	uploadQueueLimitOverride = limit
	t.Cleanup(func() { uploadQueueLimitOverride = previous })
}

// newBacklogTree builds a tree of 'folders' folders under the root, each holding 'files' files.
func newBacklogTree(folders, files int) *aqlTree {
	tr := newAqlTree()
	for i := 0; i < folders; i++ {
		folder := tr.addFolder(".", fmt.Sprintf("d%02d", i))
		for j := 0; j < files; j++ {
			tr.addFile(folder, fmt.Sprintf("file%03d", j))
		}
	}
	return tr
}

type backlogWalk struct {
	run      *walkRun
	counter  *backlogCountingRunner
	executor *recordingExecutor
	tree     *aqlTree
	srv      *aqlTreeServer
}

// startStalledWalk starts a walk of a tree much bigger than the upload limit, whose uploads are all stalled on a gate.
func startStalledWalk(t *testing.T) *backlogWalk {
	setQueueCapacities(t, 1_000_000, 1_000_000)
	setThreads(t, 3, 2)
	setUploadQueueLimitOverride(t, testUploadQueueLimit)
	tree := newBacklogTree(5, 40)
	srv := newAqlTreeServer(t, tree)
	stateManager := initSaturationState(t)
	executor := newRecordingExecutor()
	executor.gate = make(chan struct{})
	// A transfer in flight is not released by a stop, like the transfer of a large file.
	executor.ignoreContext = true
	t.Cleanup(func() {
		select {
		case <-executor.gate:
		default:
			close(executor.gate)
		}
	})
	counter := &backlogCountingRunner{}
	run := startWalkWithOptions(t, stateManager, srv, executor, walkOptions{
		wrapUploader: func(r parallel.Runner) parallel.Runner {
			counter.Runner = r
			return counter
		},
	})
	return &backlogWalk{run: run, counter: counter, executor: executor, tree: tree, srv: srv}
}

// awaitBuildersBlockedOnTheLimit waits until the uploads are stalled and the backlog has reached the limit.
func (w *backlogWalk) awaitBuildersBlockedOnTheLimit(t *testing.T) {
	require.True(t, waitForCondition(10*time.Second, func() bool {
		return w.executor.started.Load() == 2 && w.counter.backlog() >= testUploadQueueLimit
	}), "the backlog never reached the limit: started=%d backlog=%d", w.executor.started.Load(), w.counter.backlog())
	// Give the builders time to overshoot the limit, if they are going to.
	time.Sleep(300 * time.Millisecond)
}

// With uploads stalled and a walk much faster than them, the backlog never exceeds the limit, the walk is held back instead
// of listing the whole tree, and when the uploads drain the walk resumes and every file is handed over exactly once.
func TestUploadBacklogIsBoundedWhileUploadsAreStalledAndWalkResumesOnDrain(t *testing.T) {
	w := startStalledWalk(t)
	w.awaitBuildersBlockedOnTheLimit(t)

	assert.EqualValues(t, testUploadQueueLimit, w.counter.backlog(), "the builders should fill the backlog up to the limit and wait")
	assert.LessOrEqual(t, w.counter.maxBacklog.Load(), int64(testUploadQueueLimit), "the backlog exceeded the limit")
	assert.EqualValues(t, 2, w.executor.started.Load(), "only the 2 uploader threads should be running transfers")
	// The root and at most the 3 folders the builder threads hold are listed: the walk waits for the uploads.
	assert.Less(t, len(w.srv.visitedPaths()), len(w.tree.folders)+1, "the walk should be held back by the limit")
	assert.EqualValues(t, testUploadQueueLimit, w.run.pc.uploadQueue.pendingCount())

	// The uploads drain: the walk resumes and completes.
	close(w.executor.gate)
	_, finished := w.run.wait()
	require.True(t, finished, "the walk did not resume once the uploads drained")
	assert.LessOrEqual(t, w.counter.maxBacklog.Load(), int64(testUploadQueueLimit), "the backlog exceeded the limit")
	assertAllFoldersVisitedOnce(t, w.tree, w.srv)
	assertEverythingHandedToUploaderOnce(t, w.tree, w.executor)
	assert.Zero(t, w.run.pc.uploadQueue.pendingCount(), "every reservation should have been given back")
}

// A graceful stop while the builders wait for room in the upload queue releases them at once (while the uploads are still
// stalled, so it is the stop that releases them and not a drain), the run returns without panic, the final state and
// snapshot save works, and a resumed run transfers what the stopped run did not.
func TestStopGracefullyReleasesBuildersWaitingOnTheUploadLimit(t *testing.T) {
	w := startStalledWalk(t)
	w.awaitBuildersBlockedOnTheLimit(t)
	require.Greater(t, w.run.pc.chunkBuilderProducerConsumer.ActiveThreads(), uint32(0), "the builders should be waiting on the limit")
	stateManager := w.run.phase.stateManager

	w.run.stop()
	require.True(t, waitForCondition(stopReturnTimeout, func() bool { return w.run.pc.chunkBuilderProducerConsumer.ActiveThreads() == 0 }),
		"the builders waiting on the upload limit were not released by the stop:\n"+allGoroutines())

	// The transfers in flight finish, and the run returns.
	close(w.executor.gate)
	_, finished := w.run.wait()
	require.True(t, finished, "the stopped walk did not return:\n"+allGoroutines())
	require.True(t, waitForCondition(5*time.Second, func() bool { return w.executor.started.Load() >= 2 }))
	assert.LessOrEqual(t, w.counter.maxBacklog.Load(), int64(testUploadQueueLimit))
	require.NoError(t, stateManager.SaveStateAndSnapshots(), "the final save failed")

	// Resume: the walk goes on from the snapshot and everything that was not transferred is.
	w.srv.resetVisits()
	require.NoError(t, stateManager.SetRepoState(saturationRepoKey, 0, 0, false, false))
	require.True(t, stateManager.WasSnapshotLoaded())
	resumedExecutor := newRecordingExecutor()
	resumed := startWalk(t, stateManager, w.srv, resumedExecutor)
	_, finished = resumed.wait()
	require.True(t, finished, "the resumed run did not return")
	// The stop released builders that had already counted a file in their folder's node and not handed it over. The node stays
	// unfinished, so the resumed run has to transfer those files: some files must be transferred only by the resumed run
	// (otherwise the stop did not happen while builders were waiting), and none may be left behind.
	transferredOnlyByResumedRun := 0
	for _, file := range w.tree.files {
		transferredByStoppedRun := w.executor.fileTransferred(file)
		transferredByResumedRun := resumedExecutor.fileTransferred(file)
		assert.True(t, transferredByStoppedRun || transferredByResumedRun,
			"file '%s' was transferred by neither the stopped run nor the resumed one", file)
		if !transferredByStoppedRun && transferredByResumedRun {
			transferredOnlyByResumedRun++
		}
	}
	assert.Positive(t, transferredOnlyByResumedRun, "the stop left no file for the resumed run: the stop did not release waiting builders")
}
