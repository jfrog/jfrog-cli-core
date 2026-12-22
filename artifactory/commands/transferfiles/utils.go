package transferfiles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	buildInfoUtils "github.com/jfrog/build-info-go/utils"
	"github.com/jfrog/gofrog/parallel"
	"github.com/jfrog/jfrog-cli-core/v2/artifactory/commands/transferfiles/api"
	"github.com/jfrog/jfrog-cli-core/v2/artifactory/commands/transferfiles/state"
	"github.com/jfrog/jfrog-cli-core/v2/artifactory/utils"
	"github.com/jfrog/jfrog-cli-core/v2/utils/config"
	"github.com/jfrog/jfrog-cli-core/v2/utils/coreutils"
	"github.com/jfrog/jfrog-cli-core/v2/utils/reposnapshot"
	"github.com/jfrog/jfrog-client-go/artifactory"
	"github.com/jfrog/jfrog-client-go/artifactory/services"
	serviceUtils "github.com/jfrog/jfrog-client-go/artifactory/services/utils"
	clientUtils "github.com/jfrog/jfrog-client-go/utils"
	"github.com/jfrog/jfrog-client-go/utils/errorutils"
	"github.com/jfrog/jfrog-client-go/utils/io/fileutils"
	"github.com/jfrog/jfrog-client-go/utils/log"
)

const (
	waitTimeBetweenThreadsUpdateSeconds = 20
	DefaultAqlPaginationLimit           = 10000

	StopFileName = "stop"
)

var AqlPaginationLimit = DefaultAqlPaginationLimit

// How often the polling go routine of a phase checks the settings and stop files. A variable only so that tests can shorten it.
var threadsUpdatePollInterval = waitTimeBetweenThreadsUpdateSeconds * time.Second
var curChunkBuilderThreads int

// Read by the chunk builders (through the upload queue limit) while the settings poller updates it, hence atomic.
var curChunkUploaderThreads atomic.Int64

// Set the JFrog CLI temp dir to be ~/.jfrog/transfer/tmp/
func initTempDir() (unsetTempDir func(), err error) {
	// If JFROG_CLI_TEMP_DIR environment variable provided, use it
	if os.Getenv(coreutils.TempDir) != "" {
		return
	}

	oldTempDir := fileutils.GetTempDirBase()
	var transferTempDir string
	if transferTempDir, err = coreutils.GetJfrogTransferTempDir(); err != nil {
		return
	}

	if err = fileutils.CreateDirIfNotExist(transferTempDir); err != nil {
		return
	}

	if err = fileutils.RemoveDirContents(transferTempDir); err != nil {
		return
	}
	fileutils.SetTempDirBase(transferTempDir)
	unsetTempDir = func() {
		fileutils.SetTempDirBase(oldTempDir)
	}
	return
}

type InterruptionErr struct{}

func (m *InterruptionErr) Error() string {
	return "Files transfer was interrupted by user"
}

func createTransferServiceManager(ctx context.Context, serverDetails *config.ServerDetails, httpClient *http.Client) (artifactory.ArtifactoryServicesManager, error) {
	return utils.CreateServiceManagerWithContextAndHttpClient(ctx, serverDetails, false, 0, retries, retriesWaitMilliSecs, time.Minute, httpClient)
}

func createMetadataTransferServiceManager(ctx context.Context, serverDetails *config.ServerDetails, httpClient *http.Client) (artifactory.ArtifactoryServicesManager, error) {
	return utils.CreateServiceManagerWithContextAndHttpClient(ctx, serverDetails, false, 0, metadataTransferRetries, metadataRetryWaitMilliSecs, time.Minute, httpClient)
}

func appendDistinctIfNeeded(disabledDistinctiveAql bool) string {
	if disabledDistinctiveAql {
		return `.distinct(false)`
	}
	return ""
}

func runAql(ctx context.Context, sourceRtDetails *config.ServerDetails, query string) (result *serviceUtils.AqlSearchResult, err error) {
	serviceManager, err := createAqlServiceManager(ctx, sourceRtDetails)
	if err != nil {
		return nil, err
	}
	reader, err := serviceManager.Aql(query)
	if err != nil {
		return nil, err
	}
	defer func() {
		if reader != nil {
			err = errors.Join(err, errorutils.CheckError(reader.Close()))
		}
	}()

	respBody, err := io.ReadAll(reader)
	if err != nil {
		return nil, errorutils.CheckError(err)
	}

	result = &serviceUtils.AqlSearchResult{}
	err = json.Unmarshal(respBody, result)
	return result, errorutils.CheckError(err)
}

// If repo snapshot is tracked, mark all files of a chunk as completed in their directory's node and check if node completed (done handling the directory and child directories).
func setChunkCompletedInRepoSnapshot(stateManager *state.TransferStateManager, chunkFiles []api.FileUploadStatusResponse) (err error) {
	if !stateManager.IsRepoTransferSnapshotEnabled() {
		return
	}

	var dirNode *reposnapshot.Node
	for _, file := range chunkFiles {
		dirNode, err = stateManager.GetDirectorySnapshotNodeWithLru(file.Path)
		if err != nil {
			return
		}

		// If empty dir, skip to checking completion.
		if file.Name != "" {
			if err = dirNode.DecrementFilesCount(); err != nil {
				return
			}
		}

		if err = dirNode.CheckCompleted(); err != nil {
			return
		}
	}
	return
}

func GetChunkBuilderThreads() int {
	return curChunkBuilderThreads
}

func GetChunkUploaderThreads() int {
	return int(curChunkUploaderThreads.Load())
}

func setChunkUploaderThreads(threads int) {
	curChunkUploaderThreads.Store(int64(threads))
}

func transferFileHandler(phaseBase *phaseBase, file api.FileRepresentation, errorsChannelMng *ErrorsChannelMng) parallel.TaskFunc {
	return func(threadId int) error {
		logMsgPrefix := clientUtils.GetLogMsgPrefix(threadId, false)
		log.Debug(logMsgPrefix + "Handling file transfer")
		if ShouldStop(phaseBase, nil, errorsChannelMng) {
			return errorutils.CheckErrorf("%sstopped", logMsgPrefix)
		}
		result := phaseBase.fileTransfer.TransferFile(phaseBase.context, file)
		return handleTransferFileResult(phaseBase, result, errorsChannelMng)
	}
}

// transferFileResultMutex serializes transfer-state and repository-snapshot updates.
// It may be held while snapshot/state locks are acquired, but must be released before
// TimeEstimationManager.AddChunkStatus acquires the time-estimation lock.
var transferFileResultMutex sync.Mutex

func handleTransferFileResult(phaseBase *phaseBase, result TransferResult, errorsChannelMng *ErrorsChannelMng) error {
	fileStatus := result.ToFileUploadStatus()
	if statusMovesNoBytes(result.Status) {
		fileStatus.SizeBytes = 0
	}
	// Gone-skips are reported like other skips so they appear in the errors CSV for audit; they
	// are not retryable errors and do not count as failures.
	if result.Status == api.Fail || result.Status == api.SkippedLargeProps || result.Status == api.SkippedSourceItemGone {
		if addErrorToChannel(errorsChannelMng, fileStatus) {
			return errorutils.CheckErrorf("stopped")
		}
	}
	if result.Status == api.Fail {
		if phaseBase.stateManager != nil {
			withTransferFileResultLock(func() {
				if err := setChunkCompletedInRepoSnapshot(phaseBase.stateManager, []api.FileUploadStatusResponse{fileStatus}); err != nil {
					log.Error(err)
				}
			})
		}
		return nil
	}
	if statusMovesNoBytes(result.Status) {
		if phaseBase.stateManager != nil {
			chunk := api.ChunkStatus{Files: []api.FileUploadStatusResponse{fileStatus}}
			withTransferFileResultLock(func() {
				if err := state.UpdateChunkInState(phaseBase.stateManager, &chunk); err != nil {
					log.Error(err)
				}
				if err := setChunkCompletedInRepoSnapshot(phaseBase.stateManager, chunk.Files); err != nil {
					log.Error(err)
				}
			})
		}
		return nil
	}
	if phaseBase.stateManager != nil {
		chunk := api.ChunkStatus{Files: []api.FileUploadStatusResponse{fileStatus}}
		withTransferFileResultLock(func() {
			if err := state.UpdateChunkInState(phaseBase.stateManager, &chunk); err != nil {
				log.Error(err)
			}
			if err := setChunkCompletedInRepoSnapshot(phaseBase.stateManager, chunk.Files); err != nil {
				log.Error(err)
			}
		})

		timeEstMng := &phaseBase.stateManager.TimeEstimationManager
		if err := timeEstMng.AddChunkStatus(chunk, result.DurationMillis); err != nil {
			log.Error(err)
		}
	}
	return nil
}

func withTransferFileResultLock(action func()) {
	transferFileResultMutex.Lock()
	defer transferFileResultMutex.Unlock()
	action()
}

func statusMovesNoBytes(status api.ChunkFileStatusType) bool {
	return status == api.SkippedMetadataFile ||
		status == api.SkippedNonEmptyDir ||
		status == api.SkippedSourceItemGone
}

func transferFiles(files []api.FileRepresentation, base phaseBase, delayHelper delayUploadHelper, errorsChannelMng *ErrorsChannelMng, pcWrapper *producerConsumerWrapper) (shouldStop bool, err error) {
	for _, item := range files {
		file := item
		var delayed bool
		delayed, shouldStop = delayHelper.delayUploadIfNecessary(base, file)
		if shouldStop {
			return
		}
		if delayed {
			continue
		}
		stop := func() bool { return ShouldStop(&base, &delayHelper, errorsChannelMng) }
		err = pcWrapper.addUploadTask(transferFileHandler(&base, file, errorsChannelMng), base.repoKey, stop)
		if errors.Is(err, errRunnerStopped) {
			// The phase was stopped gracefully: not an error, the files that were not handed over are transferred by a resumed run.
			return true, nil
		}
		if err != nil {
			return
		}
	}
	return
}

// Periodically reads settings file and updates the number of threads.
// Number of threads in the settings files is expected to change by running a separate command.
// The new number of threads should be almost immediately (checked every waitTimeBetweenThreadsUpdateSeconds) reflected on
// the CLI side (by updating the producer consumer if used and the local variable).
// This method also looks for '~/.jfrog/transfer/stop' file and interrupts the transfer if exists.
func periodicallyUpdateThreadsAndStopStatus(pcWrapper *producerConsumerWrapper, doneChan chan bool, buildInfoRepo bool, stateManager *state.TransferStateManager, stopSignal chan os.Signal) {
	log.Debug("Initializing polling on the settings and stop files...")
	for {
		time.Sleep(threadsUpdatePollInterval)
		if err := interruptIfRequested(stopSignal); err != nil {
			log.Error(err)
		}
		if shouldStopPolling(doneChan) {
			log.Debug("Stopping the polling on the settings and stop files for the current phase.")
			return
		}
		if err := updateThreadsWithState(pcWrapper, buildInfoRepo, stateManager); err != nil {
			log.Error(err)
		}
	}
}

func updateThreadsWithState(pcWrapper *producerConsumerWrapper, buildInfoRepo bool, stateManager *state.TransferStateManager) error {
	settings, err := utils.LoadTransferSettings()
	if err != nil {
		return err
	}
	// Applied even when there are no settings, so removing them brings the defaults back.
	refreshAqlLimits(settings)
	if settings == nil {
		return nil
	}
	calculatedChunkBuilderThreads, calculatedChunkUploaderThreads := settings.CalcNumberOfThreads(buildInfoRepo)
	if GetChunkUploaderThreads() != calculatedChunkUploaderThreads {
		if pcWrapper != nil {
			if curChunkBuilderThreads != calculatedChunkBuilderThreads {
				updateProducerConsumerMaxParallel(pcWrapper.chunkBuilderProducerConsumer, calculatedChunkBuilderThreads)
			}
			updateProducerConsumerMaxParallel(pcWrapper.chunkUploaderProducerConsumer, calculatedChunkUploaderThreads)
		}
		log.Info(fmt.Sprintf("Number of threads has been updated to %s (was %s).", strconv.Itoa(calculatedChunkUploaderThreads), strconv.Itoa(GetChunkUploaderThreads())))
		curChunkBuilderThreads = calculatedChunkBuilderThreads
		setChunkUploaderThreads(calculatedChunkUploaderThreads)
		if stateManager != nil {
			if err = stateManager.SetWorkingThreads(calculatedChunkUploaderThreads); err != nil {
				return err
			}
		}
	} else {
		log.Debug(fmt.Sprintf("No change to the number of threads has been detected. Max chunks builder threads: %d. Max chunks uploader threads: %d.",
			calculatedChunkBuilderThreads, calculatedChunkUploaderThreads))
	}
	return nil
}

func shouldStopPolling(doneChan chan bool) bool {
	select {
	case done := <-doneChan:
		return done
	default:
	}
	return false
}

// Interrupt the transfer by populating the stopSignal channel with the Interrupt signal if the '~/.jfrog/transfer/stop' file exists.
func interruptIfRequested(stopSignal chan os.Signal) error {
	transferDir, err := coreutils.GetJfrogTransferDir()
	if err != nil {
		return err
	}
	exist, err := fileutils.IsFileExists(filepath.Join(transferDir, StopFileName), false)
	if err != nil {
		return err
	}
	if exist {
		select {
		case stopSignal <- os.Interrupt:
		default:
		}
	}
	return nil
}

func updateProducerConsumerMaxParallel(producerConsumer parallel.Runner, calculatedNumberOfThreads int) {
	if producerConsumer != nil {
		producerConsumer.SetMaxParallel(calculatedNumberOfThreads)
	}
}

// Add a new error to the common error channel.
// In case an error occurs when creating the upload errors files, we would like to stop the transfer right away and stop adding elements to the channel.
func addErrorToChannel(errorsChannelMng *ErrorsChannelMng, file api.FileUploadStatusResponse) (stopped bool) {
	if errorsChannelMng.add(file) {
		log.Debug("Stop transferring data - error occurred while handling transfer's errors files.")
		return true
	}
	return false
}

// ShouldStop Stop transferring if one of the following happened:
// * Error occurred while handling errors (for example - not enough space in file system)
// * Error occurred during delayed artifacts handling
// * User interrupted the process (ctrl+c)
func ShouldStop(phase *phaseBase, delayHelper *delayUploadHelper, errorsChannelMng *ErrorsChannelMng) bool {
	if phase != nil && phase.ShouldStop() {
		log.Debug("Stop transferring data - Interrupted.")
		return true
	}
	if delayHelper != nil && delayHelper.delayedArtifactsChannelMng.shouldStop() {
		log.Debug("Stop transferring data - error occurred while handling transfer's delayed artifacts files.")
		return true
	}
	if errorsChannelMng != nil && errorsChannelMng.shouldStop() {
		log.Debug("Stop transferring data - error occurred while handling transfer's errors.")
		return true
	}
	return false
}

// getMaxUniqueSnapshots gets the local repository's setting of max unique snapshots (Maven, Gradle, NuGet, Ivy and SBT)
// or max unique tags (Docker).
// For repositories of other package types or if an error is thrown, this function returns -1.
func getMaxUniqueSnapshots(ctx context.Context, rtDetails *config.ServerDetails, repoSummary *serviceUtils.RepositorySummary) (maxUniqueSnapshots int, err error) {
	maxUniqueSnapshots = -1
	serviceManager, err := createTransferServiceManager(ctx, rtDetails, nil)
	if err != nil {
		return
	}
	switch repoSummary.PackageType {
	case maven:
		mavenLocalRepoParams := services.MavenLocalRepositoryParams{}
		err = serviceManager.GetRepository(repoSummary.RepoKey, &mavenLocalRepoParams)
		if err != nil {
			return
		}
		maxUniqueSnapshots = *mavenLocalRepoParams.MaxUniqueSnapshots
	case gradle:
		gradleLocalRepoParams := services.GradleLocalRepositoryParams{}
		err = serviceManager.GetRepository(repoSummary.RepoKey, &gradleLocalRepoParams)
		if err != nil {
			return
		}
		maxUniqueSnapshots = *gradleLocalRepoParams.MaxUniqueSnapshots
	case nuget:
		nugetLocalRepoParams := services.NugetLocalRepositoryParams{}
		err = serviceManager.GetRepository(repoSummary.RepoKey, &nugetLocalRepoParams)
		if err != nil {
			return
		}
		maxUniqueSnapshots = *nugetLocalRepoParams.MaxUniqueSnapshots
	case ivy:
		ivyLocalRepoParams := services.IvyLocalRepositoryParams{}
		err = serviceManager.GetRepository(repoSummary.RepoKey, &ivyLocalRepoParams)
		if err != nil {
			return
		}
		maxUniqueSnapshots = *ivyLocalRepoParams.MaxUniqueSnapshots
	case sbt:
		sbtLocalRepoParams := services.SbtLocalRepositoryParams{}
		err = serviceManager.GetRepository(repoSummary.RepoKey, &sbtLocalRepoParams)
		if err != nil {
			return
		}
		maxUniqueSnapshots = *sbtLocalRepoParams.MaxUniqueSnapshots
	case docker:
		dockerLocalRepoParams := services.DockerLocalRepositoryParams{}
		err = serviceManager.GetRepository(repoSummary.RepoKey, &dockerLocalRepoParams)
		if err != nil {
			return
		}
		maxUniqueSnapshots = *dockerLocalRepoParams.MaxUniqueTags
	}
	return
}

// updateMaxUniqueSnapshots updates the local repository's setting of max unique snapshots (Maven, Gradle, NuGet, Ivy and SBT)
// or max unique tags (Docker).
// For repositories of other package types, this function does nothing.
// The update never sends the repository class ('rclass'): it is taken from the source repository, and Artifactory
// rejects a class that differs from the target's stored one (for example, a federated source with a local-typed
// target, which is a common state since federation became an attribute of local repositories in SaaS 7.177.2).
// Omitting it makes the request update only the max unique snapshots/tags setting, whatever the target's class is.
func updateMaxUniqueSnapshots(ctx context.Context, rtDetails *config.ServerDetails, repoSummary *serviceUtils.RepositorySummary, newMaxUniqueSnapshots int, httpClient *http.Client) error {
	serviceManager, err := createTransferServiceManager(ctx, rtDetails, httpClient)
	if err != nil {
		return err
	}
	switch repoSummary.PackageType {
	case maven:
		return updateMaxMavenUniqueSnapshots(serviceManager, repoSummary, newMaxUniqueSnapshots)
	case gradle:
		return updateMaxGradleUniqueSnapshots(serviceManager, repoSummary, newMaxUniqueSnapshots)
	case nuget:
		return updateMaxNugetUniqueSnapshots(serviceManager, repoSummary, newMaxUniqueSnapshots)
	case ivy:
		return updateMaxIvyUniqueSnapshots(serviceManager, repoSummary, newMaxUniqueSnapshots)
	case sbt:
		return updateMaxSbtUniqueSnapshots(serviceManager, repoSummary, newMaxUniqueSnapshots)
	case docker:
		return updateMaxDockerUniqueSnapshots(serviceManager, repoSummary, newMaxUniqueSnapshots)
	}
	return nil
}

func updateMaxMavenUniqueSnapshots(serviceManager artifactory.ArtifactoryServicesManager, repoSummary *serviceUtils.RepositorySummary, newMaxUniqueSnapshots int) error {
	if strings.ToLower(repoSummary.RepoType) == services.FederatedRepositoryRepoType {
		repoParams := services.NewMavenFederatedRepositoryParams()
		repoParams.Key = repoSummary.RepoKey
		repoParams.Rclass = ""
		repoParams.MaxUniqueSnapshots = &newMaxUniqueSnapshots
		return serviceManager.UpdateFederatedRepository().Maven(repoParams)
	}
	repoParams := services.NewMavenLocalRepositoryParams()
	repoParams.Key = repoSummary.RepoKey
	repoParams.Rclass = ""
	repoParams.MaxUniqueSnapshots = &newMaxUniqueSnapshots
	return serviceManager.UpdateLocalRepository().Maven(repoParams)
}

func updateMaxGradleUniqueSnapshots(serviceManager artifactory.ArtifactoryServicesManager, repoSummary *serviceUtils.RepositorySummary, newMaxUniqueSnapshots int) error {
	if strings.ToLower(repoSummary.RepoType) == services.FederatedRepositoryRepoType {
		repoParams := services.NewGradleFederatedRepositoryParams()
		repoParams.Key = repoSummary.RepoKey
		repoParams.Rclass = ""
		repoParams.MaxUniqueSnapshots = &newMaxUniqueSnapshots
		return serviceManager.UpdateFederatedRepository().Gradle(repoParams)
	}
	repoParams := services.NewGradleLocalRepositoryParams()
	repoParams.Key = repoSummary.RepoKey
	repoParams.Rclass = ""
	repoParams.MaxUniqueSnapshots = &newMaxUniqueSnapshots
	return serviceManager.UpdateLocalRepository().Gradle(repoParams)
}

func updateMaxNugetUniqueSnapshots(serviceManager artifactory.ArtifactoryServicesManager, repoSummary *serviceUtils.RepositorySummary, newMaxUniqueSnapshots int) error {
	if strings.ToLower(repoSummary.RepoType) == services.FederatedRepositoryRepoType {
		repoParams := services.NewNugetFederatedRepositoryParams()
		repoParams.Key = repoSummary.RepoKey
		repoParams.Rclass = ""
		repoParams.MaxUniqueSnapshots = &newMaxUniqueSnapshots
		return serviceManager.UpdateFederatedRepository().Nuget(repoParams)
	}
	repoParams := services.NewNugetLocalRepositoryParams()
	repoParams.Key = repoSummary.RepoKey
	repoParams.Rclass = ""
	repoParams.MaxUniqueSnapshots = &newMaxUniqueSnapshots
	return serviceManager.UpdateLocalRepository().Nuget(repoParams)
}

func updateMaxIvyUniqueSnapshots(serviceManager artifactory.ArtifactoryServicesManager, repoSummary *serviceUtils.RepositorySummary, newMaxUniqueSnapshots int) error {
	if strings.ToLower(repoSummary.RepoType) == services.FederatedRepositoryRepoType {
		repoParams := services.NewIvyFederatedRepositoryParams()
		repoParams.Key = repoSummary.RepoKey
		repoParams.Rclass = ""
		repoParams.MaxUniqueSnapshots = &newMaxUniqueSnapshots
		return serviceManager.UpdateFederatedRepository().Ivy(repoParams)
	}
	repoParams := services.NewIvyLocalRepositoryParams()
	repoParams.Key = repoSummary.RepoKey
	repoParams.Rclass = ""
	repoParams.MaxUniqueSnapshots = &newMaxUniqueSnapshots
	return serviceManager.UpdateLocalRepository().Ivy(repoParams)
}

func updateMaxSbtUniqueSnapshots(serviceManager artifactory.ArtifactoryServicesManager, repoSummary *serviceUtils.RepositorySummary, newMaxUniqueSnapshots int) error {
	if strings.ToLower(repoSummary.RepoType) == services.FederatedRepositoryRepoType {
		repoParams := services.NewSbtFederatedRepositoryParams()
		repoParams.Key = repoSummary.RepoKey
		repoParams.Rclass = ""
		repoParams.MaxUniqueSnapshots = &newMaxUniqueSnapshots
		return serviceManager.UpdateFederatedRepository().Sbt(repoParams)
	}
	repoParams := services.NewSbtLocalRepositoryParams()
	repoParams.Key = repoSummary.RepoKey
	repoParams.Rclass = ""
	repoParams.MaxUniqueSnapshots = &newMaxUniqueSnapshots
	return serviceManager.UpdateLocalRepository().Sbt(repoParams)
}

func updateMaxDockerUniqueSnapshots(serviceManager artifactory.ArtifactoryServicesManager, repoSummary *serviceUtils.RepositorySummary, newMaxUniqueSnapshots int) error {
	if strings.ToLower(repoSummary.RepoType) == services.FederatedRepositoryRepoType {
		repoParams := services.NewDockerFederatedRepositoryParams()
		repoParams.Key = repoSummary.RepoKey
		repoParams.Rclass = ""
		repoParams.MaxUniqueTags = &newMaxUniqueSnapshots
		return serviceManager.UpdateFederatedRepository().Docker(repoParams)
	}
	repoParams := services.NewDockerLocalRepositoryParams()
	repoParams.Key = repoSummary.RepoKey
	repoParams.Rclass = ""
	repoParams.MaxUniqueTags = &newMaxUniqueSnapshots
	return serviceManager.UpdateLocalRepository().Docker(repoParams)
}

func getJfrogTransferRepoDelaysDir(repoKey string) (string, error) {
	return state.GetJfrogTransferRepoSubDir(repoKey, coreutils.JfrogTransferDelaysDirName)
}

func getJfrogTransferRepoErrorsDir(repoKey string) (string, error) {
	return state.GetJfrogTransferRepoSubDir(repoKey, coreutils.JfrogTransferErrorsDirName)
}

func getJfrogTransferRepoErrorsSubDir(repoKey, subDirName string) (string, error) {
	errorsDir, err := getJfrogTransferRepoErrorsDir(repoKey)
	if err != nil {
		return "", err
	}
	return filepath.Join(errorsDir, subDirName), nil
}

func getJfrogTransferRepoRetryableDir(repoKey string) (string, error) {
	return getJfrogTransferRepoErrorsSubDir(repoKey, coreutils.JfrogTransferRetryableErrorsDirName)
}

func getJfrogTransferRepoSkippedDir(repoKey string) (string, error) {
	return getJfrogTransferRepoErrorsSubDir(repoKey, coreutils.JfrogTransferSkippedErrorsDirName)
}

func getErrorOrDelayFiles(repoKeys []string, getDirPathFunc func(string) (string, error)) (filesPaths []string, err error) {
	var dirPath string
	for _, repoKey := range repoKeys {
		dirPath, err = getDirPathFunc(repoKey)
		if err != nil {
			return []string{}, err
		}
		exist, err := buildInfoUtils.IsDirExists(dirPath, false)
		if err != nil {
			return []string{}, err
		}
		if !exist {
			continue
		}
		files, err := buildInfoUtils.ListFiles(dirPath, false)
		if err != nil {
			return nil, err
		}
		filesPaths = append(filesPaths, files...)
	}
	return
}

// Increments index until the file path is unique.
func getUniqueErrorOrDelayFilePath(dirPath string, getFileNamePrefix func() string) (delayFilePath string, err error) {
	var exists bool
	index := 0
	for {
		delayFilePath = filepath.Join(dirPath, fmt.Sprintf("%s-%d.json", getFileNamePrefix(), index))
		exists, err = fileutils.IsFileExists(delayFilePath, false)
		if err != nil {
			return "", err
		}
		if !exists {
			break
		}
		index++
	}
	return
}

func deleteAllFiles(filesToDelete []string) (err error) {
	for _, fileToDelete := range filesToDelete {
		log.Debug("Deleting:", fileToDelete, "...")
		err = errors.Join(err, errorutils.CheckError(os.Remove(fileToDelete)))
	}
	return
}

// convertPatternToPathPrefix converts a user-provided pattern to a path prefix for matching.
// Examples:
//   - "folder/subfolder/*" -> "folder/subfolder"
//   - "folder" -> "folder"
//   - "folder/**" -> "folder"
func convertPatternToPathPrefix(pattern string) string {
	pattern = strings.TrimSuffix(pattern, "/**")
	pattern = strings.TrimSuffix(pattern, "/*")
	pattern = strings.TrimSuffix(pattern, "/")
	return pattern
}

// matchIncludeFilesPattern checks if a file path matches any of the include patterns.
// If no patterns are provided, returns true (all files match).
// The pattern matching checks if the file's path starts with any of the pattern prefixes.
func matchIncludeFilesPattern(filePath string, patterns []string) bool {
	// No patterns means include all files
	if len(patterns) == 0 {
		return true
	}

	for _, pattern := range patterns {
		prefix := convertPatternToPathPrefix(pattern)
		// Check if file path starts with the pattern prefix
		if strings.HasPrefix(filePath, prefix) {
			return true
		}
	}
	return false
}

// filterFilesByPattern filters a slice of files based on include patterns.
// If no patterns are provided, returns all files.
func filterFilesByPattern(files []api.FileRepresentation, patterns []string) []api.FileRepresentation {
	// No patterns means include all files
	if len(patterns) == 0 {
		return files
	}

	var filtered []api.FileRepresentation
	for _, file := range files {
		if matchIncludeFilesPattern(file.Path, patterns) {
			filtered = append(filtered, file)
		}
	}
	return filtered
}

// aqlInclusiveTimestampCondition returns an inclusive AQL predicate for the effective filter,
// e.g. {"created":{"$gte":"..."}}. Returns empty string when filter is nil.
func aqlInclusiveTimestampCondition(filter *timestampFilter) string {
	if filter == nil {
		return ""
	}
	return fmt.Sprintf(`{"%s":{"$gte":"%s"}}`, filter.field, filter.timestamp)
}

// aqlInclusiveTimestampAndCondition returns a comma-prefixed predicate suitable for an AQL $and array.
func aqlInclusiveTimestampAndCondition(filter *timestampFilter) string {
	if filter == nil {
		return ""
	}
	return "," + aqlInclusiveTimestampCondition(filter)
}

// aqlFileOnlyTimestampAndCondition returns a comma-prefixed field condition suitable for appending
// inside a file-only items.find object. Returns empty string when filter is nil.
func aqlFileOnlyTimestampAndCondition(filter *timestampFilter) string {
	if filter == nil {
		return ""
	}
	return fmt.Sprintf(`,"%s":{"$gte":"%s"}`, filter.field, filter.timestamp)
}

// aqlMixedContentTimestampAndCondition returns a comma-prefixed $or object suitable for an AQL $and
// array. It keeps all folders while requiring files to match the inclusive timestamp predicate.
// Returns empty string when filter is nil.
func aqlMixedContentTimestampAndCondition(filter *timestampFilter) string {
	if filter == nil {
		return ""
	}
	return fmt.Sprintf(`,{"$or":[{"type":"folder"},{"$and":[{"type":"file"},%s]}]}`, aqlInclusiveTimestampCondition(filter))
}

// generatePatternBasedAqlQuery generates an AQL query that fetches all files matching the include patterns.
// This is used when --include-files is provided, as an alternative to folder traversal.
// The query uses $or to combine multiple pattern conditions.
func generatePatternBasedAqlQuery(repoKey string, patterns []string, paginationOffset int, disabledDistinctiveAql bool, filter *timestampFilter) string {
	// Build pattern conditions for AQL
	patternConditions := generatePatternConditionsAql(patterns)
	timestampCondition := aqlFileOnlyTimestampAndCondition(filter)

	query := fmt.Sprintf(`items.find({"type":"file","repo":"%s"%s%s})`, repoKey, timestampCondition, patternConditions)
	query += `.include("repo","path","name","type","size")`
	query += fmt.Sprintf(`.sort({"$asc":["path","name"]}).offset(%d).limit(%d)`, paginationOffset*AqlPaginationLimit, AqlPaginationLimit)
	query += appendDistinctIfNeeded(disabledDistinctiveAql)
	return query
}

// generatePatternConditionsAql generates the AQL $or conditions for pattern matching.
// Returns a string like: ,"$or":[{"path":{"$match":"*pattern1*"}},{"path":{"$match":"*pattern2*"}}]
// If no patterns, returns empty string.
func generatePatternConditionsAql(patterns []string) string {
	if len(patterns) == 0 {
		return ""
	}

	var conditions []string
	for _, pattern := range patterns {
		// Convert user pattern to AQL path match pattern
		aqlPattern := convertPatternToAqlMatch(pattern)
		conditions = append(conditions, fmt.Sprintf(`{"path":{"$match":"%s"}}`, aqlPattern))
	}

	return `,"$or":[` + strings.Join(conditions, ",") + `]`
}

// convertPatternToAqlMatch converts a user-provided pattern to an AQL $match pattern.
// Examples:
//   - "folder/subfolder/*" -> "*folder/subfolder*"
//   - "folder" -> "*folder*"
//   - "folder/**" -> "*folder*"
//   - "com/jfrog/app" -> "*com/jfrog/app*"
func convertPatternToAqlMatch(pattern string) string {
	// Remove trailing wildcards
	pattern = strings.TrimSuffix(pattern, "/**")
	pattern = strings.TrimSuffix(pattern, "/*")
	pattern = strings.TrimSuffix(pattern, "/")

	// Wrap with wildcards to match anywhere in the path
	if !strings.HasPrefix(pattern, "*") {
		pattern = "*" + pattern
	}
	if !strings.HasSuffix(pattern, "*") {
		pattern += "*"
	}
	return pattern
}

// generateDiffAqlQueryWithPatterns generates a diff AQL query with pattern filtering.
func generateDiffAqlQueryWithPatterns(repoKey, fromTimestamp, toTimestamp string, patterns []string, paginationOffset int, disabledDistinctiveAql bool, filter *timestampFilter) string {
	patternOrCondition := generatePatternOrConditionForAnd(patterns)
	repoClause := fmt.Sprintf(`{"repo":"%s","type":"any"}`, repoKey)
	timestampClause := ""
	if filter != nil {
		repoClause = fmt.Sprintf(`{"repo":"%s"}`, repoKey)
		timestampClause = aqlMixedContentTimestampAndCondition(filter)
	}
	query := fmt.Sprintf(`items.find({"$and":[{"modified":{"$gte":"%s"}},{"modified":{"$lt":"%s"}},%s%s%s]})`, fromTimestamp, toTimestamp, repoClause, patternOrCondition, timestampClause)
	query += `.include("repo","path","name","type","modified","size")`
	return query + generateAqlSortingPart(paginationOffset, disabledDistinctiveAql)
}

// generateDockerManifestAqlQueryWithPatterns generates a Docker manifest AQL query with pattern filtering.
func generateDockerManifestAqlQueryWithPatterns(repoKey, fromTimestamp, toTimestamp string, patterns []string, paginationOffset int, disabledDistinctiveAql bool, filter *timestampFilter) string {
	patternOrCondition := generatePatternOrConditionForAnd(patterns)
	timestampClause := aqlInclusiveTimestampAndCondition(filter)
	query := `items.find({"$and":`
	query += fmt.Sprintf(`[{"repo":"%s"},{"modified":{"$gte":"%s"}},{"modified":{"$lt":"%s"}},{"$or":[{"name":"manifest.json"},{"name":"list.manifest.json"}]}%s%s`, repoKey, fromTimestamp, toTimestamp, patternOrCondition, timestampClause)
	query += `]}).include("repo","path","name","type","modified")`
	return query + generateAqlSortingPart(paginationOffset, disabledDistinctiveAql)
}

// generatePatternOrConditionForAnd generates pattern $or conditions for use inside $and arrays.
// Returns a string like: ,{"$or":[{"path":{"$match":"*pattern1*"}},{"path":{"$match":"*pattern2*"}}]}
// If no patterns, returns empty string.
func generatePatternOrConditionForAnd(patterns []string) string {
	if len(patterns) == 0 {
		return ""
	}

	var conditions []string
	for _, pattern := range patterns {
		aqlPattern := convertPatternToAqlMatch(pattern)
		conditions = append(conditions, fmt.Sprintf(`{"path":{"$match":"%s"}}`, aqlPattern))
	}

	return `,{"$or":[` + strings.Join(conditions, ",") + `]}`
}
