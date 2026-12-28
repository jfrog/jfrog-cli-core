package config

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Dummy values with the shape of each credential type. They are built at run time so secret scanners don't flag literals.
// testReferenceToken is in referencetoken_test.go.
var (
	testApiKey        = "AKCp8" + strings.Repeat("a", 68)
	testPlainPassword = strings.Repeat("p", 12)
	testJwt           = strings.Join([]string{
		base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)),
		base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"jfac@fake/users/admin"}`)),
		"c2lnbmF0dXJl",
	}, ".")
)

func TestAuthTypeLabel(t *testing.T) {
	testCases := []struct {
		name     string
		details  *ServerDetails
		expected string
	}{
		{name: "no server", details: nil, expected: "none"},
		{name: "no credentials", details: &ServerDetails{Url: "https://acme.jfrog.io/"}, expected: "none"},
		{name: "username only", details: &ServerDetails{User: "admin"}, expected: "none"},
		{name: "reference token in the password field", details: &ServerDetails{User: "admin", Password: testReferenceToken}, expected: "reference_token"},
		{name: "API key in the password field", details: &ServerDetails{User: "admin", Password: testApiKey}, expected: "api_key"},
		{name: "plain password", details: &ServerDetails{User: "admin", Password: testPlainPassword}, expected: "password"},
		// The password policy does not allow a JWT in the password field, so it counts with the passwords.
		{name: "JWT in the password field", details: &ServerDetails{User: "admin", Password: testJwt}, expected: "password"},
		{name: "access token", details: &ServerDetails{AccessToken: testJwt}, expected: "access_token"},
		{name: "reference token as the access token", details: &ServerDetails{AccessToken: testReferenceToken}, expected: "reference_token"},
		// The client sends an API key given as the access token with basic authentication.
		{name: "API key as the access token", details: &ServerDetails{User: "admin", AccessToken: testApiKey}, expected: "api_key"},
		// The client sends the access token when both are set, so the access token is reported.
		{name: "password and access token", details: &ServerDetails{User: "admin", Password: testPlainPassword, AccessToken: testJwt}, expected: "access_token"},
		{name: "API key in the password field and access token", details: &ServerDetails{User: "admin", Password: testApiKey, AccessToken: testJwt}, expected: "access_token"},
		// After the first-run token swap, the access token was created from the password and is renewed with it.
		// The password is reported: the goal is to find who still depends on it.
		{name: "password and generated access token", details: &ServerDetails{User: "admin", Password: testPlainPassword, AccessToken: testJwt, ArtifactoryRefreshToken: "refresh"}, expected: "password"},
		{name: "password and access token with an Access refresh token", details: &ServerDetails{User: "admin", Password: testPlainPassword, AccessToken: testJwt, RefreshToken: "refresh"}, expected: "password"},
		{name: "reference token and generated access token", details: &ServerDetails{User: "admin", Password: testReferenceToken, AccessToken: testJwt, ArtifactoryRefreshToken: "refresh"}, expected: "reference_token"},
		{name: "client certificate", details: &ServerDetails{ClientCertPath: "/certs/client.pem", ClientCertKeyPath: "/certs/client.key"}, expected: "mtls"},
		{name: "SSH key", details: &ServerDetails{SshKeyPath: "/keys/id_rsa", SshPassphrase: testPlainPassword}, expected: "ssh"},
		{name: "access token and client certificate", details: &ServerDetails{AccessToken: testJwt, ClientCertPath: "/certs/client.pem"}, expected: "access_token"},
	}
	allowed := []string{"reference_token", "access_token", "api_key", "password", "mtls", "ssh", "none"}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			label := AuthTypeLabel(testCase.details)
			assert.Equal(t, testCase.expected, label)
			// The label holds the type only, never a credential.
			assert.Contains(t, allowed, label)
			if testCase.details != nil {
				for _, secret := range []string{testCase.details.Password, testCase.details.AccessToken, testCase.details.SshPassphrase} {
					if secret != "" {
						assert.NotContains(t, label, secret)
					}
				}
			}
		})
	}
}
