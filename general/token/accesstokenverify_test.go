package token

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jfrog/jfrog-cli-core/v2/utils/config"
	"github.com/jfrog/jfrog-cli-core/v2/utils/coreutils"
	"github.com/jfrog/jfrog-client-go/access/services"
	"github.com/jfrog/jfrog-client-go/utils/errorutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	GenerateTestCert = generateTestCert
	SignToken        = signToken
	ValidHeader      = validHeader
	ValidClaims      = validClaims
)

var testNow = time.Unix(1_800_000_000, 0)

func generateTestCert(t *testing.T) (string, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	certDER, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(certDER), key
}

func signToken(t *testing.T, key *rsa.PrivateKey, header, claims map[string]interface{}) string {
	t.Helper()
	encode := func(v interface{}) string {
		data, err := json.Marshal(v)
		require.NoError(t, err)
		return base64.RawURLEncoding.EncodeToString(data)
	}
	signingInput := encode(header) + "." + encode(claims)
	digest := sha256.Sum256([]byte(signingInput))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	require.NoError(t, err)
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func validHeader() map[string]interface{} {
	return map[string]interface{}{"alg": "RS256", "typ": "JWT", "ver": "2", "kid": "test-kid"}
}

func validClaims(now time.Time) map[string]interface{} {
	return map[string]interface{}{
		"jti": "test-jti",
		"sub": testUserSub,
		"aud": "*@*",
		"scp": "applied-permissions/user",
		"iss": "jfac@01ftqhpvg3kn760kg8qbt411qy",
		"iat": now.Add(-time.Minute).Unix(),
		"exp": now.Add(time.Hour).Unix(),
		"ext": `{"revocable":"true"}`,
	}
}

type fakeAccessClient struct {
	cert                    string
	rootErr                 error
	status                  int
	details                 *services.TokenDetails
	detailsErr              error
	rootCalls               int
	detailsCalls            int
	version                 int
	versionErr              error
	artifactoryVersionCalls int
	errorBody               string
}

func fakeResponseError(status int, api string, body string) error {
	switch status {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return &services.AuthResponseError{StatusCode: status, Api: api, Body: []byte(body)}
	default:
		return &errorutils.HttpResponseError{StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)), Body: []byte(body)}
	}
}

func (f *fakeAccessClient) GetArtifactoryVersion() (*services.ArtifactoryVersion, error) {
	f.artifactoryVersionCalls++
	if f.versionErr != nil {
		return nil, f.versionErr
	}
	if err := fakeResponseError(f.version, "artifactory/api/system/version", f.errorBody); err != nil {
		return nil, err
	}
	return &services.ArtifactoryVersion{Version: "7.179.0"}, nil
}

func (f *fakeAccessClient) GetRootCertificate() (string, error) {
	f.rootCalls++
	return f.cert, f.rootErr
}

func (f *fakeAccessClient) GetOwnTokenDetails() (*services.TokenDetails, error) {
	f.detailsCalls++
	if f.detailsErr != nil {
		return nil, f.detailsErr
	}
	if err := fakeResponseError(f.status, "api/v1/tokens/me", f.errorBody); err != nil {
		return nil, err
	}
	return f.details, nil
}

func newTestCommand(token string, fake *fakeAccessClient) *AccessTokenVerifyCommand {
	cmd := NewAccessTokenVerifyCommand().SetServerDetails(&config.ServerDetails{Url: "https://jpd.example/"}).SetToken(token)
	cmd.now = func() time.Time { return testNow }
	cmd.newAccessClient = func(*config.ServerDetails) (accessClient, error) { return fake, nil }
	return cmd
}

func validSetup(t *testing.T) (*rsa.PrivateKey, *fakeAccessClient) {
	certB64, key := generateTestCert(t)
	details := &services.TokenDetails{TokenId: "id-1", Subject: testUserSub, Scope: "applied-permissions/user"}
	return key, &fakeAccessClient{cert: certB64, status: http.StatusOK, details: details, version: http.StatusOK}
}

func TestVerify_ValidIdentityToken(t *testing.T) {
	key, fake := validSetup(t)
	cmd := newTestCommand(signToken(t, key, validHeader(), validClaims(testNow)), fake)
	require.NoError(t, cmd.Run())
	assert.True(t, cmd.Result().Valid)
	assert.Equal(t, []TokenType{TokenTypeIdentity}, cmd.Result().Types)
	assert.Equal(t, TokenFormatJWT, cmd.Result().Format)
	assert.Equal(t, 1, fake.artifactoryVersionCalls)
	assert.Zero(t, fake.detailsCalls)
}

func TestVerify_InvalidHeader_NoNetworkCalls(t *testing.T) {
	key, fake := validSetup(t)
	header := validHeader()
	header["ver"] = "1"
	cmd := newTestCommand(signToken(t, key, header, validClaims(testNow)), fake)
	assert.ErrorContains(t, cmd.Run(), `expected ver "2"`)
	assert.Zero(t, fake.rootCalls+fake.artifactoryVersionCalls+fake.detailsCalls)
	assert.NotNil(t, cmd.Result().Payload)
}

func TestVerify_NoConfiguredServer(t *testing.T) {
	key, fake := validSetup(t)
	cmd := newTestCommand(signToken(t, key, validHeader(), validClaims(testNow)), fake)
	cmd.SetServerDetails(&config.ServerDetails{})
	assert.ErrorContains(t, cmd.Run(), "no JFrog server")
	assert.NotNil(t, cmd.Result().Payload)
	assert.Zero(t, fake.rootCalls)
}

func TestVerify_BadSignature_TokenNotSentToServer(t *testing.T) {
	_, fake := validSetup(t)
	_, otherKey := generateTestCert(t)
	cmd := newTestCommand(signToken(t, otherKey, validHeader(), validClaims(testNow)), fake)
	assert.ErrorContains(t, cmd.Run(), "invalid signature")
	assert.Zero(t, fake.artifactoryVersionCalls+fake.detailsCalls)
}

func TestVerify_MissingSub_BeforeServerCheck(t *testing.T) {
	key, fake := validSetup(t)
	claims := validClaims(testNow)
	delete(claims, "sub")
	cmd := newTestCommand(signToken(t, key, validHeader(), claims), fake)
	assert.ErrorContains(t, cmd.Run(), "missing required field: sub")
	assert.Zero(t, fake.artifactoryVersionCalls+fake.detailsCalls)
}

func TestVerify_Expired_BeforeServerCheck(t *testing.T) {
	key, fake := validSetup(t)
	cmd := newTestCommand(signToken(t, key, validHeader(), validClaims(testNow.Add(-2*time.Hour))), fake)
	assert.ErrorContains(t, cmd.Run(), "token expired at")
	assert.Zero(t, fake.artifactoryVersionCalls+fake.detailsCalls)
	assert.False(t, cmd.Result().Valid)
	assert.Equal(t, []TokenType{TokenTypeIdentity}, cmd.Result().Types)
}

func TestVerify_NoExpiry_Valid(t *testing.T) {
	key, fake := validSetup(t)
	claims := validClaims(testNow)
	delete(claims, "exp")
	assert.NoError(t, newTestCommand(signToken(t, key, validHeader(), claims), fake).Run())
}

func TestVerify_RootCertFetchFails(t *testing.T) {
	key, fake := validSetup(t)
	fake.rootErr = errors.New("boom")
	cmd := newTestCommand(signToken(t, key, validHeader(), validClaims(testNow)), fake)
	assert.ErrorContains(t, cmd.Run(), "GET /access/api/v1/cert/root")
}

func TestVerify_ReferenceToken_Valid(t *testing.T) {
	_, fake := validSetup(t)
	cmd := newTestCommand("opaqueReferenceValue", fake)
	require.NoError(t, cmd.Run())
	result := cmd.Result()
	assert.True(t, result.Valid)
	assert.Equal(t, TokenFormatReference, result.Format)
	assert.Equal(t, map[string]interface{}{"token_id": "id-1", "subject": testUserSub, "scope": "applied-permissions/user"}, result.Payload)
	assert.Nil(t, result.Header)
	assert.Equal(t, []TokenType{TokenTypeIdentity}, result.Types)
	assert.Zero(t, fake.rootCalls+fake.artifactoryVersionCalls)
	assert.Equal(t, 1, fake.detailsCalls)
}

func TestVerify_TypesComeFromScopesOnly(t *testing.T) {
	for _, tc := range []struct {
		sub, scp, ext string
		want          []TokenType
	}{
		{"jfrt@01ftqhpvg3kn760kg8qbt411qy", AdminScope, `{"revocable":"true"}`, []TokenType{TokenTypeAdmin}},
		{"jfrt@01ftqhpvg3kn760kg8qbt411qy/nodes/n1", "api:*", `{"revocable":"true"}`, []TokenType{TokenTypeScoped}},
		{"jffe@000/users/admin", "applied-permissions/groups:readers", `{"sid":"s1","revocable":true}`, []TokenType{TokenTypeGroups}},
		{"jffe@000", "internal:impersonation/user/admin " + AdminScope, `{"sid":"s1"}`, []TokenType{TokenTypeInternal, TokenTypeAdmin}},
	} {
		key, fake := validSetup(t)
		claims := validClaims(testNow)
		claims["sub"], claims["scp"], claims["ext"] = tc.sub, tc.scp, tc.ext
		cmd := newTestCommand(signToken(t, key, validHeader(), claims), fake)
		require.NoError(t, cmd.Run(), tc.sub)
		assert.Equal(t, tc.want, cmd.Result().Types, tc.sub)
	}
}

func TestVerify_ReferenceToken_TypesFromServerDetails(t *testing.T) {
	for _, tc := range []struct {
		details *services.TokenDetails
		want    []TokenType
	}{
		{&services.TokenDetails{Subject: "jfrt@01h", Scope: AdminScope}, []TokenType{TokenTypeAdmin}},
		{&services.TokenDetails{Subject: "jfrt@01h", Scope: `internal:x:r "applied-permissions/groups:group 1"`}, []TokenType{TokenTypeInternal, TokenTypeGroups}},
		{&services.TokenDetails{Subject: "my_token", Scope: GroupsScopePrefix + "readers"}, []TokenType{TokenTypeGroups}},
		{&services.TokenDetails{TokenId: "id-1"}, []TokenType{TokenTypeUnknown}},
		{&services.TokenDetails{TokenId: "id-1", Scope: " "}, []TokenType{TokenTypeUnknown}},
	} {
		_, fake := validSetup(t)
		fake.details = tc.details
		cmd := newTestCommand("opaqueReferenceValue", fake)
		require.NoError(t, cmd.Run())
		assert.Equal(t, tc.want, cmd.Result().Types, tc.details)
	}
}

func TestVerify_MalformedJWT_NoReferenceTokenHint(t *testing.T) {
	for _, raw := range []string{"a.b.c", "abc.def", "a.b.c.d"} {
		_, fake := validSetup(t)
		err := newTestCommand(raw, fake).Run()
		assert.ErrorContains(t, err, "failed to parse token", raw)
		assert.NotContains(t, err.Error(), "reference token", raw)
		assert.Zero(t, fake.rootCalls+fake.artifactoryVersionCalls+fake.detailsCalls, raw)
	}
}

func TestVerify_ApiKeyIsCheckedLikeAReferenceToken(t *testing.T) {
	_, fake := validSetup(t)
	fake.status, fake.version = http.StatusUnauthorized, http.StatusUnauthorized
	cmd := newTestCommand("AKCp8"+strings.Repeat("x", 68), fake)
	assert.ErrorContains(t, cmd.Run(), "token revoked: status 401 from GET /artifactory/api/system/version")
	assert.Equal(t, 1, fake.detailsCalls)
}

func TestVerify_RefreshableProfile_NeverRefreshes(t *testing.T) {
	t.Setenv(coreutils.HomeDir, t.TempDir())
	certB64, key := generateTestCert(t)
	var serverCalls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/access/api/v1/cert/root":
			_, _ = w.Write([]byte(certB64))
		case "/artifactory/api/system/version":
			serverCalls = append(serverCalls, r.URL.Path+" "+r.Header.Get("Authorization"))
			_, _ = w.Write([]byte(`{"version":"7.179.0"}`))
		case "/access/api/v1/tokens/me":
			serverCalls = append(serverCalls, r.URL.Path+" "+r.Header.Get("Authorization"))
			_, _ = w.Write([]byte(`{"token_id":"id-1","subject":"jfac@01h/users/alice","scope":"applied-permissions/user"}`))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	defer server.Close()

	now := time.Now()
	nearExpiry := func(lifetime, left time.Duration) string {
		claims := validClaims(now)
		claims["iat"] = now.Add(left - lifetime).Unix()
		claims["exp"] = now.Add(left).Unix()
		return signToken(t, key, validHeader(), claims)
	}
	noExpiry := validClaims(now)
	delete(noExpiry, "exp")
	profileToken := nearExpiry(10*time.Minute, 5*time.Minute)
	require.NoError(t, config.SaveServersConf([]*config.ServerDetails{{
		ServerId:     "login",
		Url:          server.URL + "/",
		AccessToken:  profileToken,
		RefreshToken: "refresh",
		WebLogin:     true,
		IsDefault:    true,
	}}))

	for name, token := range map[string]string{
		"10m lifetime, 5m left": nearExpiry(10*time.Minute, 5*time.Minute),
		"1h lifetime, 20m left": nearExpiry(time.Hour, 20*time.Minute),
		"no exp":                signToken(t, key, validHeader(), noExpiry),
		"profile's own token":   profileToken,
		"reference token":       "opaqueReferenceValue",
	} {
		t.Run(name, func(t *testing.T) {
			serverCalls = nil
			profile, err := config.GetSpecificConfig("login", true, true)
			require.NoError(t, err)

			start := time.Now()
			require.NoError(t, NewAccessTokenVerifyCommand().SetServerDetails(profile).SetToken(token).Run())
			assert.Less(t, time.Since(start), 5*time.Second)
			wantPath := "/artifactory/api/system/version"
			if !strings.Contains(token, ".") {
				wantPath = "/access/api/v1/tokens/me"
			}
			assert.Equal(t, []string{wantPath + " Bearer " + token}, serverCalls)

			saved, err := config.GetSpecificConfig("login", true, false)
			require.NoError(t, err)
			assert.Equal(t, profileToken, saved.AccessToken)
			assert.Equal(t, "refresh", saved.RefreshToken)
		})
	}
}

func TestTokenUnderInvestigationDetails_KeepsOnlyUrlAndClientCert(t *testing.T) {
	profile := &config.ServerDetails{
		ServerId:                "p",
		Url:                     "https://jpd.example/",
		User:                    "u",
		Password:                "p",
		AccessToken:             "profile-token",
		RefreshToken:            "r",
		ArtifactoryRefreshToken: "ar",
		SshKeyPath:              "k",
		SshPassphrase:           "s",
		ClientCertPath:          "c",
		ClientCertKeyPath:       "ck",
		InsecureTls:             true,
		WebLogin:                true,
	}
	assert.Equal(t, &config.ServerDetails{
		Url:                 "https://jpd.example/",
		ClientCertPath:      "c",
		ClientCertKeyPath:   "ck",
		AccessToken:         "token",
		DisableTokenRefresh: true,
	}, tokenUnderInvestigationDetails(profile, "token"))
}

func TestVerify_ServerDetailsHasNoRefreshTokens(t *testing.T) {
	key, fake := validSetup(t)
	cmd := newTestCommand(signToken(t, key, validHeader(), validClaims(testNow)), fake)
	profile := &config.ServerDetails{
		ServerId:                "p",
		Url:                     "https://jpd.example/",
		ArtifactoryUrl:          "https://jpd.example/artifactory/",
		AccessToken:             "profile-token",
		RefreshToken:            "r",
		ArtifactoryRefreshToken: "ar",
	}
	cmd.SetServerDetails(profile)
	require.NoError(t, cmd.Run())

	details, err := cmd.ServerDetails()
	require.NoError(t, err)
	again, err := cmd.ServerDetails()
	require.NoError(t, err)
	assert.Same(t, details, again)
	assert.Equal(t, &config.ServerDetails{
		ServerId:            "p",
		Url:                 "https://jpd.example/",
		ArtifactoryUrl:      "https://jpd.example/artifactory/",
		AccessToken:         "profile-token",
		DisableTokenRefresh: true,
	}, details)
	assert.Equal(t, "r", profile.RefreshToken)
	assert.Equal(t, "ar", profile.ArtifactoryRefreshToken)
}

func TestVerify_Status(t *testing.T) {
	expired := func(t *testing.T, key *rsa.PrivateKey) string {
		return signToken(t, key, validHeader(), validClaims(testNow.Add(-2*time.Hour)))
	}
	valid := func(t *testing.T, key *rsa.PrivateKey) string {
		return signToken(t, key, validHeader(), validClaims(testNow))
	}
	forged := func(t *testing.T, _ *rsa.PrivateKey) string {
		_, otherKey := generateTestCert(t)
		return signToken(t, otherKey, validHeader(), validClaims(testNow))
	}
	reference := func(*testing.T, *rsa.PrivateKey) string { return "opaqueReferenceValue" }
	for _, tc := range []struct {
		name  string
		token func(*testing.T, *rsa.PrivateKey) string
		setup func(*AccessTokenVerifyCommand, *fakeAccessClient)
		want  VerifyStatus
	}{
		{"valid JWT", valid, nil, VerifyStatusValid},
		{"valid reference token", reference, nil, VerifyStatusValid},
		{"unparsable JWT", func(*testing.T, *rsa.PrivateKey) string { return "a.b.c" }, nil, VerifyStatusInvalid},
		{"forged signature", forged, nil, VerifyStatusInvalid},
		{"expired", expired, nil, VerifyStatusInvalid},
		{"JWT revoked", valid, func(_ *AccessTokenVerifyCommand, f *fakeAccessClient) {
			f.version, f.status = http.StatusUnauthorized, http.StatusUnauthorized
		}, VerifyStatusInvalid},
		{"JWT rejected", valid, func(_ *AccessTokenVerifyCommand, f *fakeAccessClient) {
			f.version, f.status = http.StatusForbidden, http.StatusForbidden
		}, VerifyStatusInvalid},
		{"JWT accepted by one check", valid, func(_ *AccessTokenVerifyCommand, f *fakeAccessClient) { f.version = http.StatusUnauthorized }, VerifyStatusValid},
		{"reference token revoked", reference, func(_ *AccessTokenVerifyCommand, f *fakeAccessClient) {
			f.version, f.status = http.StatusUnauthorized, http.StatusUnauthorized
		}, VerifyStatusInvalid},
		{"reference token rejected", reference, func(_ *AccessTokenVerifyCommand, f *fakeAccessClient) {
			f.version, f.status = http.StatusForbidden, http.StatusForbidden
		}, VerifyStatusInvalid},
		{"reference token accepted by one check", reference, func(_ *AccessTokenVerifyCommand, f *fakeAccessClient) { f.status = http.StatusForbidden }, VerifyStatusValid},
		{"one check down, the other rejects", valid, func(_ *AccessTokenVerifyCommand, f *fakeAccessClient) {
			f.versionErr, f.status = errors.New("timeout"), http.StatusForbidden
		}, VerifyStatusInvalid},
		{"no server configured", valid, func(c *AccessTokenVerifyCommand, _ *fakeAccessClient) { c.SetServerDetails(&config.ServerDetails{}) }, VerifyStatusUnverified},
		{"client can't be built", valid, func(c *AccessTokenVerifyCommand, _ *fakeAccessClient) {
			c.newAccessClient = func(*config.ServerDetails) (accessClient, error) { return nil, errors.New("no certs dir") }
		}, VerifyStatusUnverified},
		{"root certificate unreachable", valid, func(_ *AccessTokenVerifyCommand, f *fakeAccessClient) { f.rootErr = errors.New("connection refused") }, VerifyStatusUnverified},
		{"root certificate unusable", valid, func(_ *AccessTokenVerifyCommand, f *fakeAccessClient) { f.cert = "not a certificate" }, VerifyStatusUnverified},
		{"both checks unreachable", valid, func(_ *AccessTokenVerifyCommand, f *fakeAccessClient) {
			f.versionErr, f.detailsErr = errors.New("timeout"), errors.New("timeout")
		}, VerifyStatusUnverified},
		{"both checks answer unexpectedly", valid, func(_ *AccessTokenVerifyCommand, f *fakeAccessClient) {
			f.version, f.status = http.StatusServiceUnavailable, http.StatusNotFound
		}, VerifyStatusUnverified},
		{"one check down, the other unexpected", reference, func(_ *AccessTokenVerifyCommand, f *fakeAccessClient) {
			f.detailsErr, f.version = errors.New("timeout"), http.StatusBadGateway
		}, VerifyStatusUnverified},
		{"JWT accepted while the other check is down", valid, func(_ *AccessTokenVerifyCommand, f *fakeAccessClient) { f.detailsErr = errors.New("timeout") }, VerifyStatusValid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, fake := validSetup(t)
			cmd := newTestCommand(tc.token(t, key), fake)
			if tc.setup != nil {
				tc.setup(cmd, fake)
			}
			err := cmd.Run()
			assert.Equal(t, tc.want, cmd.Result().Status)
			assert.Equal(t, tc.want == VerifyStatusValid, err == nil)
			assert.Equal(t, tc.want == VerifyStatusValid, cmd.Result().Valid)
		})
	}
}

func TestVerify_ServerChecks(t *testing.T) {
	const body, message = `{"errors":[{"message":"Token failed verification"}]}`, "Token failed verification"
	const version, details = "GET /artifactory/api/system/version", "GET /access/api/v1/tokens/me"
	unreachable := errors.New("connection refused")
	for _, tc := range []struct {
		name          string
		reference     bool
		versionStatus int
		versionErr    error
		detailsStatus int
		detailsErr    error
		wantErr       string
		wantStatus    VerifyStatus
		wantCalls     [2]int
	}{
		{name: "JWT accepted by system/version", versionStatus: 200, detailsStatus: 401, wantStatus: VerifyStatusValid, wantCalls: [2]int{1, 0}},
		{name: "JWT accepted only by tokens/me", versionStatus: 401, detailsStatus: 200, wantStatus: VerifyStatusValid, wantCalls: [2]int{1, 1}},
		{name: "JWT revoked", versionStatus: 401, detailsStatus: 401, wantStatus: VerifyStatusInvalid, wantCalls: [2]int{1, 1},
			wantErr: "token revoked: status 401 from " + details + ": " + message},
		{name: "JWT rejected", versionStatus: 401, detailsStatus: 403, wantStatus: VerifyStatusInvalid, wantCalls: [2]int{1, 1},
			wantErr: "token rejected by the JFrog server: status 403 from " + details + ": " + message},
		{name: "JWT revoked after a rejection", versionStatus: 403, detailsStatus: 401, wantStatus: VerifyStatusInvalid, wantCalls: [2]int{1, 1},
			wantErr: "token revoked: status 401 from " + details + ": " + message},
		{name: "JWT unverified", versionErr: unreachable, detailsStatus: 503, wantStatus: VerifyStatusUnverified, wantCalls: [2]int{1, 1},
			wantErr: "failed to check the token with the JFrog server: unexpected status 503 from " + details + ": " + message},
		{name: "JWT rejected while one check is down", versionErr: unreachable, detailsStatus: 403, wantStatus: VerifyStatusInvalid, wantCalls: [2]int{1, 1},
			wantErr: "token rejected by the JFrog server: status 403 from " + details + ": " + message},
		{name: "reference accepted by tokens/me", reference: true, versionStatus: 401, detailsStatus: 200, wantStatus: VerifyStatusValid, wantCalls: [2]int{0, 1}},
		{name: "reference accepted only by system/version", reference: true, versionStatus: 200, detailsStatus: 403, wantStatus: VerifyStatusValid, wantCalls: [2]int{1, 1}},
		{name: "reference revoked", reference: true, versionStatus: 401, detailsStatus: 401, wantStatus: VerifyStatusInvalid, wantCalls: [2]int{1, 1},
			wantErr: "token revoked: status 401 from " + version + ": " + message},
		{name: "reference revoked while one check is down", reference: true, versionErr: unreachable, detailsStatus: 401, wantStatus: VerifyStatusInvalid, wantCalls: [2]int{1, 1},
			wantErr: "token revoked: status 401 from " + details + ": " + message},
		{name: "reference unverified", reference: true, versionStatus: 502, detailsErr: unreachable, wantStatus: VerifyStatusUnverified, wantCalls: [2]int{1, 1},
			wantErr: "failed to check the token with the JFrog server: unexpected status 502 from " + version + ": " + message},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, fake := validSetup(t)
			fake.version, fake.versionErr, fake.status, fake.detailsErr, fake.errorBody = tc.versionStatus, tc.versionErr, tc.detailsStatus, tc.detailsErr, body
			token := signToken(t, key, validHeader(), validClaims(testNow))
			if tc.reference {
				token = "opaqueReferenceValue"
			}
			cmd := newTestCommand(token, fake)
			err := cmd.Run()
			if tc.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, tc.wantErr)
			}
			assert.Equal(t, tc.wantStatus, cmd.Result().Status)
			assert.Equal(t, tc.wantCalls, [2]int{fake.artifactoryVersionCalls, fake.detailsCalls})
			if tc.reference && tc.detailsStatus != 200 {
				assert.Nil(t, cmd.Result().Payload)
				assert.Nil(t, cmd.Result().Types)
			}
		})
	}
}

func TestServerMessage(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"Access errors":          {`{"errors":[{"code":"UNAUTHORIZED","message":"Invalid token, parse"}]}`, "Invalid token, parse"},
		"Artifactory errors":     {"{ \"errors\" : [ { \"status\" : 401,\n \"message\" : \"Token failed verification: parse\" } ] }", "Token failed verification: parse"},
		"several errors":         {`{"errors":[{"message":"first"},{"message":" "},{"message":"second"}]}`, "first; second"},
		"top-level message":      {`{"message":"Bad credentials"}`, "Bad credentials"},
		"JSON without a message": {`{"errors":[{"code":"UNAUTHORIZED"}]}`, ""},
		"other JSON":             {`["Bad credentials"]`, ""},
		"plain text":             {"Bad\n  Gateway", "Bad Gateway"},
		"empty body":             {"", ""},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, serverMessage([]byte(tc.body)))
		})
	}
}
