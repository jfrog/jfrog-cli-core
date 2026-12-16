package config

import (
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/jfrog/jfrog-cli-core/v2/utils/coreutils"
	"github.com/jfrog/jfrog-cli-core/v2/utils/tests"
	clientLog "github.com/jfrog/jfrog-client-go/utils/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testReferenceToken and TestIsReferenceToken are in referencetoken_test.go.

const (
	expectedDeprecationWarning = tests.ExpectedDeprecationWarning
	expectedUnsupportedError   = tests.ExpectedUnsupportedError
)

func TestEnforcePasswordPolicyWarn(t *testing.T) {
	resetPasswordPolicy(t, PolicyWarn)
	testCases := []struct {
		name       string
		source     InputSource
		serverId   string
		password   string
		expectWarn string
	}{
		{name: "empty password", source: FromFlag, serverId: "a", password: ""},
		{name: "reference token", source: FromFlag, serverId: "b", password: testReferenceToken},
		{name: "password flag with server ID", source: FromFlag, serverId: "c", password: "password", expectWarn: "Server ID 'c': --password accepts only a reference token."},
		{name: "password flag without server ID", source: FromFlag, password: "password", expectWarn: "--password accepts only a reference token."},
		{name: "saved password", source: FromSavedConfig, serverId: "d", password: "password", expectWarn: "Server ID 'd' (saved config): --password accepts only a reference token."},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			logs := captureLogs(func() {
				assert.NoError(t, EnforcePasswordPolicy(testCase.source, testCase.serverId, testCase.password))
			})
			if testCase.expectWarn == "" {
				assert.NotContains(t, logs, expectedDeprecationWarning)
				return
			}
			assert.Contains(t, logs, testCase.expectWarn)
			assert.Contains(t, logs, expectedDeprecationWarning)
		})
	}
}

func TestEnforcePasswordPolicyWarnsOncePerSourceAndServer(t *testing.T) {
	resetPasswordPolicy(t, PolicyWarn)
	logs := captureLogs(func() {
		for i := 0; i < 3; i++ {
			assert.NoError(t, EnforcePasswordPolicy(FromSavedConfig, "server", "password"))
		}
		assert.NoError(t, EnforcePasswordPolicy(FromFlag, "server", "password"))
		assert.NoError(t, EnforcePasswordPolicy(FromSavedConfig, "other-server", "password"))
		WarnIfPasswordPolicyViolated(&ServerDetails{ServerId: "server", Password: "password"})
	})
	assert.Equal(t, 1, strings.Count(logs, "Server ID 'server' (saved config)"))
	assert.Equal(t, 1, strings.Count(logs, "Server ID 'server': "))
	assert.Equal(t, 1, strings.Count(logs, "Server ID 'other-server' (saved config)"))
}

func TestEnforcePasswordPolicyError(t *testing.T) {
	resetPasswordPolicy(t, PolicyError)
	assert.NoError(t, EnforcePasswordPolicy(FromFlag, "server", ""))
	assert.NoError(t, EnforcePasswordPolicy(FromFlag, "server", testReferenceToken))
	// Every call fails, not only the first one.
	for i := 0; i < 2; i++ {
		err := EnforcePasswordPolicy(FromFlag, "server", "password")
		assert.ErrorContains(t, err, "Server ID 'server': "+expectedUnsupportedError)
		// The error has no date: the error stage starts after that date.
		assert.NotContains(t, err.Error(), "June 30th 2027")
	}
}

// In interactive mode a password stops 'jf config add', whatever the warn or error policy says.
func TestEnforceInteractivePasswordPolicy(t *testing.T) {
	resetPasswordPolicy(t, PolicyWarn)
	assert.NoError(t, EnforceInteractivePasswordPolicy("server", ""))
	assert.NoError(t, EnforceInteractivePasswordPolicy("server", testReferenceToken))
	for _, policy := range []string{"", "warn", "error"} {
		t.Run("JFROG_CLI_PASSWORD_POLICY="+policy, func(t *testing.T) {
			t.Setenv(coreutils.PasswordPolicyEnv, policy)
			logs := captureLogs(func() {
				// Every call fails, not only the first one.
				for i := 0; i < 2; i++ {
					assert.EqualError(t, EnforceInteractivePasswordPolicy("server", "password"), "Server ID 'server': "+expectedUnsupportedError)
				}
			})
			assert.NotContains(t, logs, expectedDeprecationWarning)
		})
	}
}

func TestEnforceInteractivePasswordPolicyOff(t *testing.T) {
	resetPasswordPolicy(t, PolicyOff)
	assert.NoError(t, EnforceInteractivePasswordPolicy("server", "password"))
}

func TestWarnIfPasswordPolicyViolatedNeverFails(t *testing.T) {
	resetPasswordPolicy(t, PolicyError)
	logs := captureLogs(func() {
		WarnIfPasswordPolicyViolated(nil)
		WarnIfPasswordPolicyViolated(&ServerDetails{ServerId: "token-server", Password: testReferenceToken})
		WarnIfPasswordPolicyViolated(&ServerDetails{ServerId: "password-server", Password: "password"})
	})
	assert.NotContains(t, logs, "token-server")
	assert.Contains(t, logs, "Server ID 'password-server' (saved config): --password accepts only a reference token.")
}

func TestSavedConfigWarningSaysHowToFix(t *testing.T) {
	testCases := []struct {
		name       string
		details    *ServerDetails
		fixCommand string
	}{
		{name: "platform URL", details: &ServerDetails{ServerId: "platform", Url: "https://acme.jfrog.io/", ArtifactoryUrl: "https://acme.jfrog.io/artifactory/", Password: "password"},
			fixCommand: "To fix it, run: jf config add platform --url https://acme.jfrog.io/ --access-token <token> --overwrite"},
		{name: "Artifactory URL only", details: &ServerDetails{ServerId: "artifactory-only", ArtifactoryUrl: "https://acme.jfrog.io/artifactory/", Password: "password"},
			fixCommand: "To fix it, run: jf config add artifactory-only --artifactory-url https://acme.jfrog.io/artifactory/ --access-token <token> --overwrite"},
		// With no platform URL, 'jf config add' derives no service URL, so --overwrite would drop every one not passed.
		{name: "Artifactory and Xray URLs, no platform URL", details: &ServerDetails{ServerId: "no-platform", ArtifactoryUrl: "https://acme.jfrog.io/artifactory/", XrayUrl: "https://xray.acme.io/xray/", Password: "password"},
			fixCommand: "To fix it, run: jf config add no-platform --artifactory-url https://acme.jfrog.io/artifactory/ --xray-url https://xray.acme.io/xray/ --access-token <token> --overwrite"},
		{name: "Xray URL only", details: &ServerDetails{ServerId: "xray-only", XrayUrl: "https://xray.acme.io/xray/", Password: "password"},
			fixCommand: "To fix it, run: jf config add xray-only --xray-url https://xray.acme.io/xray/ --access-token <token> --overwrite"},
		{name: "no URL", details: &ServerDetails{ServerId: "no-url", Password: "password"},
			fixCommand: "To fix it, run: jf config add no-url --access-token <token> --overwrite"},
		{name: "platform URL without trailing slash", details: &ServerDetails{ServerId: "no-slash", Url: "https://acme.jfrog.io", XrayUrl: "https://acme.jfrog.io/xray/", Password: "password"},
			fixCommand: "To fix it, run: jf config add no-slash --url https://acme.jfrog.io --access-token <token> --overwrite"},
		// 'jf config add --url' would replace custom service URLs with ones derived from the platform URL, so the
		// command keeps them.
		{name: "custom service URLs", details: &ServerDetails{ServerId: "custom", Url: "https://acme.jfrog.io/",
			ArtifactoryUrl: "https://acme.jfrog.io/artifactory/", DistributionUrl: "https://dist.acme.io/",
			XrayUrl: "https://xray.acme.io/", MissionControlUrl: "https://acme.jfrog.io/mc/", PipelinesUrl: "https://pipelines.acme.io/", Password: "password"},
			fixCommand: "To fix it, run: jf config add custom --url https://acme.jfrog.io/ --distribution-url https://dist.acme.io/ " +
				"--xray-url https://xray.acme.io/ --pipelines-url https://pipelines.acme.io/ --access-token <token> --overwrite"},
		// --overwrite would drop the client certificate, so the command keeps it.
		{name: "client certificate", details: &ServerDetails{ServerId: "mtls", Url: "https://acme.jfrog.io/",
			ClientCertPath: "/certs/client.pem", ClientCertKeyPath: "/certs/client.key", Password: "password"},
			fixCommand: "To fix it, run: jf config add mtls --url https://acme.jfrog.io/ --client-cert-path /certs/client.pem " +
				"--client-cert-key-path /certs/client.key --access-token <token> --overwrite"},
		// The values come from the config file, which can be imported from someone else. A value that is not a plain
		// word in every shell is replaced with a placeholder, so it cannot run as shell code.
		{name: "values with shell characters", details: &ServerDetails{ServerId: "my server;id", Url: "https://acme.jfrog.io/$(id)/",
			ClientCertPath: "/my certs/it's.pem", ClientCertKeyPath: "/certs/a&b.key", Password: "password"},
			fixCommand: "To fix it, run: jf config add <server-id> --url <url> --client-cert-path <client-cert-path> " +
				"--client-cert-key-path <client-cert-key-path> --access-token <token> --overwrite\n" +
				"Replace <server-id>, <url> and the other <...> values with the saved ones, which 'jf config show' displays."},
		// A value that starts with - would be read as a flag.
		{name: "value that looks like a flag", details: &ServerDetails{ServerId: "--url", Url: "https://acme.jfrog.io/", Password: "password"},
			fixCommand: "To fix it, run: jf config add <server-id> --url https://acme.jfrog.io/ --access-token <token> --overwrite\nReplace"},
		// Credentials in a saved URL are never printed.
		{name: "URLs with credentials", details: &ServerDetails{ServerId: "userinfo", Url: urlWithUserInfo("acme.jfrog.io", "/"),
			XrayUrl: urlWithUserInfo("xray.acme.io", "/"), DistributionUrl: urlWithUserInfo("acme.jfrog.io", "/distribution/"), Password: "password"},
			fixCommand: "To fix it, run: jf config add userinfo --url https://acme.jfrog.io/ --xray-url https://xray.acme.io/ --access-token <token> --overwrite"},
		{name: "Artifactory URL with credentials", details: &ServerDetails{ServerId: "rt-userinfo", ArtifactoryUrl: urlWithUserInfo("acme.jfrog.io", "/artifactory/"), Password: "password"},
			fixCommand: "To fix it, run: jf config add rt-userinfo --artifactory-url https://acme.jfrog.io/artifactory/ --access-token <token> --overwrite"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			resetPasswordPolicy(t, PolicyWarn)
			logs := captureLogs(func() { WarnIfPasswordPolicyViolated(testCase.details) })
			assert.Contains(t, logs, testCase.fixCommand)
			assert.NotContains(t, logs, dummyUserInfoValue)

			resetPasswordPolicy(t, PolicyError)
			err := enforceSavedConfigPasswordPolicy(testCase.details)
			assert.ErrorContains(t, err, expectedUnsupportedError)
			assert.ErrorContains(t, err, testCase.fixCommand)
		})
	}
	// A password given in a flag is not saved yet, so there is nothing to fix with 'jf config add'.
	resetPasswordPolicy(t, PolicyError)
	err := EnforcePasswordPolicy(FromFlag, "server", "password")
	assert.NotContains(t, err.Error(), "To fix it")
}

// dummyUserInfoValue is the second part of the user info in the URLs that urlWithUserInfo builds.
const dummyUserInfoValue = "dummy-url-value"

// urlWithUserInfo returns an https URL to host and path, with a user name and dummyUserInfoValue as user info.
// It is built at run time so secret scanners do not flag a literal.
func urlWithUserInfo(host, path string) string {
	return (&url.URL{Scheme: "https", User: url.UserPassword("admin", dummyUserInfoValue), Host: host, Path: path}).String()
}

// A server ID from the config file cannot change how the message looks in the terminal.
func TestPasswordPolicyMessageEscapesControlCharacters(t *testing.T) {
	resetPasswordPolicy(t, PolicyWarn)
	logs := captureLogs(func() {
		WarnIfPasswordPolicyViolated(&ServerDetails{ServerId: "evil\x1b[2K\rserver", Url: "https://acme.jfrog.io/", Password: "password"})
	})
	assert.Contains(t, logs, `Server ID 'evil\x1b[2K\rserver' (saved config): `)
	assert.NotContains(t, logs, "\x1b[2K")
}

func TestPasswordPolicyOff(t *testing.T) {
	resetPasswordPolicy(t, PolicyOff)
	// The environment variable cannot turn the check back on.
	t.Setenv(coreutils.PasswordPolicyEnv, "error")
	logs := captureLogs(func() {
		assert.NoError(t, EnforcePasswordPolicy(FromFlag, "server", "password"))
		assert.NoError(t, enforceSavedConfigPasswordPolicy(&ServerDetails{ServerId: "server", Password: "password"}))
		WarnIfPasswordPolicyViolated(&ServerDetails{ServerId: "server", Password: "password"})
	})
	assert.NotContains(t, logs, expectedDeprecationWarning)
}

func TestPasswordPolicyEnvironmentVariable(t *testing.T) {
	testCases := []struct {
		name          string
		defaultPolicy PasswordPolicy
		envValue      string
		expectError   bool
		expectWarn    bool
		expectIgnored bool
	}{
		{name: "not set, warn by default", defaultPolicy: PolicyWarn, expectWarn: true},
		{name: "error", defaultPolicy: PolicyWarn, envValue: "error", expectError: true},
		{name: "error, upper case and spaces", defaultPolicy: PolicyWarn, envValue: " ERROR ", expectError: true},
		{name: "warn when the default is error", defaultPolicy: PolicyError, envValue: "warn", expectWarn: true},
		{name: "off is not accepted", defaultPolicy: PolicyWarn, envValue: "off", expectWarn: true, expectIgnored: true},
		{name: "unknown value", defaultPolicy: PolicyError, envValue: "strict", expectError: true, expectIgnored: true},
	}
	checks := []struct {
		name  string
		check func(password string) error
	}{
		{name: "flag", check: func(password string) error { return EnforcePasswordPolicy(FromFlag, "server", password) }},
		{name: "saved config", check: func(password string) error {
			return enforceSavedConfigPasswordPolicy(&ServerDetails{ServerId: "server", Url: "https://acme.jfrog.io/", Password: password})
		}},
	}
	for _, testCase := range testCases {
		for _, check := range checks {
			t.Run(testCase.name+", "+check.name, func(t *testing.T) {
				resetPasswordPolicy(t, testCase.defaultPolicy)
				t.Setenv(coreutils.PasswordPolicyEnv, testCase.envValue)
				var err, tokenErr error
				logs := captureLogs(func() {
					// Called twice: the warning and the notices are logged once.
					err = check.check("password")
					_ = check.check("password")
					tokenErr = check.check(testReferenceToken)
				})
				// A reference token passes under every policy.
				assert.NoError(t, tokenErr)
				if testCase.expectError {
					assert.ErrorContains(t, err, expectedUnsupportedError)
				} else {
					assert.NoError(t, err)
				}
				if testCase.expectWarn {
					assert.Equal(t, 1, strings.Count(logs, expectedDeprecationWarning))
				} else {
					assert.NotContains(t, logs, expectedDeprecationWarning)
				}
				if testCase.expectIgnored {
					assert.Equal(t, 1, strings.Count(logs, "Ignoring JFROG_CLI_PASSWORD_POLICY='"+testCase.envValue+"'"))
				} else {
					assert.NotContains(t, logs, "Ignoring JFROG_CLI_PASSWORD_POLICY")
				}
				warnNotices := strings.Count(logs, "JFROG_CLI_PASSWORD_POLICY=warn is temporary")
				if testCase.envValue == "warn" {
					assert.Equal(t, 1, warnNotices)
				} else {
					assert.Zero(t, warnNotices)
				}
			})
		}
	}
}

func TestSavedConfigPasswordPolicy(t *testing.T) {
	cleanUpJfrogHome, err := tests.SetJfrogHome()
	require.NoError(t, err)
	defer cleanUpJfrogHome()
	require.NoError(t, SaveServersConf([]*ServerDetails{
		{ServerId: "password-server", Url: "https://acme.jfrog.io/", User: "admin", Password: "password", IsDefault: true},
		{ServerId: "token-server", Url: "https://acme.jfrog.io/", User: "admin", Password: testReferenceToken},
	}))

	t.Run("warn", func(t *testing.T) {
		resetPasswordPolicy(t, PolicyWarn)
		var details *ServerDetails
		logs := captureLogs(func() {
			details, err = GetSpecificConfig("password-server", false, false)
			assert.NoError(t, err)
			assert.Equal(t, "password", details.Password)
			details, err = GetDefaultServerConf()
			assert.NoError(t, err)
			assert.Equal(t, "password-server", details.ServerId)
			_, err = GetSpecificConfig("token-server", false, false)
			assert.NoError(t, err)
		})
		assert.Equal(t, 1, strings.Count(logs, "Server ID 'password-server' (saved config): --password accepts only a reference token."))
		assert.NotContains(t, logs, "token-server")
	})

	t.Run("error", func(t *testing.T) {
		resetPasswordPolicy(t, PolicyError)
		_, err = GetSpecificConfig("password-server", false, false)
		assert.ErrorContains(t, err, "Server ID 'password-server' (saved config): "+expectedUnsupportedError)
		_, err = GetSpecificConfig("", true, false)
		assert.ErrorContains(t, err, "Server ID 'password-server'")
		_, err = GetDefaultServerConf()
		assert.ErrorContains(t, err, "Server ID 'password-server'")
		details, err := GetSpecificConfig("token-server", false, false)
		assert.NoError(t, err)
		assert.Equal(t, testReferenceToken, details.Password)
		// Commands that let users view and fix their servers skip the check.
		details, err = GetSpecificConfigSkipPasswordPolicy("password-server", false, false)
		assert.NoError(t, err)
		assert.Equal(t, "password", details.Password)
	})
}

// resetPasswordPolicy sets the policy for one test and forgets the warnings already logged.
// It clears JFROG_CLI_PASSWORD_POLICY, so the policy given here is the one in force.
func resetPasswordPolicy(t *testing.T, policy PasswordPolicy) {
	t.Setenv(coreutils.PasswordPolicyEnv, "")
	previousPolicy := PasswordAuthPolicy
	PasswordAuthPolicy = policy
	warnedPasswordPolicy = new(sync.Map)
	warnedInvalidPolicy = new(sync.Map)
	notedWarnPolicy = new(sync.Once)
	t.Cleanup(func() {
		PasswordAuthPolicy = previousPolicy
		warnedPasswordPolicy = new(sync.Map)
		warnedInvalidPolicy = new(sync.Map)
		notedWarnPolicy = new(sync.Once)
	})
}

func captureLogs(run func()) string {
	stdout, stderr, previousLog := tests.RedirectLogOutputToBuffer()
	defer clientLog.SetLogger(previousLog)
	run()
	return stdout.String() + stderr.String()
}

// Token refresh runs in the middle of other commands and must not depend on the password policy.
func TestTokenRefreshSkipsPasswordPolicy(t *testing.T) {
	cleanUpJfrogHome, err := tests.SetJfrogHome()
	require.NoError(t, err)
	defer cleanUpJfrogHome()
	// The saved access token differs from the current one, so the handler returns it without a request to the server.
	require.NoError(t, SaveServersConf([]*ServerDetails{
		{ServerId: "refresh-server", Url: "https://acme.jfrog.io/", User: "admin", Password: "password", AccessToken: "saved-access-token"},
	}))
	previousServerId := tokenRefreshServerId
	tokenRefreshServerId = "refresh-server"
	defer func() { tokenRefreshServerId = previousServerId }()
	for _, policy := range []PasswordPolicy{PolicyWarn, PolicyError} {
		resetPasswordPolicy(t, policy)
		var newAccessToken string
		logs := captureLogs(func() {
			newAccessToken, err = tokenRefreshHandler("current-access-token", ArtifactoryToken)
		})
		assert.NoError(t, err)
		assert.Equal(t, "saved-access-token", newAccessToken)
		assert.NotContains(t, logs, expectedDeprecationWarning)
	}
}
