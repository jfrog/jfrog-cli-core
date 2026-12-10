package transferfiles

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jfrog/jfrog-cli-core/v2/artifactory/commands/transferfiles/api"
	servicesUtils "github.com/jfrog/jfrog-client-go/artifactory/services/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// JFMIG-158, CAP-4: producers that are not tasks of the builder runner.
//
// runProducerConsumers closes the uploader queue as soon as the builder runner is done and the uploader is idle, and it does not
// wait for the producers that are not tasks: the Phase 1 delayed-artifacts pass and the --include-files mode add to the uploader from
// the action goroutine. After a stop the queued tasks are skipped in an instant, so the uploader is idle (and closed) while such a
// producer is still busy, and its next add used to panic with 'send on closed channel'.
// The stop makes the runners refuse new tasks, so these producers get an error they treat as a stop.

// Starts runProducerConsumers with a builder runner that stays alive until the returned release function is called, and calls
// 'produce' from a producer goroutine. 'produce' is called twice: with firstBatch=true to hand over a first batch of files (which makes
// the uploader start), and with firstBatch=false after the phase was stopped and runProducerConsumers returned, that is, after both
// runners were closed. A panic of the second call is returned as an error.
func runProducerAfterStopAndClose(t *testing.T, produce func(pcWrapper *producerConsumerWrapper, base phaseBase, firstBatch bool) error) (producerErr error) {
	setQueueCapacities(t, 10, 10)
	setThreads(t, 2, 2)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	executor := newRecordingExecutor()
	pcWrapper := newProducerConsumerWrapper()
	phase := &fullTransferPhase{phaseBase: phaseBase{
		context:                ctx,
		fileTransfer:           executor,
		stateManager:           initSaturationState(t),
		repoKey:                saturationRepoKey,
		pcDetails:              &pcWrapper,
		locallyGeneratedFilter: &locallyGeneratedFilter{enabled: false},
		startTime:              time.Now(),
	}}

	releaseBuilder := make(chan struct{})
	_, err := pcWrapper.chunkBuilderProducerConsumer.AddTaskWithError(func(int) error {
		<-releaseBuilder
		return nil
	}, pcWrapper.errorsQueue.AddError)
	require.NoError(t, err)
	runnersClosed := make(chan struct{})
	go func() {
		defer close(runnersClosed)
		assert.NoError(t, runProducerConsumers(&pcWrapper, nil))
	}()

	firstBatchHandedOver := make(chan error, 1)
	afterClose := make(chan struct{})
	producerDone := make(chan error, 1)
	go func() {
		firstBatchHandedOver <- produce(&pcWrapper, phase.phaseBase, true)
		<-afterClose
		defer func() {
			if r := recover(); r != nil {
				producerDone <- fmt.Errorf("the producer panicked: %v", r)
			}
		}()
		producerDone <- produce(&pcWrapper, phase.phaseBase, false)
	}()

	require.NoError(t, <-firstBatchHandedOver)
	require.True(t, waitForCondition(10*time.Second, func() bool { return executor.started.Load() == 3 }), "the first batch was not transferred")
	// The Ctrl-C handler: cancel the context, then stop the phase. Then the builder runner ends, and the uploader is idle.
	cancel()
	phase.StopGracefully()
	close(releaseBuilder)
	select {
	case <-runnersClosed:
	case <-time.After(30 * time.Second):
		require.Fail(t, "runProducerConsumers did not return after the stop")
	}
	close(afterClose)
	select {
	case producerErr = <-producerDone:
	case <-time.After(30 * time.Second):
		require.Fail(t, "the producer did not return")
	}
	assert.EqualValues(t, 3, executor.started.Load(), "nothing should be handed to the uploader after the stop")
	return producerErr
}

func newFilesToTransfer(count int) (files []api.FileRepresentation) {
	for i := 0; i < count; i++ {
		files = append(files, api.FileRepresentation{Repo: saturationRepoKey, Path: "p", Name: fmt.Sprintf("f%d", i), Size: 10})
	}
	return
}

// transferFiles is the common producer of the delayed pass, the --include-files mode and Phases 2 and 3. Without delay functions
// (the last level of the delayed pass, and every package type but a few) it never checks the stop itself.
func TestTransferFilesAfterStopAndCloseReturnsStopNotPanic(t *testing.T) {
	var shouldStop bool
	err := runProducerAfterStopAndClose(t, func(pcWrapper *producerConsumerWrapper, base phaseBase, firstBatch bool) (err error) {
		delayHelper := delayUploadHelper{delayedArtifactsChannelMng: &DelayedArtifactsChannelMng{}}
		errorsChannelMng := createErrorsChannelMng()
		if firstBatch {
			_, err = transferFiles(newFilesToTransfer(3), base, delayHelper, &errorsChannelMng, pcWrapper)
			return err
		}
		shouldStop, err = transferFiles(newFilesToTransfer(1), base, delayHelper, &errorsChannelMng, pcWrapper)
		return err
	})
	assert.NoError(t, err, "a refused add is a stop, not an error that is logged and returned")
	assert.True(t, shouldStop, "the producer must be told to stop")
}

// The delayed-artifacts pass of Phase 1 reads a delay file after another, so it is busy between two files while the uploader is idle.
func TestDelayedArtifactsPassAfterStopAndCloseReturnsNoErrorNotPanic(t *testing.T) {
	delayFile := filepath.Join(t.TempDir(), "delays.json")
	content, err := json.Marshal(DelayedArtifactsFile{DelayedArtifacts: newFilesToTransfer(3)})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(delayFile, content, 0o600))

	err = runProducerAfterStopAndClose(t, func(pcWrapper *producerConsumerWrapper, base phaseBase, firstBatch bool) error {
		delayHelper := delayUploadHelper{delayedArtifactsChannelMng: &DelayedArtifactsChannelMng{}}
		errorsChannelMng := createErrorsChannelMng()
		if firstBatch {
			_, err := transferFiles(newFilesToTransfer(3), base, delayHelper, &errorsChannelMng, pcWrapper)
			return err
		}
		return consumeDelayedArtifactsFiles(pcWrapper, []string{delayFile}, base, delayHelper, &errorsChannelMng)
	})
	assert.NoError(t, err)
}

// The tasks of the folder walk treat a refused add as a stop: the walk returns no error (an error would be logged, once per task
// that was running when the stop came), and the folder whose listing was cut short is not marked as listed (a resumed run explores it).
func TestFolderWalkProducersTreatRefusedAddAsStop(t *testing.T) {
	for _, tc := range []struct {
		name string
		item servicesUtils.ResultItem
	}{
		{"child folder", servicesUtils.ResultItem{Repo: saturationRepoKey, Path: ".", Name: "d", Type: "folder"}},
		{"file", servicesUtils.ResultItem{Repo: saturationRepoKey, Path: ".", Name: "f", Type: "file", Size: 10}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setQueueCapacities(t, 10, 10)
			tree := newAqlTree()
			if tc.item.Type == "folder" {
				tree.addFolder(".", tc.item.Name)
			} else {
				tree.addFile(".", tc.item.Name)
			}
			srv := newAqlTreeServer(t, tree)
			pcWrapper := newProducerConsumerWrapper()
			phase := &fullTransferPhase{phaseBase: phaseBase{
				context:                context.Background(),
				fileTransfer:           newRecordingExecutor(),
				stateManager:           initSaturationState(t),
				repoKey:                saturationRepoKey,
				srcRtDetails:           srv.details,
				pcDetails:              &pcWrapper,
				locallyGeneratedFilter: &locallyGeneratedFilter{enabled: false},
				startTime:              time.Now(),
			}}
			delayHelper := delayUploadHelper{delayedArtifactsChannelMng: &DelayedArtifactsChannelMng{}}
			errorsChannelMng := createErrorsChannelMng()
			root, done, err := phase.getAndHandleDirectoryNode(".")
			require.NoError(t, err)
			require.False(t, done)

			// The stop came while the folder was being listed (the context is not cancelled, so only the refused add tells).
			pcWrapper.skipQueuedTasks()
			listed, err := phase.searchAndHandleFolderContents(folderParams{relativePath: "."}, "", &pcWrapper, delayHelper, &errorsChannelMng, root)
			assert.NoError(t, err)
			assert.False(t, listed, "the item was not handed over, so the folder must not be marked as listed")
			assert.Zero(t, pcWrapper.folderQueue.pending.Load(), "the place reserved for the folder must be given back")
			assert.NoError(t, pcWrapper.errorsQueue.GetError())

			// The root of the walk.
			require.NoError(t, phase.folderTraversalAction(&pcWrapper, delayHelper, &errorsChannelMng))
			assert.Zero(t, pcWrapper.folderQueue.pending.Load())
		})
	}
}
