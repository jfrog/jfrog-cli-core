package utils

import (
	"testing"
	"time"

	"github.com/jfrog/jfrog-cli-core/v2/utils/tests"
	"github.com/stretchr/testify/assert"
)

func TestNoConfig(t *testing.T) {
	// Set testing environment
	cleanUpJfrogHome, err := tests.SetJfrogHome()
	assert.NoError(t, err)
	defer cleanUpJfrogHome()

	// Load transfer settings and make sure nil is returned
	settings, err := LoadTransferSettings()
	assert.NoError(t, err)
	assert.Nil(t, settings)
}

func TestSaveAndLoad(t *testing.T) {
	// Set testing environment
	cleanUpJfrogHome, err := tests.SetJfrogHome()
	assert.NoError(t, err)
	defer cleanUpJfrogHome()

	// Save transfer settings with 10 threads
	conf := &TransferSettings{ThreadsNumber: 10}
	assert.NoError(t, SaveTransferSettings(conf))

	// Load transfer settings and make sure the number of threads is 10
	settings, err := LoadTransferSettings()
	assert.NoError(t, err)
	assert.Equal(t, 10, settings.ThreadsNumber)
}

func TestAqlLimits(t *testing.T) {
	testCases := []struct {
		name            string
		settings        *TransferSettings
		expectedTimeout time.Duration
		expectedRetries int
		expectedInvalid int
	}{
		{"nil settings use the defaults", nil, time.Minute, 600, 0},
		{"unset fields use the defaults", &TransferSettings{ThreadsNumber: 4}, time.Minute, 600, 0},
		{"configured values are used", &TransferSettings{AqlTimeoutMinutes: 15, AqlRetries: 40}, 15 * time.Minute, 40, 0},
		{"lower bounds are accepted", &TransferSettings{AqlTimeoutMinutes: MinAqlTimeoutMinutes, AqlRetries: MinAqlRetries}, time.Duration(MinAqlTimeoutMinutes) * time.Minute, MinAqlRetries, 0},
		{"upper bounds are accepted", &TransferSettings{AqlTimeoutMinutes: MaxAqlTimeoutMinutes, AqlRetries: MaxAqlRetries}, time.Duration(MaxAqlTimeoutMinutes) * time.Minute, MaxAqlRetries, 0},
		{"negative values fall back to the defaults", &TransferSettings{AqlTimeoutMinutes: -3, AqlRetries: -1}, time.Minute, 600, 2},
		{"too large timeout falls back to the default", &TransferSettings{AqlTimeoutMinutes: MaxAqlTimeoutMinutes + 1, AqlRetries: 7}, time.Minute, 7, 1},
		{"too large retries fall back to the default", &TransferSettings{AqlTimeoutMinutes: 5, AqlRetries: MaxAqlRetries + 1}, 5 * time.Minute, 600, 1},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			timeout, retries, invalid := testCase.settings.AqlLimits()
			assert.Equal(t, testCase.expectedTimeout, timeout)
			assert.Equal(t, testCase.expectedRetries, retries)
			assert.Len(t, invalid, testCase.expectedInvalid)
		})
	}
}

func TestSaveAndLoadAqlLimits(t *testing.T) {
	cleanUpJfrogHome, err := tests.SetJfrogHome()
	assert.NoError(t, err)
	defer cleanUpJfrogHome()

	assert.NoError(t, SaveTransferSettings(&TransferSettings{ThreadsNumber: 10, AqlTimeoutMinutes: 15, AqlRetries: 40}))

	settings, err := LoadTransferSettings()
	assert.NoError(t, err)
	assert.Equal(t, 10, settings.ThreadsNumber)
	assert.Equal(t, 15, settings.AqlTimeoutMinutes)
	assert.Equal(t, 40, settings.AqlRetries)
}

// A settings file that holds only the AQL values has no thread count. It must not reduce the transfer to one thread.
func TestCalcNumberOfThreads_unsetThreadsUseTheDefault(t *testing.T) {
	for _, threads := range []int{0, -3} {
		settings := &TransferSettings{ThreadsNumber: threads, AqlTimeoutMinutes: 5}
		builderThreads, uploaderThreads := settings.CalcNumberOfThreads(false)
		assert.Equal(t, DefaultThreads, builderThreads)
		assert.Equal(t, DefaultThreads, uploaderThreads)
	}
}
