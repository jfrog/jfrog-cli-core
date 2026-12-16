package config

import "regexp"

// A reference token is the URL-safe Base64 encoding of "reftkn:01:<expiry>:<random>".
// The pattern follows the server: JFrog Access (AccessAuthenticationResolver.isReferenceToken) treats a value as a
// reference token when it starts with "cmVmdGtu" (the URL-safe Base64 encoding of "reftkn"), is exactly 64 characters
// long and holds only Base64 characters. Any other value is sent to the server as a password.
var referenceTokenPattern = regexp.MustCompile(`^cmVmdGtu[A-Za-z0-9+/_=-]{56}$`)

// IsReferenceToken reports whether value has the format of a JFrog reference token.
// It is a local check of the format only: it makes no network call.
func IsReferenceToken(value string) bool {
	return referenceTokenPattern.MatchString(value)
}
