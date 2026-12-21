package utils

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jfrog/gofrog/datastructures"
	"github.com/jfrog/jfrog-cli-core/v2/artifactory/utils"
	"github.com/jfrog/jfrog-cli-core/v2/utils/config"
	"github.com/jfrog/jfrog-cli-core/v2/utils/coreutils"
	"github.com/jfrog/jfrog-client-go/access"
	"github.com/jfrog/jfrog-client-go/artifactory"
	"github.com/jfrog/jfrog-client-go/artifactory/services"
	clientUtils "github.com/jfrog/jfrog-client-go/utils"
	"github.com/jfrog/jfrog-client-go/utils/errorutils"
	"github.com/jfrog/jfrog-client-go/utils/io/httputils"
	"github.com/jfrog/jfrog-client-go/utils/log"
	"golang.org/x/exp/slices"
)

const (
	MinJFrogProjectsArtifactoryVersion = "7.0.0"
	defaultAdminUsername               = "admin"
	defaultAdminPassword               = "password"
	// The message of Artifactory when it refuses to create a remote repository because it blocks its URL, such as an internal or
	// private address on JFrog SaaS (RemoteReposConfigInterceptor). The response is 400, with the body
	// {"errors":[{"status":400,"message":"Found a remote repository(ies) containing blacklisted URLs"}]}.
	blockedRemoteUrlMessage = "Found a remote repository(ies) containing blacklisted URLs"
	// The token scope that the native config transfer API requires, when the target is set to require it
	nativeConfigTransferTokenScope = "system:config-transfer:x" // #nosec G101 -- a token scope name, not a credential
)

type TransferConfigBase struct {
	SourceServerDetails      *config.ServerDetails
	TargetServerDetails      *config.ServerDetails
	SourceArtifactoryManager artifactory.ArtifactoryServicesManager
	TargetArtifactoryManager artifactory.ArtifactoryServicesManager
	SourceAccessManager      *access.AccessServicesManager
	TargetAccessManager      *access.AccessServicesManager
	IncludeReposPatterns     []string
	ExcludeReposPatterns     []string
	FederatedMembersRemoved  bool
}

func NewTransferConfigBase(sourceServer, targetServer *config.ServerDetails) *TransferConfigBase {
	return &TransferConfigBase{
		SourceServerDetails: sourceServer,
		TargetServerDetails: targetServer,
	}
}

func (tcb *TransferConfigBase) SetIncludeReposPatterns(includeReposPatterns []string) *TransferConfigBase {
	tcb.IncludeReposPatterns = includeReposPatterns
	return tcb
}

func (tcb *TransferConfigBase) SetExcludeReposPatterns(excludeReposPatterns []string) *TransferConfigBase {
	tcb.ExcludeReposPatterns = excludeReposPatterns
	return tcb
}

func (tcb *TransferConfigBase) GetRepoFilter() *utils.IncludeExcludeFilter {
	return &utils.IncludeExcludeFilter{
		IncludePatterns: tcb.IncludeReposPatterns,
		ExcludePatterns: tcb.ExcludeReposPatterns,
	}
}

func (tcb *TransferConfigBase) CreateServiceManagers(dryRun bool) (err error) {
	if tcb.SourceArtifactoryManager, err = utils.CreateServiceManager(tcb.SourceServerDetails, -1, 0, dryRun); err != nil {
		return
	}
	if tcb.TargetArtifactoryManager, err = utils.CreateServiceManager(tcb.TargetServerDetails, -1, 0, dryRun); err != nil {
		return
	}
	if tcb.SourceAccessManager, err = utils.CreateAccessServiceManager(tcb.SourceServerDetails, false); err != nil {
		return
	}
	if tcb.TargetAccessManager, err = utils.CreateAccessServiceManager(tcb.TargetServerDetails, false); err != nil {
		return
	}
	return
}

// Make sure that the server is configured with a valid admin Access Token.
// serverDetails - The server to check
// accessManager - Access Manager to run ping
func (tcb *TransferConfigBase) ValidateAccessServerConnection(serverDetails *config.ServerDetails, accessManager *access.AccessServicesManager) error {
	if serverDetails.Password != "" {
		return errorutils.CheckErrorf("it looks like you configured the '%[1]s' instance with username and password.\n"+
			"This command can be used with admin Access Token only.\n"+
			"Please use the 'jf c edit %[1]s' command to configure the Access Token, and then re-run the command", serverDetails.ServerId)
	}

	if _, err := accessManager.Ping(); err != nil {
		return errors.Join(err, fmt.Errorf("the '%[1]s' instance Access Token is not valid. Please provide a valid access token by running the 'jf c edit %[1]s'", serverDetails.ServerId))
	}
	return nil
}

// Make sure source and target Artifactory URLs are different.
func (tcb *TransferConfigBase) ValidateDifferentServers() error {
	// Avoid exporting and importing to the same server
	log.Info("Verifying source and target servers are different...")
	if tcb.SourceServerDetails.GetArtifactoryUrl() == tcb.TargetServerDetails.GetArtifactoryUrl() {
		return errorutils.CheckErrorf("The source and target Artifactory servers are identical, but should be different.")
	}

	return nil
}

// Create a map between the repository types to the list of repositories to transfer.
func (tcb *TransferConfigBase) GetSelectedRepositories() (map[utils.RepoType][]services.RepositoryDetails, error) {
	allTargetRepos, err := tcb.getAllTargetRepositories()
	if err != nil {
		return nil, err
	}

	result := make(map[utils.RepoType][]services.RepositoryDetails, len(utils.RepoTypes)+1)
	sourceRepos, err := tcb.SourceArtifactoryManager.GetAllRepositories()
	if err != nil {
		return nil, err
	}

	includeExcludeFilter := tcb.GetRepoFilter()
	for _, sourceRepo := range *sourceRepos {
		if shouldIncludeRepo, err := includeExcludeFilter.ShouldIncludeRepository(sourceRepo.Key); err != nil {
			return nil, err
		} else if shouldIncludeRepo {
			if allTargetRepos.Exists(sourceRepo.Key) {
				log.Info("Repository '" + sourceRepo.Key + "' already exists in the target Artifactory server. Skipping.")
				continue
			}
			repoType := utils.RepoTypeFromString(sourceRepo.Type)
			result[repoType] = append(result[repoType], sourceRepo)
		}
	}
	return result, nil
}

// Deactivate key encryption in Artifactory, to allow retrieving raw text values in the artifactory-config.xml or in a remote repository.
func (tcb *TransferConfigBase) DeactivateKeyEncryption() (reactivateKeyEncryption func() error, err error) {
	var wasEncrypted bool
	if wasEncrypted, err = tcb.SourceArtifactoryManager.DeactivateKeyEncryption(); err != nil {
		return func() error { return nil }, err
	}
	if !wasEncrypted {
		return func() error { return nil }, nil
	}
	return tcb.SourceArtifactoryManager.ActivateKeyEncryption, nil
}

// Transfer all repositories to the target Artifactory server
// reposToTransfer - Map between a repository type to the list of repository names
// remoteRepositories - Remote repositories params, we get the remote repository params in an earlier stage after decryption
// A remote repository that the target refuses to create because it blocks its URL is skipped, and the transfer continues.
// The virtual repositories are then created without their references to it. If any repository was skipped, a *SkippedRepositoriesError
// is returned, also when the transfer stopped on another error later on (joined with that error).
func (tcb *TransferConfigBase) TransferRepositoriesToTarget(reposToTransfer map[utils.RepoType][]services.RepositoryDetails, remoteRepositories []interface{}) (err error) {
	skipped := &SkippedRepositoriesError{}
	defer func() {
		if len(skipped.skippedRemotes) > 0 {
			err = errors.Join(err, errorutils.CheckError(skipped))
		}
	}()
	// Transfer remote repositories
	for i, remoteRepositoryName := range reposToTransfer[utils.Remote] {
		if err = tcb.createRepositoryAndAssignToProject(remoteRepositories[i], remoteRepositoryName); err != nil {
			if !isBlockedRemoteUrlError(err) {
				return
			}
			log.Warn(fmt.Sprintf("Skipping the remote repository '%s': the target Artifactory refused to create it, because it blocks its URL.", remoteRepositoryName.Key))
			skipped.skippedRemotes = append(skipped.skippedRemotes, remoteRepositoryName.Key)
			err = nil
		}
	}
	// Transfer local, federated and unknown repositories.
	for _, repoType := range []utils.RepoType{utils.Local, utils.Federated, utils.Unknown} {
		if len(reposToTransfer[repoType]) == 0 {
			continue
		}

		if err = tcb.transferSpecificRepositoriesToTarget(reposToTransfer[repoType], repoType); err != nil {
			return
		}
	}
	if len(reposToTransfer[utils.Virtual]) == 0 {
		return
	}
	skipped.virtuals, err = tcb.transferVirtualRepositoriesToTarget(reposToTransfer[utils.Virtual], skipped.skippedRemotes)
	return
}

// Returns true if the error is the refusal of the target Artifactory to create a remote repository because it blocks its URL.
// Narrow on purpose: any other error, including another 400, must stop the transfer.
func isBlockedRemoteUrlError(err error) bool {
	var responseErr *errorutils.HttpResponseError
	return errors.As(err, &responseErr) && responseErr.StatusCode == http.StatusBadRequest &&
		bytes.Contains(responseErr.Body, []byte(blockedRemoteUrlMessage))
}

// The references to the skipped repositories that were removed from a virtual repository
type virtualReferencesRemoved struct {
	virtualKey     string
	removedMembers []string
	// The external dependencies remote repository (npm, bower), if it was removed
	removedExternalDependenciesRemote string
}

func (v virtualReferencesRemoved) String() string {
	var removed []string
	if len(v.removedMembers) > 0 {
		removed = append(removed, "without "+strings.Join(v.removedMembers, ", "))
	}
	if v.removedExternalDependenciesRemote != "" {
		removed = append(removed, "without its external dependencies remote repository "+v.removedExternalDependenciesRemote)
	}
	return fmt.Sprintf("%s (%s)", v.virtualKey, strings.Join(removed, "; "))
}

// The outcome of the transfer of the virtual repositories
type virtualsReport struct {
	// The virtual repositories that were completed without their references to the skipped repositories
	changed []virtualReferencesRemoved
	// The virtual repositories that were created, but not completed with their members, because the transfer stopped
	withoutMembers []string
}

// SkippedRepositoriesError is the error of a transfer that skipped remote repositories, because the target blocks their URLs.
// The other repositories were transferred.
type SkippedRepositoriesError struct {
	skippedRemotes []string
	virtuals       virtualsReport
}

func (e *SkippedRepositoriesError) Error() string {
	pick := e.pickByCount
	message := fmt.Sprintf("the target Artifactory refused to create %d remote %s, because it blocks %s "+
		"(the target blocks internal or private URLs, for example on JFrog SaaS). %s skipped: %s.",
		len(e.skippedRemotes), pick("repository", "repositories"), pick("its URL", "their URLs"),
		pick("This repository was", "These repositories were"), strings.Join(e.skippedRemotes, ", "))
	if len(e.virtuals.changed) > 0 {
		changed := make([]string, 0, len(e.virtuals.changed))
		for _, virtual := range e.virtuals.changed {
			changed = append(changed, virtual.String())
		}
		message += fmt.Sprintf("\nThese virtual repositories were created without their references to the skipped %s: %s.",
			pick("repository", "repositories"), strings.Join(changed, ", "))
	}
	if len(e.virtuals.withoutMembers) > 0 {
		message += fmt.Sprintf("\nThese virtual repositories were created, but their members were not added, because the transfer stopped: %s. "+
			"Add their members on the target Artifactory, or delete them before you run this command again: "+
			"the command skips the repositories that already exist on the target.",
			strings.Join(e.virtuals.withoutMembers, ", "))
	}
	message += fmt.Sprintf("\nThe 'jf rt transfer-files' command will not transfer the skipped %s. ", pick("repository", "repositories"))
	message += fmt.Sprintf("To transfer %s, create %s on the target Artifactory with a URL that it allows", pick("it", "them"), pick("it", "them"))
	if len(e.virtuals.changed) > 0 {
		message += fmt.Sprintf(", and add %s back to the virtual repositories listed above", pick("it", "them"))
	}
	message += fmt.Sprintf(". Alternatively, exclude %s with --exclude-repos the next time you run this command. "+
		"This works only if no included virtual repository has %s as a member or as its external dependencies remote repository: "+
		"otherwise exclude that virtual repository too, "+
		"or first create the remote %s on the target with a URL that it allows.",
		pick("it", "them"), pick("it", "them"), pick("repository", "repositories"))
	return message
}

// Summary returns the error in a single line, for outputs that show it in one place, such as a table cell
func (e *SkippedRepositoriesError) Summary() string {
	return fmt.Sprintf("the target Artifactory refused to create %d remote %s, because it blocks %s: %s. See the warning in the log for the details.",
		len(e.skippedRemotes), e.pickByCount("repository", "repositories"), e.pickByCount("its URL", "their URLs"), strings.Join(e.skippedRemotes, ", "))
}

func (e *SkippedRepositoriesError) pickByCount(singular, plural string) string {
	if len(e.skippedRemotes) == 1 {
		return singular
	}
	return plural
}

// SummarizeSkippedRepositoriesError logs the details of a *SkippedRepositoriesError in the error, and returns the error with
// its single line summary instead. Any other error is returned as is.
func SummarizeSkippedRepositoriesError(err error) error {
	var skippedErr *SkippedRepositoriesError
	if !errors.As(err, &skippedErr) {
		return err
	}
	log.Warn(skippedErr.Error())
	summary := errors.New(skippedErr.Summary())
	joined, isJoined := err.(interface{ Unwrap() []error })
	if !isJoined {
		return summary
	}
	errs := joined.Unwrap()
	summarized := make([]error, 0, len(errs))
	for _, joinedErr := range errs {
		if joinedErr == error(skippedErr) {
			joinedErr = summary
		}
		summarized = append(summarized, joinedErr)
	}
	return errors.Join(summarized...)
}

// The name of the reference of a virtual repository to its external dependencies remote repository (npm, bower)
const externalDependenciesRemoteRepoParam = "externalDependenciesRemoteRepo"

// Removes the references to the skipped repositories from the params of a virtual repository: its members, and its external
// dependencies remote repository, which Artifactory requires to exist when the virtual repository is created or updated.
// The default deployment repository is not checked: it is always a local or federated repository, and only remote repositories are skipped.
// Returns the virtual repository params, and the removed references, or nil if none was removed.
func removeSkippedVirtualReferences(virtualKey string, virtualParams interface{}, skippedRepos []string) (interface{}, *virtualReferencesRemoved, error) {
	if len(skippedRepos) == 0 {
		return virtualParams, nil, nil
	}
	virtualParamsMap, err := InterfaceToMap(virtualParams)
	if err != nil {
		return nil, nil, err
	}
	removed := virtualReferencesRemoved{virtualKey: virtualKey}
	if members, ok := virtualParamsMap["repositories"].([]interface{}); ok {
		keptMembers := make([]interface{}, 0, len(members))
		for _, member := range members {
			if memberKey, isString := member.(string); isString && slices.Contains(skippedRepos, memberKey) {
				removed.removedMembers = append(removed.removedMembers, memberKey)
				continue
			}
			keptMembers = append(keptMembers, member)
		}
		virtualParamsMap["repositories"] = keptMembers
	}
	if externalRemote, ok := virtualParamsMap[externalDependenciesRemoteRepoParam].(string); ok && slices.Contains(skippedRepos, externalRemote) {
		delete(virtualParamsMap, externalDependenciesRemoteRepoParam)
		removed.removedExternalDependenciesRemote = externalRemote
	}
	if len(removed.removedMembers) == 0 && removed.removedExternalDependenciesRemote == "" {
		return virtualParams, nil, nil
	}
	return virtualParamsMap, &removed, nil
}

// Get a set of all repositories in the target Artifactory server.
func (tcb *TransferConfigBase) getAllTargetRepositories() (*datastructures.Set[string], error) {
	targetRepos, err := tcb.TargetArtifactoryManager.GetAllRepositories()
	if err != nil {
		return nil, err
	}
	allTargetRepos := datastructures.MakeSet[string]()
	for _, targetRepo := range *targetRepos {
		allTargetRepos.Add(targetRepo.Key)
	}
	return allTargetRepos, nil
}

// Transfer local, federated, unknown, or virtual repositories
// reposToTransfer - Repositories names to transfer
// repoType - Repository type
func (tcb *TransferConfigBase) transferSpecificRepositoriesToTarget(reposToTransfer []services.RepositoryDetails, repoType utils.RepoType) (err error) {
	for _, repo := range reposToTransfer {
		var params interface{}
		if err = tcb.SourceArtifactoryManager.GetRepository(repo.Key, &params); err != nil {
			return
		}
		if repoType == utils.Federated {
			if params, err = tcb.removeFederatedMembers(params); err != nil {
				return
			}
		}
		if err = tcb.createRepositoryAndAssignToProject(params, repo); err != nil {
			return
		}
	}
	return
}

// Transfer virtual repositories
// reposToTransfer - Repositories names to transfer
// skippedRepos    - Repositories that were not created on the target. The references of the virtual repositories to them are removed.
// Returns the virtual repositories whose references were removed, and those left without members if the transfer stopped.
func (tcb *TransferConfigBase) transferVirtualRepositoriesToTarget(reposToTransfer []services.RepositoryDetails, skippedRepos []string) (report virtualsReport, err error) {
	allReposParams := make(map[string]interface{})
	removedReferences := make(map[string]virtualReferencesRemoved)
	var created []string
	updated := datastructures.MakeSet[string]()
	defer func() {
		for _, repoKey := range created {
			if !updated.Exists(repoKey) {
				report.withoutMembers = append(report.withoutMembers, repoKey)
			} else if removed, exists := removedReferences[repoKey]; exists {
				report.changed = append(report.changed, removed)
			}
		}
	}()
	// Step 1 - Get and create all virtual repositories with the included repositories removed
	for _, repoToTransfer := range reposToTransfer {
		// Get repository params
		var singleRepoParams interface{}
		if err = tcb.SourceArtifactoryManager.GetRepository(repoToTransfer.Key, &singleRepoParams); err != nil {
			return
		}
		// Remove the references to the skipped repositories, from both the creation and the update
		var removed *virtualReferencesRemoved
		if singleRepoParams, removed, err = removeSkippedVirtualReferences(repoToTransfer.Key, singleRepoParams, skippedRepos); err != nil {
			return
		}
		allReposParams[repoToTransfer.Key] = singleRepoParams
		var singleRepoParamsMap map[string]interface{}
		if singleRepoParamsMap, err = InterfaceToMap(singleRepoParams); err != nil {
			return
		}

		// Create virtual repository without included repositories and default deployment repo, which may not exist yet
		delete(singleRepoParamsMap, "repositories")
		delete(singleRepoParamsMap, "defaultDeploymentRepo")
		if err = tcb.createRepositoryAndAssignToProject(singleRepoParamsMap, repoToTransfer); err != nil {
			return
		}
		created = append(created, repoToTransfer.Key)
		// Logged once the virtual repository exists, so that the log names only virtual repositories that were created
		if removed != nil {
			logRemovedVirtualReferences(*removed)
			removedReferences[repoToTransfer.Key] = *removed
		}
	}

	// Step 2 - Update all virtual repositories with the included repositories
	for _, repoToTransfer := range reposToTransfer {
		if err = tcb.TargetArtifactoryManager.UpdateRepositoryWithParams(allReposParams[repoToTransfer.Key], repoToTransfer.Key); err != nil {
			return
		}
		updated.Add(repoToTransfer.Key)
	}
	return
}

func logRemovedVirtualReferences(removed virtualReferencesRemoved) {
	if len(removed.removedMembers) > 0 {
		noun := "repository"
		if len(removed.removedMembers) > 1 {
			noun = "repositories"
		}
		log.Warn(fmt.Sprintf("Removing the skipped %s %s from the members of the virtual repository '%s'.",
			noun, strings.Join(removed.removedMembers, ", "), removed.virtualKey))
	}
	if removed.removedExternalDependenciesRemote != "" {
		log.Warn(fmt.Sprintf("Removing the skipped repository %s from the external dependencies remote repository of the virtual repository '%s'.",
			removed.removedExternalDependenciesRemote, removed.virtualKey))
	}
}

// Get all remote repositories. This method must run after disabling Artifactory key encryption.
// remoteRepositoryNames - Remote repository names to transfer
func (tcb *TransferConfigBase) GetAllRemoteRepositories(remoteRepositoryNames []string) ([]interface{}, error) {
	remoteRepositories := make([]interface{}, 0, len(remoteRepositoryNames))
	for _, repoKey := range remoteRepositoryNames {
		var repoDetails interface{}
		if err := tcb.SourceArtifactoryManager.GetRepository(repoKey, &repoDetails); err != nil {
			return nil, err
		}
		remoteRepositories = append(remoteRepositories, repoDetails)
	}
	return remoteRepositories, nil
}

// AddNativeConfigTransferForbiddenHint adds a hint to the error of a native config transfer request that the target rejected with 403.
// The server sends the cause in the reason phrase only, which HTTP/2 drops, so it cannot be told: not a SaaS target, config transfer
// not enabled, system import disabled (import only), not an admin, or a token without the required scope. There is no automatic fallback to the plugin: it would hide these causes.
func AddNativeConfigTransferForbiddenHint(err error) error {
	return errorutils.CheckError(fmt.Errorf("%w\nHint: the target Artifactory refused the native config transfer API. "+
		"The native API works only on JFrog SaaS targets with config transfer enabled in MyJFrog (and, for the import, with system import enabled on the target), "+
		"and requires an admin access token (with the %s scope, if the target requires it). "+
		"To use the config-import plugin instead, run the command again with --config-transfer-method=plugin", err, nativeConfigTransferTokenScope))
}

func CreateArtifactoryClientDetails(serviceManager artifactory.ArtifactoryServicesManager) (*httputils.HttpClientDetails, error) {
	config := serviceManager.GetConfig()
	if config == nil {
		return nil, errorutils.CheckErrorf("expected full config, but no configuration exists")
	}
	rtDetails := config.GetServiceDetails()
	if rtDetails == nil {
		return nil, errorutils.CheckErrorf("artifactory details not configured")
	}
	clientDetails := rtDetails.CreateHttpClientDetails()
	return &clientDetails, nil
}

// Check if there is a configured user using default credentials 'admin:password' by pinging Artifactory.
func (tcb *TransferConfigBase) IsDefaultCredentials() (bool, error) {
	// Check if admin is locked
	lockedUsers, err := tcb.SourceArtifactoryManager.GetLockedUsers()
	if err != nil {
		return false, err
	}
	if slices.Contains(lockedUsers, defaultAdminUsername) {
		return false, nil
	}

	// Ping Artifactory with the default admin:password credentials
	artDetails := config.ServerDetails{ArtifactoryUrl: clientUtils.AddTrailingSlashIfNeeded(tcb.SourceServerDetails.ArtifactoryUrl), User: defaultAdminUsername, Password: defaultAdminPassword}
	servicesManager, err := utils.CreateServiceManager(&artDetails, -1, 0, false)
	if err != nil {
		return false, err
	}

	// This cannot be executed with commands.Exec()! Doing so will cause usage report being sent with admin:password as well.
	if _, err = servicesManager.Ping(); err == nil {
		log.Output()
		log.Warn("The default 'admin:password' credentials are used by a configured user in your source platform.\n" +
			"Those credentials will be transferred to your SaaS target platform.")
		return true, nil
	}

	// If the password of the admin user is not the default one, reset the failed login attempts counter in Artifactory
	// by unlocking the user. We do that to avoid login suspension to the admin user.
	return false, tcb.SourceArtifactoryManager.UnlockUser(defaultAdminUsername)
}

func (tcb *TransferConfigBase) LogTitle(title string) {
	log.Info(coreutils.PrintBoldTitle(fmt.Sprintf("========== %s ==========", title)))
}

// Remove federated members from the input federated repository.
// federatedRepoParams - Federated repository parameters
func (tcb *TransferConfigBase) removeFederatedMembers(federatedRepoParams interface{}) (interface{}, error) {
	repoMap, err := InterfaceToMap(federatedRepoParams)
	if err != nil {
		return nil, err
	}
	if _, exist := repoMap["members"]; exist {
		delete(repoMap, "members")
		tcb.FederatedMembersRemoved = true
	} else {
		return federatedRepoParams, nil
	}
	return MapToInterface(repoMap)
}

// Create a repository in the target server and assign the repository to the required project, if any.
// repoParams - Repository parameters
// repoKey    - Repository key
func (tcb *TransferConfigBase) createRepositoryAndAssignToProject(repoParams interface{}, repoDetails services.RepositoryDetails) (err error) {
	var projectKey string
	if repoParams, projectKey, err = removeProjectKeyIfNeeded(repoParams, repoDetails.Key); err != nil {
		return
	}
	if projectKey != "" {
		// Workaround - It's possible that the repository could be assigned to a project in the access.bootstrap.json.
		// This is why we make sure to detach it before actually creating the repository.
		// If the project isn't linked to the repository, an error might come up, but we ignore it because we can't
		// be certain whether the repository was actually assigned to the project or not.
		_ = tcb.TargetAccessManager.UnassignRepoFromProject(repoDetails.Key)
	}
	if err = tcb.TargetArtifactoryManager.CreateRepositoryWithParams(repoParams, repoDetails.Key); err != nil {
		return
	}
	if projectKey != "" {
		return tcb.TargetAccessManager.AssignRepoToProject(repoDetails.Key, projectKey, true)
	}
	return
}

// Remove non-default project key from the repository parameters if existed and the repository key does not start with it.
// This is needed to allow creating repository assigned to projects so that the repository name is not starting with the project key prefix.
// Returns the updated repository params, the project key if removed and an error if any.
func removeProjectKeyIfNeeded(repoParams interface{}, repoKey string) (interface{}, string, error) {
	var projectKey string
	repoMap, err := InterfaceToMap(repoParams)
	if err != nil {
		return nil, "", err
	}
	if value, exist := repoMap["projectKey"]; exist {
		var ok bool
		if projectKey, ok = value.(string); !ok {
			return nil, "", errorutils.CheckErrorf("couldn't parse the 'projectKey' value '%v' of repository '%s'", value, repoKey)
		}
		if projectKey == "default" || strings.HasPrefix(repoKey, projectKey+"-") {
			// The repository key is starting with the project key prefix:
			// <project-key>-<repo-name>
			return repoParams, "", nil
		}
		delete(repoMap, "projectKey")
	} else {
		return repoParams, "", nil
	}
	response, err := MapToInterface(repoMap)
	if err != nil {
		return nil, "", err
	}
	return response, projectKey, errorutils.CheckError(err)
}

// During the transfer-config commands we remove federated members, if existed.
// This method log an info that the federated members should be reconfigured in the target server.
func (tcb *TransferConfigBase) LogIfFederatedMemberRemoved() {
	if tcb.FederatedMembersRemoved {
		log.Info("☝️  Your Federated repositories have been transferred to your target instance, but their members have been removed on the target.\n",
			"You should add members to your Federated repositories on your target instance as described here:",
			coreutils.JFrogHelpUrl+"jfrog-artifactory-documentation/federated-repositories")
	}
}

// Convert the input JSON interface to a map.
// jsonInterface - JSON interface, such as repository params
func InterfaceToMap(jsonInterface interface{}) (map[string]interface{}, error) {
	b, err := json.Marshal(jsonInterface)
	if err != nil {
		return nil, errorutils.CheckError(err)
	}
	newMap := make(map[string]interface{})
	err = errorutils.CheckError(json.Unmarshal(b, &newMap))
	return newMap, err
}

// Convert the input map to JSON interface.
// mapToTransfer - Map of string to interface, such as repository name
func MapToInterface(mapToTransfer map[string]interface{}) (interface{}, error) {
	repoBytes, err := json.Marshal(mapToTransfer)
	if err != nil {
		return nil, errorutils.CheckError(err)
	}
	var response interface{}
	err = json.Unmarshal(repoBytes, &response)
	return response, errorutils.CheckError(err)
}
