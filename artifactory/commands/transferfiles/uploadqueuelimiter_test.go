package transferfiles

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jfrog/jfrog-cli-core/v2/artifactory/commands/transferfiles/api"
	clientUtils "github.com/jfrog/jfrog-client-go/utils"
	"github.com/jfrog/jfrog-client-go/utils/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// JFMIG-159: unit tests of the limiter that bounds the upload tasks waiting in the uploader queue.

func fixedLimit(limit int64) func() int64 { return func() int64 { return limit } }

func neverStop() bool { return false }

func TestUploadQueueLimiterNeverExceedsLimitUnderConcurrency(t *testing.T) {
	const limit, goroutines, rounds = 5, 40, 20
	limiter := newUploadQueueLimiter(fixedLimit(limit))
	var inside, maxInside atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				if limiter.reserve(neverStop) {
					t.Error("reserve reported a stop, but nothing stopped")
					return
				}
				current := inside.Add(1)
				for {
					previous := maxInside.Load()
					if current <= previous || maxInside.CompareAndSwap(previous, current) {
						break
					}
				}
				time.Sleep(100 * time.Microsecond)
				inside.Add(-1)
				limiter.release()
			}
		}()
	}
	wg.Wait()
	assert.LessOrEqual(t, maxInside.Load(), int64(limit), "more reservations were held at once than the limit")
	assert.EqualValues(t, limit, maxInside.Load(), "the limit should have been reached by this load")
	assert.Zero(t, limiter.pendingCount())
}

func TestUploadQueueLimiterTryReserveRespectsLimit(t *testing.T) {
	limiter := newUploadQueueLimiter(fixedLimit(2))
	assert.True(t, limiter.tryReserve())
	assert.True(t, limiter.tryReserve())
	assert.False(t, limiter.tryReserve())
	limiter.release()
	assert.True(t, limiter.tryReserve())
}

// A waiter holds no place: when the stop releases it, the pending count is unchanged.
func TestUploadQueueLimiterStopReleasesWaiters(t *testing.T) {
	limiter := newUploadQueueLimiter(fixedLimit(1))
	require.False(t, limiter.reserve(neverStop))
	var stop atomic.Bool
	const waiters = 10
	results := make(chan bool, waiters)
	for i := 0; i < waiters; i++ {
		go func() { results <- limiter.reserve(stop.Load) }()
	}
	select {
	case <-results:
		t.Fatal("a waiter returned although the limiter is full and nothing stopped")
	case <-time.After(100 * time.Millisecond):
	}
	stop.Store(true)
	for i := 0; i < waiters; i++ {
		select {
		case stopped := <-results:
			assert.True(t, stopped, "a released waiter should report the stop")
		case <-time.After(5 * time.Second):
			t.Fatal("the stop did not release all waiters")
		}
	}
	assert.EqualValues(t, 1, limiter.pendingCount(), "a stopped waiter must not keep a reservation")
}

// The limit is read at wait time: a waiter is let in when the limit grows, and when it shrinks nobody gets in until the
// backlog is below the new limit.
func TestUploadQueueLimiterFollowsLimitChanges(t *testing.T) {
	var limit atomic.Int64
	limit.Store(1)
	limiter := newUploadQueueLimiter(limit.Load)
	require.False(t, limiter.reserve(neverStop))

	admitted := make(chan struct{})
	go func() {
		limiter.reserve(neverStop)
		close(admitted)
	}()
	select {
	case <-admitted:
		t.Fatal("admitted above the limit")
	case <-time.After(100 * time.Millisecond):
	}
	limit.Store(2)
	select {
	case <-admitted:
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter was not admitted after the limit grew")
	}
	assert.EqualValues(t, 2, limiter.pendingCount())

	// Shrink below the backlog: nothing is admitted until the backlog drops under the new limit.
	limit.Store(1)
	assert.False(t, limiter.tryReserve())
	limiter.release()
	assert.False(t, limiter.tryReserve(), "pending (1) is not below the limit (1)")
	limiter.release()
	assert.True(t, limiter.tryReserve())
}

func TestDefaultUploadQueueLimit(t *testing.T) {
	setUploadQueueLimitOverride(t, 0)
	for _, tc := range []struct {
		name     string
		threads  int
		capacity uint
		override int64
		expected int64
	}{
		{"multiplier of the threads", 8, 1_000_000, 0, 8 * uploadBacklogPerThread},
		{"default threads", 16, tasksMaxCapacity, 0, 16 * uploadBacklogPerThread},
		{"clamped to the queue capacity", 8, 100, 0, 100},
		{"at least one", 8, 0, 0, 1},
		{"no threads is one thread", 0, 1_000_000, 0, uploadBacklogPerThread},
		{"override", 8, 1_000_000, 7, 7},
		{"override clamped to the capacity", 8, 5, 7, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setThreads(t, 4, tc.threads)
			setUploadQueueLimitOverride(t, tc.override)
			assert.Equal(t, tc.expected, defaultUploadQueueLimit(tc.capacity)())
		})
	}
	// The threads can change while the phase runs: the limit follows them.
	setThreads(t, 4, 2)
	limit := defaultUploadQueueLimit(1_000_000)
	assert.EqualValues(t, 2*uploadBacklogPerThread, limit())
	setChunkUploaderThreads(5)
	assert.EqualValues(t, 5*uploadBacklogPerThread, limit())
}

func TestNilUploadQueueLimiterDoesNotLimit(t *testing.T) {
	var limiter *uploadQueueLimiter
	assert.False(t, limiter.reserve(neverStop))
	assert.True(t, limiter.tryReserve())
	limiter.release()
	assert.Zero(t, limiter.pendingCount())
}

func newUploadTestWrapper(t *testing.T, limit int64) (*producerConsumerWrapper, *atomic.Bool) {
	runner, stopped := newStopAwareRunnerForTest(1, 100)
	t.Cleanup(func() { runner.Done() })
	return &producerConsumerWrapper{
		chunkUploaderProducerConsumer: runner,
		errorsQueue:                   clientUtils.NewErrorsQueue(1),
		stopped:                       stopped,
		uploadQueue:                   newUploadQueueLimiter(fixedLimit(limit)),
	}, stopped
}

// The reservation is held while the task is queued and given back when the task starts, not when it ends.
func TestAddUploadTaskReleasesReservationWhenTaskStarts(t *testing.T) {
	pc, _ := newUploadTestWrapper(t, 2)
	started, finish := make(chan struct{}), make(chan struct{})
	go pc.chunkUploaderProducerConsumer.Run()

	require.NoError(t, pc.addUploadTask(func(int) error {
		close(started)
		<-finish
		return nil
	}, "repo", neverStop))
	<-started
	assert.True(t, waitForCondition(5*time.Second, func() bool { return pc.uploadQueue.pendingCount() == 0 }),
		"the reservation should be given back once the task started, although it is still running")
	close(finish)
}

// A reservation that cannot be used is given back: the runner refused the task.
func TestAddUploadTaskReleasesReservationWhenAddFails(t *testing.T) {
	pc, stopped := newUploadTestWrapper(t, 2)
	stopped.Store(true)
	err := pc.addUploadTask(func(int) error { return nil }, "repo", neverStop)
	assert.ErrorIs(t, err, errRunnerStopped)
	assert.Zero(t, pc.uploadQueue.pendingCount())
}

// A producer that waits on a full limiter learns about the stop as errRunnerStopped, which every producer already handles
// as 'stop quietly', and takes no place.
func TestAddUploadTaskReturnsRunnerStoppedWhenStoppedWhileWaiting(t *testing.T) {
	pc, _ := newUploadTestWrapper(t, 1)
	// The runner is not running: the first task stays queued and keeps the only place.
	require.NoError(t, pc.addUploadTask(func(int) error { return nil }, "repo", neverStop))
	var stop atomic.Bool
	result := make(chan error, 1)
	go func() { result <- pc.addUploadTask(func(int) error { return nil }, "repo", stop.Load) }()
	select {
	case err := <-result:
		t.Fatalf("the add did not wait for room, it returned: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	stop.Store(true)
	select {
	case err := <-result:
		assert.ErrorIs(t, err, errRunnerStopped)
	case <-time.After(5 * time.Second):
		t.Fatal("the stop did not release the waiting add")
	}
	assert.EqualValues(t, 1, pc.uploadQueue.pendingCount())
}

// Reports that the cap engaged once per phase run, not once per file.
func TestUploadQueueLogsOnceWhenItEngages(t *testing.T) {
	outBuffer, errBuffer, previousLog := redirectLogToSafeBuffers()
	defer log.SetLogger(previousLog)
	pc, _ := newUploadTestWrapper(t, 1)
	// The runner is not running: the first task stays queued and keeps the only place.
	require.NoError(t, pc.addUploadTask(func(int) error { return nil }, "repo", neverStop))
	for i := 0; i < 3; i++ {
		var stop atomic.Bool
		done := make(chan error, 1)
		go func() { done <- pc.addUploadTask(func(int) error { return nil }, "repo", stop.Load) }()
		time.Sleep(3 * uploadQueueWaitInterval)
		stop.Store(true)
		select {
		case err := <-done:
			require.ErrorIs(t, err, errRunnerStopped)
		case <-time.After(5 * time.Second):
			t.Fatal("the stop did not release the waiting add")
		}
	}
	logged := outBuffer.String() + errBuffer.String()
	assert.Equal(t, 1, strings.Count(logged, "reached its limit"), logged)
}

// The graceful stop of the wrapper alone releases a waiting producer: neither the context is cancelled nor the stop function
// of the phase reports anything.
func TestAddUploadTaskReleasedByWrapperStopAlone(t *testing.T) {
	pc, stopped := newUploadTestWrapper(t, 1)
	// The runner is not running: the first task stays queued and keeps the only place.
	require.NoError(t, pc.addUploadTask(func(int) error { return nil }, "repo", neverStop))
	result := make(chan error, 1)
	go func() { result <- pc.addUploadTask(func(int) error { return nil }, "repo", neverStop) }()
	select {
	case err := <-result:
		t.Fatalf("the add did not wait for room, it returned: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	stopped.Store(true)
	select {
	case err := <-result:
		assert.ErrorIs(t, err, errRunnerStopped)
	case <-time.After(5 * time.Second):
		t.Fatal("the wrapper stop alone did not release the waiting add")
	}
	assert.EqualValues(t, 1, pc.uploadQueue.pendingCount())
}

// A producer that is not a task of the builder runner (the include-patterns action goroutine, delayed artifacts, errors retry,
// files diff) is held back by the limiter while the uploads are slow, and everything it adds is uploaded once they proceed.
func TestUploadQueueLimitsProducerThatIsNotABuilderTask(t *testing.T) {
	const limit, files = 2, 12
	pc, _ := newUploadTestWrapper(t, limit)
	gate := make(chan struct{})
	var releaseGate sync.Once
	openGate := func() { releaseGate.Do(func() { close(gate) }) }
	defer openGate()
	var ran atomic.Int64
	go pc.chunkUploaderProducerConsumer.Run()

	producerDone := make(chan error, 1)
	go func() {
		for i := 0; i < files; i++ {
			err := pc.addUploadTask(func(int) error {
				<-gate
				ran.Add(1)
				return nil
			}, "repo", neverStop)
			if err != nil {
				producerDone <- err
				return
			}
		}
		producerDone <- nil
	}()

	// One upload thread is stalled on the gate and the queue holds up to the limit: the producer cannot get further.
	select {
	case err := <-producerDone:
		t.Fatalf("the producer was not held back by the limiter, it returned: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	assert.LessOrEqual(t, pc.uploadQueue.pendingCount(), int64(limit))

	openGate()
	select {
	case err := <-producerDone:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the producer did not finish after the uploads proceeded")
	}
	assert.True(t, waitForCondition(10*time.Second, func() bool { return ran.Load() == files }), "ran %d of %d uploads", ran.Load(), files)
	assert.True(t, waitForCondition(5*time.Second, func() bool { return pc.uploadQueue.pendingCount() == 0 }))
}

// Phases 2 and 3 (delayed artifacts, errors retry, files diff) stop through the cancelled context, without the wrapper's stop
// flag: transferFiles must return quietly and take no place.
func TestTransferFilesReleasedByContextCancelAlone(t *testing.T) {
	pc, stopped := newUploadTestWrapper(t, 1)
	// The runner is not running: the first task keeps the only place.
	require.NoError(t, pc.addUploadTask(func(int) error { return nil }, "repo", neverStop))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	base := phaseBase{context: ctx, repoKey: "repo"}
	type outcome struct {
		shouldStop bool
		err        error
	}
	done := make(chan outcome, 1)
	go func() {
		shouldStop, err := transferFiles([]api.FileRepresentation{{Repo: "repo", Path: "a", Name: "b"}}, base,
			delayUploadHelper{delayedArtifactsChannelMng: &DelayedArtifactsChannelMng{}}, nil, pc)
		done <- outcome{shouldStop, err}
	}()
	select {
	case <-done:
		t.Fatal("transferFiles returned without waiting for room")
	case <-time.After(150 * time.Millisecond):
	}
	require.False(t, stopped.Load(), "this test is about a stop without the wrapper's stop flag")
	cancel()
	select {
	case res := <-done:
		assert.True(t, res.shouldStop)
		assert.NoError(t, res.err)
	case <-time.After(5 * time.Second):
		t.Fatal("the context cancel did not release transferFiles")
	}
	assert.EqualValues(t, 1, pc.uploadQueue.pendingCount())
}

// Cancel(true) on the uploader runner (phase.StopGracefully) drains the queued tasks without running or releasing them, so
// the pending count stays up. A waiting producer must still be released, and a late producer turned away.
func TestUploaderCancelDoesNotHangWaitingProducer(t *testing.T) {
	const limit = 3
	pc, _ := newUploadTestWrapper(t, limit)
	started, finish := make(chan struct{}), make(chan struct{})
	var releaseFinish sync.Once
	defer func() { releaseFinish.Do(func() { close(finish) }) }()
	go pc.chunkUploaderProducerConsumer.Run()
	var once atomic.Bool
	stalled := func(int) error {
		if once.CompareAndSwap(false, true) {
			close(started)
		}
		<-finish
		return nil
	}
	require.NoError(t, pc.addUploadTask(stalled, "repo", neverStop))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the uploader did not start the first task")
	}
	// The only thread is stalled: the next tasks stay queued and fill the limit.
	for i := 0; i < limit; i++ {
		require.NoError(t, pc.addUploadTask(func(int) error { return nil }, "repo", neverStop))
	}
	require.EqualValues(t, limit, pc.uploadQueue.pendingCount())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := func() bool { return ctx.Err() != nil }
	waiter := make(chan error, 1)
	go func() { waiter <- pc.addUploadTask(func(int) error { return nil }, "repo", stop) }()
	select {
	case err := <-waiter:
		t.Fatalf("the producer did not wait for room, it returned: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	// What the command does on an interruption: cancel the context, then stop the phase gracefully.
	cancel()
	pc.chunkUploaderProducerConsumer.Cancel(true)
	select {
	case err := <-waiter:
		assert.ErrorIs(t, err, errRunnerStopped)
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting producer was not released")
	}
	// A late producer is turned away quietly, whatever the pending count.
	lateResult := make(chan error, 1)
	go func() { lateResult <- pc.addUploadTask(func(int) error { return nil }, "repo", stop) }()
	select {
	case err := <-lateResult:
		assert.ErrorIs(t, err, errRunnerStopped)
	case <-time.After(5 * time.Second):
		t.Fatal("a late producer hung")
	}
}

// The limit reads the number of uploader threads from the builder goroutines while the settings poller updates it.
func TestUploadQueueLimitIsRaceFreeWithThreadsUpdates(t *testing.T) {
	setUploadQueueLimitOverride(t, 0)
	setThreads(t, 2, 2)
	limiter := newUploadQueueLimiter(defaultUploadQueueLimit(1_000_000))
	stop := make(chan struct{})
	pollerDone := make(chan struct{})
	go func() { // what periodicallyUpdateThreadsAndStopStatus does
		defer close(pollerDone)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				setChunkUploaderThreads(2 + i%3)
				time.Sleep(100 * time.Microsecond)
			}
		}
	}()
	for i := 0; i < 500; i++ { // a builder reserving places
		if limiter.tryReserve() {
			limiter.release()
		}
		time.Sleep(10 * time.Microsecond)
	}
	close(stop)
	select {
	case <-pollerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the poller did not stop")
	}
}
