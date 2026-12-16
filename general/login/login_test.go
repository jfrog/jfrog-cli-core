package login

import (
	"testing"

	"github.com/jfrog/jfrog-cli-core/v2/utils/config"
	utilsTests "github.com/jfrog/jfrog-cli-core/v2/utils/tests"
	clientLog "github.com/jfrog/jfrog-client-go/utils/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSetServerId(t *testing.T) {
	lc := NewLoginCommand()
	result := lc.SetServerId("my-server")
	assert.Equal(t, "my-server", lc.serverId)
	// Verify fluent API returns the same instance
	assert.Same(t, lc, result)
}

func TestSetDisableTokenRefresh(t *testing.T) {
	lc := NewLoginCommand()
	disableTokenRefresh := true
	result := lc.SetDisableTokenRefresh(&disableTokenRefresh)
	require.NotNil(t, lc.disableTokenRefresh)
	assert.True(t, *lc.disableTokenRefresh)
	// Verify fluent API returns the same instance
	assert.Same(t, lc, result)

	// Passing nil should leave any previously configured value untouched (i.e. clears back to "not specified")
	lc.SetDisableTokenRefresh(nil)
	assert.Nil(t, lc.disableTokenRefresh)
}

func TestSetLegacy(t *testing.T) {
	lc := NewLoginCommand()
	result := lc.SetLegacy(true)
	assert.True(t, lc.legacy)
	// Verify fluent API returns the same instance
	assert.Same(t, lc, result)
}

func TestRunWithNonExistentServerId(t *testing.T) {
	cleanUp, err := utilsTests.SetJfrogHome()
	require.NoError(t, err)
	defer cleanUp()

	// At least one server must exist so GetConfig actually looks up by ID
	err = config.SaveServersConf([]*config.ServerDetails{
		{ServerId: "other-server", Url: "https://example.jfrog.io/"},
	})
	require.NoError(t, err)

	lc := NewLoginCommand().SetServerId("non-existent-server")
	err = lc.Run()
	assert.ErrorContains(t, err, "non-existent-server")
}

// Logging in replaces the saved credentials, so it must not check the saved password against the password policy.
func TestExistingServerLoginSkipsPasswordPolicy(t *testing.T) {
	cleanUpJfrogHome, err := utilsTests.SetJfrogHome()
	require.NoError(t, err)
	defer cleanUpJfrogHome()
	// An SSH URL stops the login right after the server is read, before any prompt or network call.
	serverId := "login-saved-password"
	require.NoError(t, config.SaveServersConf([]*config.ServerDetails{
		{ServerId: serverId, Url: "ssh://acme.jfrog.io:1339/", User: "admin", Password: "password", IsDefault: true},
	}))

	stdout, stderr, previousLog := utilsTests.RedirectLogOutputToBuffer()
	defer clientLog.SetLogger(previousLog)
	err = existingServerLogin(serverId, nil, false)

	assert.ErrorContains(t, err, "web login cannot be performed via SSH")
	assert.NotContains(t, stdout.String()+stderr.String(), "--password accepts only a reference token")
}
