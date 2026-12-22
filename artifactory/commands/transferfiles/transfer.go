package transferfiles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/jfrog/gofrog/safeconvert"
	"github.com/jfrog/gofrog/version"
	"github.com/jfrog/jfrog-cli-core/v2/artifactory/commands/transferfiles/api"
	"github.com/jfrog/jfrog-cli-core/v2/artifactory/commands/transferfiles/state"
	"github.com/jfrog/jfrog-cli-core/v2/artifactory/commands/utils/precheckrunner"
	"github.com/jfrog/jfrog-cli-core/v2/artifactory/utils"
	"github.com/jfrog/jfrog-cli-core/v2/utils/config"
	"github.com/jfrog/jfrog-cli-core/v2/utils/coreutils"
	usageReporter "github.com/jfrog/jfrog-cli-core/v2/utils/usage"
	"github.com/jfrog/jfrog-client-go/artifactory/services"
	serviceUtils "github.com/jfrog/jfrog-client-go/artifactory/services/utils"
	"github.com/jfrog/jfrog-client-go/artifactory/usage"
	"github.com/jfrog/jfrog-client-go/utils/errorutils"
	"github.com/jfrog/jfrog-client-go/utils/io/fileutils"
	"github.com/jfrog/jfrog-client-go/utils/log"
	"golang.org/x/exp/slices"
)

const (
	// Size of the channel where the transfer's go routines write the transfer errors
	fileWritersChannelSize       = 500000
	retries                      = 600
	retriesWaitMilliSecs         = 5000
	metadataTransferRetries      = 5
	metadataRetryWaitMilliSecs   = 1000
	disableDistinctAqlMinVersion = "7.37"
	// Exact UTC-millisecond timestamp expected by --created-after / --downloaded-after.
	timestampFilterLayout = "2006-01-02T15:04:05.000Z"
)

type timestampFilterField string

const (
	createdFilterField    timestampFilterField = "created"
	downloadedFilterField timestampFilterField = "stat.downloaded"
)

// timestampFilter is the resolved AQL timestamp criterion for the current invocation.
type timestampFilter struct {
	field     timestampFilterField
	timestamp string
}

type TransferFilesCommand struct {
	context                   context.Context
	cancelFunc                context.CancelFunc
	sourceServerDetails       *config.ServerDetails
	targetServerDetails       *config.ServerDetails
	sourceStorageInfoManager  *utils.StorageInfoManager
	targetStorageInfoManager  *utils.StorageInfoManager
	checkExistenceInFilestore bool
	progressbar               *TransferProgressMng
	includeReposPatterns      []string
	excludeReposPatterns      []string
	includeFilesPatterns      []string
	createdAfter              string
	downloadedAfter           string
	timestampFilter           *timestampFilter
	ignoreState               bool
	proxyKey                  string
	status                    bool
	stop                      bool
	stopSignal                chan os.Signal
	threadDump                func() error
	stateManager              *state.TransferStateManager
	preChecks                 bool
	locallyGeneratedFilter    *locallyGeneratedFilter
	// Optimization in Artifactory version 7.37 and above enables the exclusion of setting DISTINCT in SQL queries
	disabledDistinctiveAql bool
	sourceClient           *SourceClient
	targetClient           *TargetClient
	fileTransfer           *FileTransfer
	targetProxyTransport   http.RoundTripper
}

func NewTransferFilesCommand(sourceServer, targetServer *config.ServerDetails) (*TransferFilesCommand, error) {
	stateManager, err := state.NewTransferStateManager(false)
	if err != nil {
		return nil, err
	}
	ctx, cancelFunc := context.WithCancel(context.Background())
	return &TransferFilesCommand{
		context:             ctx,
		cancelFunc:          cancelFunc,
		sourceServerDetails: sourceServer,
		targetServerDetails: targetServer,
		stateManager:        stateManager,
		stopSignal:          make(chan os.Signal, 1),
	}, nil
}

func (tdc *TransferFilesCommand) CommandName() string {
	return "rt_transfer_files"
}

func (tdc *TransferFilesCommand) SetFilestore(filestore bool) {
	tdc.checkExistenceInFilestore = filestore
}

func (tdc *TransferFilesCommand) SetIncludeReposPatterns(includeReposPatterns []string) {
	tdc.includeReposPatterns = includeReposPatterns
}

func (tdc *TransferFilesCommand) SetExcludeReposPatterns(excludeReposPatterns []string) {
	tdc.excludeReposPatterns = excludeReposPatterns
}

func (tdc *TransferFilesCommand) SetIncludeFilesPatterns(includeFilesPatterns []string) {
	tdc.includeFilesPatterns = includeFilesPatterns
}

func (tdc *TransferFilesCommand) SetCreatedAfter(createdAfter string) {
	tdc.createdAfter = createdAfter
}

func (tdc *TransferFilesCommand) SetDownloadedAfter(downloadedAfter string) {
	tdc.downloadedAfter = downloadedAfter
}

func (tdc *TransferFilesCommand) SetIgnoreState(ignoreState bool) {
	tdc.ignoreState = ignoreState
}

// resolveTimestampFilter validates the raw timestamp options and returns the effective filter.
// When both options are set, --created-after takes precedence and --downloaded-after is ignored with a warning.
func (tdc *TransferFilesCommand) resolveTimestampFilter() (*timestampFilter, error) {
	if tdc.createdAfter == "" && tdc.downloadedAfter == "" {
		return nil, nil
	}
	if tdc.createdAfter != "" {
		if tdc.downloadedAfter != "" {
			log.Warn("Both --created-after and --downloaded-after were provided; using --created-after and ignoring --downloaded-after")
		}
		return parseTimestampFilter(createdFilterField, tdc.createdAfter)
	}
	return parseTimestampFilter(downloadedFilterField, tdc.downloadedAfter)
}

func parseTimestampFilter(field timestampFilterField, value string) (*timestampFilter, error) {
	parsed, err := time.Parse(timestampFilterLayout, value)
	if err != nil || parsed.Format(timestampFilterLayout) != value {
		return nil, errorutils.CheckErrorf("invalid timestamp %q: expected format YYYY-MM-DDTHH:mm:ss.sssZ", value)
	}
	if parsed.After(time.Now().UTC()) {
		return nil, errorutils.CheckErrorf("timestamp %q must not be in the future", value)
	}
	return &timestampFilter{field: field, timestamp: value}, nil
}

// SetProxyKey stores the --proxy-key value, which selects the proxy used for requests to the target.
func (tdc *TransferFilesCommand) SetProxyKey(proxyKey string) {
	tdc.proxyKey = proxyKey
}

func (tdc *TransferFilesCommand) SetStatus(status bool) {
	tdc.status = status
}

func (tdc *TransferFilesCommand) SetStop(stop bool) {
	tdc.stop = stop
}

func (tdc *TransferFilesCommand) SetPreChecks(check bool) {
	tdc.preChecks = check
}

// TransferFilesResult holds a summary of the transfer-files operation, available after Run() returns.
type TransferFilesResult struct {
	// Total number of repositories to transfer
	TotalRepositories int64
	// Number of repositories successfully transferred
	TransferredRepositories int64
	// Total number of files to transfer
	TotalFiles int64
	// Number of files successfully transferred
	TransferredFiles int64
	// Total data size in bytes
	TotalSizeBytes int64
	// Transferred data size in bytes
	TransferredSizeBytes int64
	// Number of transfer failures
	TransferFailures uint64
}

// Result returns the transfer summary after Run() completes.
// The fields reflect the state at the end of the last Run() call.
func (tdc *TransferFilesCommand) Result() TransferFilesResult {
	if tdc.stateManager == nil {
		return TransferFilesResult{}
	}
	return TransferFilesResult{
		TotalRepositories:       tdc.stateManager.TotalRepositories.TotalUnits,
		TransferredRepositories: tdc.stateManager.TotalRepositories.TransferredUnits,
		TotalFiles:              tdc.stateManager.OverallTransfer.TotalUnits,
		TransferredFiles:        tdc.stateManager.OverallTransfer.TransferredUnits,
		TotalSizeBytes:          tdc.stateManager.OverallTransfer.TotalSizeBytes,
		TransferredSizeBytes:    tdc.stateManager.OverallTransfer.TransferredSizeBytes,
		TransferFailures:        tdc.stateManager.TransferFailures,
	}
}

func (tdc *TransferFilesCommand) Run() (err error) {
	if tdc.status {
		return ShowStatus()
	}
	if tdc.stop {
		return tdc.signalStop()
	}
	if tdc.proxyKey != "" {
		proxyURL, parseErr := resolveProxyKeyURL(tdc.context, tdc.proxyKey, tdc.sourceServerDetails)
		if parseErr != nil {
			return parseErr
		}
		tdc.targetProxyTransport, err = newTargetProxyTransport(proxyURL, tdc.targetServerDetails)
		if err != nil {
			return err
		}
	}
	if tdc.timestampFilter, err = tdc.resolveTimestampFilter(); err != nil {
		return err
	}
	if err = tdc.stateManager.TryLockTransferStateManager(); err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, tdc.stateManager.UnlockTransferStateManager())
	}()
	if _, err = tdc.stateManager.InitStartTimestamp(); err != nil {
		return err
	}

	tdc.sourceClient, err = NewSourceClient(tdc.context, tdc.sourceServerDetails)
	if err != nil {
		return err
	}
	tdc.targetClient, err = NewTargetClient(tdc.context, tdc.targetServerDetails, tdc.targetProxyTransport)
	if err != nil {
		return err
	}
	tdc.fileTransfer = NewFileTransfer(tdc.sourceClient, tdc.targetClient, FileTransferOptions{})

	log.Info("Verifying target Artifactory server connectivity...")
	// Source compatibility is no longer plugin-gated; initDistinctAql() only toggles AQL distinct for >=7.37.
	if err = tdc.targetClient.Ping(tdc.context); err != nil {
		return err
	}
	log.Info("Connectivity check passed!")

	if err = tdc.initDistinctAql(); err != nil {
		return err
	}

	if tdc.preChecks {
		if runner, err := tdc.NewTransferDataPreChecksRunner(); err != nil {
			return err
		} else {
			return runner.Run(tdc.context, tdc.sourceServerDetails)
		}
	}

	if err = tdc.initTransferDir(); err != nil {
		return err
	}

	if err = assertSupportedTransferDirStructure(); err != nil {
		return err
	}

	if err = tdc.initStorageInfoManagers(); err != nil {
		return err
	}

	sourceLocalRepos, sourceBuildInfoRepos, err := tdc.getAllLocalRepos(tdc.sourceServerDetails, tdc.sourceStorageInfoManager, false)
	if err != nil {
		return err
	}
	allSourceLocalRepos := append(slices.Clone(sourceLocalRepos), sourceBuildInfoRepos...)
	targetLocalRepos, targetBuildInfoRepos, err := tdc.getAllLocalRepos(tdc.targetServerDetails, tdc.targetStorageInfoManager, true)
	if err != nil {
		return err
	}

	if err = tdc.initLocallyGeneratedFilter(); err != nil {
		return err
	}

	// Handle interruptions
	finishStopping, newPhase := tdc.handleStop()
	defer finishStopping()

	if err = tdc.removeOldFilesIfNeeded(allSourceLocalRepos); err != nil {
		return err
	}

	if err = tdc.initStateManager(allSourceLocalRepos, sourceBuildInfoRepos); err != nil {
		return err
	}

	// Init and Set progress bar with the length of the source local and build info repositories
	err = initTransferProgressMng(allSourceLocalRepos, tdc, 0)
	if err != nil {
		return err
	}

	unsetTempDir, err := initTempDir()
	if err != nil {
		return err
	}
	defer unsetTempDir()

	go tdc.reportTransferFilesUsage()

	// Transfer local repositories
	if err := tdc.transferRepos(sourceLocalRepos, targetLocalRepos, false, newPhase); err != nil {
		return tdc.cleanup(err, sourceLocalRepos)
	}

	// Transfer build-info repositories
	if err := tdc.transferRepos(sourceBuildInfoRepos, targetBuildInfoRepos, true, newPhase); err != nil {
		return tdc.cleanup(err, allSourceLocalRepos)
	}

	// Close progressBar and create CSV errors summary file
	return tdc.cleanup(err, allSourceLocalRepos)
}

func (tdc *TransferFilesCommand) initStateManager(allSourceLocalRepos, sourceBuildInfoRepos []string) error {
	_, totalBiFiles, err := tdc.sourceStorageInfoManager.GetReposTotalSizeAndFiles(sourceBuildInfoRepos...)
	if err != nil {
		return err
	}
	totalSizeBytes, totalFiles, err := tdc.sourceStorageInfoManager.GetReposTotalSizeAndFiles(allSourceLocalRepos...)
	if err != nil {
		return err
	}
	// Init State Manager's fields values
	tdc.stateManager.OverallTransfer.TotalSizeBytes = totalSizeBytes
	tdc.stateManager.OverallTransfer.TotalUnits = totalFiles
	tdc.stateManager.TotalRepositories.TotalUnits = int64(len(allSourceLocalRepos))
	tdc.stateManager.OverallBiFiles.TotalUnits = totalBiFiles
	tdc.stateManager.ResetCurrentTotalTransferredBytes()
	if !tdc.ignoreState {
		numberInitialErrors, e := getRetryErrorCount(allSourceLocalRepos)
		if e != nil {
			return e
		}
		unsignedNumberInitialErrors, err := safeconvert.IntToUint(numberInitialErrors)
		if err != nil {
			return fmt.Errorf("failed to convert number of initial errors to uint: %w", err)
		}
		tdc.stateManager.TransferFailures = uint64(unsignedNumberInitialErrors)

		numberInitialDelays, e := getDelayedFilesCount(allSourceLocalRepos)
		if e != nil {
			return e
		}
		unsignedNumberInitialDelay, err := safeconvert.IntToUint(numberInitialDelays)
		if err != nil {
			return err
		}
		tdc.stateManager.DelayedFiles = uint64(unsignedNumberInitialDelay)
	} else {
		tdc.stateManager.VisitedFolders = 0
		tdc.stateManager.TransferFailures = 0
		tdc.stateManager.DelayedFiles = 0
	}
	// Counted per run (the skipped rows themselves stay in the errors files).
	tdc.stateManager.SkippedSourceGone = 0
	return nil
}

func (tdc *TransferFilesCommand) reportTransferFilesUsage() {
	log.Debug(usageReporter.ArtifactoryCallHomePrefix, "Sending Transfer Files info...")
	sourceStorageInfo, err := tdc.sourceStorageInfoManager.GetStorageInfo()
	if err != nil {
		log.Debug(err.Error())
		return
	}
	sourceServiceId, err := tdc.sourceStorageInfoManager.GetServiceId()
	if err != nil {
		log.Debug(err.Error())
		return
	}

	reportUsageAttributes := []usage.ReportUsageAttribute{
		{
			AttributeName:  "sourceServiceId",
			AttributeValue: sourceServiceId,
		},
		{
			AttributeName:  "sourceStorageSize",
			AttributeValue: sourceStorageInfo.BinariesSize,
		},
	}
	if err = usage.NewArtifactoryCallHome().Send(coreutils.GetCliUserAgent(), tdc.CommandName(), tdc.targetStorageInfoManager.GetServiceManager(), reportUsageAttributes...); err != nil {
		log.Debug(err.Error())
	}
}

func (tdc *TransferFilesCommand) initStorageInfoManagers() error {
	// Init source storage info manager
	storageInfoManager, err := utils.NewStorageInfoManager(tdc.context, tdc.sourceServerDetails)
	if err != nil {
		return err
	}
	tdc.sourceStorageInfoManager = storageInfoManager
	if err := storageInfoManager.CalculateStorageInfo(); err != nil {
		return err
	}

	// Init target storage info manager
	storageInfoManager, err = utils.NewStorageInfoManagerWithHttpClient(tdc.context, tdc.targetServerDetails, tdc.targetServiceHTTPClient())
	if err != nil {
		return err
	}
	tdc.targetStorageInfoManager = storageInfoManager
	return storageInfoManager.CalculateStorageInfo()
}

func (tdc *TransferFilesCommand) initDistinctAql() error {
	// Init source storage services manager
	servicesManager, err := createTransferServiceManager(tdc.context, tdc.sourceServerDetails, nil)
	if err != nil {
		return err
	}

	// Getting source Artifactory version
	sourceArtifactoryVersion, err := servicesManager.GetVersion()
	if err != nil {
		return err
	}

	// If version is at least 7.37, add .distinct(false) to AQL queries
	if version.NewVersion(sourceArtifactoryVersion).AtLeast(disableDistinctAqlMinVersion) {
		tdc.disabledDistinctiveAql = true
		log.Debug(fmt.Sprintf("The source Artifactory version is above %s (%s). Adding .distinct(false) to AQL requests.",
			disableDistinctAqlMinVersion, sourceArtifactoryVersion))
	}
	return nil
}

// Creates the Pre-checks runner for the data transfer command
func (tdc *TransferFilesCommand) NewTransferDataPreChecksRunner() (runner *precheckrunner.PreCheckRunner, err error) {
	// Get relevant repos
	serviceManager, err := createTransferServiceManager(tdc.context, tdc.sourceServerDetails, nil)
	if err != nil {
		return
	}
	localRepos, err := utils.GetFilteredRepositoriesWithFilterParams(serviceManager, tdc.includeReposPatterns, tdc.excludeReposPatterns, services.RepositoriesFilterParams{RepoType: utils.Local.String()})
	if err != nil {
		return
	}
	federatedRepos, err := utils.GetFilteredRepositoriesWithFilterParams(serviceManager, tdc.includeReposPatterns, tdc.excludeReposPatterns, services.RepositoriesFilterParams{RepoType: utils.Federated.String()})
	if err != nil {
		return
	}

	runner = precheckrunner.NewPreChecksRunner()

	// Add pre checks here
	runner.AddCheck(NewLongPropertyCheck(append(localRepos, federatedRepos...), tdc.disabledDistinctiveAql))

	return
}

func (tdc *TransferFilesCommand) transferRepos(sourceRepos []string, targetRepos []string,
	buildInfoRepo bool, newPhase *transferPhase) error {
	for _, repoKey := range sourceRepos {
		if tdc.shouldStop() {
			return nil
		}
		err := tdc.transferSingleRepo(repoKey, targetRepos, buildInfoRepo, newPhase)
		if err != nil {
			return err
		}
	}
	return nil
}

func (tdc *TransferFilesCommand) transferSingleRepo(sourceRepoKey string, targetRepos []string,
	buildInfoRepo bool, newPhase *transferPhase) (err error) {
	if !slices.Contains(targetRepos, sourceRepoKey) {
		log.Error("repository '" + sourceRepoKey + "' does not exist in target. Skipping...")
		return
	}

	repoSummary, err := tdc.sourceStorageInfoManager.GetRepoSummary(sourceRepoKey)
	if err != nil {
		log.Error(err.Error() + ". Skipping...")
		return nil
	}

	if tdc.progressbar != nil {
		tdc.progressbar.NewRepository(sourceRepoKey)
	}

	if err = tdc.updateRepoState(repoSummary, buildInfoRepo); err != nil {
		return
	}

	restoreFunc, err := tdc.handleMaxUniqueSnapshots(repoSummary)
	if err != nil {
		return
	}
	defer func() {
		if restoreFunc != nil {
			err = errors.Join(err, restoreFunc())
		}
	}()

	if err = tdc.initCurThreads(buildInfoRepo); err != nil {
		return
	}
	minChecksumDeploySize, err := utils.GetMinChecksumDeploySize()
	if err != nil {
		return
	}
	for currentPhaseId := 0; currentPhaseId < NumberOfPhases; currentPhaseId++ {
		if tdc.shouldStop() {
			return
		}
		*newPhase = createTransferPhase(currentPhaseId)
		if err = tdc.stateManager.SetRepoPhase(currentPhaseId); err != nil {
			return
		}
		if err = tdc.startPhase(newPhase, sourceRepoKey, buildInfoRepo, *repoSummary, minChecksumDeploySize); err != nil {
			return
		}
	}
	return tdc.stateManager.IncRepositoriesTransferred()
}

func (tdc *TransferFilesCommand) updateRepoState(repoSummary *serviceUtils.RepositorySummary, buildInfoRepo bool) error {
	filesCount, err := utils.GetFilesCountFromRepositorySummary(repoSummary)
	if err != nil {
		return err
	}

	usedSpaceInBytes, err := utils.GetUsedSpaceInBytes(repoSummary)
	if err != nil {
		return err
	}

	return tdc.stateManager.SetRepoState(repoSummary.RepoKey, usedSpaceInBytes, filesCount, buildInfoRepo, tdc.ignoreState)
}

func (tdc *TransferFilesCommand) initTransferDir() error {
	transferDir, err := coreutils.GetJfrogTransferDir()
	if err != nil {
		return err
	}
	exist, err := fileutils.IsDirExists(transferDir, false)
	if err != nil {
		return err
	}
	if exist {
		// Remove ~/.jfrog/transfer/stop if exist
		if err = os.RemoveAll(filepath.Join(transferDir, StopFileName)); err != nil {
			return errorutils.CheckError(err)
		}
	}
	return errorutils.CheckError(os.MkdirAll(transferDir, 0777))
}

func (tdc *TransferFilesCommand) removeOldFilesIfNeeded(repos []string) error {
	// If we ignore the old state, we need to remove all the old unused files so the process can start clean
	if tdc.ignoreState {
		// Both the retryable and the skipped errors of previous runs: stale skipped rows (e.g. items
		// that vanished from the source) would otherwise reappear in the errors CSV of a clean run.
		for _, isRetry := range []bool{true, false} {
			errFiles, err := getErrorsFiles(repos, isRetry)
			if err != nil {
				return err
			}
			for _, file := range errFiles {
				err = os.Remove(file)
				if err != nil {
					return errorutils.CheckError(err)
				}
			}
		}
		delayFiles, err := getDelayFiles(repos)
		if err != nil {
			return err
		}
		for _, file := range delayFiles {
			err = os.Remove(file)
			if err != nil {
				return errorutils.CheckError(err)
			}
		}
	}
	return nil
}

func (tdc *TransferFilesCommand) startPhase(newPhase *transferPhase, repo string, buildInfoRepo bool, repoSummary serviceUtils.RepositorySummary, minChecksumDeploySize int64) error {
	tdc.initNewPhase(*newPhase, repoSummary, repo, buildInfoRepo, minChecksumDeploySize)
	skip, err := (*newPhase).shouldSkipPhase()
	if err != nil || skip {
		return err
	}
	err = (*newPhase).phaseStarted()
	if err != nil {
		return err
	}
	err = (*newPhase).initProgressBar()
	if err != nil {
		return err
	}
	if tdc.disabledDistinctiveAql {
		(*newPhase).setDisabledDistinctiveAql()
	}
	printPhaseChange("Running '" + (*newPhase).getPhaseName() + "' for repo '" + repo + "'...")
	err = (*newPhase).run()
	if err != nil {
		return err
	}
	printPhaseChange("Done running '" + (*newPhase).getPhaseName() + "' for repo '" + repo + "'.")
	err = (*newPhase).phaseDone()
	if err != nil {
		return err
	}
	// Persist state after each phase so Phase 2 completed=true and HandledRange are not lost
	// when the next repo's SetRepoState replaces in-memory state before the throttle persists.
	if tdc.stateManager.CurrentRepo.Name != "" {
		if saveErr := tdc.stateManager.SaveStateAndSnapshots(); saveErr != nil {
			log.Error("Couldn't save transfer state", saveErr)
			return saveErr
		}
	}
	return nil
}

// Handle interrupted signal.
// shouldStop - Pointer to boolean variable, if the process gets interrupted shouldStop will be set to true
// newPhase - The current running phase
func (tdc *TransferFilesCommand) handleStop() (func(), *transferPhase) {
	var newPhase transferPhase
	finishStop := make(chan bool)
	signal.Notify(tdc.stopSignal, os.Interrupt, syscall.SIGTERM)
	go func() {
		defer close(finishStop)
		// Wait for the stop signal or close(stopSignal) to happen
		if <-tdc.stopSignal == nil {
			// The stopSignal channel is closed
			return
		}
		// Before interrupting the process, do a thread dump
		if err := tdc.dumpThreads(); err != nil {
			log.Error(err)
		}
		tdc.cancelFunc()
		if newPhase != nil {
			newPhase.StopGracefully()
		}
		log.Info("Gracefully stopping files transfer...")
	}()

	// Return a cleanup function that closes the stopSignal channel and wait for close if needed
	return func() {
		// Close the stop signal channel
		close(tdc.stopSignal)
		if tdc.shouldStop() {
			// If we should stop, wait for stop to happen
			<-finishStop
		}
	}, &newPhase
}

func (tdc *TransferFilesCommand) initNewPhase(newPhase transferPhase, repoSummary serviceUtils.RepositorySummary, repoKey string, buildInfoRepo bool, minChecksumDeploySize int64) {
	newPhase.setContext(tdc.context)
	newPhase.setRepoKey(repoKey)
	newPhase.setCheckExistenceInFilestore(tdc.checkExistenceInFilestore)
	newPhase.setSourceDetails(tdc.sourceServerDetails)
	newPhase.setTargetDetails(tdc.targetServerDetails)
	newPhase.setRepoSummary(repoSummary)
	newPhase.setProgressBar(tdc.progressbar)
	newPhase.setStateManager(tdc.stateManager)
	newPhase.setBuildInfo(buildInfoRepo)
	newPhase.setPackageType(repoSummary.PackageType)
	newPhase.setLocallyGeneratedFilter(tdc.locallyGeneratedFilter)
	newPhase.setStopSignal(tdc.stopSignal)
	newPhase.setMinCheckSumDeploySize(minChecksumDeploySize)
	newPhase.setIncludeFilesPatterns(tdc.includeFilesPatterns)
	newPhase.setTimestampFilter(tdc.timestampFilter)
	if tdc.fileTransfer != nil {
		tdc.fileTransfer.ConfigureOptions(FileTransferOptions{
			TargetDeployOptions: TargetDeployOptions{
				BuildInfoRepo:             buildInfoRepo,
				MinChecksumDeploySize:     minChecksumDeploySize,
				CheckExistenceInFilestore: tdc.checkExistenceInFilestore,
				PackageType:               repoSummary.PackageType,
			},
		})
	}
	newPhase.setFileTransfer(tdc.fileTransfer)
}

// Get all local and build-info repositories of the input server
// serverDetails      - Source or target server details
// storageInfoManager - Source or target storage info manager
func (tdc *TransferFilesCommand) getAllLocalRepos(serverDetails *config.ServerDetails, storageInfoManager *utils.StorageInfoManager, isTarget bool) ([]string, []string, error) {
	serviceManager, err := createTransferServiceManager(tdc.context, serverDetails, tdc.httpClientForServer(isTarget))
	if err != nil {
		return []string{}, []string{}, err
	}
	excludeRepoPatternsWithBuildInfo := tdc.excludeReposPatterns
	excludeRepoPatternsWithBuildInfo = append(excludeRepoPatternsWithBuildInfo, "*-build-info")
	localRepos, err := utils.GetFilteredRepositoriesWithFilterParams(serviceManager, tdc.includeReposPatterns, excludeRepoPatternsWithBuildInfo, services.RepositoriesFilterParams{RepoType: utils.Local.String()})
	if err != nil {
		return []string{}, []string{}, err
	}
	federatedRepos, err := utils.GetFilteredRepositoriesWithFilterParams(serviceManager, tdc.includeReposPatterns, excludeRepoPatternsWithBuildInfo, services.RepositoriesFilterParams{RepoType: utils.Federated.String()})
	if err != nil {
		return []string{}, []string{}, err
	}

	storageInfo, err := storageInfoManager.GetStorageInfo()
	if err != nil {
		return []string{}, []string{}, err
	}

	buildInfoRepoKeys, err := utils.GetFilteredBuildInfoRepositories(storageInfo, tdc.includeReposPatterns, tdc.excludeReposPatterns)
	if err != nil {
		return []string{}, []string{}, err
	}

	return append(localRepos, federatedRepos...), buildInfoRepoKeys, err
}

func (tdc *TransferFilesCommand) initCurThreads(buildInfoRepo bool) error {
	// Use default threads if settings file doesn't exist or an error occurred.
	setChunkUploaderThreads(utils.DefaultThreads)
	curChunkBuilderThreads = utils.DefaultThreads
	settings, err := utils.LoadTransferSettings()
	if err != nil {
		return err
	}
	refreshAqlLimits(settings)
	if settings != nil {
		var uploaderThreads int
		curChunkBuilderThreads, uploaderThreads = settings.CalcNumberOfThreads(buildInfoRepo)
		setChunkUploaderThreads(uploaderThreads)
		if buildInfoRepo && uploaderThreads < settings.ThreadsNumber {
			log.Info("Build info transferring - using reduced number of threads")
		}
	}
	if tdc.stateManager != nil {
		if err = tdc.stateManager.SetWorkingThreads(GetChunkUploaderThreads()); err != nil {
			return err
		}
	}

	log.Info("Running with maximum", strconv.Itoa(GetChunkUploaderThreads()), "working threads...")
	log.Info(aqlLimitsMessage())
	return nil
}

func (tdc *TransferFilesCommand) initLocallyGeneratedFilter() error {
	servicesManager, err := createTransferServiceManager(tdc.context, tdc.targetServerDetails, tdc.targetServiceHTTPClient())
	if err != nil {
		return err
	}
	targetArtifactoryVersion, err := servicesManager.GetVersion()
	if err != nil {
		return err
	}
	tdc.locallyGeneratedFilter = NewLocallyGenerated(tdc.context, servicesManager, targetArtifactoryVersion)
	return err
}

func printPhaseChange(message string) {
	log.Info("========== " + message + " ==========")
}

// If an error occurred cleanup will:
// 1. Close progressBar
// 2. Create CSV errors summary file
func (tdc *TransferFilesCommand) cleanup(originalErr error, sourceRepos []string) (err error) {
	err = originalErr
	// Quit progress bar (before printing logs)
	if tdc.progressbar != nil {
		err = errors.Join(err, tdc.progressbar.Quit())
	}
	// Transferring finished successfully
	if originalErr == nil {
		log.Info("Files transfer is complete!")
	}
	// Items whose source vanished are skipped without failing the run; make the count visible.
	if skippedGone := takeSourceItemGoneSkipCount(); skippedGone > 0 {
		log.Warn(fmt.Sprintf("%d item(s) were skipped because they no longer exist in the source (deleted during the transfer). They are listed in the errors summary CSV with status %s and will not be retried automatically; verify they were really deleted.", skippedGone, api.SkippedSourceItemGone))
	}
	if tdc.stateManager.CurrentRepo.Name != "" {
		e := tdc.stateManager.SaveStateAndSnapshots()
		if e != nil {
			log.Error("Couldn't save transfer state", e)
			if err == nil {
				err = e
			}
		}
	}

	csvErrorsFile, e := createErrorsCsvSummary(sourceRepos, tdc.stateManager.GetStartTimestamp())
	if e != nil {
		log.Error("Couldn't create the errors CSV file", e)
		if err == nil {
			err = e
		}
	}

	if csvErrorsFile != "" {
		log.Info(fmt.Sprintf("Errors occurred during the transfer. Check the errors summary CSV file in: %s", csvErrorsFile))
	}
	return
}

// handleMaxUniqueSnapshots handles special cases regarding the Max Unique Snapshots/Tags setting of repositories of
// these package types: Maven, Gradle, NuGet, Ivy, SBT and Docker.
// TL;DR: we might have repositories in the source with more snapshots than the maximum (in Max Unique Snapshots/Tags),
// so we turn it off at the beginning of the transfer and turn it back on at the end.
//
// And in more detail:
// The cleanup of old snapshots in Artifactory is triggered by uploading a new snapshot only, so we might have
// repositories with more snapshots than the maximum (by setting the Max Unique Snapshots/Tags on a repository with more
// snapshots than the maximum without uploading a new snapshot afterwards).
// In such repositories, the transfer process uploads the snapshots to the target instance and triggers the cleanup, so
// eventually the repository in the target might have fewer snapshots than in the source.
// To handle this, we turn off the Max Unique Snapshots/Tags setting (by setting it 0) at the beginning of the transfer
// of the repository, and copy it from the source at the end.
func (tdc *TransferFilesCommand) handleMaxUniqueSnapshots(repoSummary *serviceUtils.RepositorySummary) (restoreFunc func() error, err error) {
	// Get the source repository's max unique snapshots setting
	srcMaxUniqueSnapshots, err := getMaxUniqueSnapshots(tdc.context, tdc.sourceServerDetails, repoSummary)
	if err != nil {
		return
	}

	// If it's a Maven, Gradle, NuGet, Ivy, SBT or Docker repository, update its max unique snapshots setting to 0.
	// srcMaxUniqueSnapshots == -1 means it's a repository of another package type.
	if srcMaxUniqueSnapshots != -1 {
		err = updateMaxUniqueSnapshots(tdc.context, tdc.targetServerDetails, repoSummary, 0, tdc.targetServiceHTTPClient())
		if err != nil {
			return
		}
	}

	restoreFunc = func() (err error) {
		// Update the target repository's max unique snapshots setting to be the same as in the source, only if it's not 0.
		if srcMaxUniqueSnapshots > 0 {
			err = updateMaxUniqueSnapshots(tdc.context, tdc.targetServerDetails, repoSummary, srcMaxUniqueSnapshots, tdc.targetServiceHTTPClient())
		}
		return
	}
	return
}

// Create the '~/.jfrog/transfer/stop' file to mark the transfer-file process to stop
func (tdc *TransferFilesCommand) signalStop() error {
	running, err := tdc.stateManager.Running()
	if err != nil {
		return err
	}
	if !running {
		return errorutils.CheckErrorf("There is no active file transfer process.")
	}

	transferDir, err := coreutils.GetJfrogTransferDir()
	if err != nil {
		return err
	}

	exist, err := fileutils.IsFileExists(filepath.Join(transferDir, StopFileName), false)
	if err != nil {
		return err
	}
	if exist {
		return errorutils.CheckErrorf("Graceful stop is already in progress. Please wait...")
	}

	if stopFile, err := os.Create(filepath.Join(transferDir, StopFileName)); err != nil {
		return errorutils.CheckError(err)
	} else if err = stopFile.Close(); err != nil {
		return errorutils.CheckError(err)
	}
	log.Info("Gracefully stopping files transfer...")
	return nil
}

func (tdc *TransferFilesCommand) shouldStop() bool {
	return tdc.context.Err() != nil
}

// Loop on json files containing FilesErrors and collect them to one FilesErrors object.
func parseErrorsFromLogFiles(logPaths []string) (allErrors FilesErrors, err error) {
	for _, logPath := range logPaths {
		var exists bool
		exists, err = fileutils.IsFileExists(logPath, false)
		if err != nil {
			return
		}
		if !exists {
			err = fmt.Errorf("log file: %s does not exist", logPath)
			return
		}
		var content []byte
		content, err = fileutils.ReadFile(logPath)
		if err != nil {
			return
		}
		fileErrors := new(FilesErrors)
		err = errorutils.CheckError(json.Unmarshal(content, &fileErrors))
		if err != nil {
			return
		}
		allErrors.Errors = append(allErrors.Errors, fileErrors.Errors...)
	}
	return
}

func assertSupportedTransferDirStructure() error {
	return state.VerifyTransferRunStatusVersion()
}

func (tdc *TransferFilesCommand) dumpThreads() error {
	if tdc.threadDump != nil {
		return tdc.threadDump()
	}
	return doThreadDump()
}

func doThreadDump() error {
	log.Info("Starting thread dumping...")
	threadDump, err := coreutils.NewProfiler().ThreadDump()
	if err != nil {
		return err
	}
	log.Info(threadDump)
	log.Info("Thread dump ended successfully")
	return nil
}
