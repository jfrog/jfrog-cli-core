package config

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// testReferenceToken has the reference token format: the URL-safe Base64 encoding of
// "reftkn:01:<expiry>:<27 characters>", so 48 bytes and 64 characters.
// It is built at run time so secret scanners don't flag a literal.
var testReferenceToken = base64.URLEncoding.EncodeToString([]byte("reftkn:01:0000000000:" + strings.Repeat("A", 27)))

func TestIsReferenceToken(t *testing.T) {
	withExpiry := base64.URLEncoding.EncodeToString([]byte("reftkn:01:1799999999:abcdefghijklmnopqrstuvwxyz0"))
	// These bytes encode to the URL-safe Base64 characters '-' and '_'.
	withUrlSafeSymbols := base64.URLEncoding.EncodeToString([]byte("reftkn:01:1799999999:" + strings.Repeat("\xfb\xff", 13) + "x"))
	testCases := []struct {
		name     string
		value    string
		expected bool
	}{
		{name: "reference token", value: testReferenceToken, expected: true},
		{name: "reference token with expiry", value: withExpiry, expected: true},
		{name: "reference token with URL-safe symbols", value: withUrlSafeSymbols, expected: true},
		{name: "empty", value: "", expected: false},
		{name: "password", value: "password", expected: false},
		{name: "API key", value: "AKCp8" + strings.Repeat("a", 68), expected: false},
		{name: "access token (JWT)", value: "eyJ2ZXIiOiIyIn0.eyJzdWIiOiJ1c2VyIn0.c2lnbmF0dXJl", expected: false},
		{name: "prefix only", value: "cmVmdGtu", expected: false},
		{name: "one character short", value: testReferenceToken[:63], expected: false},
		{name: "one character long", value: testReferenceToken + "A", expected: false},
		{name: "wrong prefix", value: "X" + testReferenceToken[1:], expected: false},
		{name: "character outside Base64", value: testReferenceToken[:63] + "!", expected: false},
		{name: "space inside", value: testReferenceToken[:63] + " ", expected: false},
		{name: "leading space", value: " " + testReferenceToken, expected: false},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			assert.Equal(t, testCase.expected, IsReferenceToken(testCase.value), "value of length %d", len(testCase.value))
		})
	}
}
