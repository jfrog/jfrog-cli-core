package commands

import (
	"encoding/json"
	"github.com/jfrog/jfrog-cli-core/v2/general/token"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"

	"github.com/jfrog/jfrog-cli-core/v2/common/tests"
	utilsTests "github.com/jfrog/jfrog-cli-core/v2/utils/tests"
	"github.com/jfrog/jfrog-client-go/utils/io/fileutils"

	"github.com/jfrog/jfrog-cli-core/v2/utils/config"
	"github.com/jfrog/jfrog-cli-core/v2/utils/coreutils"
	"github.com/jfrog/jfrog-cli-core/v2/utils/log"
	clientLog "github.com/jfrog/jfrog-client-go/utils/log"
	"github.com/stretchr/testify/assert"
)

const (
	testServerId = "test"
	//#nosec G101 - Dummy token for tests.
	// jfrog-ignore - not a real token
	acmeConfigToken = "eyJ2ZXJzaW9uIjoyLCJ1cmwiOiJodHRwczovL2FjbWUuamZyb2cuaW8vIiwiYXJ0aWZhY3RvcnlVcmwiOiJodHRwczovL2FjbWUuamZyb2cuaW8vYXJ0aWZhY3RvcnkvIiwiZGlzdHJpYnV0aW9uVXJsIjoiaHR0cHM6Ly9hY21lLmpmcm9nLmlvL2Rpc3RyaWJ1dGlvbi8iLCJ4cmF5VXJsIjoiaHR0cHM6Ly9hY21lLmpmcm9nLmlvL3hyYXkvIiwibWlzc2lvbkNvbnRyb2xVcmwiOiJodHRwczovL2FjbWUuamZyb2cuaW8vbWMvIiwicGlwZWxpbmVzVXJsIjoiaHR0cHM6Ly9hY21lLmpmcm9nLmlvL3BpcGVsaW5lcy8iLCJ1c2VyIjoiYWRtaW4iLCJwYXNzd29yZCI6InBhc3N3b3JkIiwidG9rZW5SZWZyZXNoSW50ZXJ2YWwiOjYwLCJzZXJ2ZXJJZCI6ImFjbWUifQ=="
)

func init() {
	log.SetDefaultLogger()
}

func TestBasicAuth(t *testing.T) {
	inputDetails := tests.CreateTestServerDetails()
	inputDetails.User = "admin"
	inputDetails.Password = "password"
	configAndTest(t, inputDetails, false)

	// Interactive mode stops on a password (TestInteractiveConfigStopsOnPassword), so it uses a reference token.
	inputDetails.Password = testReferenceToken
	configAndTest(t, inputDetails, true)
}

func TestUsernameSavedLowercase(t *testing.T) {
	inputDetails := tests.CreateTestServerDetails()
	inputDetails.User = "ADMIN"
	inputDetails.Password = "password"

	outputConfig, err := configAndGetTestServer(t, inputDetails, false, false)
	assert.NoError(t, err)
	assert.Equal(t, outputConfig.User, "admin", "The config command is supposed to save username as lowercase")
}

func TestDefaultServerId(t *testing.T) {
	inputDetails := tests.CreateTestServerDetails()
	inputDetails.User = "admin"
	// Interactive mode stops on a password, so the test uses a reference token.
	inputDetails.Password = testReferenceToken
	// Remove server ID to verify the default one will be applied in non-interactive execution.
	inputDetails.ServerId = ""

	doConfig(t, "", inputDetails, false, true, false)
	outputConfig, err := GetConfig(config.DefaultServerId, false)
	assert.NoError(t, err)
	assert.Equal(t, config.DefaultServerId, outputConfig.ServerId)
	assert.NoError(t, NewConfigCommand(Delete, config.DefaultServerId).Run())
}

func TestArtifactorySshKey(t *testing.T) {
	inputDetails := tests.CreateTestServerDetails()
	inputDetails.SshKeyPath = "/tmp/sshKey"
	inputDetails.SshPassphrase = "123456"
	inputDetails.ArtifactoryUrl = "ssh://localhost:1339/"

	configAndTest(t, inputDetails, false)
	configAndTest(t, inputDetails, true)
}

func TestAccessToken(t *testing.T) {
	inputDetails := tests.CreateTestServerDetails()
	inputDetails.AccessToken = "accessToken"

	configAndTest(t, inputDetails, false)
	configAndTest(t, inputDetails, true)
}

func TestAccessTokenWithUsername(t *testing.T) {
	inputDetails := tests.CreateTestServerDetails()
	inputDetails.AccessToken = "accessToken"
	inputDetails.User = "ADMIN"

	configAndTest(t, inputDetails, false)
	configAndTest(t, inputDetails, true)
}

func TestApiKeyInAccessToken(t *testing.T) {
	inputDetails := tests.CreateTestServerDetails()
	apiKey := "AKCp8" + "fsafsadfkljaodjpioqwu4-32742398ujklwertjp89347583jtklsdfmgklsdjuftp397859jsdklfnsljgflkdsjlgjld"
	inputDetails.AccessToken = apiKey

	// Should throw error if access token is API key and no username
	configCmd := NewConfigCommand(AddOrEdit, testServerId).SetDetails(inputDetails).SetUseBasicAuthOnly(true).SetInteractive(false)
	configCmd.disablePrompts = true
	assert.ErrorContains(t, configCmd.Run(), "the provided Access Token is an API key")

	// Should work without error if access token is API key but username exists
	inputDetails.User = "ADMIN"
	configCmd.SetDetails(inputDetails)
	assert.NoError(t, configCmd.Run())
}

func TestMTLS(t *testing.T) {
	inputDetails := tests.CreateTestServerDetails()
	inputDetails.ClientCertPath = "test/cert/path"
	inputDetails.ClientCertKeyPath = "test/cert/key/path"

	configAndTest(t, inputDetails, false)
	configAndTest(t, inputDetails, true)
}

func TestArtifactoryRefreshToken(t *testing.T) {
	// Import after tokens were generated.
	inputDetails := tests.CreateTestServerDetails()
	inputDetails.User = "admin"
	// Interactive mode stops on a password, so the test uses a reference token.
	inputDetails.Password = testReferenceToken
	inputDetails.AccessToken = "accessToken"
	inputDetails.ArtifactoryRefreshToken = "refreshToken"

	configAndTest(t, inputDetails, false)
	configAndTest(t, inputDetails, true)

	// Import before tokens were generated.
	inputDetails.AccessToken = ""
	inputDetails.ArtifactoryRefreshToken = ""
	configAndTest(t, inputDetails, false)
	configAndTest(t, inputDetails, true)
}

func TestEmptyCredentials(t *testing.T) {
	configAndTest(t, tests.CreateTestServerDetails(), false)
}

func TestUrls(t *testing.T) {
	t.Run("non-interactive", func(t *testing.T) { testUrls(t, false) })
	t.Run("interactive", func(t *testing.T) { testUrls(t, true) })
}

func testUrls(t *testing.T, interactive bool) {
	inputDetails := config.ServerDetails{
		// Interactive mode stops on a password, so the test uses a reference token.
		Url: "http://localhost:8080", User: "admin", Password: testReferenceToken,
		ServerId: testServerId, ClientCertPath: "test/cert/path", ClientCertKeyPath: "test/cert/key/path",
		IsDefault: false}

	outputConfig, err := configAndGetTestServer(t, &inputDetails, false, interactive)
	assert.NoError(t, err)

	assert.Equal(t, "http://localhost:8080/", outputConfig.GetUrl())
	assert.Equal(t, "http://localhost:8080/artifactory/", outputConfig.GetArtifactoryUrl())
	assert.Equal(t, "http://localhost:8080/distribution/", outputConfig.GetDistributionUrl())
	assert.Equal(t, "http://localhost:8080/xray/", outputConfig.GetXrayUrl())
	assert.Equal(t, "http://localhost:8080/mc/", outputConfig.GetMissionControlUrl())
	assert.Equal(t, "http://localhost:8080/pipelines/", outputConfig.GetPipelinesUrl())

	inputDetails.ArtifactoryUrl = "http://localhost:8081/artifactory"
	inputDetails.DistributionUrl = "http://localhost:8081/distribution"
	inputDetails.XrayUrl = "http://localhost:8081/xray"
	inputDetails.MissionControlUrl = "http://localhost:8081/mc"
	inputDetails.PipelinesUrl = "http://localhost:8081/pipelines"
	inputDetails.AccessUrl = "http://localhost:8081/access"

	outputConfig, err = configAndGetTestServer(t, &inputDetails, false, interactive)
	assert.NoError(t, err)

	assert.Equal(t, "http://localhost:8080/", outputConfig.GetUrl())
	assert.Equal(t, "http://localhost:8081/artifactory/", outputConfig.GetArtifactoryUrl())
	assert.Equal(t, "http://localhost:8081/distribution/", outputConfig.GetDistributionUrl())
	assert.Equal(t, "http://localhost:8081/xray/", outputConfig.GetXrayUrl())
	assert.Equal(t, "http://localhost:8081/mc/", outputConfig.GetMissionControlUrl())
	assert.Equal(t, "http://localhost:8081/pipelines/", outputConfig.GetPipelinesUrl())
}

func TestBasicAuthOnlyOption(t *testing.T) {
	inputDetails := tests.CreateTestServerDetails()
	inputDetails.User = "admin"
	inputDetails.Password = "password"

	// Verify setting the option disables refreshable tokens.
	outputConfig, err := configAndGetTestServer(t, inputDetails, true, false)
	assert.NoError(t, err)
	assert.Equal(t, coreutils.TokenRefreshDisabled, outputConfig.ArtifactoryTokenRefreshInterval, "expected refreshable token to be disabled")
	assert.NoError(t, NewConfigCommand(Delete, testServerId).Run())

	// Verify setting the option enables refreshable tokens.
	outputConfig, err = configAndGetTestServer(t, inputDetails, false, false)
	assert.NoError(t, err)
	assert.Equal(t, coreutils.TokenRefreshDefaultInterval, outputConfig.ArtifactoryTokenRefreshInterval, "expected refreshable token to be enabled")
	assert.NoError(t, NewConfigCommand(Delete, testServerId).Run())
}

func TestMakeDefaultOption(t *testing.T) {
	cleanUpJfrogHome, err := utilsTests.SetJfrogHome()
	assert.NoError(t, err)
	defer cleanUpJfrogHome()

	originalDefault := tests.CreateTestServerDetails()
	originalDefault.ServerId = "originalDefault"
	originalDefault.IsDefault = false
	newDefault := tests.CreateTestServerDetails()
	newDefault.ServerId = "newDefault"
	newDefault.IsDefault = false

	// Config the first server, and expect it to be default because it is the only server.
	configAndAssertDefault(t, originalDefault, false)
	defer deleteServer(t, originalDefault.ServerId)

	// Config a second server and pass the makeDefault option.
	configAndAssertDefault(t, newDefault, true)
	defer deleteServer(t, newDefault.ServerId)
}

func configAndAssertDefault(t *testing.T, inputDetails *config.ServerDetails, makeDefault bool) {
	outputConfig, err := configAndGetServer(t, inputDetails.ServerId, inputDetails, false, false, makeDefault)
	assert.NoError(t, err)
	assert.Equal(t, inputDetails.ServerId, outputConfig.ServerId)
	assert.True(t, outputConfig.IsDefault)
}

func deleteServer(t *testing.T, serverId string) {
	assert.NoError(t, NewConfigCommand(Delete, serverId).Run())
}

type unsafeUrlTest struct {
	url    string
	isSafe bool
}

var unsafeUrlTestCases = []unsafeUrlTest{
	// Safe URLs
	{"https://acme.jfrog.io", true},
	{"http://127.0.0.1", true},
	{"http://localhost", true},
	{"http://127.0.0.1:8081", true},
	{"http://localhost:8081", true},
	{"ssh://localhost:1339/", true},

	// Unsafe URLs:
	// jfrog-ignore - unsafe url for tests
	{"http://acme.jfrog.io", false},
	// jfrog-ignore - unsafe url for tests
	{"http://acme.jfrog.io:8081", false},
	{"http://localhost-123", false},
}

func TestAssertUrlsSafe(t *testing.T) {
	for _, testCase := range unsafeUrlTestCases {
		t.Run(testCase.url, func(t *testing.T) {
			// Test non-interactive - should pass with a warning message
			inputDetails := &config.ServerDetails{Url: testCase.url, ServerId: testServerId}
			configAndTest(t, inputDetails, false)

			// Test interactive - should fail with an error
			configCmd := NewConfigCommand(AddOrEdit, testServerId).SetDetails(inputDetails).SetInteractive(true)
			configCmd.disablePrompts = true
			err := configCmd.Run()
			if testCase.isSafe {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, "config was aborted due to an insecure HTTP connection")
			}
		})
	}
}

func TestExportEmptyConfig(t *testing.T) {
	cliHome, exist := os.LookupEnv(coreutils.HomeDir)
	defer func() {
		if exist {
			assert.NoError(t, os.Setenv(coreutils.HomeDir, cliHome))
		} else {
			assert.NoError(t, os.Unsetenv(coreutils.HomeDir))
		}
	}()
	tempDirPath, err := fileutils.CreateTempDir()
	assert.NoError(t, err)
	defer func() {
		assert.NoError(t, fileutils.RemoveTempDir(tempDirPath), "Couldn't remove temp dir")
	}()
	assert.NoError(t, os.Setenv(coreutils.HomeDir, tempDirPath))
	assert.Error(t, Export(""))
}

func TestKeyEncryption(t *testing.T) {
	cleanUpJfrogHome, err := utilsTests.SetJfrogHome()
	assert.NoError(t, err)
	defer cleanUpJfrogHome()

	assert.NoError(t, os.Setenv(coreutils.EncryptionKey, "p3aNuTbUtt3rJ3lly&ChEEsEPlEasE!!"))
	defer func() {
		assert.NoError(t, os.Unsetenv(coreutils.EncryptionKey))
	}()
	inputDetails := tests.CreateTestServerDetails()
	inputDetails.User = "admin"
	// Interactive mode stops on a password, so the test uses a reference token.
	inputDetails.Password = testReferenceToken

	configAndTest(t, inputDetails, true)
	configAndTest(t, inputDetails, false)
}

func TestKeyDecryptionError(t *testing.T) {
	cleanUpJfrogHome, err := utilsTests.SetJfrogHome()
	assert.NoError(t, err)
	defer cleanUpJfrogHome()

	assert.NoError(t, os.Setenv(coreutils.EncryptionKey, "p3aNuTbUtt3rJ3lly&ChEEsEPlEasE!!"))
	defer func() {
		assert.NoError(t, os.Unsetenv(coreutils.EncryptionKey))
	}()

	inputDetails := tests.CreateTestServerDetails()
	inputDetails.User = "admin"
	inputDetails.Password = "password"

	// Configure server with JFROG_CLI_ENCRYPTION_KEY set
	configCmd := NewConfigCommand(AddOrEdit, testServerId).SetDetails(inputDetails).SetUseBasicAuthOnly(true).SetInteractive(false)
	configCmd.disablePrompts = true
	assert.NoError(t, configCmd.Run())

	// Get the server details when JFROG_CLI_ENCRYPTION_KEY is not set and expect an error
	assert.NoError(t, os.Unsetenv(coreutils.EncryptionKey))
	_, err = GetConfig(testServerId, false)
	assert.ErrorContains(t, err, "cannot decrypt config")
}

func TestImport(t *testing.T) {
	// Create temp jfrog home
	cleanUpJfrogHome, err := utilsTests.SetJfrogHome()
	assert.NoError(t, err)
	defer cleanUpJfrogHome()

	// Import config token
	assert.NoError(t, Import(acmeConfigToken))
	serverDetails, err := GetConfig("acme", true)
	assert.NoError(t, err)

	// Verify that the configuration was imported correctly
	assert.Equal(t, "https://acme.jfrog.io/", serverDetails.GetUrl())
	assert.Equal(t, "https://acme.jfrog.io/artifactory/", serverDetails.GetArtifactoryUrl())
	assert.Equal(t, "https://acme.jfrog.io/distribution/", serverDetails.GetDistributionUrl())
	assert.Equal(t, "https://acme.jfrog.io/xray/", serverDetails.GetXrayUrl())
	assert.Equal(t, "https://acme.jfrog.io/mc/", serverDetails.GetMissionControlUrl())
	assert.Equal(t, "https://acme.jfrog.io/pipelines/", serverDetails.GetPipelinesUrl())
	assert.Equal(t, "admin", serverDetails.GetUser())
	assert.Equal(t, "password", serverDetails.GetPassword())
}

func TestValidateOidcParams(t *testing.T) {
	testsCases := []struct {
		name        string
		platformUrl string
		oidcParams  *token.OidcParams
		expectError bool
		errContains string
	}{
		{
			name:        "All parameters set",
			platformUrl: "https://my.jfrog.com",
			oidcParams: &token.OidcParams{
				TokenId:      "token123",
				ProviderName: "MyProvider",
			},
			expectError: false,
		},
		{
			name:        "Missing platform URL",
			platformUrl: "",
			oidcParams: &token.OidcParams{
				TokenId:      "token123",
				ProviderName: "MyProvider",
			},
			expectError: true,
			errContains: "--url",
		},
		{
			name:        "Missing OIDC Token ID",
			platformUrl: "https://my.jfrog.com",
			oidcParams: &token.OidcParams{
				TokenId:      "",
				ProviderName: "MyProvider",
			},
			expectError: true,
			errContains: "--oidc-token-id",
		},
		{
			name:        "Missing OIDC Provider Name",
			platformUrl: "https://my.jfrog.com",
			oidcParams: &token.OidcParams{
				TokenId:      "token123",
				ProviderName: "",
			},
			expectError: true,
			errContains: "--oidc-provider",
		},
	}

	for _, tt := range testsCases {
		t.Run(tt.name, func(t *testing.T) {
			err := validateOidcParams(tt.platformUrl, tt.oidcParams)
			if tt.expectError {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.errContains)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func testExportImport(t *testing.T, inputDetails *config.ServerDetails) {
	configToken, err := config.Export(inputDetails)
	assert.NoError(t, err)
	outputDetails, err := config.Import(configToken)
	assert.NoError(t, err)
	assert.Equal(t, configStructToString(t, inputDetails), configStructToString(t, outputDetails), "unexpected configuration was saved to file")
}

func configAndTest(t *testing.T, inputDetails *config.ServerDetails, interactive bool) {
	outputConfig, err := configAndGetTestServer(t, inputDetails, true, interactive)
	assert.NoError(t, err)
	assert.Equal(t, configStructToString(t, inputDetails), configStructToString(t, outputConfig), "unexpected configuration was saved to file")
	assert.NoError(t, NewConfigCommand(Delete, testServerId).Run())
	testExportImport(t, inputDetails)
}

func configAndGetTestServer(t *testing.T, inputDetails *config.ServerDetails, basicAuthOnly, interactive bool) (*config.ServerDetails, error) {
	return configAndGetServer(t, testServerId, inputDetails, basicAuthOnly, interactive, false)
}

func configAndGetServer(t *testing.T, serverId string, inputDetails *config.ServerDetails, basicAuthOnly, interactive, makeDefault bool) (*config.ServerDetails, error) {
	doConfig(t, serverId, inputDetails, basicAuthOnly, interactive, makeDefault)
	return GetConfig(serverId, false)
}

func doConfig(t *testing.T, serverId string, inputDetails *config.ServerDetails, basicAuthOnly, interactive, makeDefault bool) {
	configCmd := NewConfigCommand(AddOrEdit, serverId).SetDetails(inputDetails).SetUseBasicAuthOnly(basicAuthOnly).
		SetInteractive(interactive).SetMakeDefault(makeDefault)
	configCmd.disablePrompts = true
	assert.NoError(t, configCmd.Run())
}

func configStructToString(t *testing.T, artConfig *config.ServerDetails) string {
	artConfig.IsDefault = false
	marshaledStruct, err := json.Marshal(*artConfig) // #nosec G117 -- test helper
	assert.NoError(t, err)
	return string(marshaledStruct)
}

// Username and password stay in the interactive menu: the password is checked by config.EnforcePasswordPolicy,
// the same as --password, so only a reference token is accepted without a warning.
func TestInteractiveAuthMethodsIncludeBasicAuth(t *testing.T) {
	assert.Equal(t, []AuthenticationMethod{AccessToken, WebLogin, BasicAuth, MTLS}, getInteractiveAuthMethods())
}

func TestAccessTokenOptionMentionsReferenceToken(t *testing.T) {
	// Reference tokens used to be entered through the "Username and Password / Reference token" option,
	// which is no longer offered interactively. They are entered through the access token option instead.
	assert.Contains(t, string(AccessToken), "Reference Token")
}

var testReferenceToken = utilsTests.DummyReferenceToken()

const expectedDeprecationWarning = utilsTests.ExpectedDeprecationWarning

func TestConfigWarnsWhenPasswordIsNotReferenceToken(t *testing.T) {
	testCases := []struct {
		name        string
		user        string
		password    string
		accessToken string
		interactive bool
		expectWarn  bool
	}{
		{name: "password", user: "admin", password: "password", expectWarn: true},
		{name: "access token in the password field", user: "admin", password: "eyJ2ZXIiOiIyIn0.eyJzdWIiOiJ1c2VyIn0.c2lnbmF0dXJl", expectWarn: true}, // #nosec G101 -- dummy token for tests.
		{name: "reference token in the password field", user: "admin", password: testReferenceToken, expectWarn: false},
		{name: "reference token in the password field, interactive", user: "admin", password: testReferenceToken, interactive: true, expectWarn: false},
		{name: "access token", accessToken: "accessToken", expectWarn: false},
		{name: "username only", user: "admin", expectWarn: false},
		{name: "no credentials", expectWarn: false},
	}
	for i, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			// The warning is logged once per server ID, so each case uses its own server.
			serverId := utilsTests.UniqueServerId("password-policy-" + strconv.Itoa(i))
			inputDetails := tests.CreateTestServerDetails()
			inputDetails.User = testCase.user
			inputDetails.Password = testCase.password
			inputDetails.AccessToken = testCase.accessToken

			stdout, stderr, previousLog := utilsTests.RedirectLogOutputToBuffer()
			doConfig(t, serverId, inputDetails, false, testCase.interactive, false)
			clientLog.SetLogger(previousLog)
			defer deleteServer(t, serverId)

			// The warning is a log line: it goes to stderr and never to the command output.
			assert.NotContains(t, stdout.String(), expectedDeprecationWarning)
			if testCase.expectWarn {
				assert.Contains(t, stderr.String(), expectedDeprecationWarning)
				assert.Contains(t, stderr.String(), "Server ID '"+serverId+"'", "the warning should name the server")
			} else {
				assert.NotContains(t, stderr.String(), expectedDeprecationWarning)
			}
			// Under the warn policy the server is still saved with the given password.
			savedDetails, err := config.GetSpecificConfigSkipPasswordPolicy(serverId, false, false)
			assert.NoError(t, err)
			assert.Equal(t, testCase.password, savedDetails.Password)
		})
	}
}

// In interactive mode a password stops 'jf config add' before anything is saved or sent to the server.
func TestInteractiveConfigStopsOnPassword(t *testing.T) {
	testCases := []struct {
		name     string
		password string
	}{
		{name: "password", password: "password"},
		{name: "access token in the password field", password: "eyJ2ZXIiOiIyIn0.eyJzdWIiOiJ1c2VyIn0.c2lnbmF0dXJl"}, // #nosec G101 -- dummy token for tests.
	}
	for i, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			serverId := utilsTests.UniqueServerId("interactive-password-" + strconv.Itoa(i))
			inputDetails := tests.CreateTestServerDetails()
			inputDetails.User = "admin"
			inputDetails.Password = testCase.password

			stdout, stderr, previousLog := utilsTests.RedirectLogOutputToBuffer()
			configCmd := NewConfigCommand(AddOrEdit, serverId).SetDetails(inputDetails).SetInteractive(true)
			configCmd.disablePrompts = true
			err := configCmd.Run()
			clientLog.SetLogger(previousLog)

			assert.EqualError(t, err, "Server ID '"+serverId+"': "+utilsTests.ExpectedUnsupportedError)
			assert.NotContains(t, stdout.String()+stderr.String(), expectedDeprecationWarning, "interactive mode stops, it does not warn")
			_, err = config.GetSpecificConfigSkipPasswordPolicy(serverId, false, false)
			assert.EqualError(t, err, "Server ID '"+serverId+"' does not exist.", "the server should not be saved")
		})
	}
}

func TestConfigCommandsWarnForPasswordServer(t *testing.T) {
	testCases := []struct {
		name       string
		password   string
		run        func(serverId string) error
		expectWarn bool
	}{
		{name: "show password server", password: "password", run: ShowConfig, expectWarn: true},
		{name: "show reference token server", password: testReferenceToken, run: ShowConfig, expectWarn: false},
		{name: "use password server", password: "password", run: func(serverId string) error { return NewConfigCommand(Use, serverId).Run() }, expectWarn: true},
		{name: "use reference token server", password: testReferenceToken, run: func(serverId string) error { return NewConfigCommand(Use, serverId).Run() }, expectWarn: false},
		{name: "export password server", password: "password", run: Export, expectWarn: true},
		{name: "export reference token server", password: testReferenceToken, run: Export, expectWarn: false},
		{name: "get password server", password: "password", run: func(serverId string) error { _, err := GetConfig(serverId, false); return err }, expectWarn: true},
		{name: "get reference token server", password: testReferenceToken, run: func(serverId string) error { _, err := GetConfig(serverId, false); return err }, expectWarn: false},
	}
	for i, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			// The warning is logged once per server ID, so each case uses its own server.
			serverId := utilsTests.UniqueServerId("saved-password-policy-" + strconv.Itoa(i))
			serverDetails := tests.CreateTestServerDetails()
			serverDetails.User = "admin"
			serverDetails.Password = testCase.password
			// Saved directly, so that the check made by 'config add' does not use up the warning.
			assert.NoError(t, saveTestServer(serverId, serverDetails))
			defer deleteServer(t, serverId)

			stdout, stderr, previousLog := utilsTests.RedirectLogOutputToBuffer()
			defer clientLog.SetLogger(previousLog)
			assert.NoError(t, testCase.run(serverId))

			// show and export print to the command output, which scripts parse: the warning must stay on stderr.
			assert.NotContains(t, stdout.String(), expectedDeprecationWarning)
			if testCase.expectWarn {
				assert.Contains(t, stderr.String(), expectedDeprecationWarning)
				assert.Contains(t, stderr.String(), "Server ID '"+serverId+"'")
			} else {
				assert.NotContains(t, stderr.String(), expectedDeprecationWarning)
			}
		})
	}
}

// With encPassword, 'config add' saves what Artifactory's encryptedPassword returns. For a reference token that is
// the same token (checked on JFrog Cloud), so the saved server still passes the password policy.
func TestConfigWithEncryptedReferenceToken(t *testing.T) {
	encryptRequests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/artifactory/api/security/encryptedPassword" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		encryptRequests++
		_, password, _ := r.BasicAuth()
		// Like Artifactory for a reference token, the test server returns the value it was given.
		_, _ = w.Write([]byte(password)) // #nosec G705 -- a test server that answers a dummy token as plain text.
	}))
	defer server.Close()

	serverId := utilsTests.UniqueServerId("encrypted-reference-token")
	inputDetails := &config.ServerDetails{Url: server.URL + "/", User: "admin", Password: testReferenceToken}
	stdout, stderr, previousLog := utilsTests.RedirectLogOutputToBuffer()
	defer clientLog.SetLogger(previousLog)
	configCmd := NewConfigCommand(AddOrEdit, serverId).SetDetails(inputDetails).SetUseBasicAuthOnly(true).
		SetInteractive(false).SetEncPassword(true)
	assert.NoError(t, configCmd.Run())
	defer deleteServer(t, serverId)
	assert.Equal(t, 1, encryptRequests, "config add should ask Artifactory to encrypt the password")

	savedDetails, err := config.GetSpecificConfig(serverId, false, false)
	assert.NoError(t, err)
	assert.Equal(t, testReferenceToken, savedDetails.Password)
	assert.NotContains(t, stdout.String()+stderr.String(), expectedDeprecationWarning)
}

func saveTestServer(serverId string, serverDetails *config.ServerDetails) error {
	configurations, err := config.GetAllServersConfigs()
	if err != nil {
		return err
	}
	serverDetails.ServerId = serverId
	return config.SaveServersConf(append(configurations, serverDetails))
}
