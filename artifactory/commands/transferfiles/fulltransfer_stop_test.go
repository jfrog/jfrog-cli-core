package transferfiles

// JFMIG-158, CAP-4: a graceful stop of the Phase 1 folder walk must return, never panic, and leave a snapshot that a
// resumed run can finish from.
//
// The stress test drives the real phase.run() (doTransfer, the errors writer, the polling go routine, both runners)
// and stops it the way the Ctrl-C handler does, while the builder and uploader threads are alive and both queues hold
// a large backlog. A stop that races with live consumers used to hang forever (gofrog's non-forced Cancel drains the
// queue while the consumers keep taking tasks from it), so every wait here is bounded.

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jfrog/jfrog-cli-core/v2/artifactory/commands/transferfiles/api"
	"github.com/jfrog/jfrog-cli-core/v2/artifactory/commands/transferfiles/state"
	"github.com/jfrog/jfrog-cli-core/v2/utils/tests"
	"github.com/jfrog/jfrog-client-go/utils/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	stopStressIterations = 300
	// A stop of a healthy run returns in milliseconds. A hang never returns.
	stopReturnTimeout = 30 * time.Second
)

// phaseRun is one call of fullTransferPhase.run(), the way the transfer command makes it.
type phaseRun struct {
	phase  *fullTransferPhase
	cancel context.CancelFunc
	done   chan error
}

func startPhaseRun(t *testing.T, stateManager *state.TransferStateManager, srv *aqlTreeServer, executor fileTransferExecutor, iteration int) *phaseRun {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	pcWrapper := newProducerConsumerWrapper()
	phase := &fullTransferPhase{phaseBase: phaseBase{
		context:      ctx,
		fileTransfer: executor,
		stateManager: stateManager,
		repoKey:      saturationRepoKey,
		srcRtDetails: srv.details,
		pcDetails:    &pcWrapper,
		// The errors files of a run are named after its start time.
		startTime:              time.Now().Add(time.Duration(iteration) * time.Millisecond),
		locallyGeneratedFilter: &locallyGeneratedFilter{enabled: false},
	}}
	run := &phaseRun{phase: phase, cancel: cancel, done: make(chan error, 1)}
	go func() { run.done <- phase.run() }()
	return run
}

// stop does what the Ctrl-C handler does: cancel the command's context, then stop the phase.
func (run *phaseRun) stop() {
	run.cancel()
	run.phase.StopGracefully()
}

func allGoroutines() string {
	buf := make([]byte, 1<<22)
	return string(buf[:runtime.Stack(buf, true)])
}

func setPollInterval(t *testing.T, interval time.Duration) {
	previous := threadsUpdatePollInterval
	threadsUpdatePollInterval = interval
	t.Cleanup(func() { threadsUpdatePollInterval = previous })
}

// newStressTree builds a tree whose root and level-1 folders hold 'width' sub-folders, and where every folder holds
// 'files' files, so that both the builder queue and the uploader queue build up a backlog.
func newStressTree(width, files int) *aqlTree {
	tr := newAqlTree()
	addFiles := func(folder string) {
		for i := 0; i < files; i++ {
			tr.addFile(folder, fmt.Sprintf("file%d", i))
		}
	}
	addFiles(".")
	for i := 0; i < width; i++ {
		l1 := tr.addFolder(".", fmt.Sprintf("d%04d", i))
		addFiles(l1)
		for j := 0; j < width; j++ {
			l2 := tr.addFolder(l1, fmt.Sprintf("d%04d", j))
			addFiles(l2)
		}
	}
	return tr
}

// Stops the real phase run 300 times in a row at varying points of a walk, with live consumers and a large backlog in
// the queues, and checks that every stop returns an interruption error, that the final state save works, that nothing
// panics, and that a stop does not flood the log with one error per dropped task.
// Both queue sizes are covered: a queue that never fills, builder queues that saturate (the walk then explores folders
// itself), and an uploader queue that fills (the builders then block handing files over).
func TestStopGracefullyStress(t *testing.T) {
	_, _, previousLog := tests.RedirectLogOutputToBuffer()
	defer log.SetLogger(previousLog)
	setPollInterval(t, 5*time.Millisecond)

	for _, tc := range []struct {
		name             string
		builderCapacity  uint
		uploaderCapacity uint
	}{
		{"queues not saturated", 1_000_000, 1_000_000},
		{"builder queue of 5", 5, 1_000_000},
		{"uploader queue saturated", 1_000_000, 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setQueueCapacities(t, tc.builderCapacity, tc.uploaderCapacity)
			setThreads(t, 12, 8)
			tree := newStressTree(100, 2)
			srv := newAqlTreeServer(t, tree)
			stateManager := initSaturationState(t)
			logBuffer, errBuffer, _ := tests.RedirectLogOutputToBuffer()

			stopped := 0
			for i := 0; i < stopStressIterations; i++ {
				srv.resetVisits()
				require.NoError(t, stateManager.SetRepoState(saturationRepoKey, 0, 0, false, true))
				executor := newRecordingExecutor()
				executor.work = 30 * time.Microsecond
				run := startPhaseRun(t, stateManager, srv, executor, i)

				// Stop at a different point of the walk in each iteration.
				stopAfterAqlCalls := int64(5 + (i*7)%60)
				require.True(t, waitForCondition(30*time.Second, func() bool { return srv.total.Load() >= stopAfterAqlCalls }),
					"iteration %d: the walk made only %d AQL calls", i, srv.total.Load())
				run.stop()

				select {
				case err := <-run.done:
					var interruption *InterruptionErr
					if errors.As(err, &interruption) {
						stopped++
					}
					// The stop may lose a race against a walk that already failed or finished, but it never ends in
					// anything but an interruption or a clean end.
					if err != nil {
						assert.ErrorAs(t, err, &interruption, "iteration %d", i)
					}
				case <-time.After(stopReturnTimeout):
					require.FailNow(t, fmt.Sprintf("iteration %d: StopGracefully did not make the phase return after %s", i, stopReturnTimeout), allGoroutines())
				}
				require.NoError(t, stateManager.SaveStateAndSnapshots(), "iteration %d: the final save failed", i)
				run.cancel()
			}
			assert.Equal(t, stopStressIterations, stopped, "every walk should have been interrupted")

			// Nothing is logged per dropped task: a stop reports a handful of errors (in-flight requests), not thousands.
			errorLines := strings.Count(logBuffer.String()+errBuffer.String(), "[Error]")
			assert.Less(t, errorLines, stopStressIterations*60, "a stop should not log one error per dropped task")
		})
	}

	// The runners of the stopped phases close: none of their consumer threads is left.
	// (Other goroutines remain for a while: HTTP connections of the mock server, and gofrog's 10 seconds timers.)
	assert.True(t, waitForCondition(20*time.Second, func() bool {
		return !strings.Contains(allGoroutines(), "parallel.(*runner).addThread")
	}), "consumer threads of the stopped runners are still alive")
}

// ---- A folder whose listing was cut short by a stop must not be marked as fully explored ----

// When a stop cuts a folder's listing short, the folder is left 'exploring' instead of being marked 'done exploring'.
// Otherwise the files that were already handed over complete it, it is persisted as completed with only part of its
// children, and a resumed run skips it: its remaining files are never transferred.
func TestFolderWalkStopMidListingLeavesFolderExploringAndResumeTransfersTheRest(t *testing.T) {
	for _, tc := range []struct {
		name            string
		builderCapacity uint
	}{
		{"queued folder", 1_000_000},
		// The queue is taken by a0, so b is explored by the thread that found it.
		{"inline folder", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setQueueCapacities(t, tc.builderCapacity, 1_000_000)
			setThreads(t, 1, 4)
			tree := newAqlTree()
			tree.addFolder(".", "a0")
			b := tree.addFolder(".", "b")
			for _, name := range []string{"f1", "f2", "f3", "f4"} {
				tree.addFile(b, name)
			}
			srv := newAqlTreeServer(t, tree)
			stateManager := initSaturationState(t)
			// f1 and f2 are in flight (and ignore the stop, like the transfer of a large file) when the stop comes.
			executor := newRecordingExecutor()
			executor.gate = make(chan struct{})
			executor.ignoreContext = true

			runReady := make(chan *walkRun)
			hookCalled := make(chan struct{})
			options := walkOptions{
				delayedArtifactsChannelMng: &DelayedArtifactsChannelMng{channel: make(chan api.FileRepresentation, 10)},
				shouldDelayFunctions: []shouldDelayUpload{func(name string) bool {
					if name != "f3" {
						return false
					}
					// The stop lands inside the item loop of 'b', once f1 and f2 are in flight: f3 and f4 are never reached.
					for executor.started.Load() < 2 {
						time.Sleep(time.Millisecond)
					}
					run := <-runReady
					run.stop()
					close(hookCalled)
					// f3 is delayed, so it is not handed to the uploader.
					return true
				}},
			}
			run := startWalkWithOptions(t, stateManager, srv, executor, options)
			runReady <- run

			<-hookCalled
			// The builders are done with the stopped listing. Only then do the in-flight files finish.
			require.True(t, waitForCondition(5*time.Second, func() bool { return run.pc.chunkBuilderProducerConsumer.ActiveThreads() == 0 }))
			time.Sleep(100 * time.Millisecond)
			close(executor.gate)
			_, finished := run.wait(saturationWalkTimeout)
			require.True(t, finished, "the stopped walk did not return")
			require.True(t, waitForCondition(5*time.Second, func() bool { return executor.fileTransferred("b/f1") && executor.fileTransferred("b/f2") }))
			bNode, err := stateManager.LookUpNode("b")
			require.NoError(t, err)
			// Give the bookkeeping of the finished transfers time to complete the folder, if it is going to.
			waitForCondition(300*time.Millisecond, func() bool {
				completed, _ := bNode.IsCompleted()
				return completed
			})
			completed, err := bNode.IsCompleted()
			require.NoError(t, err)
			assert.False(t, completed, "the folder was listed only up to f2, so it must not be completed")
			// 'b' may no longer be found once it completed (a completed root drops its children), so the root is checked too.
			root, err := stateManager.LookUpNode(".")
			require.NoError(t, err)
			rootCompleted, err := root.IsCompleted()
			require.NoError(t, err)
			assert.False(t, rootCompleted, "the folder was listed only up to f2, so the root must not be completed")
			require.NoError(t, stateManager.SaveStateAndSnapshots())

			// Resume: the folder is explored again, and what the first run never reached is transferred.
			srv.resetVisits()
			require.NoError(t, stateManager.SetRepoState(saturationRepoKey, 0, 0, false, false))
			require.True(t, stateManager.WasSnapshotLoaded())
			resumedExecutor := newRecordingExecutor()
			resumed := startWalk(t, stateManager, srv, resumedExecutor)
			_, finished = resumed.wait(saturationWalkTimeout)
			require.True(t, finished, "the resumed run did not return")
			// The run may return while the last transfers are still being handled: wait for them.
			root, err = stateManager.LookUpNode(".")
			require.NoError(t, err)
			assert.True(t, waitForCondition(5*time.Second, func() bool {
				completed, _ := root.IsCompleted()
				return completed
			}), "the resumed run should complete the root")
			assert.True(t, resumedExecutor.fileTransferred("b/f3"), "f3 should be transferred by the resumed run")
			assert.True(t, resumedExecutor.fileTransferred("b/f4"), "f4 should be transferred by the resumed run")
		})
	}
}

// A stop that lands while the LAST item of the LAST page is being handled must not mark the folder as listed either.
// The item loop checks the stop before each item, and the delay functions check it again before the item is handed over,
// so a stop in between drops the last item without any later check noticing: the page loop ends because it was the last page.
// The folder would then be marked done exploring, completed by the files that were handed over, and a resumed run would skip it.
func TestFolderWalkStopOnLastItemOfLastPageLeavesFolderExploringAndResumeTransfersIt(t *testing.T) {
	setQueueCapacities(t, 1_000_000, 1_000_000)
	setThreads(t, 1, 4)
	tree := newAqlTree()
	b := tree.addFolder(".", "b")
	tree.addFile(b, "f1")
	tree.addFile(b, "f2")
	srv := newAqlTreeServer(t, tree)
	stateManager := initSaturationState(t)
	// f1 is in flight (and ignores the stop, like the transfer of a large file) when the stop comes.
	executor := newRecordingExecutor()
	executor.gate = make(chan struct{})
	executor.ignoreContext = true

	runReady := make(chan *walkRun)
	hookCalled := make(chan struct{})
	options := walkOptions{
		delayedArtifactsChannelMng: &DelayedArtifactsChannelMng{channel: make(chan api.FileRepresentation, 10)},
		// Two delay functions: the stop lands inside the first one for f2, so the item loop's own check had passed, and the
		// check before the second function drops f2.
		shouldDelayFunctions: []shouldDelayUpload{
			func(name string) bool {
				if name != "f2" {
					return false
				}
				for executor.started.Load() < 1 {
					time.Sleep(time.Millisecond)
				}
				run := <-runReady
				run.stop()
				close(hookCalled)
				return false
			},
			func(string) bool { return false },
		},
	}
	run := startWalkWithOptions(t, stateManager, srv, executor, options)
	runReady <- run

	<-hookCalled
	require.True(t, waitForCondition(5*time.Second, func() bool { return run.pc.chunkBuilderProducerConsumer.ActiveThreads() == 0 }))
	time.Sleep(100 * time.Millisecond)
	close(executor.gate)
	_, finished := run.wait(saturationWalkTimeout)
	require.True(t, finished, "the stopped walk did not return")
	require.True(t, waitForCondition(5*time.Second, func() bool { return executor.fileTransferred("b/f1") }))
	assert.False(t, executor.fileTransferred("b/f2"), "f2 was dropped by the stop")
	// Give the bookkeeping of the finished transfer time to complete the folder, if it is going to.
	root, err := stateManager.LookUpNode(".")
	require.NoError(t, err)
	waitForCondition(300*time.Millisecond, func() bool {
		completed, _ := root.IsCompleted()
		return completed
	})
	rootCompleted, err := root.IsCompleted()
	require.NoError(t, err)
	assert.False(t, rootCompleted, "f2 was never handed over, so the root must not be completed")
	require.NoError(t, stateManager.SaveStateAndSnapshots())

	// Resume: the folder must be explored again, and f2 transferred.
	srv.resetVisits()
	require.NoError(t, stateManager.SetRepoState(saturationRepoKey, 0, 0, false, false))
	require.True(t, stateManager.WasSnapshotLoaded())
	resumedExecutor := newRecordingExecutor()
	resumed := startWalk(t, stateManager, srv, resumedExecutor)
	_, finished = resumed.wait(saturationWalkTimeout)
	require.True(t, finished, "the resumed run did not return")
	assert.Contains(t, srv.visitedPaths(), "b", "the resumed run must explore the folder again")
	assert.True(t, waitForCondition(5*time.Second, func() bool { return resumedExecutor.fileTransferred("b/f2") }),
		"f2 should be transferred by the resumed run")
}
