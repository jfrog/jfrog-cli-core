package utils

import (
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/jfrog/jfrog-cli-core/v2/artifactory/utils"
	commonTests "github.com/jfrog/jfrog-cli-core/v2/common/tests"
	"github.com/jfrog/jfrog-cli-core/v2/utils/config"
	coreTests "github.com/jfrog/jfrog-cli-core/v2/utils/tests"
	"github.com/jfrog/jfrog-client-go/artifactory/services"
	"github.com/jfrog/jfrog-client-go/utils/io/fileutils"
	"github.com/jfrog/jfrog-client-go/utils/log"
	"golang.org/x/exp/slices"

	"github.com/stretchr/testify/assert"
)

const (
	repoKey    = "repoKey"
	projectKey = "test-proj"
)

var transferConfigTestDir = filepath.Join("testdata", "transferconfig")

func TestIsDefaultCredentialsDefault(t *testing.T) {
	unlockCounter := 0
	testServer, serverDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.RequestURI {
		case "/api/security/lockedUsers":
			w.WriteHeader(http.StatusOK)
			_, err := w.Write([]byte("[]"))
			assert.NoError(t, err)
		case "/api/system/ping":
			w.WriteHeader(http.StatusOK)
			_, err := w.Write([]byte("OK"))
			assert.NoError(t, err)
		default:
			w.WriteHeader(http.StatusOK)
			_, err := w.Write([]byte("User admin was successfully unlocked"))
			assert.NoError(t, err)
			unlockCounter++
		}
	})
	defer testServer.Close()

	isDefaultCreds, err := createTransferConfigBase(t, serverDetails, serverDetails).IsDefaultCredentials()
	assert.NoError(t, err)
	assert.True(t, isDefaultCreds)
	assert.Equal(t, 0, unlockCounter)
}

func TestIsDefaultCredentialsNotDefault(t *testing.T) {
	unlockCounter := 0
	testServer, serverDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.RequestURI {
		case "/api/security/lockedUsers":
			w.WriteHeader(http.StatusOK)
			_, err := w.Write([]byte("[]"))
			assert.NoError(t, err)
		case "/api/system/ping":
			w.WriteHeader(http.StatusUnauthorized)
			_, err := w.Write([]byte("{\n  \"errors\" : [ {\n    \"status\" : 401,\n    \"message\" : \"Bad credentials\"\n  } ]\n}"))
			assert.NoError(t, err)
		default:
			w.WriteHeader(http.StatusOK)
			_, err := w.Write([]byte("User admin was successfully unlocked"))
			assert.NoError(t, err)
			unlockCounter++
		}
	})
	defer testServer.Close()

	isDefaultCreds, err := createTransferConfigBase(t, serverDetails, serverDetails).IsDefaultCredentials()
	assert.NoError(t, err)
	assert.False(t, isDefaultCreds)
	assert.Equal(t, 1, unlockCounter)
}

func TestIsDefaultCredentialsLocked(t *testing.T) {
	pingCounter := 0
	unlockCounter := 0
	testServer, serverDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.RequestURI {
		case "/api/security/lockedUsers":
			w.WriteHeader(http.StatusOK)
			_, err := w.Write([]byte("[ \"admin\" ]"))
			assert.NoError(t, err)
		case "/api/system/ping":
			w.WriteHeader(http.StatusUnauthorized)
			_, err := w.Write([]byte("{\n  \"errors\" : [ {\n    \"status\" : 401,\n    \"message\" : \"Bad credentials\"\n  } ]\n}"))
			assert.NoError(t, err)
			pingCounter++
		default:
			w.WriteHeader(http.StatusOK)
			_, err := w.Write([]byte("User admin was successfully unlocked"))
			assert.NoError(t, err)
			unlockCounter++
		}
	})
	defer testServer.Close()

	isDefaultCreds, err := createTransferConfigBase(t, serverDetails, serverDetails).IsDefaultCredentials()
	assert.NoError(t, err)
	assert.False(t, isDefaultCreds)
	assert.Equal(t, 0, pingCounter)
	assert.Equal(t, 0, unlockCounter)
}

func TestValidateDifferentServers(t *testing.T) {
	var sourceRtVersion string
	// Create transfer config command
	_, sourceServerDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, _ *http.Request) {
		content, err := json.Marshal(VersionResponse{Version: sourceRtVersion})
		assert.NoError(t, err)
		_, err = w.Write(content)
		assert.NoError(t, err)
	})

	t.Run("Same source and target servers", func(t *testing.T) {
		err := createTransferConfigBase(t, sourceServerDetails, sourceServerDetails).ValidateDifferentServers()
		assert.ErrorContains(t, err, "The source and target Artifactory servers are identical, but should be different.")
	})
}

func TestGetSelectedRepositories(t *testing.T) {
	sourceTestServer, sourceServerDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		repositories := &[]services.RepositoryDetails{
			{Key: "generic-local", Type: "local"}, {Key: "generic-local-filter", Type: "local"}, {Key: "generic-local-existed", Type: "local"},
			{Key: "generic-remote", Type: "remote"}, {Key: "generic-filter-remote", Type: "remote"},
			{Key: "generic-virtual", Type: "virtual"}, {Key: "filter-generic-virtual", Type: "virtual"},
			{Key: "generic-federated", Type: "federated"}, {Key: "generic-federated-filter", Type: "federated"},
		}
		reposBytes, err := json.Marshal(repositories)
		assert.NoError(t, err)
		_, err = w.Write(reposBytes)
		assert.NoError(t, err)
	})
	defer sourceTestServer.Close()
	targetTestServer, targetServerDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		repositories := &[]services.RepositoryDetails{{Key: "generic-local-existed", Type: "local"}}
		reposBytes, err := json.Marshal(repositories)
		assert.NoError(t, err)
		_, err = w.Write(reposBytes)
		assert.NoError(t, err)
	})
	defer targetTestServer.Close()

	transferConfigBase := createTransferConfigBase(t, sourceServerDetails, targetServerDetails)
	transferConfigBase.SetExcludeReposPatterns([]string{"*filter*"})
	selectedRepos, err := transferConfigBase.GetSelectedRepositories()
	assert.NoError(t, err)
	assert.Len(t, selectedRepos, 4)
	assert.Equal(t, []services.RepositoryDetails{{Key: "generic-local", Type: "local"}}, selectedRepos[utils.Local])
	assert.Equal(t, []services.RepositoryDetails{{Key: "generic-remote", Type: "remote"}}, selectedRepos[utils.Remote])
	assert.Equal(t, []services.RepositoryDetails{{Key: "generic-virtual", Type: "virtual"}}, selectedRepos[utils.Virtual])
	assert.Equal(t, []services.RepositoryDetails{{Key: "generic-federated", Type: "federated"}}, selectedRepos[utils.Federated])
}

func TestTransferRepositoryToTarget(t *testing.T) {
	federatedRepo := readRepoConfig(t, "federated_repo")
	federatedRepoWithoutMembers := readRepoConfig(t, "federated_repo_without_members")

	testServer, serverDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		switch r.Method {
		case http.MethodGet:
			switch r.RequestURI {
			case "/api/repositories/federated-local":
				_, err := w.Write(federatedRepo)
				assert.NoError(t, err)
			case "/api/repositories/federated-local-no-members":
				_, err := w.Write(federatedRepoWithoutMembers)
				assert.NoError(t, err)
			default:
				assert.Fail(t, "Unexpected request URI "+r.RequestURI)
			}
		case http.MethodPut:
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.Equal(t, getRepoParamsMap(t, federatedRepoWithoutMembers), getRepoParamsMap(t, body))
		default:
			assert.Fail(t, "Unexpected method "+r.Method)
		}
	})
	defer testServer.Close()

	transferConfigBase := createTransferConfigBase(t, serverDetails, serverDetails)
	assert.False(t, transferConfigBase.FederatedMembersRemoved)
	err := transferConfigBase.transferSpecificRepositoriesToTarget([]services.RepositoryDetails{
		{Key: "federated-local"}, {Key: "federated-local-no-members"}}, utils.Federated)
	assert.NoError(t, err)
	assert.True(t, transferConfigBase.FederatedMembersRemoved)
}

func TestTransferVirtualRepositoriesToTarget(t *testing.T) {
	virtualRepoA := readRepoConfig(t, "virtual_repo_a")
	virtualRepoB := readRepoConfig(t, "virtual_repo_b")

	testServer, serverDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		switch r.Method {
		case http.MethodGet:
			switch r.RequestURI {
			case "/api/repositories/a-virtual":
				_, err := w.Write(virtualRepoA)
				assert.NoError(t, err)
			case "/api/repositories/b-virtual":
				_, err := w.Write(virtualRepoB)
				assert.NoError(t, err)
			default:
				assert.Fail(t, "Unexpected request URI "+r.RequestURI)
			}
		case http.MethodPut, http.MethodPost:
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)

			expectedVirtualRepoAParamsMap := getRepoParamsMap(t, virtualRepoA)
			expectedVirtualRepoBParamsMap := getRepoParamsMap(t, virtualRepoB)

			if r.Method == http.MethodPut {
				delete(expectedVirtualRepoAParamsMap, "repositories")
				delete(expectedVirtualRepoBParamsMap, "repositories")
				delete(expectedVirtualRepoAParamsMap, "defaultDeploymentRepo")
				delete(expectedVirtualRepoBParamsMap, "defaultDeploymentRepo")
			}

			switch r.RequestURI {
			case "/api/repositories/a-virtual":
				assert.Equal(t, expectedVirtualRepoAParamsMap, getRepoParamsMap(t, body))
			case "/api/repositories/b-virtual":
				assert.Equal(t, expectedVirtualRepoBParamsMap, getRepoParamsMap(t, body))
			default:
				assert.Fail(t, "Unexpected request URI "+r.RequestURI)
			}
		}
	})
	defer testServer.Close()

	transferConfigBase := createTransferConfigBase(t, serverDetails, serverDetails)
	report, err := transferConfigBase.transferVirtualRepositoriesToTarget([]services.RepositoryDetails{{Key: "a-virtual"}, {Key: "b-virtual"}}, nil)
	assert.NoError(t, err)
	assert.Empty(t, report.changed)
	assert.Empty(t, report.withoutMembers)
}

func TestDeactivateKeyEncryption(t *testing.T) {
	testDeactivateKeyEncryption(t, true)
}

func TestDeactivateKeyEncryptionNotEncrypted(t *testing.T) {
	testDeactivateKeyEncryption(t, false)
}

func testDeactivateKeyEncryption(t *testing.T, wasEncrypted bool) {
	decrypted := false
	reactivated := false
	testServer, serverDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.RequestURI {
		case "/api/system/decrypt":
			if wasEncrypted {
				w.WriteHeader(http.StatusOK)
			} else {
				w.WriteHeader(http.StatusConflict)
			}
			decrypted = true
		case "/api/system/encrypt":
			reactivated = true
			w.WriteHeader(http.StatusOK)
		}
	})
	defer testServer.Close()
	transferConfigBase := createTransferConfigBase(t, serverDetails, serverDetails)

	reactivate, err := transferConfigBase.DeactivateKeyEncryption()
	assert.NoError(t, err)
	assert.True(t, decrypted)

	assert.False(t, reactivated)
	assert.NoError(t, reactivate())
	assert.Equal(t, reactivated, wasEncrypted)
}

var removeProjectKeyCases = []struct {
	repoKey            string
	projectKey         string
	expectedProjectKey string
}{
	{repoKey: repoKey, projectKey: "", expectedProjectKey: ""},
	{repoKey: repoKey, projectKey: "default", expectedProjectKey: ""},
	{repoKey: repoKey, projectKey: projectKey, expectedProjectKey: projectKey},
	{repoKey: projectKey + "-" + repoKey, projectKey: projectKey, expectedProjectKey: ""},
}

func TestRemoveProjectKey(t *testing.T) {
	repoParams := services.NewLocalRepositoryBaseParams()

	for _, testCase := range removeProjectKeyCases {
		t.Run(testCase.repoKey, func(t *testing.T) {
			repoParams.ProjectKey = testCase.projectKey
			actualRepoParams, actualProjectKey, err := removeProjectKeyIfNeeded(repoParams, testCase.repoKey)
			assert.NoError(t, err)
			assert.Equal(t, testCase.expectedProjectKey, actualProjectKey)
			if testCase.expectedProjectKey == "" {
				assert.Equal(t, repoParams, actualRepoParams)
			} else {
				assert.NotEqual(t, repoParams, actualRepoParams)
			}
		})
	}
}

func TestRemoveProjectKeyIllegal(t *testing.T) {
	type illegalRepoParamsStruct struct {
		ProjectKey int `json:"projectKey"`
	}
	illegalRepoParams := &illegalRepoParamsStruct{ProjectKey: 7}
	actualRepoParams, projectKey, err := removeProjectKeyIfNeeded(illegalRepoParams, repoKey)
	assert.ErrorContains(t, err, "couldn't parse the 'projectKey' value '7' of repository 'repoKey'")
	assert.Empty(t, projectKey)
	assert.Nil(t, actualRepoParams)
}

func TestCreateRepositoryAndAssignToProject(t *testing.T) {
	projectUnassigned := false
	repositoryCreated := false
	projectAssigned := false
	testServer, serverDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.RequestURI {
		case "/access/api/v1/projects/_/attach/repositories/local-repo":
			projectUnassigned = true
		case "/api/repositories/local-repo":
			repositoryCreated = true
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			_, exist := getRepoParamsMap(t, body)["projectKey"]
			assert.False(t, exist)
		case "/access/api/v1/projects/_/attach/repositories/local-repo/test-proj?force=true":
			projectAssigned = true
		default:
			assert.Fail(t, "Unexpected request URI: "+r.RequestURI)
		}
		w.WriteHeader(http.StatusOK)
	})
	defer testServer.Close()
	transferConfigBase := createTransferConfigBase(t, serverDetails, serverDetails)

	repoParams := services.NewLocalRepositoryBaseParams()
	repoParams.Key = "local-repo"
	repoParams.ProjectKey = projectKey
	err := transferConfigBase.createRepositoryAndAssignToProject(repoParams, services.RepositoryDetails{Key: repoParams.Key})
	assert.NoError(t, err)
	assert.True(t, projectUnassigned)
	assert.True(t, repositoryCreated)
	assert.True(t, projectAssigned)
}

func createTransferConfigBase(t *testing.T, sourceServerDetails, targetServerDetails *config.ServerDetails) *TransferConfigBase {
	transferConfigBase := NewTransferConfigBase(sourceServerDetails, targetServerDetails)
	assert.NoError(t, transferConfigBase.CreateServiceManagers(false))
	return transferConfigBase
}

func getRepoParamsMap(t *testing.T, body []byte) map[string]interface{} {
	var repoParams interface{}
	assert.NoError(t, json.Unmarshal(body, &repoParams))
	repoParamsMap, err := InterfaceToMap(repoParams)
	assert.NoError(t, err)
	return repoParamsMap
}

func readRepoConfig(t *testing.T, fileName string) []byte {
	repoConfig, err := fileutils.ReadFile(filepath.Join(transferConfigTestDir, fileName+".json"))
	assert.NoError(t, err)
	return repoConfig
}

// The response of Artifactory when it refuses to create a remote repository whose URL it blocks: RemoteReposConfigInterceptor
// throws IllegalArgumentException("Found a remote repository(ies) containing blacklisted URLs"), which IllegalArgumentExceptionMapper
// returns as 400 with an ErrorResponse body
const blockedRemoteUrlResponse = "{\n  \"errors\" : [ {\n    \"status\" : 400,\n    \"message\" : \"Found a remote repository(ies) containing blacklisted URLs\"\n  } ]\n}"

// A mock Artifactory that serves the source repositories (GET), and records the repositories created (PUT) and updated (POST) on the target.
// createResponse returns the status and body of the creation of a repository, or 0 for a successful one. updateResponse does the same
// for the update, when set. With validateReferences, a virtual repository that references a repository that was not created is refused
// as Artifactory does (VirtualRepositoryCreateUpdateHelper).
type phase5Mock struct {
	mu                 sync.Mutex
	created            []string
	createdParams      map[string]map[string]interface{}
	updated            map[string]map[string]interface{}
	updateResponse     func(repoKey string) (int, string)
	validateReferences bool
}

func (m *phase5Mock) createdKeys() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.created...)
}

func (m *phase5Mock) createParams(repoKey string) map[string]interface{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.createdParams[repoKey]
}

func (m *phase5Mock) updatedParams(repoKey string) map[string]interface{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.updated[repoKey]
}

// The error message of Artifactory for a virtual repository that references a repository that does not exist, or an empty string
func (m *phase5Mock) missingReference(params map[string]interface{}) string {
	if !m.validateReferences || params["rclass"] != "virtual" {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if external, ok := params["externalDependenciesRemoteRepo"].(string); ok && external != "" && !slices.Contains(m.created, external) {
		return "Remote repository " + external + " does not exist"
	}
	members, _ := params["repositories"].([]interface{})
	for _, member := range members {
		if memberKey, _ := member.(string); !slices.Contains(m.created, memberKey) {
			return "Repository " + memberKey + " does not exist"
		}
	}
	return ""
}

func respondPhase5Error(t *testing.T, w http.ResponseWriter, status int, body string) {
	w.WriteHeader(status)
	_, err := w.Write([]byte(body))
	assert.NoError(t, err)
}

func newPhase5Mock(t *testing.T, sourceRepos map[string]string, createResponse func(repoKey string) (int, string)) (*TransferConfigBase, *phase5Mock) {
	mock := &phase5Mock{createdParams: map[string]map[string]interface{}{}, updated: map[string]map[string]interface{}{}}
	testServer, serverDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		repoKey := strings.TrimPrefix(r.RequestURI, "/api/repositories/")
		switch r.Method {
		case http.MethodGet:
			params, exists := sourceRepos[repoKey]
			if !assert.True(t, exists, "Unexpected request: GET "+r.RequestURI) {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, err := w.Write([]byte(params))
			assert.NoError(t, err)
		case http.MethodPut:
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			params := getRepoParamsMap(t, body)
			if status, responseBody := createResponse(repoKey); status != 0 {
				respondPhase5Error(t, w, status, responseBody)
				return
			}
			if missing := mock.missingReference(params); missing != "" {
				respondPhase5Error(t, w, http.StatusBadRequest, `{"errors":[{"status":400,"message":"`+missing+`"}]}`)
				return
			}
			mock.mu.Lock()
			mock.created = append(mock.created, repoKey)
			mock.createdParams[repoKey] = params
			mock.mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case http.MethodPost:
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			params := getRepoParamsMap(t, body)
			if mock.updateResponse != nil {
				if status, responseBody := mock.updateResponse(repoKey); status != 0 {
					respondPhase5Error(t, w, status, responseBody)
					return
				}
			}
			if missing := mock.missingReference(params); missing != "" {
				respondPhase5Error(t, w, http.StatusBadRequest, `{"errors":[{"status":400,"message":"`+missing+`"}]}`)
				return
			}
			mock.mu.Lock()
			mock.updated[repoKey] = params
			mock.mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			assert.Fail(t, "Unexpected request: "+r.Method+" "+r.RequestURI)
		}
	})
	t.Cleanup(testServer.Close)
	return createTransferConfigBase(t, serverDetails, serverDetails), mock
}

func remoteRepoParams(repoKey, url string) map[string]interface{} {
	return map[string]interface{}{"key": repoKey, "rclass": "remote", "packageType": "generic", "url": url}
}

func refuseBlockedRemotes(repoKey string) (int, string) {
	if strings.HasPrefix(repoKey, "blocked-") {
		return http.StatusBadRequest, blockedRemoteUrlResponse
	}
	return 0, ""
}

// F6-a/b: the target refuses to create a remote repository with a blocked URL (an internal or private one on JFrog SaaS).
// It is skipped, every other repository is created, and the virtual repositories are created without it.
// The transfer still ends with an error that lists what was skipped.
func TestTransferRepositoriesToTargetSkipsRemotesWithBlockedUrls(t *testing.T) {
	transferConfigBase, mock := newPhase5Mock(t, map[string]string{
		"a-local":   `{"key":"a-local","rclass":"local","packageType":"generic"}`,
		"v-virtual": `{"key":"v-virtual","rclass":"virtual","packageType":"generic","repositories":["blocked-remote","ok-remote","a-local"],"defaultDeploymentRepo":"a-local"}`,
		"w-virtual": `{"key":"w-virtual","rclass":"virtual","packageType":"generic","repositories":["a-local"]}`,
		"x-virtual": `{"key":"x-virtual","rclass":"virtual","packageType":"generic","repositories":["blocked-remote-2","blocked-remote"]}`,
	}, refuseBlockedRemotes)
	stdout, stderr, previousLog := coreTests.RedirectLogOutputToBuffer()
	defer log.SetLogger(previousLog)

	err := transferConfigBase.TransferRepositoriesToTarget(map[utils.RepoType][]services.RepositoryDetails{
		utils.Remote:  {{Key: "blocked-remote"}, {Key: "ok-remote"}, {Key: "blocked-remote-2"}},
		utils.Local:   {{Key: "a-local"}},
		utils.Virtual: {{Key: "v-virtual"}, {Key: "w-virtual"}, {Key: "x-virtual"}},
	}, []interface{}{
		remoteRepoParams("blocked-remote", "http://10.0.0.1/"),
		remoteRepoParams("ok-remote", "https://example.invalid/"),
		remoteRepoParams("blocked-remote-2", "http://localhost:8081/"),
	})

	assert.ElementsMatch(t, []string{"ok-remote", "a-local", "v-virtual", "w-virtual", "x-virtual"}, mock.createdKeys())
	// The virtual repositories get their members, except the skipped ones
	assert.Equal(t, []interface{}{"ok-remote", "a-local"}, mock.updatedParams("v-virtual")["repositories"])
	assert.Equal(t, "a-local", mock.updatedParams("v-virtual")["defaultDeploymentRepo"], "the default deployment repository is a local one, and is kept")
	assert.Equal(t, []interface{}{"a-local"}, mock.updatedParams("w-virtual")["repositories"])
	assert.Equal(t, []interface{}{}, mock.updatedParams("x-virtual")["repositories"])

	if assert.Error(t, err, "a transfer that skipped repositories must not succeed") {
		message := err.Error()
		assert.Contains(t, message, "blocked-remote, blocked-remote-2")
		assert.Contains(t, message, "v-virtual (without blocked-remote)")
		assert.Contains(t, message, "x-virtual (without blocked-remote-2, blocked-remote)")
		assert.NotContains(t, message, "w-virtual", "a virtual repository that did not include a skipped repository is unchanged")
		assert.Contains(t, message, "blocks internal or private URLs")
		assert.Contains(t, message, "with a URL that it allows")
		assert.Contains(t, message, "--exclude-repos")
		assert.Contains(t, message, "transfer-files")
	}
	output := stdout.String() + stderr.String()
	assert.Contains(t, output, "Skipping the remote repository 'blocked-remote'")
	assert.Contains(t, output, "Skipping the remote repository 'blocked-remote-2'")
	assert.Contains(t, output, "Removing the skipped repository blocked-remote from the members of the virtual repository 'v-virtual'")
	assert.Contains(t, output, "Removing the skipped repositories blocked-remote-2, blocked-remote from the members of the virtual repository 'x-virtual'")
}

// Only the refusal of a blocked URL is skipped. Any other error stops the transfer of the repositories, as before.
func TestTransferRepositoriesToTargetStopsOnOtherCreateErrors(t *testing.T) {
	testCases := []struct {
		name   string
		status int
		body   string
		// The HTTP client reports a 5xx that it gave up on with its own error, which has no status
		statusInError bool
	}{
		{"other bad request", http.StatusBadRequest, `{"errors":[{"status":400,"message":"Failed to create repository 'failing-remote'. Details: invalid package type"}]}`, true},
		// The HTTP client retries a 5xx and then reports its own error, so this case does not reach the status check of the matcher
		{"blocked URL message with a server error", http.StatusInternalServerError, blockedRemoteUrlResponse, false},
		{"forbidden", http.StatusForbidden, "", true},
		{"part of the blocked URL message", http.StatusBadRequest, "Found a remote repository(ies)", true},
		// The HTTP client does not retry these, so the matcher gets their status and body: only the status tells them apart from a refusal
		{"blocked URL message with a conflict", http.StatusConflict, blockedRemoteUrlResponse, true},
		{"blocked URL message with an unprocessable entity", http.StatusUnprocessableEntity, blockedRemoteUrlResponse, true},
		{"blocked URL message with a forbidden", http.StatusForbidden, blockedRemoteUrlResponse, true},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			transferConfigBase, mock := newPhase5Mock(t, nil, func(repoKey string) (int, string) {
				if repoKey == "failing-remote" {
					return testCase.status, testCase.body
				}
				return 0, ""
			})
			setTargetClientRetries(t, transferConfigBase, 0)

			err := transferConfigBase.TransferRepositoriesToTarget(map[utils.RepoType][]services.RepositoryDetails{
				utils.Remote: {{Key: "failing-remote"}, {Key: "next-remote"}},
			}, []interface{}{remoteRepoParams("failing-remote", "https://example.invalid/one"), remoteRepoParams("next-remote", "https://example.invalid/two")})

			if assert.Error(t, err) {
				if testCase.statusInError {
					assert.Contains(t, err.Error(), strconv.Itoa(testCase.status))
				}
				assert.NotContains(t, err.Error(), "--exclude-repos")
			}
			assert.Empty(t, mock.createdKeys(), "the transfer stops at the first error")
		})
	}
}

// An error after a skipped repository stops the transfer, and the skipped repositories are still reported
func TestTransferRepositoriesToTargetReportsSkippedRemotesOnLaterError(t *testing.T) {
	transferConfigBase, mock := newPhase5Mock(t, map[string]string{
		"a-local": `{"key":"a-local","rclass":"local","packageType":"generic"}`,
	}, func(repoKey string) (int, string) {
		if repoKey == "a-local" {
			return http.StatusBadRequest, `{"errors":[{"status":400,"message":"local repository refused"}]}`
		}
		return refuseBlockedRemotes(repoKey)
	})

	err := transferConfigBase.TransferRepositoriesToTarget(map[utils.RepoType][]services.RepositoryDetails{
		utils.Remote: {{Key: "blocked-remote"}, {Key: "ok-remote"}},
		utils.Local:  {{Key: "a-local"}},
	}, []interface{}{remoteRepoParams("blocked-remote", "http://10.0.0.1/"), remoteRepoParams("ok-remote", "https://example.invalid/")})

	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "local repository refused")
		assert.Contains(t, err.Error(), "blocked-remote")
		assert.Contains(t, err.Error(), "--exclude-repos")
	}
	assert.Equal(t, []string{"ok-remote"}, mock.createdKeys())
}

// Rebuilds the target service manager with the given number of HTTP client retries, so that a 5xx is not retried by the client
func setTargetClientRetries(t *testing.T, transferConfigBase *TransferConfigBase, retries int) {
	manager, err := utils.CreateServiceManager(transferConfigBase.TargetServerDetails, retries, 0, false)
	assert.NoError(t, err)
	transferConfigBase.TargetArtifactoryManager = manager
}

// M1: a virtual repository can name a skipped remote as its external dependencies remote repository (npm, bower). Artifactory refuses
// to create or update such a virtual ("Remote repository X does not exist"), which used to stop the transfer in step 1 and leave the
// virtual repositories created before it without members. The reference is removed, and every virtual repository gets its members.
func TestTransferRepositoriesToTargetRemovesSkippedExternalDependenciesRemote(t *testing.T) {
	transferConfigBase, mock := newPhase5Mock(t, map[string]string{
		"a-virtual":   `{"key":"a-virtual","rclass":"virtual","packageType":"npm","repositories":["ok-remote"]}`,
		"npm-virtual": `{"key":"npm-virtual","rclass":"virtual","packageType":"npm","repositories":["blocked-remote","ok-remote"],"externalDependenciesEnabled":true,"externalDependenciesRemoteRepo":"blocked-remote"}`,
		"ext-virtual": `{"key":"ext-virtual","rclass":"virtual","packageType":"npm","repositories":["ok-remote"],"externalDependenciesEnabled":true,"externalDependenciesRemoteRepo":"blocked-remote"}`,
		"ok-virtual":  `{"key":"ok-virtual","rclass":"virtual","packageType":"npm","repositories":["ok-remote"],"externalDependenciesEnabled":true,"externalDependenciesRemoteRepo":"ok-remote"}`,
	}, refuseBlockedRemotes)
	mock.validateReferences = true

	err := transferConfigBase.TransferRepositoriesToTarget(map[utils.RepoType][]services.RepositoryDetails{
		utils.Remote:  {{Key: "blocked-remote"}, {Key: "ok-remote"}},
		utils.Virtual: {{Key: "a-virtual"}, {Key: "npm-virtual"}, {Key: "ext-virtual"}, {Key: "ok-virtual"}},
	}, []interface{}{remoteRepoParams("blocked-remote", "http://10.0.0.1/"), remoteRepoParams("ok-remote", "https://example.invalid/")})

	assert.Equal(t, []string{"ok-remote", "a-virtual", "npm-virtual", "ext-virtual", "ok-virtual"}, mock.createdKeys())
	for _, virtualKey := range []string{"a-virtual", "npm-virtual", "ext-virtual", "ok-virtual"} {
		assert.Equal(t, []interface{}{"ok-remote"}, mock.updatedParams(virtualKey)["repositories"], "%s must end with its members", virtualKey)
	}
	for _, virtualKey := range []string{"npm-virtual", "ext-virtual"} {
		assert.NotContains(t, mock.createParams(virtualKey), "externalDependenciesRemoteRepo", "%s create", virtualKey)
		assert.NotContains(t, mock.updatedParams(virtualKey), "externalDependenciesRemoteRepo", "%s update", virtualKey)
		assert.Equal(t, true, mock.updatedParams(virtualKey)["externalDependenciesEnabled"], "only the reference is removed")
	}
	assert.Equal(t, "ok-remote", mock.updatedParams("ok-virtual")["externalDependenciesRemoteRepo"], "a transferred remote is kept")
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "npm-virtual (without blocked-remote; without its external dependencies remote repository blocked-remote)")
		assert.Contains(t, err.Error(), "ext-virtual (without its external dependencies remote repository blocked-remote)")
		assert.NotContains(t, err.Error(), "a-virtual")
		assert.NotContains(t, err.Error(), "ok-virtual")
		assert.NotContains(t, err.Error(), "does not exist")
	}
}

// n4: when the transfer stops in step 1 or step 2, the error says which virtual repositories were created without their members,
// and lists as changed only the virtual repositories that were completed
func TestTransferRepositoriesToTargetReportsVirtualsLeftWithoutMembers(t *testing.T) {
	transferConfigBase, mock := newPhase5Mock(t, map[string]string{
		"v1-virtual": `{"key":"v1-virtual","rclass":"virtual","packageType":"generic","repositories":["blocked-remote","ok-remote"]}`,
		"v2-virtual": `{"key":"v2-virtual","rclass":"virtual","packageType":"generic","repositories":["blocked-remote","ok-remote"]}`,
		"v3-virtual": `{"key":"v3-virtual","rclass":"virtual","packageType":"generic","repositories":["ok-remote"]}`,
	}, refuseBlockedRemotes)
	mock.updateResponse = func(repoKey string) (int, string) {
		if repoKey == "v2-virtual" {
			return http.StatusBadRequest, `{"errors":[{"status":400,"message":"update refused"}]}`
		}
		return 0, ""
	}

	err := transferConfigBase.TransferRepositoriesToTarget(map[utils.RepoType][]services.RepositoryDetails{
		utils.Remote:  {{Key: "blocked-remote"}, {Key: "ok-remote"}},
		utils.Virtual: {{Key: "v1-virtual"}, {Key: "v2-virtual"}, {Key: "v3-virtual"}},
	}, []interface{}{remoteRepoParams("blocked-remote", "http://10.0.0.1/"), remoteRepoParams("ok-remote", "https://example.invalid/")})

	assert.Equal(t, []interface{}{"ok-remote"}, mock.updatedParams("v1-virtual")["repositories"])
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "update refused")
		assert.Contains(t, err.Error(), "v1-virtual (without blocked-remote)")
		assert.NotContains(t, err.Error(), "v2-virtual (without", "its update failed")
		assert.Contains(t, err.Error(), "were created, but their members were not added, because the transfer stopped: v2-virtual, v3-virtual.")
		// A re-run skips the repositories that already exist on the target, so it would not complete them
		assert.Contains(t, err.Error(), "Add their members on the target Artifactory, or delete them before you run this command again: "+
			"the command skips the repositories that already exist on the target.")
	}
}

// R3: the removal of the references is logged only for a virtual repository that was created
func TestTransferRepositoriesToTargetLogsRemovedReferencesOfCreatedVirtualsOnly(t *testing.T) {
	transferConfigBase, _ := newPhase5Mock(t, map[string]string{
		"a-virtual":   `{"key":"a-virtual","rclass":"virtual","packageType":"npm","repositories":["blocked-remote","ok-remote"]}`,
		"npm-virtual": `{"key":"npm-virtual","rclass":"virtual","packageType":"npm","repositories":["blocked-remote","ok-remote"],"externalDependenciesRemoteRepo":"blocked-remote"}`,
	}, func(repoKey string) (int, string) {
		if repoKey == "npm-virtual" {
			return http.StatusBadRequest, `{"errors":[{"status":400,"message":"virtual repository refused"}]}`
		}
		return refuseBlockedRemotes(repoKey)
	})
	stdout, stderr, previousLog := coreTests.RedirectLogOutputToBuffer()
	defer log.SetLogger(previousLog)

	err := transferConfigBase.TransferRepositoriesToTarget(map[utils.RepoType][]services.RepositoryDetails{
		utils.Remote:  {{Key: "blocked-remote"}, {Key: "ok-remote"}},
		utils.Virtual: {{Key: "a-virtual"}, {Key: "npm-virtual"}},
	}, []interface{}{remoteRepoParams("blocked-remote", "http://10.0.0.1/"), remoteRepoParams("ok-remote", "https://example.invalid/")})

	assert.ErrorContains(t, err, "virtual repository refused")
	output := stdout.String() + stderr.String()
	assert.Contains(t, output, "Removing the skipped repository blocked-remote from the members of the virtual repository 'a-virtual'")
	assert.NotContains(t, output, "virtual repository 'npm-virtual'", "npm-virtual was not created")
}

// The wording of the error for a single skipped repository, with no virtual repository changed (n2, n3), and the advice on
// --exclude-repos, which works only when no included virtual repository has the excluded repository as a member (m4)
func TestTransferRepositoriesToTargetSkippedErrorWording(t *testing.T) {
	transferConfigBase, _ := newPhase5Mock(t, nil, refuseBlockedRemotes)

	err := transferConfigBase.TransferRepositoriesToTarget(map[utils.RepoType][]services.RepositoryDetails{
		utils.Remote: {{Key: "blocked-remote"}, {Key: "ok-remote"}},
	}, []interface{}{remoteRepoParams("blocked-remote", "http://10.0.0.1/"), remoteRepoParams("ok-remote", "https://example.invalid/")})

	if assert.Error(t, err) {
		message := err.Error()
		assert.Contains(t, message, "refused to create 1 remote repository, because it blocks its URL")
		assert.Contains(t, message, "This repository was skipped: blocked-remote.")
		assert.Contains(t, message, "will not transfer the skipped repository.")
		assert.NotContains(t, message, "repositories")
		assert.NotContains(t, message, "virtual repositories listed above", "no virtual repository is listed")
		assert.Contains(t, message, "--exclude-repos")
		assert.Contains(t, message, "This works only if no included virtual repository has it as a member or as its external dependencies remote repository")
		assert.Contains(t, message, "otherwise exclude that virtual repository too, or first create the remote repository on the target with a URL that it allows")
	}
}
