//go:build !server

package server

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// RFC 6749 §3.1: authorization request parameters must not be repeated. The
// endpoint used to take the first value of each and drop the rest, so a
// request the client and the server read differently was accepted.
func TestOAuthLoginHTTP_Authorize_RepeatedParameterRefused(t *testing.T) {
	f := newOAuthFlow(t, nil)
	regID := f.register(oauthTestRedirect)
	_, challenge := pkce()
	resource := oauthTestOrigin + "/mcp/oauth/cursor"
	base := func() url.Values {
		return url.Values{
			"response_type": {"code"}, "client_id": {regID}, "redirect_uri": {oauthTestRedirect},
			"code_challenge": {challenge}, "code_challenge_method": {"S256"}, "resource": {resource},
			"state": {"st"},
		}
	}

	// A repeated client_id or redirect_uri names no one client or callback:
	// an error page, never a redirect.
	for _, p := range []string{"client_id", "redirect_uri"} {
		q := base()
		q.Add(p, q.Get(p))
		rec := f.get("/oauth/authorize?"+q.Encode(), nil)
		assert.Equal(t, http.StatusBadRequest, rec.Code, p)
		assert.Empty(t, rec.Header().Get("Location"), p)
		assert.Contains(t, rec.Body.String(), p+" must not be repeated", p)
	}

	// Any other repeated parameter is redirected back with an error, and no
	// sign-in request is created.
	for p, wantErr := range map[string]string{
		"state":                 "invalid_request",
		"response_type":         "invalid_request",
		"code_challenge":        "invalid_request",
		"code_challenge_method": "invalid_request",
		"resource":              "invalid_target",
	} {
		q := base()
		q.Add(p, q.Get(p))
		rec := f.get("/oauth/authorize?"+q.Encode(), nil)
		require.Equal(t, http.StatusFound, rec.Code, p)
		loc, err := url.Parse(rec.Header().Get("Location"))
		require.NoError(t, err, p)
		assert.Equal(t, "/callback", loc.Path, "%s: redirected to the client, not to the consent page", p)
		assert.Equal(t, wantErr, loc.Query().Get("error"), p)
		if p == "state" {
			// Which of two states is the client's own is unknown: neither is
			// echoed (#2220).
			assert.False(t, loc.Query().Has("state"), "a repeated state is not echoed: %s", loc)
		} else {
			assert.Equal(t, "st", loc.Query().Get("state"), p)
		}
	}

	// A repeated state is not echoed even when another repeated parameter
	// decides the error.
	{
		q := base()
		q.Add("response_type", "code")
		q.Add("state", "other")
		rec := f.get("/oauth/authorize?"+q.Encode(), nil)
		require.Equal(t, http.StatusFound, rec.Code)
		loc, err := url.Parse(rec.Header().Get("Location"))
		require.NoError(t, err)
		assert.Equal(t, "invalid_request", loc.Query().Get("error"))
		assert.False(t, loc.Query().Has("state"), "a repeated state is not echoed: %s", loc)
	}

	// A repeated resource is refused the same way whichever value comes
	// first, an eligible one or one naming no client (#2220).
	for _, order := range [][]string{
		{resource, oauthTestOrigin + "/mcp/oauth/no-such-client"},
		{oauthTestOrigin + "/mcp/oauth/no-such-client", resource},
	} {
		q := base()
		q["resource"] = order
		rec := f.get("/oauth/authorize?"+q.Encode(), nil)
		require.Equal(t, http.StatusFound, rec.Code, "%v: %s", order, rec.Body.String())
		loc, err := url.Parse(rec.Header().Get("Location"))
		require.NoError(t, err)
		assert.Equal(t, "invalid_target", loc.Query().Get("error"), order)
	}

	// A parameter sent once well-formed and once with a value that does not
	// decode is still repeated: url.Values drops the malformed pair (#2220).
	rec0 := f.get("/oauth/authorize?"+base().Encode()+"&client_id=%zz", nil)
	assert.Equal(t, http.StatusBadRequest, rec0.Code)
	assert.Empty(t, rec0.Header().Get("Location"))
	assert.Contains(t, rec0.Body.String(), "client_id must not be repeated")
	rec0 = f.get("/oauth/authorize?"+base().Encode()+"&code_challenge=%zz", nil)
	require.Equal(t, http.StatusFound, rec0.Code)
	loc0, err := url.Parse(rec0.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "/callback", loc0.Path, "no sign-in request")
	assert.Equal(t, "invalid_request", loc0.Query().Get("error"))

	// The same request with each parameter once still starts a sign-in.
	rec := f.get("/oauth/authorize?"+base().Encode(), nil)
	require.Equal(t, http.StatusFound, rec.Code)
	assert.True(t, strings.HasPrefix(rec.Header().Get("Location"), oauthTestOrigin+"/ui/authorize?request="), rec.Header().Get("Location"))
}

// RFC 6749 §3.2 and §5.2: a token request with a repeated parameter is
// invalid_request (invalid_target for resource). It is refused before the
// code or refresh token is looked at, so neither is used up.
func TestOAuthLoginHTTP_Token_RepeatedParameterRefused(t *testing.T) {
	f := newOAuthFlow(t, nil)
	regID := f.register(oauthTestRedirect)
	verifier, challenge := pkce()
	resource := oauthTestOrigin + "/mcp/oauth/cursor"
	code := f.approve(f.authorize(regID, oauthTestRedirect, challenge, resource), "cursor")
	form := func() url.Values {
		return url.Values{
			"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {oauthTestRedirect},
			"client_id": {regID}, "code_verifier": {verifier}, "resource": {resource},
		}
	}

	for p, wantErr := range map[string]string{
		"grant_type":    "invalid_request",
		"code":          "invalid_request",
		"redirect_uri":  "invalid_request",
		"client_id":     "invalid_request",
		"code_verifier": "invalid_request",
		"resource":      "invalid_target",
	} {
		v := form()
		v.Add(p, "other")
		rec := f.postForm("/oauth/token", v)
		assert.Equal(t, http.StatusBadRequest, rec.Code, p)
		assert.Equal(t, wantErr, decodeBody(t, rec)["error"], p)
	}

	// The code was not consumed by the refused requests.
	rec := f.postForm("/oauth/token", form())
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	refresh, _ := decodeBody(t, rec)["refresh_token"].(string)
	require.NotEmpty(t, refresh)

	// A repeated refresh_token is refused, and the token is not rotated.
	rec = f.postForm("/oauth/token", url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {refresh, "other"}, "client_id": {regID},
	})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "invalid_request", decodeBody(t, rec)["error"])
	rec = f.refreshWith(regID, refresh)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}
