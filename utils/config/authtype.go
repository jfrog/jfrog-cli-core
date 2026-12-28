package config

import (
	"github.com/jfrog/jfrog-client-go/http/httpclient"
)

// RTECO-2798: measure which authentication type the CLI uses, before password authentication is restricted.

// AuthTypeLabel returns the authentication type of the server, for the usage metric. It never returns a credential.
// The values are:
//   - "reference_token": the credential sent has the reference token format.
//   - "access_token": an access token that is not a reference token, such as a JWT.
//   - "api_key": an API key, in the password field or in the access token field.
//   - "password": any other password, including a JWT in the password field.
//   - "mtls": a client certificate, with no password or token.
//   - "ssh": an SSH key, with no password or token.
//   - "none": no credentials.
//
// The label follows the credential the client sends: when both are set, the client sends the access token.
// The one exception is an access token that the CLI created from the password (the first-run token swap, which
// saves a refresh token with it). That token is renewed with the password, so the password is reported:
// the goal is to find who still depends on it.
func AuthTypeLabel(details *ServerDetails) string {
	switch {
	case details == nil:
		return "none"
	case details.Password != "" && isAccessTokenCreatedFromPassword(details):
		return passwordFieldAuthType(details.Password)
	case details.AccessToken != "":
		return accessTokenFieldAuthType(details.AccessToken)
	case details.Password != "":
		return passwordFieldAuthType(details.Password)
	case details.ClientCertPath != "":
		return "mtls"
	case details.SshKeyPath != "":
		return "ssh"
	default:
		return "none"
	}
}

// isAccessTokenCreatedFromPassword uses the same rule as excludeRefreshableTokensFromDetails: an access token saved
// with a refresh token, next to a password, was created by the CLI from that password.
func isAccessTokenCreatedFromPassword(details *ServerDetails) bool {
	return details.AccessToken != "" && (details.ArtifactoryRefreshToken != "" || details.RefreshToken != "")
}

func passwordFieldAuthType(value string) string {
	switch {
	case IsReferenceToken(value):
		return "reference_token"
	case httpclient.IsApiKey(value):
		return "api_key"
	default:
		return "password"
	}
}

// accessTokenFieldAuthType classifies the access token field. The client sends an API key found there with basic
// authentication (httpclient.setAuthentication), so it is reported as an API key.
func accessTokenFieldAuthType(value string) string {
	switch {
	case IsReferenceToken(value):
		return "reference_token"
	case httpclient.IsApiKey(value):
		return "api_key"
	default:
		return "access_token"
	}
}
