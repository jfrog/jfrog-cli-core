// Package tokentest has the JWT helpers shared by the token package's internal and external tests.
// They live in a regular package because tools that type-check a directory by its file list, like gosec,
// don't see identifiers that one _test.go file exports to an external test package.
package tokentest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const UserSub = "jfac@01ftqhpvg3kn760kg8qbt411qy/users/admin"

func GenerateTestCert(t *testing.T) (string, *rsa.PrivateKey) {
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

func SignToken(t *testing.T, key *rsa.PrivateKey, header, claims map[string]interface{}) string {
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

func ValidHeader() map[string]interface{} {
	return map[string]interface{}{"alg": "RS256", "typ": "JWT", "ver": "2", "kid": "test-kid"}
}

func ValidClaims(now time.Time) map[string]interface{} {
	return map[string]interface{}{
		"jti": "test-jti",
		"sub": UserSub,
		"aud": "*@*",
		"scp": "applied-permissions/user",
		"iss": "jfac@01ftqhpvg3kn760kg8qbt411qy",
		"iat": now.Add(-time.Minute).Unix(),
		"exp": now.Add(time.Hour).Unix(),
		"ext": `{"revocable":"true"}`,
	}
}
