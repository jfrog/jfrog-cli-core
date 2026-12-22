package transfer

import (
	"testing"
	"time"

	"github.com/jfrog/jfrog-cli-core/v2/artifactory/utils"
	"github.com/stretchr/testify/assert"
)

func TestBuildTransferSettings(t *testing.T) {
	testCases := []struct {
		name        string
		current     *utils.TransferSettings
		threads     string
		timeout     string
		retries     string
		expected    *utils.TransferSettings
		expectedErr string
	}{
		{
			name:     "all values changed",
			current:  &utils.TransferSettings{ThreadsNumber: 8},
			threads:  "12",
			timeout:  "15",
			retries:  "40",
			expected: &utils.TransferSettings{ThreadsNumber: 12, AqlTimeoutMinutes: 15, AqlRetries: 40},
		},
		{
			name:     "only the timeout changed keeps threads and retries",
			current:  &utils.TransferSettings{ThreadsNumber: 12, AqlTimeoutMinutes: 3, AqlRetries: 40},
			threads:  "12",
			timeout:  "20",
			retries:  "40",
			expected: &utils.TransferSettings{ThreadsNumber: 12, AqlTimeoutMinutes: 20, AqlRetries: 40},
		},
		{
			name:     "defaults accepted with nothing saved before leave the AQL settings unset",
			current:  nil,
			threads:  "8",
			timeout:  "1",
			retries:  "600",
			expected: &utils.TransferSettings{ThreadsNumber: 8},
		},
		{
			name:     "a value equal to the default overrides a saved value",
			current:  &utils.TransferSettings{ThreadsNumber: 8, AqlTimeoutMinutes: 15, AqlRetries: 40},
			threads:  "8",
			timeout:  "1",
			retries:  "600",
			expected: &utils.TransferSettings{ThreadsNumber: 8},
		},
		{
			name:        "timeout above the limit is rejected",
			current:     nil,
			threads:     "8",
			timeout:     "121",
			retries:     "600",
			expectedErr: "between 1 and 120",
		},
		{
			name:        "timeout below the limit is rejected",
			current:     nil,
			threads:     "8",
			timeout:     "0",
			retries:     "600",
			expectedErr: "between 1 and 120",
		},
		{
			name:        "timeout that is not a number is rejected",
			current:     nil,
			threads:     "8",
			timeout:     "ten",
			retries:     "600",
			expectedErr: "between 1 and 120",
		},
		{
			name:        "retries above the limit are rejected",
			current:     nil,
			threads:     "8",
			timeout:     "5",
			retries:     "1001",
			expectedErr: "between 1 and 1000",
		},
		{
			name:        "retries below the limit are rejected",
			current:     nil,
			threads:     "8",
			timeout:     "5",
			retries:     "0",
			expectedErr: "between 1 and 1000",
		},
		{
			name:        "invalid threads are still rejected",
			current:     nil,
			threads:     "0",
			timeout:     "5",
			retries:     "10",
			expectedErr: "between 1 and 1024",
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			settings, err := buildTransferSettings(testCase.current, testCase.threads, testCase.timeout, testCase.retries)
			if testCase.expectedErr != "" {
				assert.ErrorContains(t, err, testCase.expectedErr)
				assert.Nil(t, settings)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, testCase.expected, settings)
		})
	}
}

func TestAqlWorstCaseMessage(t *testing.T) {
	// 601 attempts of 1 minute, plus 600 waits of 5 seconds.
	assert.Equal(t, "Note - a failing AQL request is given up after about 10h51m0s (up to 601 attempts of up to 1m0s each, 5 seconds apart).",
		aqlWorstCaseMessage(time.Minute, 600))
	// 2 attempts of 5 minutes, plus one wait of 5 seconds.
	assert.Equal(t, "Note - a failing AQL request is given up after about 10m5s (up to 2 attempts of up to 5m0s each, 5 seconds apart).",
		aqlWorstCaseMessage(5*time.Minute, 1))
}
