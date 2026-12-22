package transferfiles

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	artifactoryutils "github.com/jfrog/jfrog-cli-core/v2/artifactory/utils"
	"github.com/jfrog/jfrog-cli-core/v2/utils/tests"
	"github.com/jfrog/jfrog-client-go/utils/log"
	clientutilstests "github.com/jfrog/jfrog-client-go/utils/tests"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Clears the configured AQL limits before and after a test, so tests do not affect each other.
func resetAqlLimits(t *testing.T) {
	reset := func() {
		configuredAqlLimits.Store(nil)
		warnedInvalidAqlSettings.Clear()
	}
	reset()
	t.Cleanup(reset)
}

// The thread counts are package-level state that other tests depend on, so a test that changes them restores them.
func restoreThreads(t *testing.T) {
	builderThreads, uploaderThreads := curChunkBuilderThreads, GetChunkUploaderThreads()
	t.Cleanup(func() {
		curChunkBuilderThreads = builderThreads
		setChunkUploaderThreads(uploaderThreads)
	})
}

func TestGetAqlLimits_defaultsWhenNothingIsConfigured(t *testing.T) {
	resetAqlLimits(t)

	timeout, aqlRetries := getAqlLimits()
	assert.Equal(t, time.Minute, timeout)
	assert.Equal(t, retries, aqlRetries)
}

func TestSetAqlLimits(t *testing.T) {
	resetAqlLimits(t)

	setAqlLimits(15*time.Minute, 40)
	timeout, aqlRetries := getAqlLimits()
	assert.Equal(t, 15*time.Minute, timeout)
	assert.Equal(t, 40, aqlRetries)
}

func TestRefreshAqlLimits(t *testing.T) {
	previousLog := clientutilstests.RedirectLogOutputToNil()
	defer log.SetLogger(previousLog)

	testCases := []struct {
		name            string
		settings        *artifactoryutils.TransferSettings
		expectedTimeout time.Duration
		expectedRetries int
	}{
		{"nil settings give the defaults", nil, time.Minute, retries},
		{"unset values give the defaults", &artifactoryutils.TransferSettings{ThreadsNumber: 3}, time.Minute, retries},
		{"configured values are applied", &artifactoryutils.TransferSettings{AqlTimeoutMinutes: 15, AqlRetries: 40}, 15 * time.Minute, 40},
		{"invalid values give the defaults", &artifactoryutils.TransferSettings{AqlTimeoutMinutes: 500, AqlRetries: -2}, time.Minute, retries},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			resetAqlLimits(t)
			// Start from non-default values, to see that a refresh replaces them.
			setAqlLimits(90*time.Minute, 999)

			refreshAqlLimits(testCase.settings)

			timeout, aqlRetries := getAqlLimits()
			assert.Equal(t, testCase.expectedTimeout, timeout)
			assert.Equal(t, testCase.expectedRetries, aqlRetries)
		})
	}
}

func TestCreateAqlServiceManager_usesConfiguredLimits(t *testing.T) {
	resetAqlLimits(t)
	details := newTestTargetServerDetails("http://127.0.0.1:1")

	manager, err := createAqlServiceManager(context.Background(), details)
	require.NoError(t, err)
	assert.Equal(t, retries, manager.GetConfig().GetHttpRetries())
	assert.Equal(t, time.Minute, manager.GetConfig().GetOverallRequestTimeout())

	setAqlLimits(7*time.Minute, 11)
	manager, err = createAqlServiceManager(context.Background(), details)
	require.NoError(t, err)
	assert.Equal(t, 11, manager.GetConfig().GetHttpRetries())
	assert.Equal(t, 7*time.Minute, manager.GetConfig().GetOverallRequestTimeout())

	// The target and the other source calls keep their own limits.
	sharedManager, err := createTransferServiceManager(context.Background(), details, nil)
	require.NoError(t, err)
	assert.Equal(t, retries, sharedManager.GetConfig().GetHttpRetries())
	assert.Equal(t, time.Minute, sharedManager.GetConfig().GetOverallRequestTimeout())
}

func TestRunAql_usesConfiguredTimeout(t *testing.T) {
	const serverDelay = 500 * time.Millisecond
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(serverDelay)
		_, err := w.Write([]byte(`{"results":[{"repo":"repo","path":"a","name":"b.txt","type":"file","size":1}],"range":{"start_pos":0,"end_pos":1,"total":1}}`))
		assert.NoError(t, err)
	}))
	defer server.Close()
	details := newTestTargetServerDetails(server.URL)
	previousLog := clientutilstests.RedirectLogOutputToNil()
	defer log.SetLogger(previousLog)

	// A timeout shorter than the server's answer time fails. No retries, so the test does not wait between attempts.
	resetAqlLimits(t)
	setAqlLimits(100*time.Millisecond, 0)
	_, err := runAql(context.Background(), details, "items.find({})")
	assert.ErrorContains(t, err, "Client.Timeout")

	// A timeout longer than the server's answer time succeeds.
	setAqlLimits(10*time.Second, 0)
	result, err := runAql(context.Background(), details, "items.find({})")
	require.NoError(t, err)
	require.Len(t, result.Results, 1)
	assert.Equal(t, "b.txt", result.Results[0].Name)
}

func TestUpdateThreadsWithState_refreshesAqlLimits(t *testing.T) {
	cleanUpJfrogHome, err := tests.SetJfrogHome()
	require.NoError(t, err)
	defer cleanUpJfrogHome()
	resetAqlLimits(t)
	restoreThreads(t)
	previousLog := clientutilstests.RedirectLogOutputToNil()
	defer log.SetLogger(previousLog)

	require.NoError(t, artifactoryutils.SaveTransferSettings(&artifactoryutils.TransferSettings{ThreadsNumber: 4, AqlTimeoutMinutes: 15, AqlRetries: 40}))
	require.NoError(t, updateThreadsWithState(nil, false, nil))
	timeout, aqlRetries := getAqlLimits()
	assert.Equal(t, 15*time.Minute, timeout)
	assert.Equal(t, 40, aqlRetries)

	// A value changed while the transfer runs is picked up by the next poll.
	require.NoError(t, artifactoryutils.SaveTransferSettings(&artifactoryutils.TransferSettings{ThreadsNumber: 4, AqlTimeoutMinutes: 30, AqlRetries: 40}))
	require.NoError(t, updateThreadsWithState(nil, false, nil))
	timeout, _ = getAqlLimits()
	assert.Equal(t, 30*time.Minute, timeout)
}

func TestInitCurThreads_loadsAqlLimits(t *testing.T) {
	cleanUpJfrogHome, err := tests.SetJfrogHome()
	require.NoError(t, err)
	defer cleanUpJfrogHome()
	resetAqlLimits(t)
	restoreThreads(t)
	previousLog := clientutilstests.RedirectLogOutputToNil()
	defer log.SetLogger(previousLog)

	// Nothing saved: the defaults apply.
	require.NoError(t, (&TransferFilesCommand{}).initCurThreads(false))
	timeout, aqlRetries := getAqlLimits()
	assert.Equal(t, time.Minute, timeout)
	assert.Equal(t, retries, aqlRetries)

	require.NoError(t, artifactoryutils.SaveTransferSettings(&artifactoryutils.TransferSettings{ThreadsNumber: 4, AqlTimeoutMinutes: 20, AqlRetries: 5}))
	require.NoError(t, (&TransferFilesCommand{}).initCurThreads(false))
	timeout, aqlRetries = getAqlLimits()
	assert.Equal(t, 20*time.Minute, timeout)
	assert.Equal(t, 5, aqlRetries)
}

func TestGetDirectoryContentAql_errorNamesTheFolder(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
	}))
	defer server.Close()
	previousLog := clientutilstests.RedirectLogOutputToNil()
	defer log.SetLogger(previousLog)
	resetAqlLimits(t)
	setAqlLimits(50*time.Millisecond, 0)

	phase := &fullTransferPhase{phaseBase: phaseBase{context: context.Background(), repoKey: "my-repo", srcRtDetails: newTestTargetServerDetails(server.URL)}}
	_, _, err := phase.getDirectoryContentAql("org/lib", 0)

	require.Error(t, err)
	assert.ErrorContains(t, err, "my-repo/org/lib")
	assert.ErrorContains(t, err, "Client.Timeout")
}

func TestAqlLimitsMessage(t *testing.T) {
	resetAqlLimits(t)
	assert.Equal(t, "AQL requests to the source Artifactory use a timeout of 1m0s and a maximum of 600 retries.", aqlLimitsMessage())

	setAqlLimits(15*time.Minute, 40)
	assert.Equal(t, "AQL requests to the source Artifactory use a timeout of 15m0s and a maximum of 40 retries.", aqlLimitsMessage())
}

func TestGetPatternMatchingFiles_errorNamesTheRepository(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
	}))
	defer server.Close()
	previousLog := clientutilstests.RedirectLogOutputToNil()
	defer log.SetLogger(previousLog)
	resetAqlLimits(t)
	setAqlLimits(50*time.Millisecond, 0)

	phase := &fullTransferPhase{phaseBase: phaseBase{context: context.Background(), repoKey: "my-repo", srcRtDetails: newTestTargetServerDetails(server.URL), includeFilesPatterns: []string{"org/*"}}}
	_, _, err := phase.getPatternMatchingFiles(0)

	require.Error(t, err)
	assert.ErrorContains(t, err, "my-repo")
	assert.ErrorContains(t, err, "Client.Timeout")
}

func TestThreadsFromSettingsWithOnlyAqlValues(t *testing.T) {
	cleanUpJfrogHome, err := tests.SetJfrogHome()
	require.NoError(t, err)
	defer cleanUpJfrogHome()
	resetAqlLimits(t)
	restoreThreads(t)
	previousLog := clientutilstests.RedirectLogOutputToNil()
	defer log.SetLogger(previousLog)

	// The settings file has no thread count, as when a script writes only the AQL values.
	require.NoError(t, artifactoryutils.SaveTransferSettings(&artifactoryutils.TransferSettings{AqlTimeoutMinutes: 5}))

	require.NoError(t, (&TransferFilesCommand{}).initCurThreads(false))
	assert.Equal(t, artifactoryutils.DefaultThreads, GetChunkUploaderThreads())
	assert.Equal(t, artifactoryutils.DefaultThreads, GetChunkBuilderThreads())

	setChunkUploaderThreads(3)
	require.NoError(t, updateThreadsWithState(nil, false, nil))
	assert.Equal(t, artifactoryutils.DefaultThreads, GetChunkUploaderThreads())
}

func newSlowAqlDiffPhase(t *testing.T, packageType string) *filesDiffPhase {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
	}))
	t.Cleanup(server.Close)
	resetAqlLimits(t)
	setAqlLimits(50*time.Millisecond, 0)
	return &filesDiffPhase{phaseBase: phaseBase{context: context.Background(), repoKey: "my-repo", packageType: packageType, srcRtDetails: newTestTargetServerDetails(server.URL)}}
}

func TestGetTimeFrameFilesDiff_errorNamesTheRepository(t *testing.T) {
	previousLog := clientutilstests.RedirectLogOutputToNil()
	defer log.SetLogger(previousLog)

	for _, packageType := range []string{"generic", docker} {
		t.Run(packageType, func(t *testing.T) {
			phase := newSlowAqlDiffPhase(t, packageType)
			_, _, err := phase.getTimeFrameFilesDiff("2026-01-01T00:00:00.000Z", "2026-01-02T00:00:00.000Z", 0)
			require.Error(t, err)
			assert.ErrorContains(t, err, "my-repo")
			assert.ErrorContains(t, err, "2026-01-01T00:00:00.000Z")
			assert.ErrorContains(t, err, "Client.Timeout")
		})
	}
}
