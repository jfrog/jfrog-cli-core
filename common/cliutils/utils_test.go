package cliutils

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jfrog/jfrog-cli-core/v2/common/commands"
	testUtils "github.com/jfrog/jfrog-cli-core/v2/utils/tests"

	"github.com/jfrog/jfrog-cli-core/v2/utils/config"
	"github.com/jfrog/jfrog-cli-core/v2/utils/coreutils"
	clientLog "github.com/jfrog/jfrog-client-go/utils/log"
	"github.com/stretchr/testify/assert"
)

func TestReadJFrogApplicationKeyFromConfigOrEnv(t *testing.T) {
	configFilePath := filepath.Join(JfConfigDirName, JfConfigFileName)

	// Test cases
	tests := []struct {
		name           string
		configContent  string
		envValue       string
		expectedResult string
	}{
		{
			name:           "Application key in config file",
			configContent:  "application:\n  key: configKey",
			envValue:       "",
			expectedResult: "configKey",
		},
		{
			name:           "Application key in environment variable",
			configContent:  "",
			envValue:       "envKey",
			expectedResult: "envKey",
		},
		{
			name:           "Application key in both config file and environment variable",
			configContent:  "application:\n  key: configKey",
			envValue:       "envKey",
			expectedResult: "envKey",
		},
		{
			name:           "No application key in config file or environment variable",
			configContent:  "",
			envValue:       "",
			expectedResult: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup temp dir for each test
			testDirPath, err := filepath.Abs(filepath.Join("../", "tests", "applicationConfigTestDir"))
			assert.NoError(t, err)
			_, cleanUp := testUtils.CreateTestWorkspace(t, testDirPath)

			// Write config content to file
			if tt.configContent != "" {
				err = os.WriteFile(configFilePath, []byte(tt.configContent), 0644)
				assert.NoError(t, err)
			}

			// Set environment variable
			if tt.envValue != "" {
				assert.NoError(t, os.Setenv(coreutils.ApplicationKey, tt.envValue))
			} else {
				assert.NoError(t, os.Unsetenv(coreutils.ApplicationKey))
			}

			// Call the function
			result := ReadJFrogApplicationKeyFromConfigOrEnv()

			// Assert the result
			assert.Equal(t, tt.expectedResult, result)
			// delete temp folder
			cleanUp()
		})
	}
}

func TestShouldOfferConfig_AgentSkipsPrompt(t *testing.T) {
	tests := []struct {
		name      string
		ciEnv     string
		agentEnv  string // CLAUDE_CODE_CHILD_SESSION to simulate an agent
		wantOffer bool
		wantErr   bool
	}{
		{
			name:      "agent env set — no prompt",
			agentEnv:  "1",
			wantOffer: false,
		},
		{
			name:      "CI=true — no prompt",
			ciEnv:     "true",
			wantOffer: false,
		},
		{
			name:      "CI=true and agent set — no prompt",
			ciEnv:     "true",
			agentEnv:  "1",
			wantOffer: false,
		},
		{
			name:      "neither CI nor agent — would prompt (AskYesNo returns false on non-TTY)",
			wantOffer: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Ensure no server config exists for the duration of this subtest.
			_, cleanUp := testUtils.CreateTestWorkspace(t, t.TempDir())
			defer cleanUp()

			// Reset the memoized execution context so our env var changes take effect.
			commands.ResetExecutionContextForTest()
			defer commands.ResetExecutionContextForTest()

			if tt.ciEnv != "" {
				assert.NoError(t, os.Setenv(coreutils.CI, tt.ciEnv))
				defer func() { _ = os.Unsetenv(coreutils.CI) }()
			} else {
				_ = os.Unsetenv(coreutils.CI)
			}

			if tt.agentEnv != "" {
				assert.NoError(t, os.Setenv("CLAUDE_CODE_CHILD_SESSION", tt.agentEnv))
				defer func() { _ = os.Unsetenv("CLAUDE_CODE_CHILD_SESSION") }()
			} else {
				_ = os.Unsetenv("CLAUDE_CODE_CHILD_SESSION")
			}

			offer, err := ShouldOfferConfig()
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.wantOffer, offer)
		})
	}
}

func TestCreateServerDetailsWithConfigOfferChecksPasswordFlag(t *testing.T) {
	// Do not offer to configure a server: no prompt in tests.
	t.Setenv(coreutils.CI, "true")
	referenceToken := testUtils.DummyReferenceToken()
	testCases := []struct {
		name       string
		serverId   string
		password   string
		expectWarn bool
	}{
		{name: "password", serverId: "flags-password", password: "password", expectWarn: true},
		{name: "reference token", serverId: "flags-reference-token", password: referenceToken, expectWarn: false},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			serverId := testUtils.UniqueServerId(testCase.serverId)
			stdout, stderr, previousLog := testUtils.RedirectLogOutputToBuffer()
			defer clientLog.SetLogger(previousLog)
			details, err := CreateServerDetailsWithConfigOffer(func() (*config.ServerDetails, error) {
				return &config.ServerDetails{ServerId: serverId, Url: "https://acme.jfrog.io/", User: "admin", Password: testCase.password}, nil
			}, false)
			assert.NoError(t, err)
			// Under the warn policy, the flags are used as given.
			assert.Equal(t, testCase.password, details.Password)
			// The warning is a log line: it goes to stderr and never to the command output.
			assert.NotContains(t, stdout.String(), "--password accepts only a reference token")
			if testCase.expectWarn {
				assert.Contains(t, stderr.String(), "Server ID '"+serverId+"': --password accepts only a reference token.")
			} else {
				assert.NotContains(t, stderr.String(), "--password accepts only a reference token")
			}
		})
	}
}
