package transferconfig

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jfrog/jfrog-cli-core/v2/artifactory/utils"
	commonTests "github.com/jfrog/jfrog-cli-core/v2/common/tests"
	"github.com/jfrog/jfrog-cli-core/v2/utils/config"
	utilsTests "github.com/jfrog/jfrog-cli-core/v2/utils/tests"
	clientutils "github.com/jfrog/jfrog-client-go/utils"
	"github.com/jfrog/jfrog-client-go/utils/io/httputils"
	"github.com/jfrog/jfrog-client-go/utils/log"
	"github.com/stretchr/testify/assert"
)

const nativeImportPath = "/" + configTransferImportRestApi

// nativeRecordedRequest is a request received by the mock target server
type nativeRecordedRequest struct {
	method      string
	uri         string
	body        string
	contentType string
	user        string
	// The access token, when the request is authenticated with one (Bearer)
	token string
}

// nativeMock is a mock target server that records the requests and answers them using a per-request responder
type nativeMock struct {
	mu       sync.Mutex
	requests []nativeRecordedRequest
}

func (m *nativeMock) recorded() []nativeRecordedRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]nativeRecordedRequest(nil), m.requests...)
}

// Creates a native importer on top of a mock server. The responder gets the 0-based index of the request.
func newNativeImporterWithMock(t *testing.T, responder func(index int, w http.ResponseWriter, r *http.Request)) (*nativeImporter, *TransferConfigCommand, *nativeMock) {
	mock := &nativeMock{}
	testServer, serverDetails, _ := commonTests.CreateRtRestsMockServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		user, _, _ := r.BasicAuth()
		token, isBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !isBearer {
			token = ""
		}
		mock.mu.Lock()
		index := len(mock.requests)
		mock.requests = append(mock.requests, nativeRecordedRequest{method: r.Method, uri: r.RequestURI, body: string(body), contentType: r.Header.Get("Content-Type"), user: user, token: token})
		mock.mu.Unlock()
		responder(index, w, r)
	})
	t.Cleanup(testServer.Close)
	serverDetails.User, serverDetails.Password = "target-user", "target-pass"
	cmd := createTransferConfigCommand(t, &config.ServerDetails{Url: "dummy-url", User: "source-user", Password: "source-pass"}, serverDetails)
	// The HTTP client has its own retries on 5xx, which would multiply the requests counted by the tests.
	// They are disabled here, and enabled back by the tests that cover their interaction with the importer.
	setTargetClientRetries(t, cmd, 0)
	importer := newNativeImporter(cmd)
	// Do not wait between the retries of start()
	importer.retryIntervalMilliSecs = 0
	return importer, cmd, mock
}

// Rebuilds the target service manager with the given number of HTTP client retries (negative - the client default)
func setTargetClientRetries(t *testing.T, cmd *TransferConfigCommand, retries int) {
	manager, err := utils.CreateServiceManager(cmd.TargetServerDetails, retries, 0, false)
	assert.NoError(t, err)
	cmd.TargetArtifactoryManager = manager
}

func respondNative(w http.ResponseWriter, status int, body string) {
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// Drops the connection of the current request without answering it, as a network failure or a restarting server would
func dropNativeConnection(t *testing.T, w http.ResponseWriter) {
	hijacker, ok := w.(http.Hijacker)
	if !assert.True(t, ok, "the response writer must support hijacking") {
		return
	}
	conn, _, err := hijacker.Hijack()
	if assert.NoError(t, err) {
		assert.NoError(t, conn.Close())
	}
}

func TestNativeImporterImplementsConfigImporter(t *testing.T) {
	var _ configImporter = (*nativeImporter)(nil)
}

// The tests set the retry interval to 0, so the production value has to be pinned separately
func TestNewNativeImporterRetryInterval(t *testing.T) {
	cmd := createTransferConfigCommand(t, &config.ServerDetails{Url: "dummy-url"}, &config.ServerDetails{Url: "dummy-url"})
	importer := newNativeImporter(cmd)
	assert.Equal(t, importStartRetriesIntervalMilliSecs, importer.retryIntervalMilliSecs)
	// The tests shorten the request time limits, so the production values are pinned here
	assert.Equal(t, nativePollRequestTimeout, importer.pollRequestTimeout)
	assert.Equal(t, nativeStartBaseTimeout, importer.startBaseTimeout)
	assert.Same(t, cmd, importer.tcc)
}

func TestNativeImporterVerifyMakesNoServerCalls(t *testing.T) {
	importer, _, mock := newNativeImporterWithMock(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		respondNative(w, http.StatusInternalServerError, "unexpected")
	})
	assert.NoError(t, importer.verify())
	assert.Empty(t, mock.recorded())
}

// The native importer ignores the target working dir (the plugin importer sends it to the plugin), which must not go unnoticed
func TestNativeImporterVerifyWarnsOnTargetWorkingDir(t *testing.T) {
	testCases := []struct {
		name       string
		workingDir string
		expectWarn bool
	}{
		{"working dir set", "/opt/jfrog/work", true},
		{"working dir not set", "", false},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			importer, cmd, mock := newNativeImporterWithMock(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
				respondNative(w, http.StatusInternalServerError, "unexpected")
			})
			cmd.targetWorkingDir = testCase.workingDir
			stdout, stderr, previousLog := utilsTests.RedirectLogOutputToBuffer()
			defer log.SetLogger(previousLog)

			assert.NoError(t, importer.verify())
			logged := stdout.String() + stderr.String()
			if testCase.expectWarn {
				assert.Contains(t, logged, "[Warn]")
				assert.Contains(t, logged, "target working dir")
				assert.Contains(t, logged, testCase.workingDir)
			} else {
				assert.NotContains(t, logged, "[Warn]")
			}
			assert.Empty(t, mock.recorded(), "verify() must not call the server")
		})
	}
}

func TestNativeImporterStart(t *testing.T) {
	importer, _, mock := newNativeImporterWithMock(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		respondNative(w, http.StatusAccepted, `{"id":"import-42"}`)
	})
	ref, err := importer.start(bytes.NewBufferString("the-zip"))
	assert.NoError(t, err)
	assert.Equal(t, "import-42", ref)

	requests := mock.recorded()
	if assert.Len(t, requests, 1) {
		assert.Equal(t, http.MethodPost, requests[0].method)
		assert.Equal(t, nativeImportPath, requests[0].uri)
		assert.Equal(t, "the-zip", requests[0].body)
		assert.Equal(t, "application/octet-stream", requests[0].contentType)
		assert.Equal(t, "target-user", requests[0].user)
	}
}

// The import id may be a JSON string or a JSON number. Anything else is not an id.
func TestNativeImporterStartDecodesIdTolerantly(t *testing.T) {
	testCases := []struct {
		name        string
		body        string
		expectedRef string
		expectErr   bool
	}{
		{"string id", `{"id":"abc-1"}`, "abc-1", false},
		{"numeric string id", `{"id":"42"}`, "42", false},
		{"integer id", `{"id":42}`, "42", false},
		{"zero id", `{"id":0}`, "0", false},
		{"big integer id keeps all digits", `{"id":12345678901234567890}`, "12345678901234567890", false},
		{"fractional id", `{"id":1.5}`, "1.5", false},
		{"extra fields are ignored", `{"id":7,"status":"RUNNING"}`, "7", false},
		{"null id", `{"id":null}`, "", true},
		{"empty id", `{"id":""}`, "", true},
		{"missing id", `{"other":"x"}`, "", true},
		{"boolean id", `{"id":true}`, "", true},
		{"object id", `{"id":{"a":1}}`, "", true},
		{"array id", `{"id":[1]}`, "", true},
		{"bad json", `{"id":`, "", true},
		{"empty body", ``, "", true},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			importer, _, mock := newNativeImporterWithMock(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
				respondNative(w, http.StatusAccepted, testCase.body)
			})
			ref, err := importer.start(bytes.NewBufferString("zip"))
			assert.Equal(t, testCase.expectedRef, ref)
			assert.Equal(t, testCase.expectErr, err != nil, "error: %v", err)
			assert.Len(t, mock.recorded(), 1, "an accepted start must not be retried")
		})
	}
}

// A numeric id is polled as its decimal text
func TestNativeImporterPollsNumericId(t *testing.T) {
	importer, _, mock := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, _ *http.Request) {
		if index == 0 {
			respondNative(w, http.StatusAccepted, `{"id":42}`)
			return
		}
		respondNative(w, http.StatusOK, "done")
	})
	action := startNativeImporter(t, importer, "42")
	stop, _, err := action()
	assert.NoError(t, err)
	assert.True(t, stop)
	requests := mock.recorded()
	if assert.Len(t, requests, 2) {
		assert.Equal(t, nativeImportPath+"/42", requests[1].uri)
	}
}

func TestNativeImporterStartInvalidAcceptedResponse(t *testing.T) {
	testCases := []struct {
		name string
		body string
	}{
		{"empty id", `{"id":""}`},
		{"missing id", `{}`},
		{"empty body", ``},
		{"bad json", `not-json`},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			importer, _, mock := newNativeImporterWithMock(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
				respondNative(w, http.StatusAccepted, testCase.body)
			})
			ref, err := importer.start(bytes.NewBufferString("zip"))
			assert.Error(t, err)
			assert.Empty(t, ref)
			assert.Len(t, mock.recorded(), 1, "a malformed 202 must not be retried, the import may already be running")
		})
	}
}

// 403 (not admin), 423 (import already running) and any other non 5xx failure are surfaced as is and never retried
func TestNativeImporterStartFailsWithoutRetry(t *testing.T) {
	testCases := []struct {
		status int
		body   string
	}{
		{http.StatusForbidden, "admin required"},
		{http.StatusLocked, "import in progress"},
		{http.StatusNotFound, "no such endpoint"},
		{http.StatusBadRequest, "bad zip"},
		{http.StatusOK, "unexpected-200"},
	}
	for _, testCase := range testCases {
		t.Run(http.StatusText(testCase.status), func(t *testing.T) {
			importer, _, mock := newNativeImporterWithMock(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
				respondNative(w, testCase.status, testCase.body)
			})
			ref, err := importer.start(bytes.NewBufferString("zip"))
			if assert.Error(t, err) {
				assert.Contains(t, err.Error(), testCase.body, "the server error must be surfaced as is")
			}
			assert.Empty(t, ref)
			assert.Len(t, mock.recorded(), 1)
		})
	}
}

// 423 means another import is running on the target. The server names it with activeId, which the error shows.
func TestNativeImporterStartLockedNamesTheRunningImport(t *testing.T) {
	testCases := []struct {
		name        string
		body        string
		expected    []string
		notExpected []string
	}{
		// The status URL of the running import is checked separately, since it depends on the mock server URL.
		// With an id, the server message adds nothing and is left out.
		{"with active id", `{"message":"Another config transfer import is in progress","activeId":"abc-123"}`,
			[]string{"already running", "abc-123", "Wait for it to finish"}, []string{"Another config transfer import is in progress"}},
		// Another POST holds the lock while it starts its import: the server has no id to give yet
		{"without active id", `{"message":"Another config transfer import is in progress"}`,
			[]string{"already running", "Another config transfer import is in progress", "Wait for it to finish"}, []string{"import id"}},
		// A JSON body with neither field is reported as is
		{"neither field", `{"other":"value"}`,
			[]string{"423", `"other"`}, []string{"already running"}},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			importer, _, mock := newNativeImporterWithMock(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				respondNative(w, http.StatusLocked, testCase.body)
			})
			ref, err := importer.start(bytes.NewBufferString("zip"))
			assert.Empty(t, ref)
			assert.Len(t, mock.recorded(), 1, "a running import is final, start must not be retried")
			if assert.Error(t, err) {
				for _, text := range testCase.expected {
					assert.Contains(t, err.Error(), text)
				}
				for _, text := range testCase.notExpected {
					assert.NotContains(t, err.Error(), text)
				}
			}
		})
	}
}

// The import of a 423 names the running import with the URL of its status. That import may be this command's own,
// when an earlier start attempt was accepted but its response was lost.
func TestNativeImporterStartLockedPointsToTheRunningImportStatus(t *testing.T) {
	importer, _, _ := newNativeImporterWithMock(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		respondNative(w, http.StatusLocked, `{"message":"Another config transfer import is in progress","activeId":"abc-123"}`)
	})
	_, err := importer.start(bytes.NewBufferString("zip"))
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), importer.statusUrl("abc-123"))
	}
}

// The CLI stops waiting after this limit. The server keeps a live import running (202) on the node that runs it,
// whatever its duration, so this is a bound on the wait and not a server-side guarantee.
func TestNativeImporterPollingTimeout(t *testing.T) {
	importer := newNativeImporter(createTransferConfigCommand(t, &config.ServerDetails{Url: "dummy-url"}, &config.ServerDetails{Url: "dummy-url"}))
	assert.Equal(t, 65*time.Minute, importer.pollingTimeout())
}

// A timed out native import may still be running on the target: the error names it and where to check its status
func TestNativeImporterPollingTimeoutErrorNamesTheImport(t *testing.T) {
	cmd := createTransferConfigCommand(t, &config.ServerDetails{Url: "dummy-url"},
		&config.ServerDetails{Url: "http://target/", ArtifactoryUrl: "http://target/artifactory/"})
	importer := newNativeImporter(cmd)
	timeoutErr := clientutils.RetryExecutorTimeoutError{}

	err := importer.pollingTimeoutError("a/b c", timeoutErr)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "a/b c")
		assert.Contains(t, err.Error(), "http://target/artifactory/api/configTransfer/import/a%2Fb%20c")
		assert.Contains(t, err.Error(), "may still be running")
		assert.Contains(t, err.Error(), "65 minutes")
		assert.Contains(t, err.Error(), "repositories were not imported", "the skipped phase must be named")
		assert.Contains(t, err.Error(), "source Artifactory credentials", "the import replaces the target users")
	}
	assert.ErrorAs(t, err, &timeoutErr, "the timeout error must stay inspectable")
}

// An import reported interrupted (500) may still be running: in HA, another node marks it interrupted after the maximum
// duration and frees the lock, while the node that runs it continues. The error must say so, so that the user does not
// start a second import alongside it. Other 500s (an aborted import) are reported as before.
func TestNativeImporterPollingInterruptedImportMayStillRun(t *testing.T) {
	testCases := []struct {
		name        string
		body        string
		mayStillRun bool
	}{
		{"interrupted", "Config import i1 was interrupted: node ct-node left the cluster", true},
		{"aborted", "Config import i1 aborted: Import failed", false},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			importer, _, _ := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, _ *http.Request) {
				if index == 0 {
					respondNative(w, http.StatusAccepted, `{"id":"i1"}`)
					return
				}
				respondNative(w, http.StatusInternalServerError, testCase.body)
			})
			action := startNativeImporter(t, importer, "i1")
			stop, _, err := action()
			assert.True(t, stop)
			if assert.Error(t, err) {
				assert.Contains(t, err.Error(), testCase.body, "the server error must be kept")
				if testCase.mayStillRun {
					assert.Contains(t, err.Error(), "may still be running")
					assert.Contains(t, err.Error(), importer.statusUrl("i1"))
				} else {
					assert.NotContains(t, err.Error(), "may still be running")
				}
			}
		})
	}
}

// The switch to the source credentials is logged, so that a 401/403 seen on the target is explained in the CLI output
func TestNativeImporterPollingLogsTheCredentialsSwitch(t *testing.T) {
	logs := redirectLogs(t)
	importer, _, _ := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, _ *http.Request) {
		switch index {
		case 0:
			respondNative(w, http.StatusAccepted, `{"id":"i1"}`)
		default:
			respondNative(w, http.StatusUnauthorized, "")
		}
	})
	action := startNativeImporter(t, importer, "i1")
	stop, _, err := action()
	assert.NoError(t, err)
	assert.False(t, stop)
	assert.Contains(t, logs.String(), "Switching to the source Artifactory credentials")
}

func TestNativeImporterStartRetriesOnServerError(t *testing.T) {
	importer, _, mock := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, _ *http.Request) {
		if index < 2 {
			respondNative(w, http.StatusServiceUnavailable, "busy")
			return
		}
		respondNative(w, http.StatusAccepted, `{"id":"after-retry"}`)
	})
	ref, err := importer.start(bytes.NewBufferString("zip"))
	assert.NoError(t, err)
	assert.Equal(t, "after-retry", ref)
	requests := mock.recorded()
	if assert.Len(t, requests, 3) {
		// The body is sent in full on every attempt
		for _, request := range requests {
			assert.Equal(t, "zip", request.body)
		}
	}
}

func TestNativeImporterStartGivesUpAfterRetries(t *testing.T) {
	importer, _, mock := newNativeImporterWithMock(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		respondNative(w, http.StatusInternalServerError, "boom")
	})
	ref, err := importer.start(bytes.NewBufferString("zip"))
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "boom")
	}
	assert.Empty(t, ref)
	assert.Len(t, mock.recorded(), importStartRetries+1)
}

// A dropped connection is a transport error: start() must retry it, and succeed once the server answers
func TestNativeImporterStartRetriesOnTransportError(t *testing.T) {
	const droppedConnections = 2
	importer, _, mock := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, _ *http.Request) {
		if index < droppedConnections {
			dropNativeConnection(t, w)
			return
		}
		respondNative(w, http.StatusAccepted, `{"id":"after-drops"}`)
	})
	ref, err := importer.start(bytes.NewBufferString("zip"))
	assert.NoError(t, err)
	assert.Equal(t, "after-drops", ref)
	requests := mock.recorded()
	if assert.Len(t, requests, droppedConnections+1, "every dropped connection must be retried") {
		for _, request := range requests {
			assert.Equal(t, "zip", request.body, "the body is sent in full on every attempt")
		}
	}
}

// Transport errors are retried a bounded number of times, and then reported
func TestNativeImporterStartGivesUpOnTransportError(t *testing.T) {
	importer, _, mock := newNativeImporterWithMock(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		dropNativeConnection(t, w)
	})
	ref, err := importer.start(bytes.NewBufferString("zip"))
	assert.Error(t, err)
	assert.Empty(t, ref)
	assert.Len(t, mock.recorded(), importStartRetries+1)
}

// The Content-Type of the import must not leak into the client details shared with the polling
func TestNativeImporterStartDoesNotMutateSharedHeaders(t *testing.T) {
	var pollContentType string
	importer, _, mock := newNativeImporterWithMock(t, func(_ int, w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			respondNative(w, http.StatusAccepted, `{"id":"abc"}`)
			return
		}
		pollContentType = r.Header.Get("Content-Type")
		respondNative(w, http.StatusOK, "done")
	})
	ref, err := importer.start(bytes.NewBufferString("zip"))
	assert.NoError(t, err)
	if assert.NotNil(t, importer.rtDetails) {
		assert.NotContains(t, importer.rtDetails.Headers, "Content-Type")
	}

	stop, _, err := importer.pollingAction(ref)()
	assert.NoError(t, err)
	assert.True(t, stop)
	assert.Len(t, mock.recorded(), 2)
	assert.NotEqual(t, "application/octet-stream", pollContentType)
}

// Starts the importer against the mock server, and returns the polling action
func startNativeImporter(t *testing.T, importer *nativeImporter, id string) func() (bool, []byte, error) {
	importer.rtDetails = nil
	ref, err := importer.start(bytes.NewBufferString("zip"))
	assert.NoError(t, err)
	assert.Equal(t, id, ref)
	return importer.pollingAction(ref)
}

func TestNativeImporterPolling(t *testing.T) {
	statuses := []int{http.StatusAccepted, http.StatusAccepted, http.StatusOK}
	importer, _, mock := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, _ *http.Request) {
		if index == 0 {
			respondNative(w, http.StatusAccepted, `{"id":"my id/1"}`)
			return
		}
		respondNative(w, statuses[index-1], "log line")
	})
	action := startNativeImporter(t, importer, "my id/1")

	for i := 0; i < 2; i++ {
		stop, body, err := action()
		assert.NoError(t, err)
		assert.False(t, stop)
		assert.Nil(t, body)
	}
	stop, body, err := action()
	assert.NoError(t, err)
	assert.True(t, stop)
	assert.Equal(t, "log line", string(body))

	requests := mock.recorded()
	if assert.Len(t, requests, 4) {
		for _, request := range requests[1:] {
			assert.Equal(t, http.MethodGet, request.method)
			assert.Equal(t, nativeImportPath+"/my%20id%2F1", request.uri, "the id must be path-escaped")
			assert.Equal(t, "target-user", request.user)
		}
	}
}

func TestNativeImporterPollingStopsWithError(t *testing.T) {
	testCases := []struct {
		name          string
		status        int
		body          string
		expectedInErr []string
	}{
		{"unknown or expired id", http.StatusNotFound, "no such import", []string{"404"}},
		{"server error with body", http.StatusInternalServerError, "import crashed: details", []string{"500", "import crashed: details"}},
		{"unexpected status", http.StatusTeapot, "teapot", []string{"418"}},
		{"unexpected 200-range status", http.StatusNoContent, "", []string{"204"}},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			importer, _, mock := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, _ *http.Request) {
				if index == 0 {
					respondNative(w, http.StatusAccepted, `{"id":"i1"}`)
					return
				}
				respondNative(w, testCase.status, testCase.body)
			})
			action := startNativeImporter(t, importer, "i1")
			stop, body, err := action()
			if assert.Error(t, err) {
				for _, expected := range testCase.expectedInErr {
					assert.Contains(t, err.Error(), expected)
				}
			}
			assert.True(t, stop, "polling must stop on %d", testCase.status)
			assert.Nil(t, body)
			assert.Len(t, mock.recorded(), 2)
		})
	}
}

// 401 and 403 mean that the target user was replaced by the import: the credentials are switched to the source ones, once
func TestNativeImporterPollingSwitchesCredentialsOnce(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			importer, cmd, mock := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, _ *http.Request) {
				switch index {
				case 0:
					respondNative(w, http.StatusAccepted, `{"id":"i1"}`)
				case 1:
					respondNative(w, status, "user deleted")
				case 2:
					respondNative(w, http.StatusAccepted, "")
				default:
					respondNative(w, http.StatusOK, "done")
				}
			})
			action := startNativeImporter(t, importer, "i1")
			assert.False(t, importer.credentialsSwitched)

			stop, body, err := action()
			assert.NoError(t, err)
			assert.False(t, stop)
			assert.Nil(t, body)
			assert.True(t, importer.credentialsSwitched)
			assert.Equal(t, "source-user", cmd.TargetServerDetails.GetUser())

			stop, _, err = action()
			assert.NoError(t, err)
			assert.False(t, stop)
			stop, body, err = action()
			assert.NoError(t, err)
			assert.True(t, stop)
			assert.Equal(t, "done", string(body))

			var users []string
			for _, request := range mock.recorded() {
				users = append(users, request.user)
			}
			assert.Equal(t, []string{"target-user", "target-user", "source-user", "source-user"}, users)
		})
	}
}

// A 401 after the switch, once sourceCredentialsAcceptanceTimeout has passed since the switch, means that the source
// access token is not accepted either: stop instead of polling forever
func TestNativeImporterPollingSecondUnauthorizedFails(t *testing.T) {
	importer, cmd, mock := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, _ *http.Request) {
		if index == 0 {
			respondNative(w, http.StatusAccepted, `{"id":"i1"}`)
			return
		}
		respondNative(w, http.StatusUnauthorized, "nope")
	})
	useSourceAccessToken(cmd.SourceServerDetails)
	action := startNativeImporter(t, importer, "i1")

	stop, _, err := action()
	assert.NoError(t, err)
	assert.False(t, stop)
	// The window is measured from the switch: move the switch back, so that the window has just passed
	importer.credentialsSwitchedAt = time.Now().Add(-sourceCredentialsAcceptanceTimeout)

	stop, body, err := action()
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "401")
	}
	assert.True(t, stop)
	assert.Nil(t, body)
	assert.Len(t, mock.recorded(), 3)
}

// After the import, the target may reject the source access token (401) for a while. Within sourceCredentialsAcceptanceTimeout
// from the switch, a 401 is logged with the server response and the polling continues.
func TestNativeImporterPollingUnauthorizedAfterSwitchWithinWindowContinues(t *testing.T) {
	logs := redirectLogs(t)
	importer, cmd, mock := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, _ *http.Request) {
		switch index {
		case 0:
			respondNative(w, http.StatusAccepted, `{"id":"i1"}`)
		case 1:
			respondNative(w, http.StatusUnauthorized, "user replaced")
		case 2, 3:
			respondNative(w, http.StatusUnauthorized, tokenNotVerifiedResponse)
		case 4:
			respondNative(w, http.StatusAccepted, "")
		default:
			respondNative(w, http.StatusOK, "done")
		}
	})
	useSourceAccessToken(cmd.SourceServerDetails)
	action := startNativeImporter(t, importer, "i1")

	for i := 0; i < 4; i++ {
		stop, body, err := action()
		assert.NoError(t, err, "poll %d", i)
		assert.False(t, stop, "poll %d", i)
		assert.Nil(t, body)
	}
	stop, body, err := action()
	assert.NoError(t, err)
	assert.True(t, stop)
	assert.Equal(t, "done", string(body))

	assert.Equal(t, 2, strings.Count(logs.String(), sourceCredentialsNotAcceptedLog), "a warning is logged for each 401 after the switch")
	assert.Equal(t, 2, strings.Count(logs.String(), "401 Unauthorized - Token failed verification: signature"), "the warning shows the server response")
	assert.Equal(t, characterizationSourceToken, cmd.TargetServerDetails.GetAccessToken(), "the credentials are switched once, and kept")
	var credentials []string
	for _, request := range mock.recorded() {
		credentials = append(credentials, request.user+request.token)
	}
	assert.Equal(t, []string{"target-user", "target-user", characterizationSourceToken, characterizationSourceToken, characterizationSourceToken, characterizationSourceToken}, credentials)
}

// With a username and password (Basic), every 401 counts as a failed login on the target and may lock the user.
// A 401 after the switch therefore stops the polling at once, as before, also within the window.
func TestNativeImporterPollingBasicAuthSecondUnauthorizedFails(t *testing.T) {
	logs := redirectLogs(t)
	importer, _, mock := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, _ *http.Request) {
		if index == 0 {
			respondNative(w, http.StatusAccepted, `{"id":"i1"}`)
			return
		}
		respondNative(w, http.StatusUnauthorized, "Bad credentials")
	})
	action := startNativeImporter(t, importer, "i1")

	stop, _, err := action()
	assert.NoError(t, err)
	assert.False(t, stop)

	stop, body, err := action()
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "401")
	}
	assert.True(t, stop)
	assert.Nil(t, body)
	assert.Len(t, mock.recorded(), 3)
	assert.NotContains(t, logs.String(), sourceCredentialsNotAcceptedLog)
}

// The window starts at the switch, and not when the import started: an import that ran longer than the window still
// gets the whole window after the switch, and the window still ends.
func TestNativeImporterPollingWindowStartsAtTheSwitch(t *testing.T) {
	const window = 500 * time.Millisecond
	setSourceCredentialsWait(t, window, time.Millisecond)
	importer, cmd, _ := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, _ *http.Request) {
		switch index {
		case 0:
			respondNative(w, http.StatusAccepted, `{"id":"i1"}`)
		case 1:
			respondNative(w, http.StatusAccepted, "")
		default:
			respondNative(w, http.StatusUnauthorized, tokenNotVerifiedResponse)
		}
	})
	useSourceAccessToken(cmd.SourceServerDetails)
	started := time.Now()
	action := startNativeImporter(t, importer, "i1")

	// The import runs longer than the window, before the target credentials are rejected
	stop, _, err := action()
	assert.NoError(t, err)
	assert.False(t, stop)
	time.Sleep(window + 100*time.Millisecond)

	stop, _, err = action()
	assert.NoError(t, err)
	assert.False(t, stop)
	assert.True(t, importer.credentialsSwitched)
	assert.True(t, importer.credentialsSwitchedAt.After(started.Add(window)), "the window is anchored at the switch")

	stop, _, err = action()
	assert.NoError(t, err, "a 401 right after the switch is within the window")
	assert.False(t, stop)

	time.Sleep(window + 100*time.Millisecond)
	stop, _, err = action()
	assert.Error(t, err, "a 401 after the window stops the polling")
	assert.True(t, stop)
}

// Only 401 is waited for after the switch: a 403 still stops the polling at once, within the window too
func TestNativeImporterPollingForbiddenAfterSwitchFails(t *testing.T) {
	importer, cmd, mock := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, _ *http.Request) {
		switch index {
		case 0:
			respondNative(w, http.StatusAccepted, `{"id":"i1"}`)
		case 1:
			respondNative(w, http.StatusUnauthorized, "user replaced")
		default:
			respondNative(w, http.StatusForbidden, "not an admin")
		}
	})
	useSourceAccessToken(cmd.SourceServerDetails)
	action := startNativeImporter(t, importer, "i1")

	stop, _, err := action()
	assert.NoError(t, err)
	assert.False(t, stop)
	assert.True(t, importer.credentialsSwitched)

	stop, body, err := action()
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "403")
		assert.Contains(t, err.Error(), "not an admin")
	}
	assert.True(t, stop)
	assert.Nil(t, body)
	assert.Len(t, mock.recorded(), 3)
}

// A failure to rebuild the clients with the source credentials stops the polling with the error
func TestNativeImporterPollingFailedCredentialSwitchStops(t *testing.T) {
	importer, cmd, _ := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, _ *http.Request) {
		if index == 0 {
			respondNative(w, http.StatusAccepted, `{"id":"i1"}`)
			return
		}
		respondNative(w, http.StatusUnauthorized, "")
	})
	action := startNativeImporter(t, importer, "i1")
	cmd.TargetServerDetails.ClientCertPath = "/non/existing/client.crt"
	cmd.TargetServerDetails.ClientCertKeyPath = "/non/existing/client.key"

	stop, body, err := action()
	assert.Error(t, err)
	assert.True(t, stop)
	assert.Nil(t, body)
}

// Across the whole lifecycle (verify, start with a retry, polling with a credentials switch) the only requests that reach
// the target are the ones of the config transfer API. The config-import user plugin endpoint is never used.
func TestNativeImporterUsesImportEndpointOnly(t *testing.T) {
	importer, _, mock := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, _ *http.Request) {
		switch index {
		case 0:
			respondNative(w, http.StatusServiceUnavailable, "busy")
		case 1:
			respondNative(w, http.StatusAccepted, `{"id":"abc"}`)
		case 2:
			respondNative(w, http.StatusAccepted, "")
		case 3:
			respondNative(w, http.StatusUnauthorized, "user replaced")
		default:
			respondNative(w, http.StatusOK, "done")
		}
	})
	assert.NoError(t, importer.verify())
	ref, err := importer.start(bytes.NewBufferString("zip"))
	assert.NoError(t, err)
	action := importer.pollingAction(ref)
	for _, expectedStop := range []bool{false, false, true} {
		stop, _, err := action()
		assert.NoError(t, err)
		assert.Equal(t, expectedStop, stop)
	}

	requests := mock.recorded()
	if assert.Len(t, requests, 5) {
		for _, request := range requests[:2] {
			assert.Equal(t, http.MethodPost, request.method)
			assert.Equal(t, nativeImportPath, request.uri)
		}
		for _, request := range requests[2:] {
			assert.Equal(t, http.MethodGet, request.method)
			assert.Equal(t, nativeImportPath+"/abc", request.uri)
		}
	}
	for _, request := range requests {
		assert.NotContains(t, request.uri, "plugins")
	}
}

// The HTTP client retries 5xx by itself, and then returns the last response together with a retry-timeout error.
// The server error must be surfaced as is, and not be replaced by the timeout error.
func TestNativeImporterServerErrorBodySurvivesClientRetries(t *testing.T) {
	t.Run("start", func(t *testing.T) {
		importer, cmd, mock := newNativeImporterWithMock(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
			respondNative(w, http.StatusInternalServerError, "start crashed: details")
		})
		setTargetClientRetries(t, cmd, -1)
		ref, err := importer.start(bytes.NewBufferString("zip"))
		if assert.Error(t, err) {
			assert.Contains(t, err.Error(), "500")
			assert.Contains(t, err.Error(), "start crashed: details")
		}
		assert.Empty(t, ref)
		assert.GreaterOrEqual(t, len(mock.recorded()), importStartRetries+1)
	})
	t.Run("polling", func(t *testing.T) {
		importer, cmd, _ := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, _ *http.Request) {
			if index == 0 {
				respondNative(w, http.StatusAccepted, `{"id":"i1"}`)
				return
			}
			respondNative(w, http.StatusInternalServerError, "import crashed: details")
		})
		action := startNativeImporter(t, importer, "i1")
		setTargetClientRetries(t, cmd, -1)
		stop, body, err := action()
		if assert.Error(t, err) {
			assert.Contains(t, err.Error(), "500")
			assert.Contains(t, err.Error(), "import crashed: details")
		}
		assert.True(t, stop)
		assert.Nil(t, body)
	})
}

// A transport error on the status request is transient (a restarting server, a network blip): the polling keeps going,
// and completes once the server answers again. The polling request itself is not retried.
func TestNativeImporterPollingTransportErrorContinues(t *testing.T) {
	importer, _, mock := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, _ *http.Request) {
		switch index {
		case 0:
			respondNative(w, http.StatusAccepted, `{"id":"i1"}`)
		case 1, 2:
			dropNativeConnection(t, w)
		default:
			respondNative(w, http.StatusOK, "done")
		}
	})
	action := startNativeImporter(t, importer, "i1")
	for i := 0; i < 2; i++ {
		stop, body, err := action()
		assert.NoError(t, err)
		assert.False(t, stop, "polling must continue on a transport error")
		assert.Nil(t, body)
	}
	stop, body, err := action()
	assert.NoError(t, err)
	assert.True(t, stop)
	assert.Equal(t, "done", string(body))
	assert.Len(t, mock.recorded(), 4, "a polling request is not retried by the importer")
}

// 502, 503 and 504 are transient (a gateway or a restarting server): the polling keeps going and completes on 200.
// This holds with the default HTTP client retries too, which return the last response together with a retry-timeout error.
func TestNativeImporterPollingTransientStatusContinues(t *testing.T) {
	statuses := []int{http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout}
	for _, clientRetries := range []int{0, -1} {
		for _, status := range statuses {
			t.Run(fmt.Sprintf("%d with client retries %d", status, clientRetries), func(t *testing.T) {
				importer, cmd, mock := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, _ *http.Request) {
					switch {
					case index == 0:
						respondNative(w, http.StatusAccepted, `{"id":"i1"}`)
					case index < 5 && clientRetries != 0:
						// The default HTTP client makes 4 attempts at the first polling tick
						respondNative(w, status, "temporarily unavailable")
					case index == 1 && clientRetries == 0:
						respondNative(w, status, "temporarily unavailable")
					default:
						respondNative(w, http.StatusOK, "done")
					}
				})
				action := startNativeImporter(t, importer, "i1")
				setTargetClientRetries(t, cmd, clientRetries)

				stop, body, err := action()
				assert.NoError(t, err)
				assert.False(t, stop, "polling must continue on %d", status)
				assert.Nil(t, body)

				stop, body, err = action()
				assert.NoError(t, err)
				assert.True(t, stop)
				assert.Equal(t, "done", string(body))
				assert.GreaterOrEqual(t, len(mock.recorded()), 3)
			})
		}
	}
}

// Transient failures do not make the polling unbounded: the polling executor still gives up when its timeout elapses.
func TestNativeImporterPollingPersistentTransientErrorIsBoundedByExecutor(t *testing.T) {
	importer, _, _ := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, _ *http.Request) {
		if index == 0 {
			respondNative(w, http.StatusAccepted, `{"id":"i1"}`)
			return
		}
		respondNative(w, http.StatusServiceUnavailable, "down")
	})
	action := startNativeImporter(t, importer, "i1")
	executor := &httputils.PollingExecutor{Timeout: time.Second, PollingInterval: time.Second, PollingAction: action}
	_, err := executor.Execute()
	assert.Error(t, err, "a server that stays unavailable must end the polling at the executor timeout")
}

// 401/403 switch the credentials, and a transient error right after the switch is not fatal either
func TestNativeImporterPollingTransientErrorAfterCredentialSwitchContinues(t *testing.T) {
	transientResponders := map[string]func(t *testing.T, w http.ResponseWriter){
		"transport error": func(t *testing.T, w http.ResponseWriter) { dropNativeConnection(t, w) },
		"503": func(_ *testing.T, w http.ResponseWriter) {
			respondNative(w, http.StatusServiceUnavailable, "reloading")
		},
	}
	for name, transient := range transientResponders {
		t.Run(name, func(t *testing.T) {
			importer, _, mock := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, _ *http.Request) {
				switch {
				case index == 0:
					respondNative(w, http.StatusAccepted, `{"id":"i1"}`)
				case index == 1:
					respondNative(w, http.StatusUnauthorized, "user replaced")
				case index < 6:
					// The switch rebuilds the clients with the default HTTP client retries, which make 4 attempts
					transient(t, w)
				default:
					respondNative(w, http.StatusOK, "done")
				}
			})
			action := startNativeImporter(t, importer, "i1")
			for i := 0; i < 2; i++ {
				stop, _, err := action()
				assert.NoError(t, err)
				assert.False(t, stop)
			}
			assert.True(t, importer.credentialsSwitched)
			stop, body, err := action()
			assert.NoError(t, err)
			assert.True(t, stop)
			assert.Equal(t, "done", string(body))

			for i, request := range mock.recorded() {
				if i < 2 {
					assert.Equal(t, "target-user", request.user)
				} else {
					assert.Equal(t, "source-user", request.user)
				}
			}
		})
	}
}

// The polling action creates the client details by itself when start() did not run on this importer
func TestNativeImporterPollingCreatesClientDetailsLazily(t *testing.T) {
	importer, _, mock := newNativeImporterWithMock(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		respondNative(w, http.StatusOK, "done")
	})
	assert.Nil(t, importer.rtDetails)
	stop, body, err := importer.pollingAction("i1")()
	assert.NoError(t, err)
	assert.True(t, stop)
	assert.Equal(t, "done", string(body))
	if assert.NotNil(t, importer.rtDetails) {
		assert.NotContains(t, importer.rtDetails.Headers, "Content-Type")
	}
	requests := mock.recorded()
	if assert.Len(t, requests, 1) {
		assert.Equal(t, nativeImportPath+"/i1", requests[0].uri)
		assert.Equal(t, "target-user", requests[0].user)
	}
}

// A responder that accepts the request and never answers it, until the client gives up or the test ends.
// The test server waits for its handlers on Close, so it must be released before that.
func hangNativeRequest(r *http.Request, release <-chan struct{}) {
	select {
	case <-r.Context().Done():
	case <-release:
	}
}

// Returns a channel that releases the hanging responders when the test ends. Must be called after the mock is created, so that
// it is released before the mock server is closed (cleanups run last-in first-out).
func releaseHangingOnCleanup(t *testing.T) chan struct{} {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	return release
}

// Runs the function, and fails the test instead of hanging it when it does not return within the limit
func runNativeWithin(t *testing.T, name string, f func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(hangTestGuard):
		t.Fatalf("%s did not return within %s: a request that is never answered hangs the importer", name, hangTestGuard)
	}
}

const hangTestGuard = 10 * time.Second

// A poll request that is accepted and never answered must not hang the importer. It fails like a transport error, so the polling goes on.
func TestNativeImporterPollingRequestTimesOut(t *testing.T) {
	var release <-chan struct{}
	importer, cmd, mock := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, r *http.Request) {
		switch index {
		case 0:
			respondNative(w, http.StatusAccepted, `{"id":"i1"}`)
		case 1:
			hangNativeRequest(r, release)
		default:
			respondNative(w, http.StatusOK, "done")
		}
	})
	release = releaseHangingOnCleanup(t)
	importer.pollRequestTimeout = 200 * time.Millisecond
	action := startNativeImporter(t, importer, "i1")

	runNativeWithin(t, "the poll", func() {
		stop, body, err := action()
		assert.NoError(t, err, "a timed-out poll is transient")
		assert.False(t, stop)
		assert.Nil(t, body)
	})
	stop, body, err := action()
	assert.NoError(t, err)
	assert.True(t, stop)
	assert.Equal(t, "done", string(body))
	assert.Len(t, mock.recorded(), 3)
	// The limit belongs to the native importer only: the shared target manager keeps its unlimited requests
	assert.Zero(t, cmd.TargetArtifactoryManager.GetConfig().GetOverallRequestTimeout())
}

// The bound must also hold on the service manager that switchTargetToSourceCredentials rebuilds
func TestNativeImporterPollingRequestTimeoutSurvivesCredentialSwitch(t *testing.T) {
	var release <-chan struct{}
	importer, cmd, mock := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, r *http.Request) {
		switch {
		case index == 0:
			respondNative(w, http.StatusAccepted, `{"id":"i1"}`)
		case index == 1:
			respondNative(w, http.StatusUnauthorized, "user replaced")
		case index == 2:
			respondNative(w, http.StatusAccepted, "")
		case index < 7:
			// The rebuilt manager retries with the default client retries: 4 attempts, each of them hangs
			hangNativeRequest(r, release)
		default:
			respondNative(w, http.StatusOK, "done")
		}
	})
	release = releaseHangingOnCleanup(t)
	importer.pollRequestTimeout = 150 * time.Millisecond
	action := startNativeImporter(t, importer, "i1")

	for i := 0; i < 2; i++ {
		stop, _, err := action()
		assert.NoError(t, err)
		assert.False(t, stop)
	}
	assert.True(t, importer.credentialsSwitched)
	runNativeWithin(t, "the poll after the credentials switch", func() {
		stop, _, err := action()
		assert.NoError(t, err)
		assert.False(t, stop)
	})
	stop, body, err := action()
	assert.NoError(t, err)
	assert.True(t, stop)
	assert.Equal(t, "done", string(body))
	for i, request := range mock.recorded() {
		if i >= 2 {
			assert.Equal(t, "source-user", request.user)
		}
	}
	assert.Zero(t, cmd.TargetArtifactoryManager.GetConfig().GetOverallRequestTimeout())
}

// A polling that never gets an answer ends at the executor timeout instead of hanging
func TestNativeImporterPollingNeverAnsweredIsBoundedByExecutor(t *testing.T) {
	var release <-chan struct{}
	importer, _, _ := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, r *http.Request) {
		if index == 0 {
			respondNative(w, http.StatusAccepted, `{"id":"i1"}`)
			return
		}
		hangNativeRequest(r, release)
	})
	release = releaseHangingOnCleanup(t)
	importer.pollRequestTimeout = 100 * time.Millisecond
	action := startNativeImporter(t, importer, "i1")
	executor := &httputils.PollingExecutor{Timeout: time.Second, PollingInterval: 200 * time.Millisecond, PollingAction: action}
	runNativeWithin(t, "the polling", func() {
		_, err := executor.Execute()
		assert.Error(t, err)
	})
}

// A start request that is accepted and never answered times out, and is retried like any other transport error
func TestNativeImporterStartRequestTimesOut(t *testing.T) {
	var release <-chan struct{}
	importer, _, mock := newNativeImporterWithMock(t, func(index int, w http.ResponseWriter, r *http.Request) {
		if index == 0 {
			hangNativeRequest(r, release)
			return
		}
		respondNative(w, http.StatusAccepted, `{"id":"after-timeout"}`)
	})
	release = releaseHangingOnCleanup(t)
	importer.startBaseTimeout = 200 * time.Millisecond
	runNativeWithin(t, "start()", func() {
		ref, err := importer.start(bytes.NewBufferString("zip"))
		assert.NoError(t, err)
		assert.Equal(t, "after-timeout", ref)
	})
	assert.Len(t, mock.recorded(), 2)
}

// A start that is never answered gives up after the retries
func TestNativeImporterStartNeverAnsweredGivesUp(t *testing.T) {
	var release <-chan struct{}
	importer, _, mock := newNativeImporterWithMock(t, func(_ int, _ http.ResponseWriter, r *http.Request) {
		hangNativeRequest(r, release)
	})
	release = releaseHangingOnCleanup(t)
	importer.startBaseTimeout = 100 * time.Millisecond
	runNativeWithin(t, "start()", func() {
		ref, err := importer.start(bytes.NewBufferString("zip"))
		assert.Error(t, err)
		assert.Empty(t, ref)
	})
	assert.Len(t, mock.recorded(), importStartRetries+1)
}

// The upload of a big ZIP must get more time than the base: the limit grows with the size
func TestNativeImporterStartTimeoutGrowsWithZipSize(t *testing.T) {
	cmd := createTransferConfigCommand(t, &config.ServerDetails{Url: "dummy-url"}, &config.ServerDetails{Url: "dummy-url"})
	importer := newNativeImporter(cmd)
	assert.Equal(t, nativeStartBaseTimeout, importer.startTimeout(0))
	assert.Equal(t, nativeStartBaseTimeout+time.Second, importer.startTimeout(nativeStartMinUploadBytesPerSec))
	// 100 MiB at the minimal upload speed
	hundredMiB := 100 * 1024 * 1024
	expected := nativeStartBaseTimeout + time.Duration(hundredMiB/nativeStartMinUploadBytesPerSec)*time.Second
	assert.Equal(t, expected, importer.startTimeout(hundredMiB))
	assert.Greater(t, importer.startTimeout(hundredMiB), importer.startTimeout(1024))

	// The base is a field, so that tests can shorten it
	importer.startBaseTimeout = time.Millisecond
	assert.Equal(t, time.Millisecond, importer.startTimeout(0))
}

// The native API answers 403 with no body (the reason phrase only, which HTTP/2 drops) when the target is not SaaS, config transfer
// is disabled, the token lacks the required scope, or the user is not an admin. The error says what the native API needs, and
// points to the plugin method. There is no automatic fallback to the plugin.
func TestNativeImporterStartForbiddenHintsTheRequirements(t *testing.T) {
	importer, cmd, mock := newNativeImporterWithMock(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
		respondNative(w, http.StatusForbidden, "")
	})
	cmd.importer = importer

	err := cmd.importToTargetArtifactory(bytes.NewBufferString("zip"))
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "403", "the server response is kept")
		assert.Contains(t, err.Error(), "JFrog SaaS")
		assert.Contains(t, err.Error(), "MyJFrog")
		assert.Contains(t, err.Error(), "admin")
		assert.Contains(t, err.Error(), "system:config-transfer:x")
		assert.Contains(t, err.Error(), "system import")
		assert.Contains(t, err.Error(), "--config-transfer-method=plugin")
	}
	requests := mock.recorded()
	if assert.Len(t, requests, 1, "not retried, not polled, and no fallback to the plugin") {
		assert.Equal(t, nativeImportPath, requests[0].uri)
	}
}

func TestNativeImporterStartOtherFailuresHaveNoForbiddenHint(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusUnauthorized, http.StatusNotFound, http.StatusLocked} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			importer, _, _ := newNativeImporterWithMock(t, func(_ int, w http.ResponseWriter, _ *http.Request) {
				respondNative(w, status, "")
			})
			_, err := importer.start(bytes.NewBufferString("zip"))
			if assert.Error(t, err) {
				assert.NotContains(t, err.Error(), "--config-transfer-method=plugin")
			}
		})
	}
}
