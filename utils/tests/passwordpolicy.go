package tests

import (
	"encoding/base64"
	"strconv"
	"strings"
	"sync/atomic"
)

// ExpectedDeprecationWarning is the password policy warning (RTECO-2779). Tests keep their own copy of the text,
// so they fail when it changes by mistake.
const ExpectedDeprecationWarning = "--password accepts only a reference token. Passwords and API keys are deprecated and will stop working on June 30th 2027. Use a reference token, or use --access-token."

// ExpectedUnsupportedError is the password policy error, returned when the policy is "error".
const ExpectedUnsupportedError = "--password accepts only a reference token. Passwords and API keys are no longer supported. Use a reference token, or use --access-token."

// DummyReferenceToken returns a value with the reference token format: the URL-safe Base64 encoding of
// "reftkn:01:0000000000:" and 27 letters. It is built at run time so secret scanners don't flag a literal.
func DummyReferenceToken() string {
	return base64.URLEncoding.EncodeToString([]byte("reftkn:01:0000000000:" + strings.Repeat("A", 27)))
}

var serverIdCounter atomic.Int64

// UniqueServerId returns a server ID that is new in this process. The password policy warning is logged once per
// server ID, so a fixed ID would hide the warning when a test runs again in the same process (go test -count=2).
func UniqueServerId(prefix string) string {
	return prefix + "-" + strconv.FormatInt(serverIdCounter.Add(1), 10)
}
