package transferfiles

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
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
