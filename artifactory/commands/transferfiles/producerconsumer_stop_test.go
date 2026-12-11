package transferfiles

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jfrog/gofrog/parallel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// JFMIG-158, CAP-4: how the runners behave when a phase is stopped gracefully.
// The stop of the Phase 1 folder walk does not cancel the runners (see stopAwareRunner), and Phases 2 and 3 keep the stop of phaseBase.

func newStopAwareRunnerForTest(threads int, capacity uint) (*stopAwareRunner, *atomic.Bool) {
	stopped := &atomic.Bool{}
	runner := parallel.NewRunner(threads, capacity, false)
	runner.SetFinishedNotification(true)
	return &stopAwareRunner{Runner: runner, stopped: stopped}, stopped
}

// Before the stop the tasks run, the tasks that are queued when it comes are skipped, and after it nothing can be added: both
// add variants return 'runner stopped', so that a producer that is not a task of the runner (and so is not waited for) learns
// that it must stop, instead of adding to a queue that is about to be closed (it would panic). Nothing is cancelled.
func TestStopAwareRunnerSkipsQueuedTasksAndRefusesNewOnesOnceStopped(t *testing.T) {
	runner, stopped := newStopAwareRunnerForTest(1, 10)
	var ran atomic.Int64
	var errorsHandled atomic.Int64
	task := func(int) error {
		ran.Add(1)
		return assert.AnError
	}
	onError := func(error) { errorsHandled.Add(1) }

	_, err := runner.AddTask(task)
	require.NoError(t, err)
	_, err = runner.AddTaskWithError(task, onError)
	require.NoError(t, err)
	stopped.Store(true)
	// Nothing is cancelled, but nothing new is accepted either.
	_, err = runner.AddTask(task)
	assert.EqualError(t, err, "runner stopped")
	_, err = runner.AddTaskWithError(task, onError)
	assert.EqualError(t, err, "runner stopped")
	runner.Done()
	runner.Run()

	assert.Zero(t, ran.Load(), "no task had started when the stop came, so none should run")
	assert.Zero(t, errorsHandled.Load())

	runner, _ = newStopAwareRunnerForTest(1, 10)
	_, err = runner.AddTaskWithError(task, onError)
	require.NoError(t, err)
	runner.Done()
	runner.Run()
	assert.EqualValues(t, 1, ran.Load(), "a task added before any stop should run")
	assert.EqualValues(t, 1, errorsHandled.Load())
}

// A producer blocked on a full queue is released by the runner's own threads once the stop makes the queued tasks
// instant, the runner finishes by itself, and closing it afterwards does not panic. Nothing is cancelled and nothing
// waits for a timeout.
func TestStopAwareRunnerStopWithBlockedProducerAndLiveConsumers(t *testing.T) {
	runner, stopped := newStopAwareRunnerForTest(2, 1)
	release := make(chan struct{})
	var ran atomic.Int64
	slowTask := func(int) error { //nolint:unparam // the signature is fixed by the runner
		<-release
		ran.Add(1)
		return nil
	}
	// Both threads are busy and the queue is full, so the next add blocks.
	go runner.Run()
	for i := 0; i < 3; i++ {
		_, err := runner.AddTask(slowTask)
		require.NoError(t, err)
	}
	require.True(t, waitForCondition(5*time.Second, func() bool { return runner.ActiveThreads() == 2 }))
	blockedAdd := make(chan error, 1)
	go func() {
		_, err := runner.AddTask(slowTask)
		blockedAdd <- err
	}()
	select {
	case addErr := <-blockedAdd:
		require.Failf(t, "the producer was not blocked on the full queue", "add returned: %v", addErr)
	case <-time.After(200 * time.Millisecond):
	}

	stopped.Store(true)
	close(release) // the tasks that were running return
	select {
	case err := <-blockedAdd:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.Fail(t, "the blocked producer was not released")
	}
	// Its next add is refused, instead of landing in a queue that is about to be closed.
	_, err := runner.AddTask(slowTask)
	assert.EqualError(t, err, "runner stopped")
	// The runner finishes by itself, and only then is it closed.
	select {
	case <-runner.GetFinishedNotification():
	case <-time.After(5 * time.Second):
		require.Fail(t, "the runner did not finish")
	}
	assert.NotPanics(t, runner.Done)
	assert.EqualValues(t, 2, ran.Load(), "only the two tasks that had started ran")
}

// The stop of the Phase 1 walk skips the queued tasks of both runners, and does not cancel either of them.
func TestFullTransferPhaseStopGracefullyDoesNotCancelRunners(t *testing.T) {
	pcWrapper := newProducerConsumerWrapper()
	phase := &fullTransferPhase{phaseBase: phaseBase{pcDetails: &pcWrapper}}
	var ran atomic.Int64
	task := func(int) error {
		ran.Add(1)
		return nil
	}
	_, err := pcWrapper.chunkBuilderProducerConsumer.AddTask(task)
	require.NoError(t, err)

	assert.NotPanics(t, phase.StopGracefully)
	assert.NotPanics(t, phase.StopGracefully)

	// Both runners refuse new tasks, without having been cancelled.
	_, err = pcWrapper.chunkBuilderProducerConsumer.AddTask(task)
	assert.EqualError(t, err, "runner stopped")
	_, err = pcWrapper.chunkUploaderProducerConsumer.AddTaskWithError(task, pcWrapper.errorsQueue.AddError)
	assert.EqualError(t, err, "runner stopped")
	// Neither finished-notification was fired by the stop.
	select {
	case <-pcWrapper.chunkBuilderProducerConsumer.GetFinishedNotification():
		require.Fail(t, "the stop must not report the builder runner as finished")
	default:
	}
	done := make(chan error, 1)
	go func() { done <- runProducerConsumers(&pcWrapper, nil) }()
	select {
	case err = <-done:
		assert.NoError(t, err)
	case <-time.After(30 * time.Second):
		require.Fail(t, "runProducerConsumers did not return after the stop")
	}
	assert.Zero(t, ran.Load(), "tasks queued before the stop should not run")
}

// Phases 2 and 3 keep the stop of phaseBase: forced cancel of both runners. handleStop may stop a phase while the
// phase also stops itself, so stopping twice must be harmless.
func TestPhaseBaseStopGracefullyIsUnchanged(t *testing.T) {
	pcWrapper := newProducerConsumerWrapper()
	phase := &phaseBase{pcDetails: &pcWrapper}
	_, err := pcWrapper.chunkBuilderProducerConsumer.AddTask(func(int) error { return nil })
	require.NoError(t, err)

	assert.NotPanics(t, phase.StopGracefully)
	assert.NotPanics(t, phase.StopGracefully)
	_, err = pcWrapper.chunkBuilderProducerConsumer.AddTask(func(int) error { return nil })
	assert.EqualError(t, err, "runner stopped")
	_, err = pcWrapper.chunkUploaderProducerConsumer.AddTask(func(int) error { return nil })
	assert.EqualError(t, err, "runner stopped")
	done := make(chan error, 1)
	go func() { done <- runProducerConsumers(&pcWrapper, nil) }()
	select {
	case err = <-done:
		assert.NoError(t, err)
	case <-time.After(10 * time.Second):
		require.Fail(t, "runProducerConsumers did not return after the stop")
	}
}

// The limit of the folder queue is the capacity of the builder queue, never more, and never less: that is what
// guarantees a reserved add never blocks, and what keeps the walk identical to before below saturation.
func TestFolderQueueLimitIsTheBuilderQueueCapacity(t *testing.T) {
	for _, capacity := range []uint{1, 7, tasksMaxCapacity} {
		setQueueCapacities(t, capacity, 1)
		pcWrapper := newProducerConsumerWrapper()
		assert.EqualValues(t, capacity, pcWrapper.folderQueue.limit)
	}
	// A runner's queue holds at least one task.
	setQueueCapacities(t, 0, 1)
	pcWrapper := newProducerConsumerWrapper()
	assert.EqualValues(t, 1, pcWrapper.folderQueue.limit)

	limiter := newFolderQueueLimiter(2)
	assert.True(t, limiter.tryReserve())
	assert.True(t, limiter.tryReserve())
	assert.False(t, limiter.tryReserve())
	limiter.release()
	assert.True(t, limiter.tryReserve())

	// Concurrent reservations never exceed the limit.
	limiter = newFolderQueueLimiter(10)
	var granted atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if limiter.tryReserve() {
				granted.Add(1)
			}
		}()
	}
	wg.Wait()
	assert.EqualValues(t, 10, granted.Load())
}
