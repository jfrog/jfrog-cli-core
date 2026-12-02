package token

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/jfrog/jfrog-client-go/access/services"
	"github.com/jfrog/jfrog-client-go/utils/errorutils"
)

type Revocability string

const (
	Revocable           Revocability = "Revocable"
	NonRevocable        Revocability = "Non-revocable"
	RevocabilityUnknown Revocability = "Unknown"
)

type revocableMark int

const (
	notMarked revocableMark = iota
	marked
	cantCheckMark
)

type ownTokenDetails struct {
	fetched  bool
	details  *services.TokenDetails
	notFound bool
}

func newOwnTokenDetails(details *services.TokenDetails, err error) ownTokenDetails {
	outcome := ownTokenDetails{fetched: true}
	var responseErr *errorutils.HttpResponseError
	switch {
	case err == nil && usableTokenDetails(details):
		outcome.details = details
	case errors.As(err, &responseErr) && responseErr.StatusCode == http.StatusNotFound && isTokenNotFound(responseErr.Body):
		outcome.notFound = true
	}
	return outcome
}

// Access answers an unknown token with a "Not Found" detail. Any other 404 (e.g. from a gateway without the route)
// doesn't show that the token isn't stored.
func isTokenNotFound(body []byte) bool {
	var response struct {
		Errors []struct {
			Detail string `json:"detail"`
		} `json:"errors"`
	}
	if json.Unmarshal(body, &response) != nil {
		return false
	}
	for _, item := range response.Errors {
		if strings.EqualFold(item.Detail, "Not Found") {
			return true
		}
	}
	return false
}

func usableTokenDetails(details *services.TokenDetails) bool {
	return details != nil && details.TokenId != "" && details.IssuedAt != nil && *details.IssuedAt > 0 && details.Refreshable != nil
}

func (c *AccessTokenVerifyCommand) revocability() Revocability {
	if c.neverExpires() {
		return Revocable
	}
	config, err := c.client.GetSharedConfig()
	if err != nil || config == nil || config.TokenRevocableExpiryThreshold == nil {
		return RevocabilityUnknown
	}
	threshold := *config.TokenRevocableExpiryThreshold
	mark := c.mark()
	if mark == marked {
		return Revocable
	}
	if refreshable, known := c.refreshable(); known && refreshable {
		return Revocable
	}
	lifespan, lifespanKnown := c.lifespan()
	if threshold == 0 || threshold > 0 && lifespanKnown && lifespan >= threshold {
		return Revocable
	}
	if !c.tokenDetails.fetched {
		c.tokenDetails = newOwnTokenDetails(c.client.GetOwnTokenDetails())
	}
	refreshable, refreshableKnown := c.refreshable()
	switch {
	case refreshableKnown && refreshable:
		return Revocable
	case threshold > 0 && !lifespanKnown, mark == cantCheckMark, !refreshableKnown, c.result.Format == TokenFormatReference:
		return RevocabilityUnknown
	default:
		return NonRevocable
	}
}

func (c *AccessTokenVerifyCommand) neverExpires() bool {
	if c.result.Format == TokenFormatJWT {
		return c.payload.Exp == 0
	}
	details := c.tokenDetails.details
	return details != nil && (details.Expiry == nil || *details.Expiry == 0)
}

func (c *AccessTokenVerifyCommand) lifespan() (int64, bool) {
	if c.result.Format == TokenFormatJWT {
		issuedAt := int64(c.payload.Iat)
		lifespan := int64(c.payload.Exp) - issuedAt
		return lifespan, issuedAt > 0 && lifespan >= 1
	}
	details := c.tokenDetails.details
	if details == nil || details.Expiry == nil || *details.Expiry <= *details.IssuedAt {
		return 0, false
	}
	return *details.Expiry - *details.IssuedAt, true
}

func (c *AccessTokenVerifyCommand) refreshable() (refreshable, known bool) {
	switch {
	case c.tokenDetails.details != nil:
		return *c.tokenDetails.details.Refreshable, true
	case c.tokenDetails.notFound && c.result.Format == TokenFormatJWT:
		return false, true
	default:
		return false, false
	}
}

func (c *AccessTokenVerifyCommand) mark() revocableMark {
	if c.result.Format != TokenFormatJWT {
		return notMarked
	}
	return markOf(c.payload.Ext)
}

func markOf(ext string) revocableMark {
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(ext), &fields) != nil {
		return notMarked
	}
	var value interface{}
	if raw, ok := fields["revocable"]; !ok || json.Unmarshal(raw, &value) != nil {
		return notMarked
	}
	switch value := value.(type) {
	case bool:
		if value {
			return marked
		}
	case float64:
		if value > 0 {
			return marked
		}
	case string:
		if strings.EqualFold(value, "true") {
			return marked
		}
		if strings.EqualFold(strings.TrimSpace(value), "true") {
			return cantCheckMark
		}
	}
	return notMarked
}
