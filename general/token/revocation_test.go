package token

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jfrog/jfrog-cli-core/v2/general/token/tokentest"
	"github.com/jfrog/jfrog-client-go/access/services"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (f *fakeAccessClient) GetSharedConfig() (*services.SharedConfig, error) {
	f.sharedConfigCalls++
	return f.sharedConfig, f.sharedConfigErr
}

const accessNotFoundBody = `{"errors":[{"code":"NOT_FOUND","message":"HTTP 404 Not Found","detail":"Not Found"}]}`

func sharedConfigWithThreshold(threshold int64) *services.SharedConfig {
	return &services.SharedConfig{TokenRevocableExpiryThreshold: &threshold}
}

func int64Ptr(v int64) *int64 { return &v }

func boolPtr(v bool) *bool { return &v }

func usableDetails(refreshable bool) *services.TokenDetails {
	return &services.TokenDetails{TokenId: "id-1", Subject: testUserSub, Scope: "applied-permissions/user", IssuedAt: int64Ptr(1_700_000_000), Refreshable: boolPtr(refreshable)}
}

func jwtWithLifespan(t *testing.T, lifespan int64, ext interface{}) (string, *fakeAccessClient) {
	key, fake := validSetup(t)
	claims := tokentest.ValidClaims(testNow)
	exp := testNow.Add(time.Hour).Unix()
	claims["exp"], claims["iat"] = exp, exp-lifespan
	if ext == nil {
		delete(claims, "ext")
	} else {
		claims["ext"] = ext
	}
	return tokentest.SignToken(t, key, tokentest.ValidHeader(), claims), fake
}

func revocabilityOf(t *testing.T, token string, fake *fakeAccessClient) Revocability {
	t.Helper()
	cmd := newTestCommand(token, fake)
	require.NoError(t, cmd.Run())
	return cmd.Result().Revocability
}

func TestRevocableMark(t *testing.T) {
	for _, tc := range []struct {
		ext  string
		want revocableMark
	}{
		{`{"revocable":true}`, marked},
		{`{"revocable":1}`, marked},
		{`{"revocable":2}`, marked},
		{`{"revocable":"true"}`, marked},
		{`{"revocable":"TRUE"}`, marked},
		{`{"revocable":"True"}`, marked},
		{`{"revocable":" true"}`, cantCheckMark},
		{`{"revocable":"TRUE\n"}`, cantCheckMark},
		{`{"revocable":false}`, notMarked},
		{`{"revocable":0}`, notMarked},
		{`{"revocable":-1}`, notMarked},
		{`{"revocable":"false"}`, notMarked},
		{`{"revocable":"1"}`, notMarked},
		{`{"revocable":"yes"}`, notMarked},
		{`{"revocable":""}`, notMarked},
		{`{"revocable":null}`, notMarked},
		{`{"revocable":{}}`, notMarked},
		{`{"revocable":[true]}`, notMarked},
		{`{"Revocable":true}`, notMarked},
		{`{"REVOCABLE":true}`, notMarked},
		{`{"force_revocable":true}`, notMarked},
		{`{"sid":"s1"}`, notMarked},
		{`{"revocable":true} x`, notMarked},
		{`{"revocable":true}{}`, notMarked},
		{`[{"revocable":true}]`, notMarked},
		{`null`, notMarked},
		{`not json`, notMarked},
		{``, notMarked},
	} {
		assert.Equal(t, tc.want, markOf(tc.ext), tc.ext)
	}
}

func TestRevocability_NeverExpiringJwtNeedsNoCalls(t *testing.T) {
	for _, exp := range []interface{}{nil, 0} {
		key, fake := validSetup(t)
		claims := tokentest.ValidClaims(testNow)
		delete(claims, "ext")
		if exp == nil {
			delete(claims, "exp")
		} else {
			claims["exp"] = exp
		}
		assert.Equal(t, Revocable, revocabilityOf(t, tokentest.SignToken(t, key, tokentest.ValidHeader(), claims), fake), exp)
		assert.Zero(t, fake.sharedConfigCalls)
		assert.Zero(t, fake.detailsCalls)
	}
}

func TestRevocability_ThresholdUnavailableIsUnknown(t *testing.T) {
	for _, tc := range []struct {
		config *services.SharedConfig
		err    error
	}{
		{nil, errors.New("unexpected status 404")},
		{&services.SharedConfig{}, nil},
		{nil, nil},
	} {
		token, fake := jwtWithLifespan(t, 3600, `{"revocable":true}`)
		fake.sharedConfig, fake.sharedConfigErr = tc.config, tc.err
		assert.Equal(t, RevocabilityUnknown, revocabilityOf(t, token, fake))
		assert.Equal(t, 1, fake.detailsCalls)
	}
}

func TestRevocability_MarkedJwtIsRevocable(t *testing.T) {
	token, fake := jwtWithLifespan(t, 3600, `{"revocable":"TRUE"}`)
	assert.Equal(t, Revocable, revocabilityOf(t, token, fake))
	assert.Equal(t, 1, fake.sharedConfigCalls)
	assert.Equal(t, 1, fake.detailsCalls)
}

func TestRevocability_Threshold(t *testing.T) {
	for _, tc := range []struct {
		threshold, lifespan int64
		want                Revocability
	}{
		{21600, 21600, Revocable},
		{21600, 86400, Revocable},
		{21600, 21599, NonRevocable},
		{21600, 3600, NonRevocable},
		{0, 1, Revocable},
		{-1, 86400 * 365, NonRevocable},
		{-5, 60, NonRevocable},
	} {
		token, fake := jwtWithLifespan(t, tc.lifespan, nil)
		fake.sharedConfig = sharedConfigWithThreshold(tc.threshold)
		fake.status, fake.errorBody = http.StatusNotFound, accessNotFoundBody
		assert.Equal(t, tc.want, revocabilityOf(t, token, fake), "threshold %d, lifespan %d", tc.threshold, tc.lifespan)
		assert.Equal(t, 1, fake.detailsCalls)
	}
}

func TestRevocability_RefreshableJwtIsRevocable(t *testing.T) {
	token, fake := jwtWithLifespan(t, 3600, nil)
	fake.details = usableDetails(true)
	assert.Equal(t, Revocable, revocabilityOf(t, token, fake))
	assert.Equal(t, 1, fake.detailsCalls)
}

func TestRevocability_NonRefreshableStoredJwtIsNonRevocable(t *testing.T) {
	token, fake := jwtWithLifespan(t, 14400, nil)
	fake.details = usableDetails(false)
	assert.Equal(t, NonRevocable, revocabilityOf(t, token, fake))
}

func TestRevocability_UncheckedRefreshabilityIsUnknown(t *testing.T) {
	for name, setup := range map[string]func(*fakeAccessClient){
		"403":            func(f *fakeAccessClient) { f.status = http.StatusForbidden },
		"401":            func(f *fakeAccessClient) { f.status = http.StatusUnauthorized },
		"500":            func(f *fakeAccessClient) { f.status = http.StatusInternalServerError },
		"network error":  func(f *fakeAccessClient) { f.detailsErr = errors.New("connection refused") },
		"empty details":  func(f *fakeAccessClient) { f.details = &services.TokenDetails{} },
		"no token_id":    func(f *fakeAccessClient) { f.details = usableDetails(true); f.details.TokenId = "" },
		"no issued_at":   func(f *fakeAccessClient) { f.details = usableDetails(true); f.details.IssuedAt = nil },
		"issued_at 0":    func(f *fakeAccessClient) { f.details = usableDetails(true); f.details.IssuedAt = int64Ptr(0) },
		"no refreshable": func(f *fakeAccessClient) { f.details = usableDetails(true); f.details.Refreshable = nil },
		"nil details":    func(f *fakeAccessClient) { f.details = nil },
	} {
		token, fake := jwtWithLifespan(t, 3600, nil)
		setup(fake)
		assert.Equal(t, RevocabilityUnknown, revocabilityOf(t, token, fake), name)
	}
}

func TestRevocability_DetailsWithADecodeErrorAreUnknown(t *testing.T) {
	token, fake := jwtWithLifespan(t, 3600, nil)
	fake.details, fake.detailsErr = usableDetails(false), errors.New("json: cannot unmarshal string into Go struct field")
	assert.Equal(t, RevocabilityUnknown, revocabilityOf(t, token, fake))
}

func TestRevocability_UncheckableMarkIsUnknown(t *testing.T) {
	token, fake := jwtWithLifespan(t, 3600, `{"revocable":" true"}`)
	fake.status, fake.errorBody = http.StatusNotFound, accessNotFoundBody
	assert.Equal(t, RevocabilityUnknown, revocabilityOf(t, token, fake))
}

func TestRevocability_UncheckableMarkDoesNotHideARevocableLifespan(t *testing.T) {
	token, fake := jwtWithLifespan(t, 21600, `{"revocable":" true"}`)
	assert.Equal(t, Revocable, revocabilityOf(t, token, fake))
}

func TestRevocability_InvalidExtIsIgnored(t *testing.T) {
	token, fake := jwtWithLifespan(t, 3600, `{"revocable":true} x`)
	fake.status, fake.errorBody = http.StatusNotFound, accessNotFoundBody
	assert.Equal(t, NonRevocable, revocabilityOf(t, token, fake))
}

func TestRevocability_UnknownJwtLifespan(t *testing.T) {
	for _, iat := range []int64{-1, -9_000_000_000} {
		key, fake := validSetup(t)
		claims := tokentest.ValidClaims(testNow)
		delete(claims, "ext")
		claims["iat"] = iat
		fake.status, fake.errorBody = http.StatusNotFound, accessNotFoundBody
		token := tokentest.SignToken(t, key, tokentest.ValidHeader(), claims)
		assert.Equal(t, RevocabilityUnknown, revocabilityOf(t, token, fake), iat)
		fake.sharedConfig = sharedConfigWithThreshold(0)
		assert.Equal(t, Revocable, revocabilityOf(t, token, fake), iat)
	}
}

func TestRevocability_ReusesTheServerChecksTokenDetails(t *testing.T) {
	token, fake := jwtWithLifespan(t, 3600, nil)
	fake.version = http.StatusForbidden
	fake.details = usableDetails(false)
	assert.Equal(t, NonRevocable, revocabilityOf(t, token, fake))
	assert.Equal(t, 1, fake.detailsCalls)

	token, fake = jwtWithLifespan(t, 3600, nil)
	fake.version = http.StatusForbidden
	fake.details = &services.TokenDetails{}
	assert.Equal(t, RevocabilityUnknown, revocabilityOf(t, token, fake))
	assert.Equal(t, 1, fake.detailsCalls)
}

func TestRevocability_ReferenceToken(t *testing.T) {
	expiring := func(refreshable bool, lifespan int64) *services.TokenDetails {
		details := usableDetails(refreshable)
		details.Expiry = int64Ptr(*details.IssuedAt + lifespan)
		return details
	}
	for name, tc := range map[string]struct {
		details   *services.TokenDetails
		threshold int64
		want      Revocability
	}{
		"never expires":                   {usableDetails(false), 21600, Revocable},
		"expiry 0":                        {func() *services.TokenDetails { d := usableDetails(false); d.Expiry = int64Ptr(0); return d }(), 21600, Revocable},
		"refreshable":                     {expiring(true, 60), 21600, Revocable},
		"lifespan at the threshold":       {expiring(false, 21600), 21600, Revocable},
		"short lifespan":                  {expiring(false, 3600), 21600, RevocabilityUnknown},
		"negative threshold":              {expiring(false, 3600), -1, RevocabilityUnknown},
		"threshold 0":                     {expiring(false, 3600), 0, Revocable},
		"expiry before issued_at":         {expiring(false, -10), 21600, RevocabilityUnknown},
		"unusable details, never expires": {&services.TokenDetails{TokenId: "id-1"}, 21600, RevocabilityUnknown},
	} {
		_, fake := validSetup(t)
		fake.details = tc.details
		fake.sharedConfig = sharedConfigWithThreshold(tc.threshold)
		assert.Equal(t, tc.want, revocabilityOf(t, "opaqueReferenceValue", fake), name)
		assert.Equal(t, 1, fake.detailsCalls, name)
	}
}

func TestRevocability_ReferenceTokenNeverExpiringNeedsNoThreshold(t *testing.T) {
	_, fake := validSetup(t)
	fake.details = usableDetails(false)
	assert.Equal(t, Revocable, revocabilityOf(t, "opaqueReferenceValue", fake))
	assert.Zero(t, fake.sharedConfigCalls)
}

func TestRevocability_ReferenceTokenWithoutDetails(t *testing.T) {
	for _, threshold := range []int64{21600, -1} {
		_, fake := validSetup(t)
		fake.status, fake.errorBody = http.StatusNotFound, accessNotFoundBody
		fake.sharedConfig = sharedConfigWithThreshold(threshold)
		assert.Equal(t, RevocabilityUnknown, revocabilityOf(t, "opaqueReferenceValue", fake), threshold)
	}
	_, fake := validSetup(t)
	fake.status = http.StatusForbidden
	fake.sharedConfig = sharedConfigWithThreshold(0)
	assert.Equal(t, Revocable, revocabilityOf(t, "opaqueReferenceValue", fake))
}

func TestRevocability_UnknownForInvalidTokens(t *testing.T) {
	token, fake := jwtWithLifespan(t, 3600, nil)
	fake.version, fake.status = http.StatusUnauthorized, http.StatusUnauthorized
	cmd := newTestCommand(token, fake)
	require.Error(t, cmd.Run())
	assert.Equal(t, RevocabilityUnknown, cmd.Result().Revocability)
	assert.Zero(t, fake.sharedConfigCalls)
}

func TestRevocability_ForUnverifiedTokens(t *testing.T) {
	// tokens/me and the Artifactory version call fail, so the token can't be verified, but config/shared answers.
	token, fake := jwtWithLifespan(t, 21600, nil)
	fake.versionErr, fake.detailsErr = errors.New("connection refused"), errors.New("connection refused")
	cmd := newTestCommand(token, fake)
	require.Error(t, cmd.Run())
	assert.Equal(t, VerifyStatusUnverified, cmd.Result().Status)
	assert.Equal(t, Revocable, cmd.Result().Revocability)
	assert.Equal(t, 1, fake.sharedConfigCalls)
}

func TestRevocability_UnverifiedTokenWhoseServerIsDownIsUnknown(t *testing.T) {
	token, fake := jwtWithLifespan(t, 3600, nil)
	fake.versionErr, fake.detailsErr = errors.New("connection refused"), errors.New("connection refused")
	fake.sharedConfigErr = errors.New("connection refused")
	cmd := newTestCommand(token, fake)
	require.Error(t, cmd.Run())
	assert.Equal(t, VerifyStatusUnverified, cmd.Result().Status)
	assert.Equal(t, RevocabilityUnknown, cmd.Result().Revocability)
}

func TestRevocability_UnknownWithoutAServer(t *testing.T) {
	token, _ := jwtWithLifespan(t, 3600, nil)
	cmd := NewAccessTokenVerifyCommand().SetToken(token)
	require.Error(t, cmd.Run())
	assert.Equal(t, VerifyStatusUnverified, cmd.Result().Status)
	assert.Equal(t, RevocabilityUnknown, cmd.Result().Revocability)
}

func TestRevocability_UnknownForApiKeys(t *testing.T) {
	_, fake := validSetup(t)
	fake.status = http.StatusUnauthorized
	cmd := newTestCommand("AKCp8"+strings.Repeat("x", 68), fake)
	require.NoError(t, cmd.Run())
	assert.Equal(t, RevocabilityUnknown, cmd.Result().Revocability)
	assert.Zero(t, fake.sharedConfigCalls)
}

func TestRevocability_FailedCallsKeepTheVerdict(t *testing.T) {
	token, fake := jwtWithLifespan(t, 3600, nil)
	fake.sharedConfigErr = errors.New("connection refused")
	cmd := newTestCommand(token, fake)
	require.NoError(t, cmd.Run())
	assert.True(t, cmd.Result().Valid)
	assert.Equal(t, VerifyStatusValid, cmd.Result().Status)
}

func TestRevocability_IsTheLastJsonField(t *testing.T) {
	token, fake := jwtWithLifespan(t, 3600, nil)
	fake.status, fake.errorBody = http.StatusNotFound, accessNotFoundBody
	cmd := newTestCommand(token, fake)
	require.NoError(t, cmd.Run())
	data, err := json.Marshal(cmd.Result())
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(string(data), `"revocability":"Non-revocable"}`), string(data))
}

func TestRevocability_RunDoesNotReuseThePreviousTokensDetails(t *testing.T) {
	key, fake := validSetup(t)
	token := func(jti string) string {
		claims := tokentest.ValidClaims(testNow)
		claims["jti"] = jti
		delete(claims, "ext")
		return tokentest.SignToken(t, key, tokentest.ValidHeader(), claims)
	}
	fake.version, fake.details = http.StatusForbidden, usableDetails(true)
	cmd := newTestCommand(token("refreshable"), fake)
	require.NoError(t, cmd.Run())
	require.Equal(t, Revocable, cmd.Result().Revocability)

	fake.version, fake.status, fake.errorBody = http.StatusOK, http.StatusNotFound, accessNotFoundBody
	require.NoError(t, cmd.SetToken(token("not-stored")).Run())
	assert.Equal(t, NonRevocable, cmd.Result().Revocability)
}

func TestRevocability_Only404WithANotFoundDetailMeansNotStored(t *testing.T) {
	for _, tc := range []struct {
		body string
		want Revocability
	}{
		{accessNotFoundBody, NonRevocable},
		{`{"errors":[{"code":"NOT_FOUND","message":"HTTP 404 Not Found","detail":"NOT FOUND"}]}`, NonRevocable},
		{`{"errors":[{"code":"NOT_FOUND","message":"HTTP 404 Not Found","detail":"not found"}]}`, NonRevocable},
		{`{"errors":[{"code":"OTHER"},{"code":"NOT_FOUND","detail":"Not Found"}]}`, NonRevocable},
		{`{"errors":[{"code":"NOT_FOUND","message":"HTTP 404 Not Found"}]}`, RevocabilityUnknown},
		{`{"errors":[{"code":"NOT_FOUND","message":"HTTP 404 Not Found","detail":"Gone"}]}`, RevocabilityUnknown},
		{`{"errors":[{"code":"NOT_FOUND","detail":" Not Found"}]}`, RevocabilityUnknown},
		{`{"errors":[{"detail":null}]}`, RevocabilityUnknown},
		{`{"errors":[]}`, RevocabilityUnknown},
		{`{"detail":"Not Found"}`, RevocabilityUnknown},
		{`<html><body>404 Not Found</body></html>`, RevocabilityUnknown},
		{``, RevocabilityUnknown},
	} {
		token, fake := jwtWithLifespan(t, 3600, nil)
		fake.status, fake.errorBody = http.StatusNotFound, tc.body
		assert.Equal(t, tc.want, revocabilityOf(t, token, fake), tc.body)
	}
}

func TestRevocability_RefreshableIsRevocableWithoutTheThreshold(t *testing.T) {
	token, fake := jwtWithLifespan(t, 3600, nil)
	fake.details = usableDetails(true)
	fake.sharedConfigErr = errors.New("unexpected status 503")
	assert.Equal(t, Revocable, revocabilityOf(t, token, fake))
	assert.Zero(t, fake.sharedConfigCalls)
	assert.Equal(t, 1, fake.detailsCalls)

	_, fake = validSetup(t)
	fake.details = usableDetails(true)
	fake.details.Expiry = int64Ptr(*fake.details.IssuedAt + 60)
	fake.sharedConfigErr = errors.New("unexpected status 503")
	assert.Equal(t, Revocable, revocabilityOf(t, "opaqueReferenceValue", fake))
	assert.Zero(t, fake.sharedConfigCalls)
	assert.Equal(t, 1, fake.detailsCalls)
}
