package token

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	rtUtils "github.com/jfrog/jfrog-cli-core/v2/artifactory/utils"
	"github.com/jfrog/jfrog-cli-core/v2/utils/config"
	"github.com/jfrog/jfrog-client-go/access/services"
	"github.com/jfrog/jfrog-client-go/auth/accesstoken"
	"github.com/jfrog/jfrog-client-go/utils/errorutils"
)

const (
	rootCertificateCall    = "GET /access/api/v1/cert/root"
	tokenDetailsCall       = "GET /access/api/v1/tokens/me"
	artifactoryVersionCall = "GET /artifactory/api/system/version"
)

type TokenFormat string

const (
	TokenFormatJWT       TokenFormat = "JWT"
	TokenFormatReference TokenFormat = "Reference"
)

type VerifyStatus string

const (
	VerifyStatusValid      VerifyStatus = "valid"
	VerifyStatusInvalid    VerifyStatus = "invalid"
	VerifyStatusUnverified VerifyStatus = "unverified"
)

type AccessTokenVerifyResult struct {
	Valid   bool                   `json:"valid"`
	Status  VerifyStatus           `json:"status"`
	Error   string                 `json:"error,omitempty"`
	Format  TokenFormat            `json:"format,omitempty"`
	Header  *accesstoken.Header    `json:"header,omitempty"`
	Payload map[string]interface{} `json:"payload,omitempty"`
	Types   []TokenType            `json:"types,omitempty"`
}

type accessClient interface {
	GetRootCertificate() (string, error)
	GetArtifactoryVersion() (*services.ArtifactoryVersion, error)
	GetOwnTokenDetails() (*services.TokenDetails, error)
}

type AccessTokenVerifyCommand struct {
	serverDetails   *config.ServerDetails
	usageDetails    *config.ServerDetails
	token           string
	result          *AccessTokenVerifyResult
	now             func() time.Time
	newAccessClient func(*config.ServerDetails) (accessClient, error)
}

func NewAccessTokenVerifyCommand() *AccessTokenVerifyCommand {
	return &AccessTokenVerifyCommand{
		now: time.Now,
		newAccessClient: func(details *config.ServerDetails) (accessClient, error) {
			return rtUtils.CreateAccessServiceManager(details, false)
		},
	}
}

func (c *AccessTokenVerifyCommand) SetServerDetails(serverDetails *config.ServerDetails) *AccessTokenVerifyCommand {
	c.serverDetails = serverDetails
	c.usageDetails = withoutTokenRefresh(serverDetails)
	return c
}

// Usage reporting authenticates with these details; without the refresh tokens, it can't refresh or rewrite the profile mid-verification.
func withoutTokenRefresh(profile *config.ServerDetails) *config.ServerDetails {
	if profile == nil {
		return nil
	}
	details := *profile
	details.RefreshToken = ""
	details.ArtifactoryRefreshToken = ""
	details.DisableTokenRefresh = true
	return &details
}

func (c *AccessTokenVerifyCommand) SetToken(token string) *AccessTokenVerifyCommand {
	c.token = token
	return c
}

func (c *AccessTokenVerifyCommand) ServerDetails() (*config.ServerDetails, error) {
	return c.usageDetails, nil
}

func (c *AccessTokenVerifyCommand) CommandName() string {
	return "jf_access_token_verify"
}

func (c *AccessTokenVerifyCommand) Result() *AccessTokenVerifyResult {
	return c.result
}

func (c *AccessTokenVerifyCommand) Run() error {
	c.result = &AccessTokenVerifyResult{}
	if err := c.verify(); err != nil {
		c.result.Error = err.Error()
		c.result.Status = VerifyStatusInvalid
		var unverified *unverifiedError
		if errors.As(err, &unverified) {
			c.result.Status = VerifyStatusUnverified
		}
		return err
	}
	c.result.Valid = true
	c.result.Status = VerifyStatusValid
	return nil
}

type unverifiedError struct {
	err error
}

func (e *unverifiedError) Error() string {
	return e.err.Error()
}

func (e *unverifiedError) Unwrap() error {
	return e.err
}

func unverified(err error) error {
	if err == nil {
		return nil
	}
	return &unverifiedError{err: err}
}

func (c *AccessTokenVerifyCommand) verify() error {
	if !strings.Contains(c.token, ".") {
		return c.verifyReferenceToken()
	}
	return c.verifyJWT()
}

func (c *AccessTokenVerifyCommand) verifyJWT() error {
	parsed, err := accesstoken.ParseToken(c.token)
	if err != nil {
		return errorutils.CheckErrorf("failed to parse token: %s", err.Error())
	}
	c.result.Format = TokenFormatJWT
	c.result.Header = &parsed.Header
	c.result.Payload = parsed.Claims
	c.result.Types = IdentifyTokenTypes(parsed.Payload.Scp)
	if err = accesstoken.ValidateHeader(parsed.Header); err != nil {
		return err
	}
	client, err := c.createAccessClient()
	if err != nil {
		return err
	}
	if err = verifySignature(client, c.token); err != nil {
		return err
	}
	if err = accesstoken.ValidatePayloadFields(parsed.Payload); err != nil {
		return err
	}
	if err = accesstoken.ValidateExpiration(parsed.Payload, c.now()); err != nil {
		return err
	}
	return checkWithServer(
		serverCheck{call: artifactoryVersionCall, run: func() error {
			_, err := client.GetArtifactoryVersion()
			return err
		}},
		serverCheck{call: tokenDetailsCall, run: func() error {
			_, err := client.GetOwnTokenDetails()
			return err
		}},
	)
}

func (c *AccessTokenVerifyCommand) verifyReferenceToken() error {
	c.result.Format = TokenFormatReference
	client, err := c.createAccessClient()
	if err != nil {
		return err
	}
	return checkWithServer(
		serverCheck{call: tokenDetailsCall, run: func() error {
			return c.readTokenDetails(client)
		}},
		serverCheck{call: artifactoryVersionCall, run: func() error {
			_, err := client.GetArtifactoryVersion()
			return err
		}},
	)
}

func (c *AccessTokenVerifyCommand) readTokenDetails(client accessClient) error {
	details, err := client.GetOwnTokenDetails()
	if err != nil {
		return err
	}
	payload, err := detailsAsPayload(details)
	if err != nil {
		return err
	}
	c.result.Payload = payload
	c.result.Types = IdentifyTokenTypes(details.Scope)
	return nil
}

func (c *AccessTokenVerifyCommand) createAccessClient() (accessClient, error) {
	if c.serverDetails == nil || c.serverDetails.Url == "" {
		return nil, unverified(errorutils.CheckErrorf("no JFrog server with a platform URL is configured; run 'jf config add'"))
	}
	client, err := c.newAccessClient(tokenUnderInvestigationDetails(c.serverDetails, c.token))
	return client, unverified(err)
}

func verifySignature(client accessClient, token string) error {
	rootCert, err := client.GetRootCertificate()
	if err != nil {
		return unverified(errorutils.CheckErrorf("failed to fetch root certificate (%s): %s", rootCertificateCall, err.Error()))
	}
	key, err := accesstoken.ParseRootCertificate(rootCert)
	if err != nil {
		return unverified(err)
	}
	return accesstoken.ValidateSignature(token, key)
}

func asAuthResponseError(err error) (*services.AuthResponseError, bool) {
	var rejected *services.AuthResponseError
	return rejected, errors.As(err, &rejected)
}

type serverCheck struct {
	call string
	run  func() error
}

// The token is valid once any check accepts it. If none does, it's invalid when a check rejected it with 401/403,
// and unverified when no check could tell.
func checkWithServer(checks ...serverCheck) error {
	var failures []string
	var rejectedStatuses []int
	for _, check := range checks {
		err := check.run()
		if err == nil {
			return nil
		}
		failures = append(failures, checkFailure(err, check.call))
		if rejected, isRejected := asAuthResponseError(err); isRejected {
			rejectedStatuses = append(rejectedStatuses, rejected.StatusCode)
		}
	}
	details := strings.Join(failures, "; ")
	switch {
	case len(rejectedStatuses) == 0:
		return unverified(errorutils.CheckErrorf("failed to check the token with the JFrog server: %s", details))
	case slices.Contains(rejectedStatuses, http.StatusForbidden):
		return errorutils.CheckErrorf("token rejected by the JFrog server: %s", details)
	default:
		return errorutils.CheckErrorf("token revoked: %s", details)
	}
}

func checkFailure(err error, call string) string {
	var rejected *services.AuthResponseError
	var responseErr *errorutils.HttpResponseError
	switch {
	case errors.As(err, &rejected):
		return withResponseBody(fmt.Sprintf("status %d from %s", rejected.StatusCode, call), rejected.Body)
	case errors.As(err, &responseErr):
		return withResponseBody(fmt.Sprintf("unexpected status %d from %s", responseErr.StatusCode, call), responseErr.Body)
	default:
		return fmt.Sprintf("%s failed: %s", call, err.Error())
	}
}

func withResponseBody(message string, body []byte) string {
	if flat := strings.Join(strings.Fields(string(body)), " "); flat != "" {
		return message + ": " + flat
	}
	return message
}

func detailsAsPayload(details *services.TokenDetails) (map[string]interface{}, error) {
	data, err := json.Marshal(details)
	if err != nil {
		return nil, errorutils.CheckError(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	payload := map[string]interface{}{}
	return payload, errorutils.CheckError(decoder.Decode(&payload))
}

// Starts from blank details: copying the profile would carry its refresh token, and the refresh hook
// could then send the profile's own token instead of the one under investigation.
func tokenUnderInvestigationDetails(profile *config.ServerDetails, token string) *config.ServerDetails {
	details := new(config.ServerDetails)
	details.Url = profile.Url
	details.ClientCertPath = profile.ClientCertPath
	details.ClientCertKeyPath = profile.ClientCertKeyPath
	details.AccessToken = token
	details.DisableTokenRefresh = true
	return details
}
