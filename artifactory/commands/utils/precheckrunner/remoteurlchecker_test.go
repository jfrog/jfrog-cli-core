package precheckrunner

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	commandsUtils "github.com/jfrog/jfrog-cli-core/v2/artifactory/commands/utils"
	"github.com/jfrog/jfrog-cli-core/v2/artifactory/utils"
	commonTests "github.com/jfrog/jfrog-cli-core/v2/common/tests"
	"github.com/jfrog/jfrog-cli-core/v2/utils/coreutils"
	coreTests "github.com/jfrog/jfrog-cli-core/v2/utils/tests"
	"github.com/jfrog/jfrog-client-go/artifactory/services"
	clientutils "github.com/jfrog/jfrog-client-go/utils"
	"github.com/jfrog/jfrog-client-go/utils/io/fileutils"
	"github.com/jfrog/jfrog-client-go/utils/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var remoteUrlCheckerTestDir = filepath.Join("testdata", "remoteurlchecker")

func TestRemoteUrlRequest(t *testing.T) {
	// Read mock "GET artifactory/api/repository/nuget-remote" response
	nugetRepo, err := fileutils.ReadFile(filepath.Join(remoteUrlCheckerTestDir, "nuget_repo.json"))
	assert.NoError(t, err)

	// Create RemoteRepositoryCheck test object
	var remoteRepositories []interface{}
	var remoteRepository services.RemoteRepositoryBaseParams
	assert.NoError(t, json.Unmarshal(nugetRepo, &remoteRepository))
	remoteRepositoryCheck := NewRemoteRepositoryCheck(nil, append(remoteRepositories, remoteRepository))

	// Run and verify createRemoteUrlRequest
	remoteUrlRequest, err := remoteRepositoryCheck.createRemoteUrlRequest()
	assert.NoError(t, err)
	assert.Len(t, remoteUrlRequest, 1)
	assert.Equal(t, "nuget-remote", remoteUrlRequest[0].Key)
	assert.Equal(t, "https://www.nuget.org/", remoteUrlRequest[0].Url)
	assert.Equal(t, "nuget", remoteUrlRequest[0].RepoType)
	assert.Equal(t, "admin", remoteUrlRequest[0].Username)
	assert.Equal(t, "password", remoteUrlRequest[0].Password)
}

func TestEmptyRemoteUrlRequest(t *testing.T) {
	// Create RemoteRepositoryCheck test object
	remoteRepositoryCheck := NewRemoteRepositoryCheck(nil, []interface{}{})

	// Run and verify createRemoteUrlRequest
	remoteUrlRequest, err := remoteRepositoryCheck.createRemoteUrlRequest()
	assert.NoError(t, err)
	assert.Empty(t, remoteUrlRequest)
}

const (
	nativeCheckStartPath = "/api/configTransfer/remoteRepositoriesCheck"
	nativeCheckId        = "7b1c6a52-3f3e-4b1e-9a43-0c5c2d1f8e90"
	nativeCheckPollPath  = nativeCheckStartPath + "/" + nativeCheckId
	pluginCheckStartPath = "/" + commandsUtils.PluginsExecuteRestApi + "remoteRepositoriesCheck"
	pluginCheckPollPath  = "/" + commandsUtils.PluginsExecuteRestApi + "remoteRepositoriesCheckStatus"
)

// A request that the mock Artifactory received
type checkRequest struct {
	method string
	uri    string
	body   string
}

// A mock target Artifactory that records the requests and answers each with the responder. The index is per method and path.
type checkMock struct {
	mu       sync.Mutex
	requests []checkRequest
}

func (m *checkMock) all() []checkRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]checkRequest(nil), m.requests...)
}

// The requests of the given method and path
func (m *checkMock) requestsTo(method, uri string) (matching []checkRequest) {
	for _, request := range m.all() {
		if request.method == method && request.uri == uri {
			matching = append(matching, request)
		}
	}
	return
}

func respondCheck(w http.ResponseWriter, status int, body string) {
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// Creates a remote repository check on top of a mock Artifactory. The responder gets the 0-based index of the request among
// the requests with the same method and path. The check does not wait between the retries and the polls.
func newCheckWithMock(t *testing.T, native bool, responder func(index int, w http.ResponseWriter, r *http.Request)) (*RemoteRepositoryCheck, RunArguments, *checkMock) {
	// The CSV summary of the inaccessible repositories is written to the JFrog home
	t.Setenv(coreutils.HomeDir, t.TempDir())
	mock := &checkMock{}
	testServer, serverDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		mock.mu.Lock()
		index := 0
		for _, previous := range mock.requests {
			if previous.method == r.Method && previous.uri == r.RequestURI {
				index++
			}
		}
		mock.requests = append(mock.requests, checkRequest{method: r.Method, uri: r.RequestURI, body: string(body)})
		mock.mu.Unlock()
		responder(index, w, r)
	})
	t.Cleanup(testServer.Close)
	// The HTTP client has its own retries on 5xx, which would multiply the requests counted by the tests
	manager, err := utils.CreateServiceManager(serverDetails, 0, 0, false)
	require.NoError(t, err)
	remoteRepositories := []interface{}{
		// As in the command, the remote repositories are not necessarily typed: they can be maps
		map[string]interface{}{"key": "remote-1", "url": "https://example.invalid/one", "packageType": "generic"},
		map[string]interface{}{"key": "remote-2", "url": "https://example.invalid/two", "packageType": "maven"},
	}
	var check *RemoteRepositoryCheck
	if native {
		check = NewNativeRemoteRepositoryCheck(&manager, remoteRepositories)
	} else {
		check = NewRemoteRepositoryCheck(&manager, remoteRepositories)
	}
	check.retryIntervalMilliSecs = 0
	check.pollingInterval = time.Millisecond
	check.pollingTimeout = 5 * time.Second
	return check, RunArguments{Context: context.Background(), ServerDetails: serverDetails}, mock
}

func assertNoPluginRequests(t *testing.T, mock *checkMock) {
	for _, request := range mock.all() {
		assert.NotContains(t, request.uri, commandsUtils.PluginsExecuteRestApi, "unexpected plugin request: %s %s", request.method, request.uri)
	}
}

const (
	checkProgressBody = `{"status":"running","checked_repositories":1,"total_repositories":2}`
	checkAllReachable = `{"status":"completed","checked_repositories":2,"total_repositories":2}`
	checkInaccessible = `{"status":"completed","checked_repositories":2,"total_repositories":2,"inaccessible_repositories":[` +
		`{"repo_key":"remote-2","status_code":404,"reason":"Not Found","url":"https://example.invalid/two"}]}`
)

// Runs the check with a bound on its time, so that a regression that keeps polling fails fast and does not hang
func executeCheckWithin(t *testing.T, check *RemoteRepositoryCheck, args RunArguments) (passed bool, err error) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		passed, err = check.ExecuteCheck(args)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the remote repositories check did not finish")
	}
	return
}

func TestNativeRemoteCheckPollsProgressUntilAllReachable(t *testing.T) {
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.RequestURI == nativeCheckStartPath:
			respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
		case r.Method == http.MethodGet && r.RequestURI == nativeCheckPollPath && index < 2:
			respondCheck(w, http.StatusAccepted, checkProgressBody)
		case r.Method == http.MethodGet && r.RequestURI == nativeCheckPollPath:
			respondCheck(w, http.StatusOK, checkAllReachable)
		default:
			assert.Fail(t, "Unexpected request: "+r.Method+" "+r.RequestURI)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	passed, err := executeCheckWithin(t, check, args)
	assert.NoError(t, err)
	assert.True(t, passed)
	assert.Len(t, mock.requestsTo(http.MethodPost, nativeCheckStartPath), 1)
	assert.Len(t, mock.requestsTo(http.MethodGet, nativeCheckPollPath), 3, "two progress (202) polls and the final (200) one are expected")
	assertNoPluginRequests(t, mock)
}

func TestNativeRemoteCheckStartSendsTheRepositoriesRequest(t *testing.T) {
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
			return
		}
		respondCheck(w, http.StatusOK, checkAllReachable)
	})

	passed, err := executeCheckWithin(t, check, args)
	assert.NoError(t, err)
	assert.True(t, passed)
	starts := mock.requestsTo(http.MethodPost, nativeCheckStartPath)
	require.Len(t, starts, 1)
	var sent []remoteRepoSettings
	require.NoError(t, json.Unmarshal([]byte(starts[0].body), &sent))
	assert.Equal(t, []remoteRepoSettings{
		{Key: "remote-1", Url: "https://example.invalid/one", RepoType: "generic"},
		{Key: "remote-2", Url: "https://example.invalid/two", RepoType: "maven"},
	}, sent, "the request body is the same as the plugin one")
}

func TestNativeRemoteCheckInaccessibleRepositories(t *testing.T) {
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
			return
		}
		respondCheck(w, http.StatusOK, checkInaccessible)
	})

	passed, err := executeCheckWithin(t, check, args)
	assert.NoError(t, err, "inaccessible repositories fail the check, but are not an error")
	assert.False(t, passed)
	assertNoPluginRequests(t, mock)
	csvFiles := findInaccessibleRepositoriesCsvFiles(t)
	if assert.Len(t, csvFiles, 1, "the summary CSV is expected, as in the plugin path") {
		content, err := os.ReadFile(csvFiles[0])
		assert.NoError(t, err)
		assert.Contains(t, string(content), "remote-2")
		assert.Contains(t, string(content), "https://example.invalid/two")
	}
}

func TestNativeRemoteCheckPollingFailsFastOnErrorStatus(t *testing.T) {
	testCases := []struct {
		name    string
		status  int
		body    string
		message string
	}{
		{"unknown check id", http.StatusNotFound, `{"errors":[{"status":404,"message":"unknown check id"}]}`, "unknown check id"},
		{"check failed", http.StatusInternalServerError, `{"errors":[{"status":500,"message":"check failed"}]}`, "check failed"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
					return
				}
				respondCheck(w, testCase.status, testCase.body)
			})
			// A regression that keeps polling would run until this timeout
			check.pollingTimeout = 3 * time.Second
			check.pollingInterval = 50 * time.Millisecond

			started := time.Now()
			passed, err := executeCheckWithin(t, check, args)
			assert.False(t, passed)
			if assert.Error(t, err) {
				assert.Contains(t, err.Error(), strconv.Itoa(testCase.status), "the status is reported")
				assert.Contains(t, err.Error(), testCase.message, "the server message is reported")
				assert.NotContains(t, err.Error(), "may still be running", "a final server answer is not a polling timeout")
			}
			assert.Len(t, mock.requestsTo(http.MethodGet, nativeCheckPollPath), 1, "no polling is expected after the error")
			assert.Less(t, time.Since(started), 2*time.Second)
			assertNoPluginRequests(t, mock)
		})
	}
}

func TestNativeRemoteCheckPollingServerErrorBodySurvivesClientRetries(t *testing.T) {
	// With the HTTP client retries on, a 500 is returned by the client together with a retry-timeout error. The check failure
	// that the server reported must not be hidden behind it.
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
			return
		}
		respondCheck(w, http.StatusInternalServerError, `{"errors":[{"status":500,"message":"check failed"}]}`)
	})
	manager, err := utils.CreateServiceManager(args.ServerDetails, 2, 0, false)
	require.NoError(t, err)
	check.targetServicesManager = &manager

	passed, err := executeCheckWithin(t, check, args)
	assert.False(t, passed)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "500")
		assert.Contains(t, err.Error(), "check failed")
		assert.NotContains(t, err.Error(), "may still be running", "a final server answer is not a polling timeout")
	}
	assert.NotEmpty(t, mock.requestsTo(http.MethodGet, nativeCheckPollPath))
}

func TestNativeRemoteCheckStartRetriesOnServerError(t *testing.T) {
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && index < 2:
			respondCheck(w, http.StatusInternalServerError, "try later")
		case r.Method == http.MethodPost:
			respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
		default:
			respondCheck(w, http.StatusOK, checkAllReachable)
		}
	})

	passed, err := executeCheckWithin(t, check, args)
	assert.NoError(t, err)
	assert.True(t, passed)
	assert.Len(t, mock.requestsTo(http.MethodPost, nativeCheckStartPath), 3)
}

func TestNativeRemoteCheckStartGivesUpAfterRetries(t *testing.T) {
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		respondCheck(w, http.StatusServiceUnavailable, "unavailable")
	})

	passed, err := executeCheckWithin(t, check, args)
	assert.False(t, passed)
	assert.Error(t, err)
	assert.Len(t, mock.requestsTo(http.MethodPost, nativeCheckStartPath), remoteUrlCheckRetries+1)
	assert.Empty(t, mock.requestsTo(http.MethodGet, nativeCheckPollPath), "nothing to poll without a started check")
}

func TestNativeRemoteCheckStartDoesNotRetryOnNotFound(t *testing.T) {
	// Unlike the plugin, 404 is a real answer of the native API and not a plugin flakiness
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		respondCheck(w, http.StatusNotFound, "no such endpoint")
	})

	passed, err := executeCheckWithin(t, check, args)
	assert.False(t, passed)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "404")
	}
	assert.Len(t, mock.requestsTo(http.MethodPost, nativeCheckStartPath), 1)
	assertNoPluginRequests(t, mock)
}

func TestNativeRemoteCheckStartFailsOnUnexpectedStatus(t *testing.T) {
	// The plugin answers the start with 200. The native API answers it with 202 only
	for _, status := range []int{http.StatusOK, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
				respondCheck(w, status, `{"id":"`+nativeCheckId+`"}`)
			})

			passed, err := executeCheckWithin(t, check, args)
			assert.False(t, passed)
			assert.Error(t, err)
			assert.Len(t, mock.requestsTo(http.MethodPost, nativeCheckStartPath), 1, "not retried")
			assert.Empty(t, mock.requestsTo(http.MethodGet, nativeCheckPollPath))
		})
	}
}

func TestNativeRemoteCheckStartInvalidResponse(t *testing.T) {
	for name, body := range map[string]string{"not json": "<html>", "no id": `{}`, "empty id": `{"id":""}`} {
		t.Run(name, func(t *testing.T) {
			check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
				respondCheck(w, http.StatusAccepted, body)
			})

			passed, err := executeCheckWithin(t, check, args)
			assert.False(t, passed)
			assert.Error(t, err)
			assert.Len(t, mock.requestsTo(http.MethodPost, nativeCheckStartPath), 1, "the check was accepted, so a start is not retried")
			assert.Len(t, mock.all(), 1, "nothing but the start is expected, and in particular no poll")
		})
	}
}

func TestNativeRemoteCheckMakesNoPluginRequests(t *testing.T) {
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.RequestURI == nativeCheckStartPath:
			respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
		case r.Method == http.MethodGet && r.RequestURI == nativeCheckPollPath:
			respondCheck(w, http.StatusOK, checkAllReachable)
		default:
			// A plugin request gets the plugin 404, and would end up as an error
			respondCheck(w, http.StatusNotFound, "no such endpoint")
		}
	})

	passed, err := executeCheckWithin(t, check, args)
	assert.NoError(t, err)
	assert.True(t, passed)
	assert.Len(t, mock.all(), 2)
	assertNoPluginRequests(t, mock)
}

func TestPluginRemoteCheckSuccess(t *testing.T) {
	check, args, mock := newCheckWithMock(t, false, func(index int, w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.RequestURI == pluginCheckStartPath:
			respondCheck(w, http.StatusOK, `{"status":"running","total_repositories":2}`)
		case r.Method == http.MethodGet && r.RequestURI == pluginCheckPollPath && index == 0:
			respondCheck(w, http.StatusAccepted, checkProgressBody)
		case r.Method == http.MethodGet && r.RequestURI == pluginCheckPollPath:
			respondCheck(w, http.StatusOK, checkAllReachable)
		default:
			assert.Fail(t, "Unexpected request: "+r.Method+" "+r.RequestURI)
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	passed, err := executeCheckWithin(t, check, args)
	assert.NoError(t, err)
	assert.True(t, passed)
	assert.Len(t, mock.requestsTo(http.MethodPost, pluginCheckStartPath), 1)
	assert.Len(t, mock.requestsTo(http.MethodGet, pluginCheckPollPath), 2)
	for _, request := range mock.all() {
		assert.NotContains(t, request.uri, "configTransfer", "the plugin check must not use the native API: %s", request.uri)
	}
}

func TestPluginRemoteCheckInaccessibleRepositories(t *testing.T) {
	check, args, _ := newCheckWithMock(t, false, func(index int, w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			respondCheck(w, http.StatusOK, `{"status":"running","total_repositories":2}`)
			return
		}
		respondCheck(w, http.StatusOK, checkInaccessible)
	})

	passed, err := executeCheckWithin(t, check, args)
	assert.NoError(t, err)
	assert.False(t, passed)
}

func TestPluginRemoteCheckStartRetriesOnNotFound(t *testing.T) {
	// The plugin sometimes answers 404 on the start, although it is installed
	check, args, mock := newCheckWithMock(t, false, func(index int, w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && index == 0:
			respondCheck(w, http.StatusNotFound, "not found")
		case r.Method == http.MethodPost:
			respondCheck(w, http.StatusOK, `{"status":"running","total_repositories":2}`)
		default:
			respondCheck(w, http.StatusOK, checkAllReachable)
		}
	})

	passed, err := executeCheckWithin(t, check, args)
	assert.NoError(t, err)
	assert.True(t, passed)
	assert.Len(t, mock.requestsTo(http.MethodPost, pluginCheckStartPath), 2)
}

func TestPluginRemoteCheckStartDoesNotAcceptAccepted(t *testing.T) {
	// The plugin start contract is 200. 202 is the native one, and must not be mixed up with it
	check, args, mock := newCheckWithMock(t, false, func(index int, w http.ResponseWriter, r *http.Request) {
		respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
	})

	passed, err := executeCheckWithin(t, check, args)
	assert.False(t, passed)
	assert.Error(t, err)
	assert.Len(t, mock.requestsTo(http.MethodPost, pluginCheckStartPath), remoteUrlCheckRetries+1)
}

func TestPluginRemoteCheckPollingKeepsPollingOnOtherStatuses(t *testing.T) {
	// The plugin polling treats any status other than 200 and 202 as "not done yet". Kept as is for the plugin path.
	check, args, mock := newCheckWithMock(t, false, func(index int, w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			respondCheck(w, http.StatusOK, `{"status":"running","total_repositories":2}`)
		case index < 2:
			respondCheck(w, http.StatusNotFound, "not found")
		default:
			respondCheck(w, http.StatusOK, checkAllReachable)
		}
	})

	passed, err := executeCheckWithin(t, check, args)
	assert.NoError(t, err)
	assert.True(t, passed)
	assert.Len(t, mock.requestsTo(http.MethodGet, pluginCheckPollPath), 3)
}

// The inaccessible repositories CSV summaries that were written to the JFrog home
func findInaccessibleRepositoriesCsvFiles(t *testing.T) (csvFiles []string) {
	// #nosec G703 -- walks the test home dir only
	assert.NoError(t, filepath.WalkDir(os.Getenv(coreutils.HomeDir), func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasPrefix(entry.Name(), "inaccessible-repositories-") && strings.HasSuffix(entry.Name(), ".csv") {
			csvFiles = append(csvFiles, path)
		}
		return err
	}))
	return
}

func TestNativeRemoteCheckEscapesTheCheckIdInThePollUrl(t *testing.T) {
	const unsafeId = "a/b c"
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			respondCheck(w, http.StatusAccepted, `{"id":"`+unsafeId+`"}`)
			return
		}
		respondCheck(w, http.StatusOK, checkAllReachable)
	})

	passed, err := executeCheckWithin(t, check, args)
	assert.NoError(t, err)
	assert.True(t, passed)
	assert.Len(t, mock.requestsTo(http.MethodGet, nativeCheckStartPath+"/a%2Fb%20c"), 1, "%v", mock.all())
}

func TestNativeRemoteCheckAcceptsNumericId(t *testing.T) {
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			respondCheck(w, http.StatusAccepted, `{"id":12345678901234567890}`)
			return
		}
		respondCheck(w, http.StatusOK, checkAllReachable)
	})

	passed, err := executeCheckWithin(t, check, args)
	assert.NoError(t, err)
	assert.True(t, passed)
	assert.Len(t, mock.requestsTo(http.MethodGet, nativeCheckStartPath+"/12345678901234567890"), 1, "%v", mock.all())
}

func TestNativeRemoteCheckStartRejectsNonScalarId(t *testing.T) {
	for name, body := range map[string]string{"object": `{"id":{"a":1}}`, "array": `{"id":[1]}`, "null": `{"id":null}`} {
		t.Run(name, func(t *testing.T) {
			check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
				respondCheck(w, http.StatusAccepted, body)
			})
			passed, err := executeCheckWithin(t, check, args)
			assert.False(t, passed)
			assert.Error(t, err)
			assert.Len(t, mock.all(), 1)
		})
	}
}

// Drops the connection of the current request without answering it, as a network failure would
func dropCheckConnection(t *testing.T, w http.ResponseWriter) {
	hijacker, ok := w.(http.Hijacker)
	if !assert.True(t, ok, "the response writer must support hijacking") {
		return
	}
	conn, _, err := hijacker.Hijack()
	if assert.NoError(t, err) {
		assert.NoError(t, conn.Close())
	}
}

func TestNativeRemoteCheckStartRetriesOnTransportError(t *testing.T) {
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && index == 0:
			dropCheckConnection(t, w)
		case r.Method == http.MethodPost:
			respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
		default:
			respondCheck(w, http.StatusOK, checkAllReachable)
		}
	})

	passed, err := executeCheckWithin(t, check, args)
	assert.NoError(t, err)
	assert.True(t, passed)
	assert.Len(t, mock.requestsTo(http.MethodPost, nativeCheckStartPath), 2)
}

func TestNativeRemoteCheckStartGivesUpOnTransportError(t *testing.T) {
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		dropCheckConnection(t, w)
	})

	passed, err := executeCheckWithin(t, check, args)
	assert.False(t, passed)
	assert.Error(t, err)
	assert.Len(t, mock.requestsTo(http.MethodPost, nativeCheckStartPath), remoteUrlCheckRetries+1)
}

func TestNativeRemoteCheckPollingKeepsPollingOnTransportError(t *testing.T) {
	// The check keeps running on the target, so a transport error is transient, as in the native import polling
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
		case index == 0:
			dropCheckConnection(t, w)
		default:
			respondCheck(w, http.StatusOK, checkAllReachable)
		}
	})
	stdout, stderr, previousLog := coreTests.RedirectLogOutputToBuffer()
	defer log.SetLogger(previousLog)

	passed, err := executeCheckWithin(t, check, args)
	assert.NoError(t, err)
	assert.True(t, passed)
	assert.Len(t, mock.requestsTo(http.MethodGet, nativeCheckPollPath), 2, "the polling continues after a transport error")
	assert.Contains(t, stdout.String()+stderr.String(), "[Warn]")
}

func TestNativeRemoteCheckPollingGivesUpOnTransportErrorsAtPollingTimeout(t *testing.T) {
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
			return
		}
		dropCheckConnection(t, w)
	})
	check.pollingTimeout = 300 * time.Millisecond
	check.pollingInterval = 20 * time.Millisecond

	passed, err := executeCheckWithin(t, check, args)
	assert.False(t, passed)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "may still be running")
		assert.Contains(t, err.Error(), nativeCheckPollPath)
		// No poll reached the server, so the cause of the failures is only known from the last transport error
		assert.Contains(t, err.Error(), "Last status request error", "the last transport error is reported")
		assert.Contains(t, err.Error(), "EOF")
	}
	assert.Greater(t, len(mock.requestsTo(http.MethodGet, nativeCheckPollPath)), 1, "the polling is expected to continue until its timeout")
}

// Gap A: the native check waits as long as the native import does (the server allows it 60 minutes), the plugin one is unchanged
func TestRemoteCheckDefaultLimits(t *testing.T) {
	native := NewNativeRemoteRepositoryCheck(nil, nil)
	assert.Equal(t, 65*time.Minute, native.pollingTimeout)
	assert.Equal(t, time.Minute, native.pollRequestTimeout)
	assert.Equal(t, 2*time.Minute, native.startRequestTimeout)
	assert.Equal(t, remoteUrlCheckPollingInterval, native.pollingInterval)

	plugin := NewRemoteRepositoryCheck(nil, nil)
	assert.Equal(t, 30*time.Minute, plugin.pollingTimeout)
	assert.Zero(t, plugin.pollRequestTimeout, "the plugin requests have no time limit, as before")
	assert.Zero(t, plugin.startRequestTimeout, "the plugin requests have no time limit, as before")
}

// Gap A: when the CLI stops waiting, the check runs on in the target. The error says so, and says where to look.
func TestNativeRemoteCheckPollingTimeoutErrorSaysCheckMayStillBeRunning(t *testing.T) {
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
			return
		}
		respondCheck(w, http.StatusAccepted, checkProgressBody)
	})
	check.pollingTimeout = 300 * time.Millisecond
	check.pollingInterval = 20 * time.Millisecond

	passed, err := executeCheckWithin(t, check, args)
	assert.False(t, passed)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "may still be running")
		assert.Contains(t, err.Error(), nativeCheckPollPath, "the status URL is reported")
		assert.Contains(t, err.Error(), nativeCheckId, "the check id is reported")
	}
	assert.NotEmpty(t, mock.requestsTo(http.MethodGet, nativeCheckPollPath))
}

// The plugin path must not move: its polling timeout error is the polling executor one
func TestPluginRemoteCheckPollingTimeoutErrorUnchanged(t *testing.T) {
	check, args, _ := newCheckWithMock(t, false, func(index int, w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			respondCheck(w, http.StatusOK, `{"status":"running","total_repositories":2}`)
			return
		}
		respondCheck(w, http.StatusAccepted, checkProgressBody)
	})
	check.pollingTimeout = 300 * time.Millisecond
	check.pollingInterval = 20 * time.Millisecond

	passed, err := executeCheckWithin(t, check, args)
	assert.False(t, passed)
	if assert.Error(t, err) {
		assert.NotContains(t, err.Error(), "may still be running")
		var timeoutErr clientutils.RetryExecutorTimeoutError
		assert.ErrorAs(t, err, &timeoutErr)
	}
}

// The attempts of the HTTP client for a request, with its default retries (3)
const defaultClientAttempts = 4

// Blocks the request until the client gives up on it (or a safety limit), as a server that never answers would
func hangCheckRequest(r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-time.After(4 * time.Second):
	}
}

// Gap B: a status request that is never answered fails at its limit, and is polled again
func TestNativeRemoteCheckPollRequestHangIsBoundedAndPolledAgain(t *testing.T) {
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
		case index == 0:
			hangCheckRequest(r)
		default:
			respondCheck(w, http.StatusOK, checkAllReachable)
		}
	})
	check.pollRequestTimeout = 200 * time.Millisecond

	started := time.Now()
	passed, err := executeCheckWithin(t, check, args)
	assert.NoError(t, err)
	assert.True(t, passed)
	assert.Len(t, mock.requestsTo(http.MethodGet, nativeCheckPollPath), 2)
	assert.Less(t, time.Since(started), 3*time.Second, "the hanging request must be cut at its limit")
}

// Gap B: with every status request hanging, the check ends at the polling timeout and does not hang
func TestNativeRemoteCheckPollRequestsAlwaysHangingEndAtPollingTimeout(t *testing.T) {
	check, args, _ := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
			return
		}
		hangCheckRequest(r)
	})
	check.pollRequestTimeout = 100 * time.Millisecond
	check.pollingTimeout = 300 * time.Millisecond
	check.pollingInterval = 20 * time.Millisecond

	started := time.Now()
	passed, err := executeCheckWithin(t, check, args)
	assert.False(t, passed)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "may still be running")
	}
	assert.Less(t, time.Since(started), 3*time.Second)
}

// Gap B: a start request that is never answered fails at its limit, and is retried as a transport error
func TestNativeRemoteCheckStartRequestHangIsBoundedAndRetried(t *testing.T) {
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && index == 0:
			hangCheckRequest(r)
		case r.Method == http.MethodPost:
			respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
		default:
			respondCheck(w, http.StatusOK, checkAllReachable)
		}
	})
	check.startRequestTimeout = 200 * time.Millisecond

	started := time.Now()
	passed, err := executeCheckWithin(t, check, args)
	assert.NoError(t, err)
	assert.True(t, passed)
	assert.Len(t, mock.requestsTo(http.MethodPost, nativeCheckStartPath), 2)
	assert.Less(t, time.Since(started), 3*time.Second, "the hanging request must be cut at its limit")
}

func TestNativeRemoteCheckStartRequestAlwaysHangingGivesUp(t *testing.T) {
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		hangCheckRequest(r)
	})
	check.startRequestTimeout = 100 * time.Millisecond

	passed, err := executeCheckWithin(t, check, args)
	assert.False(t, passed)
	assert.Error(t, err)
	assert.Len(t, mock.requestsTo(http.MethodPost, nativeCheckStartPath), remoteUrlCheckRetries+1)
	assert.Empty(t, mock.requestsTo(http.MethodGet, nativeCheckPollPath))
}

// M-1: the HTTP client retries each failed request (3 times by default), so the polling timeout must be a wall-clock bound and not
// a number of polls. With the production retries, every status request that hangs costs 4 request limits.
func TestNativeRemoteCheckPollingTimeoutIsWallClockWithClientRetries(t *testing.T) {
	check, args, _ := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
			return
		}
		hangCheckRequest(r)
	})
	// A negative retries value selects the default of the HTTP client, as in the transfer-config command
	manager, err := utils.CreateServiceManager(args.ServerDetails, -1, 0, false)
	require.NoError(t, err)
	check.targetServicesManager = &manager
	check.pollRequestTimeout = 100 * time.Millisecond
	check.pollingTimeout = time.Second
	check.pollingInterval = 100 * time.Millisecond

	started := time.Now()
	passed, err := executeCheckWithin(t, check, args)
	elapsed := time.Since(started)
	assert.False(t, passed)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "may still be running")
	}
	// The polling timeout, plus the poll that was running when it passed (the HTTP client retries included)
	assert.Less(t, elapsed, check.pollingTimeout+(defaultClientAttempts+1)*check.pollRequestTimeout+500*time.Millisecond,
		"the polling must stop at its timeout in wall time, it took %s", elapsed)
}

// M-1: the start is retried by the command (remoteUrlCheckRetries), so its requests must not be retried by the HTTP client as well:
// "2 minutes per attempt" would otherwise be 4 x 2 minutes per attempt, 32 minutes in all.
func TestNativeRemoteCheckStartRequestsAreNotRetriedByTheClient(t *testing.T) {
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		hangCheckRequest(r)
	})
	manager, err := utils.CreateServiceManager(args.ServerDetails, -1, 0, false)
	require.NoError(t, err)
	check.targetServicesManager = &manager
	check.startRequestTimeout = 100 * time.Millisecond

	passed, err := executeCheckWithin(t, check, args)
	assert.False(t, passed)
	assert.Error(t, err)
	assert.Len(t, mock.requestsTo(http.MethodPost, nativeCheckStartPath), remoteUrlCheckRetries+1, "one request per attempt of the command")
}

// Gap B: the bounded requests use the credentials and the target of the check, and the plugin check keeps its unbounded manager
func TestRemoteCheckRequestsKeepAuthentication(t *testing.T) {
	for _, native := range []bool{true, false} {
		t.Run(strconv.FormatBool(native), func(t *testing.T) {
			var authHeaders []string
			var mu sync.Mutex
			check, args, _ := newCheckWithMock(t, native, func(index int, w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				authHeaders = append(authHeaders, r.Header.Get("Authorization"))
				mu.Unlock()
				switch {
				case r.Method == http.MethodPost && native:
					respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
				case r.Method == http.MethodPost:
					respondCheck(w, http.StatusOK, `{"status":"running","total_repositories":2}`)
				default:
					respondCheck(w, http.StatusOK, checkAllReachable)
				}
			})
			args.ServerDetails.AccessToken = "check-token"
			manager, err := utils.CreateServiceManager(args.ServerDetails, 0, 0, false)
			require.NoError(t, err)
			check.targetServicesManager = &manager

			passed, err := executeCheckWithin(t, check, args)
			assert.NoError(t, err)
			assert.True(t, passed)
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, []string{"Bearer check-token", "Bearer check-token"}, authHeaders, "the start and the status requests use the credentials of the target")
		})
	}
}

// Gap C: a gateway in front of the target answers 502/503/504 while it restarts or is overloaded. The check keeps running
// on the target, so these are polled again, as in the native import polling.
func TestNativeRemoteCheckPollingKeepsPollingOnGatewayErrors(t *testing.T) {
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
			return
		}
		switch index {
		case 0:
			respondCheck(w, http.StatusBadGateway, "bad gateway")
		case 1:
			respondCheck(w, http.StatusServiceUnavailable, "unavailable")
		case 2:
			respondCheck(w, http.StatusGatewayTimeout, "gateway timeout")
		default:
			respondCheck(w, http.StatusOK, checkAllReachable)
		}
	})
	stdout, stderr, previousLog := coreTests.RedirectLogOutputToBuffer()
	defer log.SetLogger(previousLog)

	passed, err := executeCheckWithin(t, check, args)
	assert.NoError(t, err)
	assert.True(t, passed)
	assert.Len(t, mock.requestsTo(http.MethodGet, nativeCheckPollPath), 4)
	logged := stdout.String() + stderr.String()
	// The HTTP client logs its own warnings as well, so only the ones of the check are counted
	assert.Equal(t, 3, strings.Count(logged, "[Remote repositories check] The target Artifactory is temporarily unavailable"), "one warning per gateway error: %s", logged)
	for _, status := range []string{"502", "503", "504"} {
		assert.Contains(t, logged, status)
	}
}

func TestNativeRemoteCheckPollingKeepsPollingOnEachGatewayError(t *testing.T) {
	for _, status := range []int{http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost:
					respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
				case index < 2:
					respondCheck(w, status, "gateway problem")
				default:
					respondCheck(w, http.StatusOK, checkAllReachable)
				}
			})
			passed, err := executeCheckWithin(t, check, args)
			assert.NoError(t, err)
			assert.True(t, passed)
			assert.Len(t, mock.requestsTo(http.MethodGet, nativeCheckPollPath), 3)
		})
	}
}

// The same with the HTTP client retries on, which return the last 5xx response together with a retry-timeout error
func TestNativeRemoteCheckPollingKeepsPollingOnGatewayErrorsWithClientRetries(t *testing.T) {
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
		case index < 3:
			respondCheck(w, http.StatusServiceUnavailable, "unavailable")
		default:
			respondCheck(w, http.StatusOK, checkAllReachable)
		}
	})
	manager, err := utils.CreateServiceManager(args.ServerDetails, 1, 0, false)
	require.NoError(t, err)
	check.targetServicesManager = &manager

	passed, err := executeCheckWithin(t, check, args)
	assert.NoError(t, err)
	assert.True(t, passed)
	assert.GreaterOrEqual(t, len(mock.requestsTo(http.MethodGet, nativeCheckPollPath)), 3)
}

func TestNativeRemoteCheckStartServerErrorBodySurvivesClientRetries(t *testing.T) {
	check, args, _ := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		respondCheck(w, http.StatusServiceUnavailable, "the check service is down")
	})
	manager, err := utils.CreateServiceManager(args.ServerDetails, 2, 0, false)
	require.NoError(t, err)
	check.targetServicesManager = &manager

	passed, err := executeCheckWithin(t, check, args)
	assert.False(t, passed)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "503")
		assert.Contains(t, err.Error(), "the check service is down")
	}
}

func TestNativeRemoteCheckStartStopsRetryingWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		cancel()
		respondCheck(w, http.StatusInternalServerError, "try later")
	})
	args.Context = ctx

	passed, err := executeCheckWithin(t, check, args)
	assert.False(t, passed)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Len(t, mock.requestsTo(http.MethodPost, nativeCheckStartPath), 1, "no retry is expected after the cancellation")
}

func TestCheckProgress(t *testing.T) {
	testCases := []struct {
		name          string
		checked       uint
		currentBarVal int64
		expectedDelta int64
	}{
		{"first update", 1, 0, 1},
		{"advance", 5, 2, 3},
		{"no change", 4, 4, 0},
		{"server count behind the bar", 2, 5, -3},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			delta, err := checkProgressDelta(testCase.checked, testCase.currentBarVal)
			assert.NoError(t, err)
			assert.Equal(t, testCase.expectedDelta, delta)
		})
	}

	t.Run("overflow", func(t *testing.T) {
		_, err := checkProgressDelta(math.MaxUint64, 0)
		assert.Error(t, err)
		_, err = checkProgressTotal(math.MaxUint64)
		assert.Error(t, err)
	})
	t.Run("total", func(t *testing.T) {
		total, err := checkProgressTotal(7)
		assert.NoError(t, err)
		assert.EqualValues(t, 7, total)
	})
}

// With no remote repositories there is nothing to check, so no request should be sent to the target
func TestRemoteCheckWithoutRemoteRepositoriesSendsNoRequest(t *testing.T) {
	for _, native := range []bool{true, false} {
		name := "plugin"
		if native {
			name = "native"
		}
		t.Run(name, func(t *testing.T) {
			check, args, mock := newCheckWithMock(t, native, func(index int, w http.ResponseWriter, r *http.Request) {
				assert.Fail(t, "Unexpected request: "+r.Method+" "+r.RequestURI)
				w.WriteHeader(http.StatusInternalServerError)
			})
			for _, remoteRepositories := range [][]interface{}{nil, {}} {
				check.remoteRepositories = remoteRepositories
				passed, err := executeCheckWithin(t, check, args)
				assert.NoError(t, err)
				assert.True(t, passed)
			}
			assert.Empty(t, mock.all())
		})
	}
}

// Starts the check with the given remote repositories, on the native API or the plugin, and returns the parsed body of the start request
func startCheckAndGetSentRepositories(t *testing.T, native bool, remoteRepositories []interface{}) []map[string]interface{} {
	startPath := pluginCheckStartPath
	if native {
		startPath = nativeCheckStartPath
	}
	check, args, mock := newCheckWithMock(t, native, func(index int, w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && native:
			respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
		case r.Method == http.MethodPost:
			respondCheck(w, http.StatusOK, `{"status":"running","total_repositories":`+strconv.Itoa(len(remoteRepositories))+`}`)
		default:
			respondCheck(w, http.StatusOK, checkAllReachable)
		}
	})
	check.remoteRepositories = remoteRepositories

	passed, err := executeCheckWithin(t, check, args)
	require.NoError(t, err)
	assert.True(t, passed)
	starts := mock.requestsTo(http.MethodPost, startPath)
	require.Len(t, starts, 1)
	var sent []map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(starts[0].body), &sent))
	require.Len(t, sent, len(remoteRepositories))
	return sent
}

// C9: a PyPI remote reads its index from pyPIRegistryUrl, and its url only serves the package files. The server tests
// <pypi_registry_url>/<pypi_repository_suffix>/ when the fields are sent (RTDEV-104569), so the check sends them.
// They are sent on both paths: the config-import plugin ignores unknown fields.
func TestRemoteCheckSendsThePypiRegistryFields(t *testing.T) {
	remoteRepositories := []interface{}{
		map[string]interface{}{"key": "pypi-remote", "url": "https://files.pythonhosted.org", "packageType": "pypi",
			"pyPIRegistryUrl": "https://pypi.org", "pyPIRepositorySuffix": "simple"},
		map[string]interface{}{"key": "pypi-no-registry", "url": "https://files.pythonhosted.org", "packageType": "pypi"},
		// Artifactory may return the PyPI fields for a remote of another type. They are not sent for it.
		map[string]interface{}{"key": "generic-remote", "url": "https://example.invalid/generic", "packageType": "generic",
			"pyPIRegistryUrl": "https://pypi.org", "pyPIRepositorySuffix": "simple"},
	}
	for _, native := range []bool{true, false} {
		t.Run("native="+strconv.FormatBool(native), func(t *testing.T) {
			sent := startCheckAndGetSentRepositories(t, native, remoteRepositories)
			assert.Equal(t, "https://pypi.org", sent[0]["pypi_registry_url"])
			assert.Equal(t, "simple", sent[0]["pypi_repository_suffix"])
			assert.Equal(t, "https://files.pythonhosted.org", sent[0]["url"], "the url is sent as before")
			assert.NotContains(t, sent[1], "pypi_registry_url", "an empty field is not sent")
			assert.NotContains(t, sent[1], "pypi_repository_suffix", "an empty field is not sent")
			assert.NotContains(t, sent[2], "pypi_registry_url", "only a PyPI remote has a registry URL")
			assert.NotContains(t, sent[2], "pypi_repository_suffix", "only a PyPI remote has a registry URL")
		})
	}
}

// The check reports a URL that the target blocks with this reason (RemoteRepoConnectionTester.BLOCKED_REASON).
// The target also refuses to create such a repository, so the output says so.
func TestRemoteCheckHintsThatBlockedUrlsCannotBeCreated(t *testing.T) {
	check, args, _ := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
			return
		}
		respondCheck(w, http.StatusOK, `{"status":"completed","checked_repositories":3,"total_repositories":3,"inaccessible_repositories":[`+
			`{"repo_key":"internal-remote","status_code":400,"reason":"URL is blocked","url":"http://10.0.0.1/"},`+
			`{"repo_key":"localhost-remote","status_code":400,"reason":"URL is blocked","url":"http://localhost:8081/"},`+
			`{"repo_key":"remote-2","status_code":404,"reason":"Not Found","url":"https://example.invalid/two"}]}`)
	})
	stdout, stderr, previousLog := coreTests.RedirectLogOutputToBuffer()
	defer log.SetLogger(previousLog)

	passed, err := executeCheckWithin(t, check, args)
	assert.NoError(t, err)
	assert.False(t, passed)
	output := stdout.String() + stderr.String()
	assert.Contains(t, output, "Found 3 inaccessible remote repository URLs", "the summary is unchanged")
	hint := lineContaining(output, "will refuse to create")
	if assert.NotEmpty(t, hint, "the hint is expected in:\n%s", output) {
		assert.Contains(t, hint, "internal-remote, localhost-remote")
		assert.Contains(t, hint, "--exclude-repos")
		assert.Contains(t, hint, "any virtual repository that includes them as a member or as its external dependencies remote repository")
		assert.Contains(t, hint, "change their URL")
		assert.NotContains(t, hint, "remote-2", "a repository that failed for another reason is not blocked")
	}
}

func TestRemoteCheckNoBlockedUrlHintForOtherFailures(t *testing.T) {
	check, args, _ := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			respondCheck(w, http.StatusAccepted, `{"id":"`+nativeCheckId+`"}`)
			return
		}
		// A reason that only mentions blocking is not the server's blocked URL reason
		respondCheck(w, http.StatusOK, `{"status":"completed","checked_repositories":3,"total_repositories":3,"inaccessible_repositories":[`+
			`{"repo_key":"remote-1","status_code":403,"reason":"Forbidden: the URL is blocked by a proxy","url":"https://example.invalid/one"},`+
			// The reason phrase of an upstream that answered 403 "URL is blocked": the server's own blocked outcome is always 400
			`{"repo_key":"remote-3","status_code":403,"reason":"URL is blocked","url":"https://example.invalid/three"},`+
			`{"repo_key":"remote-2","status_code":404,"reason":"Not Found","url":"https://example.invalid/two"}]}`)
	})
	stdout, stderr, previousLog := coreTests.RedirectLogOutputToBuffer()
	defer log.SetLogger(previousLog)

	passed, err := executeCheckWithin(t, check, args)
	assert.NoError(t, err)
	assert.False(t, passed)
	assert.NotContains(t, stdout.String()+stderr.String(), "will refuse to create")
}

// The first line of the output that contains the text, or an empty string
func lineContaining(output, text string) string {
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, text) {
			return line
		}
	}
	return ""
}

// The native API answers 403 with no body (the reason phrase only, which HTTP/2 drops) when the target is not SaaS, config transfer
// is disabled, the token lacks the required scope, or the user is not an admin. The error says what the native API needs, and
// points to the plugin method. There is no automatic fallback to the plugin.
func TestNativeRemoteCheckStartForbiddenHintsTheRequirements(t *testing.T) {
	check, args, mock := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
		respondCheck(w, http.StatusForbidden, "")
	})

	passed, err := executeCheckWithin(t, check, args)
	assert.False(t, passed)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "403", "the server response is kept")
		assert.Contains(t, err.Error(), "JFrog SaaS")
		assert.Contains(t, err.Error(), "MyJFrog")
		assert.Contains(t, err.Error(), "admin")
		assert.Contains(t, err.Error(), "system:config-transfer:x")
		assert.Contains(t, err.Error(), "system import")
		assert.Contains(t, err.Error(), "--config-transfer-method=plugin")
	}
	assert.Len(t, mock.all(), 1, "not retried, and no fallback to the plugin")
	assertNoPluginRequests(t, mock)
}

func TestNativeRemoteCheckStartOtherFailuresHaveNoForbiddenHint(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusUnauthorized, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			check, args, _ := newCheckWithMock(t, true, func(index int, w http.ResponseWriter, r *http.Request) {
				respondCheck(w, status, "")
			})

			_, err := executeCheckWithin(t, check, args)
			if assert.Error(t, err) {
				assert.NotContains(t, err.Error(), "--config-transfer-method=plugin")
			}
		})
	}
}
