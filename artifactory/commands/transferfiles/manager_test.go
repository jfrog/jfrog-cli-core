package transferfiles

import (
	"bytes"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jfrog/jfrog-client-go/utils/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunProducerConsumers(t *testing.T) {
	// Create the producer-consumers
	producerConsumerWrapper := newProducerConsumerWrapper()

	// Add 10 tasks for the chunkBuilderProducerConsumer. Each task provides a task to the chunkUploaderProducerConsumer.
	for i := 0; i < 10; i++ {
		_, err := producerConsumerWrapper.chunkBuilderProducerConsumer.AddTask(func(int) error {
			time.Sleep(time.Millisecond * 100)
			_, err := producerConsumerWrapper.chunkUploaderProducerConsumer.AddTask(
				func(int) error {
					time.Sleep(time.Millisecond)
					return nil
				},
			)
			assert.NoError(t, err)
			return nil
		})
		assert.NoError(t, err)
	}

	// Run the producer-consumers
	err := runProducerConsumers(&producerConsumerWrapper, nil)
	assert.NoError(t, err)

	// Assert no active treads left in the producer-consumers
	assert.Zero(t, producerConsumerWrapper.chunkBuilderProducerConsumer.ActiveThreads())
	assert.Zero(t, producerConsumerWrapper.chunkUploaderProducerConsumer.ActiveThreads())
}

// A producer that is not a chunk-builder task (include-files AQL pagination, delayed artifacts) adds uploader tasks
// directly. When it is slower than the builder's idle timeout, the uploader must stay open until the producer is done.
func TestRunProducerConsumersSlowActionProducer(t *testing.T) {
	pcWrapper := newProducerConsumerWrapper()
	var executed atomic.Int32
	addTask := func() error {
		_, err := pcWrapper.chunkUploaderProducerConsumer.AddTaskWithError(func(int) error {
			executed.Add(1)
			return nil
		}, pcWrapper.errorsQueue.AddError)
		return err
	}

	var panicked any
	var addErr error
	producerDone := make(chan struct{})
	go func() {
		defer close(producerDone)
		defer func() { panicked = recover() }()
		// First page: quick tasks.
		for i := 0; i < 20; i++ {
			if addErr = addTask(); addErr != nil {
				return
			}
		}
		// Second page: slower than the builder runner's idle timeout.
		time.Sleep(13 * time.Second)
		addErr = addTask()
	}()

	assert.NoError(t, runProducerConsumers(&pcWrapper, producerDone))
	assert.Nil(t, panicked)
	assert.NoError(t, addErr)
	assert.EqualValues(t, 21, executed.Load())
}

const allFilesFoundMessage = "All files relevant to this phase were found"

// Runs a producer-consumer with one chunk builder task and returns what it logged and the error it returned.
func runProducerConsumersWithBuilderTask(t *testing.T, task func(int) error) (logOutput string, executionErr error) {
	var logBuffer bytes.Buffer
	previousLog := log.Logger
	log.SetLogger(log.NewLogger(log.DEBUG, &logBuffer))
	defer log.SetLogger(previousLog)

	pcWrapper := newProducerConsumerWrapper()
	_, err := pcWrapper.chunkBuilderProducerConsumer.AddTaskWithError(task, pcWrapper.errorsQueue.AddError)
	require.NoError(t, err)
	executionErr = runProducerConsumers(&pcWrapper, nil)
	return logBuffer.String(), executionErr
}

func TestRunProducerConsumers_logsAllFilesFoundOnSuccess(t *testing.T) {
	logOutput, err := runProducerConsumersWithBuilderTask(t, func(int) error { return nil })
	assert.NoError(t, err)
	assert.Contains(t, logOutput, allFilesFoundMessage)
}

func TestRunProducerConsumers_doesNotLogAllFilesFoundOnFailure(t *testing.T) {
	logOutput, err := runProducerConsumersWithBuilderTask(t, func(int) error { return errors.New("AQL failed") })
	assert.ErrorContains(t, err, "AQL failed")
	assert.NotContains(t, logOutput, allFilesFoundMessage)
}

func TestRunProducerConsumers_doesNotLogAllFilesFoundWhenTheActionFailed(t *testing.T) {
	var logBuffer bytes.Buffer
	previousLog := log.Logger
	log.SetLogger(log.NewLogger(log.DEBUG, &logBuffer))
	defer log.SetLogger(previousLog)

	pcWrapper := newProducerConsumerWrapper()
	// The action (for example the include-files AQL pagination) failed, and its error does not go through the errors queue.
	pcWrapper.actionFailed.Store(true)
	_, err := pcWrapper.chunkBuilderProducerConsumer.AddTaskWithError(func(int) error { return nil }, pcWrapper.errorsQueue.AddError)
	require.NoError(t, err)

	assert.NoError(t, runProducerConsumers(&pcWrapper, nil))
	assert.NotContains(t, logBuffer.String(), allFilesFoundMessage)
}

func TestRunProducerConsumers_doesNotLogAllFilesFoundAfterAGracefulStop(t *testing.T) {
	var logBuffer bytes.Buffer
	previousLog := log.Logger
	log.SetLogger(log.NewLogger(log.DEBUG, &logBuffer))
	defer log.SetLogger(previousLog)

	pcWrapper := newProducerConsumerWrapper()
	// A graceful stop skips the queued tasks and leaves nothing in the errors queue.
	pcWrapper.skipQueuedTasks()

	assert.NoError(t, runProducerConsumers(&pcWrapper, nil))
	assert.NotContains(t, logBuffer.String(), allFilesFoundMessage)
}
