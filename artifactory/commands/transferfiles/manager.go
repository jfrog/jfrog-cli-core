package transferfiles

import (
	"sync"
	"sync/atomic"

	"github.com/jfrog/gofrog/parallel"
	"github.com/jfrog/jfrog-cli-core/v2/artifactory/commands/transferfiles/state"
	clientUtils "github.com/jfrog/jfrog-client-go/utils"
	"github.com/jfrog/jfrog-client-go/utils/errorutils"
	"github.com/jfrog/jfrog-client-go/utils/log"
)

const (
	totalNumberPollingGoRoutines = 1
	tasksMaxCapacity             = 5000000
)

// Capacities of the two producer-consumer queues. They default to tasksMaxCapacity and are variables only so that
// tests can shrink a queue and saturate it. They are not configurable by users.
var (
	builderQueueCapacity  uint = tasksMaxCapacity
	uploaderQueueCapacity uint = tasksMaxCapacity
)

type transferManager struct {
	phaseBase
	delayUploadComparisonFunctions []shouldDelayUpload
}

func newTransferManager(base phaseBase, delayUploadComparisonFunctions []shouldDelayUpload) *transferManager {
	return &transferManager{phaseBase: base, delayUploadComparisonFunctions: delayUploadComparisonFunctions}
}

type transferActionWithProducerConsumerType func(
	pcWrapper *producerConsumerWrapper,
	delayHelper delayUploadHelper,
	errorsChannelMng *ErrorsChannelMng) error

type transferDelayAction func(phase phaseBase, addedDelayFiles []string) error

// Transfer files using the 'producer-consumer' mechanism and apply a delay action.
func (ftm *transferManager) doTransferWithProducerConsumer(transferAction transferActionWithProducerConsumerType, delayAction transferDelayAction) error {
	// Set the producer-consumer value into the referenced value. This allows the Graceful Stop mechanism to access ftm.pcDetails when needed to stop the transfer.
	*ftm.pcDetails = newProducerConsumerWrapper()
	return ftm.doTransfer(ftm.pcDetails, transferAction, delayAction)
}

// This function handles a transfer process as part of a phase.
// As part of the process, the transferAction gets executed. It may utilize a producer consumer or not.
// The transferAction collects artifacts to be uploaded into chunks, and uploads them directly to the target Artifactory instance.
// In some repositories the order of deployment is important. In these cases, any artifacts that should be delayed will be collected by
// the delayedArtifactsMng and will later be handled by handleDelayedArtifactsFiles.
// Any deployment failures will be written to a file by the transferErrorsMng to be handled on next run.
// The number of threads affects both the producer consumer if used, and limits the number of chunks uploaded in parallel. The number can be externally modified,
// and will be updated on runtime by periodicallyUpdateThreadsAndStopStatus.
func (ftm *transferManager) doTransfer(pcWrapper *producerConsumerWrapper, transferAction transferActionWithProducerConsumerType, delayAction transferDelayAction) error {
	var runWaitGroup sync.WaitGroup
	var writersWaitGroup sync.WaitGroup

	// Manager for the transfer's errors statuses writing mechanism
	errorsChannelMng := createErrorsChannelMng()
	transferErrorsMng, err := newTransferErrorsToFile(ftm.repoKey, ftm.phaseId, state.ConvertTimeToEpochMilliseconds(ftm.startTime), &errorsChannelMng, ftm.progressBar, ftm.stateManager)
	if err != nil {
		return err
	}
	writersWaitGroup.Add(1)
	go func() {
		defer writersWaitGroup.Done()
		errorsChannelMng.err = transferErrorsMng.start()
	}()

	// Manager for the transfer's delayed artifacts writing mechanism
	delayedArtifactsChannelMng := createdDelayedArtifactsChannelMng()
	delayedArtifactsMng, err := newTransferDelayedArtifactsManager(&delayedArtifactsChannelMng, ftm.repoKey, state.ConvertTimeToEpochMilliseconds(ftm.startTime))
	if err != nil {
		return err
	}
	if len(ftm.delayUploadComparisonFunctions) > 0 {
		writersWaitGroup.Add(1)
		go func() {
			defer writersWaitGroup.Done()
			delayedArtifactsChannelMng.err = delayedArtifactsMng.start()
		}()
	}

	pollingTasksManager := newPollingTasksManager(totalNumberPollingGoRoutines)
	err = pollingTasksManager.start(&ftm.phaseBase, &runWaitGroup, pcWrapper)
	if err != nil {
		pollingTasksManager.stop()
		return err
	}
	// Transfer action to execute.
	runWaitGroup.Add(1)
	actionDone := make(chan struct{})
	var actionErr error
	var delayUploadHelper = delayUploadHelper{
		ftm.delayUploadComparisonFunctions,
		&delayedArtifactsChannelMng,
	}
	go func() {
		defer runWaitGroup.Done()
		// Signals that the action will not add any more tasks, whether it succeeded, failed or was stopped.
		defer close(actionDone)
		actionErr = transferAction(pcWrapper, delayUploadHelper, &errorsChannelMng)
		// Set before 'actionDone' is closed, which is what runProducerConsumers waits for.
		if actionErr != nil && pcWrapper != nil && pcWrapper.actionFailed != nil {
			pcWrapper.actionFailed.Store(true)
		}
		if pcWrapper == nil {
			pollingTasksManager.stop()
		}
	}()

	// Run producer consumers. This is a blocking function, which makes sure the producer consumers are closed before anything else.
	executionErr := runProducerConsumers(pcWrapper, actionDone)
	pollingTasksManager.stop()
	// Wait for 'transferAction', producer consumers and polling go routines to exit.
	runWaitGroup.Wait()
	// Close writer channels.
	errorsChannelMng.close()
	delayedArtifactsChannelMng.close()
	// Wait for writers channels to exit. Writers must exit last.
	writersWaitGroup.Wait()

	var returnedError error
	for _, err := range []error{actionErr, errorsChannelMng.err, delayedArtifactsChannelMng.err, executionErr, ftm.getInterruptionErr()} {
		if err != nil {
			log.Error(err)
			returnedError = err
		}
	}

	// If delayed action was provided, handle it now.
	if returnedError == nil && delayAction != nil {
		var addedDelayFiles []string
		// If the transfer generated new delay files provide them
		if delayedArtifactsMng.delayedWriter != nil {
			addedDelayFiles = delayedArtifactsMng.delayedWriter.contentFiles
		}
		returnedError = delayAction(ftm.phaseBase, addedDelayFiles)
	}
	return returnedError
}

// PollingTasksManager coordinates the background go routines that run alongside a transfer phase.
// The name and 'doneChannel'/'totalGoRoutines' bookkeeping predate GET/PUT transfer, when this managed
// both a chunk-upload poller and the thread/stop-status poller; today only the latter
// (periodicallyUpdateThreadsAndStopStatus) runs, but the type is kept generic since more than one
// go routine may be added again in the future.
type PollingTasksManager struct {
	// Done channel notifies the polling go routines that no more tasks are expected.
	doneChannel chan bool
	// Number of go routines expected to write to the doneChannel
	totalGoRoutines int
	// The actual number of running go routines
	totalRunningGoRoutines int
}

func newPollingTasksManager(totalGoRoutines int) PollingTasksManager {
	// The channel's size is 'totalGoRoutines', since there are a limited number of routines that need to be signaled to stop by 'doneChannel'.
	return PollingTasksManager{doneChannel: make(chan bool, totalGoRoutines), totalGoRoutines: totalGoRoutines}
}

// Runs the polling go routine(s) for a transfer phase. Currently starts a single go routine that
// periodically updates the worker threads count & checks whether the process should be stopped.
func (ptm *PollingTasksManager) start(phaseBase *phaseBase, runWaitGroup *sync.WaitGroup, pcWrapper *producerConsumerWrapper) error {
	// Update threads by polling on the settings file.
	runWaitGroup.Add(1)
	err := ptm.addGoRoutine()
	if err != nil {
		return err
	}
	go func() {
		defer runWaitGroup.Done()
		periodicallyUpdateThreadsAndStopStatus(pcWrapper, ptm.doneChannel, phaseBase.buildInfoRepo, phaseBase.stateManager, phaseBase.stopSignal)
	}()

	if phaseBase.stateManager != nil {
		if err := phaseBase.stateManager.SetWorkingThreads(GetChunkUploaderThreads()); err != nil {
			log.Error("Couldn't set the current number of working threads:", err.Error())
		}
	}
	return nil
}

func (ptm *PollingTasksManager) addGoRoutine() error {
	if ptm.totalGoRoutines < ptm.totalRunningGoRoutines+1 {
		return errorutils.CheckErrorf("can't create another polling go routine. maximum number of go routines is: %d", ptm.totalGoRoutines)
	}
	ptm.totalRunningGoRoutines++
	return nil
}

func (ptm *PollingTasksManager) stop() {
	for i := 0; i < ptm.totalRunningGoRoutines; i++ {
		ptm.doneChannel <- true
	}
}

func newProducerConsumerWrapper() producerConsumerWrapper {
	chunkUploaderProducerConsumer := parallel.NewRunner(GetChunkUploaderThreads(), uploaderQueueCapacity, false)
	chunkBuilderProducerConsumer := parallel.NewRunner(GetChunkBuilderThreads(), builderQueueCapacity, false)
	chunkUploaderProducerConsumer.SetFinishedNotification(true)
	chunkBuilderProducerConsumer.SetFinishedNotification(true)
	errorsQueue := clientUtils.NewErrorsQueue(1)
	stopped := &atomic.Bool{}

	return producerConsumerWrapper{
		actionFailed:                  &atomic.Bool{},
		chunkUploaderProducerConsumer: &stopAwareRunner{Runner: chunkUploaderProducerConsumer, stopped: stopped},
		chunkBuilderProducerConsumer:  &stopAwareRunner{Runner: chunkBuilderProducerConsumer, stopped: stopped},
		stopped:                       stopped,
		errorsQueue:                   errorsQueue,
		folderQueue:                   newFolderQueueLimiter(builderQueueCapacity),
		uploadQueue:                   newUploadQueueLimiter(defaultUploadQueueLimit(uploaderQueueCapacity)),
	}
}

// Runs the producer consumers until all tasks are done.
// 'actionDone' is closed once the transfer action, which may add tasks directly to the chunk uploader without going through
// a chunk builder task, has returned. The uploader is kept open until then, since it can look idle while such a producer
// is busy (for example, fetching the next AQL page). A nil 'actionDone' means the action adds tasks only before this call.
func runProducerConsumers(pcWrapper *producerConsumerWrapper, actionDone <-chan struct{}) (executionErr error) {
	go func() {
		pcWrapper.chunkUploaderProducerConsumer.Run()
	}()
	go func() {
		<-pcWrapper.chunkBuilderProducerConsumer.GetFinishedNotification()
		log.Debug("Chunk builder producer consumer has completed all tasks.")
		pcWrapper.chunkBuilderProducerConsumer.Done()
	}()

	pcWrapper.chunkBuilderProducerConsumer.Run()
	if actionDone != nil {
		<-actionDone
	}
	if pcWrapper.chunkUploaderProducerConsumer.IsStarted() {
		pcWrapper.chunkUploaderProducerConsumer.ResetFinishNotificationIfActive()
		<-pcWrapper.chunkUploaderProducerConsumer.GetFinishedNotification()
		log.Debug("Chunk uploaded producer consumer has completed all tasks. All files relevant to this phase have all been uploaded.")
	}
	pcWrapper.chunkUploaderProducerConsumer.Done()
	executionErr = pcWrapper.errorsQueue.GetError()
	// The chunk builders also finish when a task failed, so this is only true when the phase ended without an error.
	if executionErr == nil && !(pcWrapper.actionFailed != nil && pcWrapper.actionFailed.Load()) {
		log.Debug("All files relevant to this phase were found and added to chunks that are being uploaded...")
	}
	return
}
