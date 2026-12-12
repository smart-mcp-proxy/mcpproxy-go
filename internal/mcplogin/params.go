package mcplogin

import (
	"net/url"
	"strings"
)

// AuthorizeParams are the parameters the authorization endpoints read.
// client_id and redirect_uri come first: RepeatedParam reports them before
// the others, so the caller can refuse them without a redirect.
var AuthorizeParams = []string{
	"client_id", "redirect_uri", "response_type", "state",
	"code_challenge", "code_challenge_method", "resource",
}

// TokenParams are the parameters the token endpoints read.
var TokenParams = []string{
	"grant_type", "code", "redirect_uri", "client_id",
	"code_verifier", "refresh_token", "resource",
}

// RepeatedParam returns the first of names that v holds more than once, or
// "" when each appears at most once.
//
// RFC 6749 §3.1 and §3.2: request parameters MUST NOT be included more than
// once, and such a request is invalid_request. The endpoints read one value
// with url.Values.Get, which takes the first and silently drops the rest, so
// they ask this first. RFC 8707 lets a client repeat resource to ask for
// several resources; these servers issue a token for exactly one, so a
// repeated resource is refused (invalid_target) rather than narrowed to the
// first one.
func RepeatedParam(v url.Values, names []string) string {
	for _, name := range names {
		if len(v[name]) > 1 {
			return name
		}
	}
	return ""
}

// RepeatedParamInQuery is RepeatedParam over a raw query string. url.Query
// and url.ParseQuery drop a pair whose key or value does not decode, so a
// parameter sent once well-formed and once malformed looks single in
// url.Values, and the endpoint would use the well-formed one. Every pair
// counts here, its key decoded when it can be.
func RepeatedParamInQuery(rawQuery string, names []string) string {
	count := make(map[string]int, len(names))
	for _, name := range names {
		count[name] = 0
	}
	for _, pair := range strings.Split(rawQuery, "&") {
		if pair == "" {
			continue
		}
		key, _, _ := strings.Cut(pair, "=")
		if k, err := url.QueryUnescape(key); err == nil {
			key = k
		}
		if _, named := count[key]; named {
			count[key]++
		}
	}
	for _, name := range names {
		if count[name] > 1 {
			return name
		}
	}
	return ""
}

// StateToEcho is the state an error redirect may carry: none when state
// itself was sent more than once, whatever other parameter also repeats,
// since the client could not tell which of its values came back.
func StateToEcho(rawQuery, state string) string {
	if RepeatedParamInQuery(rawQuery, []string{"state"}) != "" {
		return ""
	}
	return state
}
