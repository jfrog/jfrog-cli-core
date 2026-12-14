package transferconfig

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jfrog/jfrog-cli-core/v2/artifactory/commands/generic"
	commandUtils "github.com/jfrog/jfrog-cli-core/v2/artifactory/commands/utils"
	"github.com/jfrog/jfrog-cli-core/v2/artifactory/utils"
	commonTests "github.com/jfrog/jfrog-cli-core/v2/common/tests"
	"github.com/jfrog/jfrog-cli-core/v2/utils/config"
	"github.com/jfrog/jfrog-cli-core/v2/utils/coreutils"
	"github.com/jfrog/jfrog-cli-core/v2/utils/tests"
	"github.com/jfrog/jfrog-client-go/artifactory/services"
	"github.com/jfrog/jfrog-client-go/utils/errorutils"
	"github.com/jfrog/jfrog-client-go/utils/io/fileutils"
	"github.com/stretchr/testify/assert"
)

func TestExportSourceArtifactory(t *testing.T) {
	// Create transfer config command
	testServer, serverDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)

		// Read body
		content, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		var actual services.ExportBody
		assert.NoError(t, json.Unmarshal(content, &actual))

		// Make sure all parameters as expected
		assert.False(t, *actual.IncludeMetadata)
		assert.False(t, *actual.Verbose)
		assert.True(t, *actual.ExcludeContent)
		assert.Nil(t, actual.CreateArchive)
		assert.Nil(t, actual.M2)

		// Create the export-dir in the export path
		assert.NoError(t, os.Mkdir(filepath.Join(actual.ExportPath, "export-dir"), os.ModePerm))
	})
	defer testServer.Close()

	// Create working dir
	tmpDir, createTempDirCallback := tests.CreateTempDirWithCallbackAndAssert(t)
	defer createTempDirCallback()

	// Test export source artifactory
	transferConfigCmd := createTransferConfigCommand(t, serverDetails, nil).SetSourceWorkingDir(tmpDir)
	exportDir, cleanUp, err := transferConfigCmd.exportSourceArtifactory()
	assert.NoError(t, err)
	assert.DirExists(t, exportDir)
	assert.NoError(t, cleanUp())
	assert.NoDirExists(t, exportDir)
	assert.True(t, strings.HasPrefix(exportDir, tmpDir))
}

func TestImportToTargetArtifactory(t *testing.T) {
	// Create transfer config command
	testServer, serverDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)

		content, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		if r.RequestURI == "/"+commandUtils.PluginsExecuteRestApi+"configImport" {
			// Read body
			assert.Equal(t, []byte("zip-content"), content)
			_, err = w.Write([]byte("123456"))
			assert.NoError(t, err)
			return
		}

		assert.Equal(t, []byte("123456"), content)
	})
	defer testServer.Close()

	// Test export source artifactory
	transferConfigCmd := createTransferConfigCommand(t, nil, serverDetails)
	err := transferConfigCmd.importToTargetArtifactory(bytes.NewBuffer([]byte("zip-content")))
	assert.NoError(t, err)
}

func TestGetConfigXml(t *testing.T) {
	// Create transfer config command
	testServer, serverDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if r.RequestURI == "/api/system/configuration" {
			_, err := w.Write([]byte("<config></config>"))
			assert.NoError(t, err)
		}
	})
	defer testServer.Close()

	// Test get config xml
	transferConfigCmd := createTransferConfigCommand(t, serverDetails, nil)
	configXml, _, err := transferConfigCmd.getEncryptedItems(make(map[utils.RepoType][]services.RepositoryDetails))
	assert.NoError(t, err)
	assert.Equal(t, "<config></config>", configXml)
}

func TestValidateTargetServer(t *testing.T) {
	var users []services.User
	// Create transfer config command
	testServer, serverDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.RequestURI {
		case "/" + commandUtils.PluginsExecuteRestApi + "checkPermissions":
			w.WriteHeader(http.StatusOK)
		case "/" + commandUtils.PluginsExecuteRestApi + "configImportVersion":
			content, err := json.Marshal(commandUtils.VersionResponse{Version: "1.0.0"})
			assert.NoError(t, err)
			_, err = w.Write(content)
			assert.NoError(t, err)
		case "/api/system/version":
			content, err := json.Marshal(commandUtils.VersionResponse{Version: "7.0.0"})
			assert.NoError(t, err)
			_, err = w.Write(content)
			assert.NoError(t, err)
		default:
			content, err := json.Marshal(users) // #nosec G117 -- test mock response
			assert.NoError(t, err)
			_, err = w.Write(content)
			assert.NoError(t, err)
			users = append(users, services.User{})
		}
	})
	defer testServer.Close()

	transferConfigCmd := createTransferConfigCommand(t, &config.ServerDetails{Url: "dummy-url"}, serverDetails)
	// Test no users
	err := transferConfigCmd.validateTargetServer()
	assert.NoError(t, err)

	// Test 1 users
	err = transferConfigCmd.validateTargetServer()
	assert.NoError(t, err)

	// Test 2 users
	err = transferConfigCmd.validateTargetServer()
	assert.NoError(t, err)

	// Test 3 users
	err = transferConfigCmd.validateTargetServer()
	assert.ErrorContains(t, err, "cowardly refusing to import the config to the target server, because it contains more than 2 users.")

	// Assert force = true
	transferConfigCmd.force = true
	err = transferConfigCmd.validateTargetServer()
	assert.NoError(t, err)
}

func TestVerifyConfigImportPluginNotInstalled(t *testing.T) {
	// Create transfer config command
	testServer, serverDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, err := w.Write([]byte("Not found"))
		assert.NoError(t, err)
	})
	defer testServer.Close()

	transferConfigCmd := createTransferConfigCommand(t, &config.ServerDetails{Url: "dummy-url"}, serverDetails)
	err := transferConfigCmd.importer.verify()
	assert.ErrorContains(t, err, "Response from Artifactory: 404 Not Found.")
}

func TestVerifyConfigImportPluginForbidden(t *testing.T) {
	// Create transfer config command
	testServer, serverDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, err := w.Write([]byte("An admin user is required"))
		assert.NoError(t, err)
	})
	defer testServer.Close()

	transferConfigCmd := createTransferConfigCommand(t, &config.ServerDetails{Url: "dummy-url"}, serverDetails)
	err := transferConfigCmd.importer.verify()
	assert.ErrorContains(t, err, "Response from Artifactory: 403 Forbidden.")
}

func TestCreateExportPath(t *testing.T) {
	transferConfigBase := NewTransferConfigCommand(nil, nil)

	// Create export path and check results
	exportPath, unsetTempDir, err := transferConfigBase.createExportPath()
	unsetTempDir()
	assert.NoError(t, err)
	assert.NotEmpty(t, exportPath)
	assert.DirExists(t, exportPath)

	// Create working dir
	const testExportDir = "test-export-dir"
	tmpDir, createTempDirCallback := tests.CreateTempDirWithCallbackAndAssert(t)
	defer createTempDirCallback()
	tmpDir = filepath.Join(tmpDir, testExportDir)
	assert.NoError(t, os.MkdirAll(tmpDir, 0700))
	transferConfigBase.sourceWorkingDir = tmpDir

	// Create export path with custom working dir
	exportPath, unsetTempDir, err = transferConfigBase.createExportPath()
	unsetTempDir()
	assert.NoError(t, err)
	assert.True(t, strings.HasPrefix(exportPath, tmpDir))
	assert.DirExists(t, exportPath)

	// Ensure unsetTempDir did work
	assert.NotContains(t, fileutils.GetTempDirBase(), testExportDir)
}

func createTransferConfigCommand(t *testing.T, sourceServerDetails, targetServerDetails *config.ServerDetails) *TransferConfigCommand {
	transferConfigBase := NewTransferConfigCommand(sourceServerDetails, targetServerDetails)
	var err error
	if sourceServerDetails != nil {
		transferConfigBase.SourceArtifactoryManager, err = utils.CreateServiceManager(sourceServerDetails, -1, 0, false)
		assert.NoError(t, err)
	}
	if targetServerDetails != nil {
		transferConfigBase.TargetArtifactoryManager, err = utils.CreateServiceManager(targetServerDetails, -1, 0, false)
		assert.NoError(t, err)
	}
	return transferConfigBase
}

var validateMinVersionAndDifferentServersCases = []struct {
	testName      string
	sourceVersion string
	targetVersion string
	expectedError string
}{
	{testName: "Same version", sourceVersion: minTransferConfigArtifactoryVersion, targetVersion: minTransferConfigArtifactoryVersion, expectedError: ""},
	{testName: "Different versions", sourceVersion: "7.0.0", targetVersion: "7.0.1", expectedError: ""},
	{testName: "Low Artifactory version", sourceVersion: "6.0.0", targetVersion: "7.0.0", expectedError: "while this operation requires version"},
	{testName: "Source newer than target", sourceVersion: "7.0.1", targetVersion: "7.0.0", expectedError: "can't be higher than the target Artifactory version"},
}

func TestValidateMinVersion(t *testing.T) {
	var sourceRtVersion, targetRtVersion string
	// Create transfer config command
	sourceTestServer, sourceServerDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, _ *http.Request) {
		content, err := json.Marshal(commandUtils.VersionResponse{Version: sourceRtVersion})
		assert.NoError(t, err)
		_, err = w.Write(content)
		assert.NoError(t, err)
	})
	defer sourceTestServer.Close()
	targetTestServer, targetServerDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, _ *http.Request) {
		content, err := json.Marshal(commandUtils.VersionResponse{Version: targetRtVersion})
		assert.NoError(t, err)
		_, err = w.Write(content)
		assert.NoError(t, err)
	})
	defer targetTestServer.Close()

	for _, testCase := range validateMinVersionAndDifferentServersCases {
		t.Run(testCase.testName, func(t *testing.T) {
			sourceRtVersion = testCase.sourceVersion
			targetRtVersion = testCase.targetVersion
			actualSourceRtVersion, err := createTransferConfigCommand(t, sourceServerDetails, targetServerDetails).validateMinVersion()
			if testCase.expectedError == "" {
				assert.NoError(t, err)
				assert.Equal(t, sourceRtVersion, actualSourceRtVersion)
			} else {
				assert.ErrorContains(t, err, testCase.expectedError)
			}
		})
	}
}

func TestValidateAccessServerConnection(t *testing.T) {
	// Create transfer config command
	testServer, serverDetails, accessManager := commonTests.CreateAccessRestsMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.RequestURI {
		case "/access/api/v1/system/ping":
			w.WriteHeader(http.StatusOK)
		default:
			assert.Fail(t, "Unexpected request URI: "+r.RequestURI)
		}
	})
	defer testServer.Close()

	transferConfigCmd := createTransferConfigCommand(t, nil, nil)
	err := transferConfigCmd.ValidateAccessServerConnection(serverDetails, accessManager)
	assert.NoError(t, err)
}

func TestValidateAccessServerConnectionForbidden(t *testing.T) {
	// Create transfer config command
	testServer, serverDetails, accessManager := commonTests.CreateAccessRestsMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.RequestURI {
		case "/access/api/v1/system/ping":
			w.WriteHeader(http.StatusForbidden)
		default:
			assert.Fail(t, "Unexpected request URI: "+r.RequestURI)
		}
	})
	defer testServer.Close()

	transferConfigCmd := createTransferConfigCommand(t, nil, nil)
	// Assert access token invalid error
	err := transferConfigCmd.ValidateAccessServerConnection(serverDetails, accessManager)
	assert.ErrorContains(t, err, "the 'test-server' instance Access Token is not valid. Please provide a valid access token by running the 'jf c edit test-server'")
}

// The response of Artifactory when it refuses to create a remote repository whose URL it blocks (RemoteReposConfigInterceptor
// throws IllegalArgumentException, which IllegalArgumentExceptionMapper returns as 400 with an ErrorResponse)
const blockedRemoteUrlResponse = "{\n  \"errors\" : [ {\n    \"status\" : 400,\n    \"message\" : \"Found a remote repository(ies) containing blacklisted URLs\"\n  } ]\n}"

// Creates a mock target Artifactory that refuses to create the remote repositories blocked-remote (blocked URL) and failing-remote
// (another error), and records the created repositories
func newPhase5Target(t *testing.T) (*TransferConfigCommand, *[]string) {
	var created []string
	var mu sync.Mutex
	testServer, serverDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			assert.Fail(t, "Unexpected request: "+r.Method+" "+r.RequestURI)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if r.RequestURI == "/api/repositories/blocked-remote" {
			w.WriteHeader(http.StatusBadRequest)
			_, err := w.Write([]byte(blockedRemoteUrlResponse))
			assert.NoError(t, err)
			return
		}
		if r.RequestURI == "/api/repositories/failing-remote" {
			w.WriteHeader(http.StatusBadRequest)
			_, err := w.Write([]byte(`{"errors":[{"status":400,"message":"invalid repository"}]}`))
			assert.NoError(t, err)
			return
		}
		mu.Lock()
		created = append(created, r.RequestURI)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	t.Cleanup(testServer.Close)
	return createTransferConfigCommand(t, serverDetails, serverDetails), &created
}

// F6: a remote repository that the target refuses for its URL is skipped, and the others are created. The command still fails:
// a transfer that skipped repositories is not reported as successful.
func TestTransferRepositoriesWithSkippedRemoteFails(t *testing.T) {
	cmd, created := newPhase5Target(t)
	cmd.FederatedMembersRemoved = true
	logs := redirectLogs(t)

	err := cmd.transferRepositoriesAndConclude(map[utils.RepoType][]services.RepositoryDetails{
		utils.Remote: {{Key: "blocked-remote"}, {Key: "ok-remote"}},
	}, []interface{}{
		map[string]interface{}{"key": "blocked-remote", "rclass": "remote", "url": "http://10.0.0.1/"},
		map[string]interface{}{"key": "ok-remote", "rclass": "remote", "url": "https://example.invalid/"},
	})

	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "blocked-remote")
		assert.Contains(t, err.Error(), "--exclude-repos")
	}
	assert.Equal(t, []string{"/api/repositories/ok-remote"}, *created, "the transfer continues after a skipped repository")
	assert.NotContains(t, logs.String(), "Config transfer completed successfully!")
	// The other repositories were transferred, and the user is expected to continue: the reminders are still printed
	assert.Contains(t, logs.String(), "Please make sure to disable configuration transfer in MyJFrog before running the 'jf transfer-files' command.")
	assert.Contains(t, logs.String(), "Your Federated repositories have been transferred to your target instance")
}

// A phase 5 failure with no skipped repository keeps stopping the command without the reminders, as before
func TestTransferRepositoriesHardFailureHasNoReminders(t *testing.T) {
	cmd, _ := newPhase5Target(t)
	logs := redirectLogs(t)

	err := cmd.transferRepositoriesAndConclude(map[utils.RepoType][]services.RepositoryDetails{
		utils.Remote: {{Key: "failing-remote"}},
	}, []interface{}{map[string]interface{}{"key": "failing-remote", "rclass": "remote", "url": "https://example.invalid/"}})

	assert.Error(t, err)
	assert.NotContains(t, logs.String(), "Config transfer completed successfully!")
	assert.NotContains(t, logs.String(), "disable configuration transfer in MyJFrog")
}

func TestTransferRepositoriesWithoutSkippedRemoteSucceeds(t *testing.T) {
	cmd, created := newPhase5Target(t)
	logs := redirectLogs(t)

	err := cmd.transferRepositoriesAndConclude(map[utils.RepoType][]services.RepositoryDetails{
		utils.Remote: {{Key: "ok-remote"}},
	}, []interface{}{map[string]interface{}{"key": "ok-remote", "rclass": "remote", "url": "https://example.invalid/"}})

	assert.NoError(t, err)
	assert.Equal(t, []string{"/api/repositories/ok-remote"}, *created)
	assert.Contains(t, logs.String(), "Config transfer completed successfully!")
}

// The response of the target Access when it does not verify the source token yet, as seen right after an import on SaaS
const tokenNotVerifiedResponse = `{"errors":[{"status":401,"message":"Token failed verification: signature"}]}` // #nosec G101 -- test fixture, not a credential

// A fragment of the warning logged before each retry of the ping
const sourceCredentialsNotAcceptedLog = "does not accept the source Artifactory credentials yet"

// The access token of the source server, in the tests where the source credentials are an access token (Bearer)
const characterizationSourceToken = "source-token"

// Shortens the wait for the source credentials to be accepted by the target, so that the tests do not wait for it.
// The wait is held in package variables: tests that change it must not run in parallel.
func setSourceCredentialsWait(t *testing.T, timeout, interval time.Duration) {
	previousTimeout, previousInterval := sourceCredentialsAcceptanceTimeout, sourceCredentialsRetryInterval
	sourceCredentialsAcceptanceTimeout, sourceCredentialsRetryInterval = timeout, interval
	t.Cleanup(func() {
		sourceCredentialsAcceptanceTimeout, sourceCredentialsRetryInterval = previousTimeout, previousInterval
	})
}

// Makes the source credentials an access token (Bearer) instead of a username and password (Basic)
func useSourceAccessToken(details *config.ServerDetails) {
	details.Password = ""
	details.AccessToken = characterizationSourceToken
}

// Creates a command whose target is a mock server. The pings are answered by the responder, which gets the 0-based index of
// the ping. Any other request is rejected with 401 when sent with the target credentials, which the import replaced, and
// accepted otherwise. With sourceToken, the source credentials are an access token, otherwise a username and password.
// The CLI configuration written by updateServerDetails goes to a temporary JFrog home.
func newPingTarget(t *testing.T, sourceToken bool, responder func(index int, w http.ResponseWriter)) (*TransferConfigCommand, *requestRecorder) {
	t.Setenv(coreutils.HomeDir, t.TempDir())
	recorder := &requestRecorder{}
	var pings atomic.Int32
	testServer, serverDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		recorder.record(r)
		if r.RequestURI == "/api/system/ping" {
			responder(int(pings.Add(1)-1), w)
			return
		}
		if user, _, _ := r.BasicAuth(); user == characterizationTargetUser {
			respondNative(w, http.StatusUnauthorized, `{"errors":[{"status":401,"message":"Bad credentials"}]}`)
			return
		}
		if r.RequestURI == "/api/repositories" {
			respondNative(w, http.StatusOK, "[]")
			return
		}
		respondNative(w, http.StatusOK, "OK")
	})
	t.Cleanup(testServer.Close)
	serverDetails.ServerId = "target-server"
	cmd := createCharacterizationCommand(t, serverDetails)
	if sourceToken {
		useSourceAccessToken(cmd.SourceServerDetails)
	}
	return cmd, recorder
}

func pingRequests(recorder *requestRecorder) (pings []recordedRequest) {
	for _, request := range recorder.all() {
		if request.uri == "/api/system/ping" {
			pings = append(pings, request)
		}
	}
	return
}

// The tests shorten the wait for the source credentials, so the production values are pinned here
func TestSourceCredentialsWaitValues(t *testing.T) {
	assert.Equal(t, 3*time.Minute, sourceCredentialsAcceptanceTimeout)
	assert.Equal(t, 10*time.Second, sourceCredentialsRetryInterval)
}

// After the import, the target may reject the source access token (401) for a while. The ping waits for it, logging the
// server response on each retry, and the CLI configuration is then updated as before.
func TestUpdateServerDetailsRetriesWhileSourceTokenIsRejected(t *testing.T) {
	setSourceCredentialsWait(t, time.Minute, time.Millisecond)
	logs := redirectLogs(t)
	cmd, recorder := newPingTarget(t, true, func(index int, w http.ResponseWriter) {
		if index < 3 {
			respondNative(w, http.StatusUnauthorized, tokenNotVerifiedResponse)
			return
		}
		respondNative(w, http.StatusOK, "OK")
	})

	assert.NoError(t, cmd.updateServerDetails())

	pings := pingRequests(recorder)
	assert.Len(t, pings, 4)
	for _, ping := range pings {
		assert.Equal(t, characterizationSourceToken, ping.token)
	}
	assert.Equal(t, 3, strings.Count(logs.String(), sourceCredentialsNotAcceptedLog), "a warning is logged before each retry")
	assert.Equal(t, 3, strings.Count(logs.String(), "401 Unauthorized - Token failed verification: signature"), "the warning shows the server response")
	stored, err := config.GetSpecificConfig("target-server", false, false)
	if assert.NoError(t, err) && assert.NotNil(t, stored) {
		assert.Equal(t, characterizationSourceToken, stored.AccessToken)
	}
}

// When the target keeps rejecting the source access token, the ping gives up after the timeout. The error keeps the server
// response, and tells that the config was imported but the repositories were not, and how to continue.
func TestUpdateServerDetailsGivesUpWhenSourceTokenStaysRejected(t *testing.T) {
	setSourceCredentialsWait(t, 5*time.Millisecond, time.Millisecond)
	cmd, recorder := newPingTarget(t, true, func(_ int, w http.ResponseWriter) {
		respondNative(w, http.StatusUnauthorized, tokenNotVerifiedResponse)
	})

	err := cmd.updateServerDetails()

	if assert.Error(t, err) {
		var responseErr *errorutils.HttpResponseError
		if assert.ErrorAs(t, err, &responseErr) {
			assert.Equal(t, http.StatusUnauthorized, responseErr.StatusCode)
		}
		assert.Contains(t, err.Error(), "Token failed verification: signature")
		assert.Contains(t, err.Error(), "The config was imported to the target Artifactory")
		assert.Contains(t, err.Error(), "the repositories were not transferred")
		assert.Contains(t, err.Error(), "'jf config edit target-server'")
		assert.Contains(t, err.Error(), "run the command again with --force")
	}
	// The first ping, and one retry per interval within the timeout
	assert.Len(t, pingRequests(recorder), 6)
	_, err = config.GetSpecificConfig("target-server", false, false)
	assert.Error(t, err, "the CLI configuration is not updated when the ping fails")
}

// Only 401 is waited for. Any other error fails at once, as before: no retry by the command, no warning and no hint.
func TestUpdateServerDetailsOtherErrorsFailAtOnce(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			setSourceCredentialsWait(t, 5*time.Millisecond, time.Millisecond)
			logs := redirectLogs(t)
			cmd, recorder := newPingTarget(t, true, func(_ int, w http.ResponseWriter) {
				respondNative(w, status, "nope")
			})
			// The requests of a single ping, which include the HTTP client's own retries on 5xx
			assert.Error(t, generic.NewPingCommand().SetServerDetails(cmd.TargetServerDetails).Run())
			singlePingRequests := len(recorder.all())

			err := cmd.updateServerDetails()

			if assert.Error(t, err) {
				assert.NotContains(t, err.Error(), "--force")
			}
			assert.Len(t, recorder.all(), 2*singlePingRequests)
			assert.NotContains(t, logs.String(), sourceCredentialsNotAcceptedLog)
		})
	}
}

// With a username and password (Basic), every 401 counts as a failed login on the target and may lock the user.
// The ping is therefore not retried, as before: one ping, and its error as is.
func TestUpdateServerDetailsBasicAuthFailsAtOnce(t *testing.T) {
	setSourceCredentialsWait(t, 5*time.Millisecond, time.Millisecond)
	logs := redirectLogs(t)
	cmd, recorder := newPingTarget(t, false, func(_ int, w http.ResponseWriter) {
		respondNative(w, http.StatusUnauthorized, `{"errors":[{"status":401,"message":"Bad credentials"}]}`)
	})

	err := cmd.updateServerDetails()

	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "Bad credentials")
		assert.NotContains(t, err.Error(), "--force")
	}
	pings := pingRequests(recorder)
	if assert.Len(t, pings, 1) {
		assert.Equal(t, characterizationSourceUser, pings[0].user)
	}
	assert.NotContains(t, logs.String(), sourceCredentialsNotAcceptedLog)
}

// A retry interval of 0 does not divide by zero: the ping is not retried, and the error has the hint
func TestUpdateServerDetailsZeroRetryInterval(t *testing.T) {
	setSourceCredentialsWait(t, time.Minute, 0)
	cmd, recorder := newPingTarget(t, true, func(_ int, w http.ResponseWriter) {
		respondNative(w, http.StatusUnauthorized, tokenNotVerifiedResponse)
	})

	var err error
	assert.NotPanics(t, func() { err = cmd.updateServerDetails() })

	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "--force")
	}
	assert.Len(t, pingRequests(recorder), 1)
}

// After a successful ping, the next phase (the repositories) uses the source credentials that the ping verified, and not
// the target credentials, which the import replaced: the target Artifactory and Access service managers are rebuilt.
func TestUpdateServerDetailsNextPhaseUsesSourceCredentials(t *testing.T) {
	for _, sourceToken := range []bool{true, false} {
		t.Run(fmt.Sprintf("access token %t", sourceToken), func(t *testing.T) {
			cmd, recorder := newPingTarget(t, sourceToken, func(_ int, w http.ResponseWriter) {
				respondNative(w, http.StatusOK, "OK")
			})
			// The service managers of the command, as created by Run, with the target credentials
			var err error
			cmd.TargetAccessManager, err = utils.CreateAccessServiceManager(cmd.TargetServerDetails, false)
			assert.NoError(t, err)

			assert.NoError(t, cmd.updateServerDetails())

			_, err = cmd.TargetArtifactoryManager.GetAllRepositories()
			assert.NoError(t, err)
			_, err = cmd.TargetAccessManager.Ping()
			assert.NoError(t, err)
			requests := recorder.all()
			if assert.Len(t, requests, 3) {
				for _, request := range requests[1:] {
					if sourceToken {
						assert.Equal(t, characterizationSourceToken, request.token, request.String())
					} else {
						assert.Equal(t, characterizationSourceUser, request.user, request.String())
					}
				}
			}
		})
	}
}
