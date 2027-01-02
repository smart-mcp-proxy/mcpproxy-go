//go:build !server

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/mcplogin"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/remoteingress"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

const remoteRepeatRedirect = "https://chatgpt.com/connector_platform_oauth_redirect"

// The remote sign-in endpoints refuse a repeated OAuth parameter instead of
// using its first value (RFC 6749 §3.1, §3.2).
func TestRemoteOAuthHTTP_RepeatedParameterRefused(t *testing.T) {
	on := true
	srv := newOAuthLoginTestServer(t, func(c *config.Config) {
		c.MCPOAuthEnabled = true
		c.RemoteOAuth = &config.RemoteOAuthConfig{Enabled: true, PublicOrigin: remoteTestOrigin}
		c.Profiles = append(c.Profiles, config.ProfileConfig{Name: "phone", MaxTier: "read", AllowRemote: &on})
	})
	svc := srv.remoteSvc()
	require.NotNil(t, svc)
	_, err := svc.CreateClient(context.Background(), runtime.Actor{Kind: "admin", Name: "test"}, "chatgpt", "ChatGPT", "phone")
	require.NoError(t, err)
	resp, regErr, err := svc.Register(context.Background(), mcplogin.RegistrationRequest{RedirectURIs: []string{remoteRepeatRedirect}, ClientName: "ChatGPT"})
	require.NoError(t, err)
	require.Nil(t, regErr)
	regID, _ := resp["client_id"].(string)
	require.NotEmpty(t, regID)
	_, challenge := pkce()
	d := remoteDecision{classify: true, serve: true, origin: remoteTestOrigin}

	authorize := func(q url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, remoteTestOrigin+"/oauth/authorize?"+q.Encode(), http.NoBody)
		rec := httptest.NewRecorder()
		srv.remoteAuthorize(rec, r, d, remoteingress.Result{})
		return rec
	}
	query := func() url.Values {
		return url.Values{
			"response_type": {"code"}, "client_id": {regID}, "redirect_uri": {remoteRepeatRedirect},
			"code_challenge": {challenge}, "code_challenge_method": {"S256"},
			"resource": {remoteTestOrigin + "/mcp/oauth/chatgpt"}, "state": {"st"},
		}
	}

	// A repeated client_id: an error page, no redirect, no sign-in request.
	q := query()
	q.Add("client_id", regID)
	rec := authorize(q)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Empty(t, rec.Header().Get("Location"))
	assert.Contains(t, rec.Body.String(), "client_id must not be repeated")

	// A repeated state is sent back to the client's callback with
	// invalid_request instead of starting a sign-in that waits for approval.
	q = query()
	q.Add("state", "other")
	rec = authorize(q)
	require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
	loc, err := url.Parse(rec.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "chatgpt.com", loc.Host, "redirected to the client, not to the waiting page")
	assert.Equal(t, "invalid_request", loc.Query().Get("error"))
	assert.False(t, loc.Query().Has("state"), "a repeated state is not echoed (#2220): %s", loc)
	assert.Equal(t, remoteTestOrigin, loc.Query().Get("iss"))
	assert.Empty(t, rec.Result().Cookies(), "no sign-in request was bound to the browser")

	// The same request with each parameter once starts a sign-in.
	rec = authorize(query())
	require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
	assert.True(t, strings.HasPrefix(rec.Header().Get("Location"), remoteTestOrigin+remoteWaitPath+"?request="), rec.Header().Get("Location"))

	// Token: a repeated parameter is invalid_request (invalid_target for
	// resource), decided before the code or refresh token is looked at.
	for p, want := range map[string]string{"code": "invalid_request", "refresh_token": "invalid_request", "grant_type": "invalid_request", "resource": "invalid_target"} {
		form := url.Values{"grant_type": {"authorization_code"}, "client_id": {regID}, "code": {"mcp_rac_x"}}
		form.Add(p, "a")
		form.Add(p, "b")
		r := httptest.NewRequest(http.MethodPost, remoteTestOrigin+"/oauth/token", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		srv.remoteToken(rec, r, remoteingress.Result{})
		assert.Equal(t, http.StatusBadRequest, rec.Code, p)
		var body map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), p)
		assert.Equal(t, want, body["error"], p)
	}
}

// A refused repeated token request touches nothing: the real code is still
// exchangeable afterwards, and the real refresh token is not rotated (#2220).
func TestRemoteOAuthHTTP_RepeatedTokenParameterKeepsCodeAndRefreshToken(t *testing.T) {
	on := true
	srv := newOAuthLoginTestServer(t, func(c *config.Config) {
		c.MCPOAuthEnabled = true
		c.RemoteOAuth = &config.RemoteOAuthConfig{Enabled: true, PublicOrigin: remoteTestOrigin}
		c.Profiles = append(c.Profiles, config.ProfileConfig{Name: "phone", MaxTier: "read", AllowRemote: &on})
	})
	svc := srv.remoteSvc()
	require.NotNil(t, svc)
	admin := runtime.Actor{Kind: "admin", Name: "test"}
	_, err := svc.CreateClient(context.Background(), admin, "chatgpt", "ChatGPT", "phone")
	require.NoError(t, err)
	resp, regErr, err := svc.Register(context.Background(), mcplogin.RegistrationRequest{RedirectURIs: []string{remoteRepeatRedirect}, ClientName: "ChatGPT"})
	require.NoError(t, err)
	require.Nil(t, regErr)
	regID, _ := resp["client_id"].(string)
	verifier, challenge := pkce()

	res, aerr := svc.BeginAuthorization(runtime.RemoteAuthorizeInput{
		RegistrationID: regID, RedirectURI: remoteRepeatRedirect, State: "st", CodeChallenge: challenge,
		Method: "S256", Resource: remoteTestOrigin + "/mcp/oauth/chatgpt", ResponseType: "code",
	})
	require.Nil(t, aerr)
	w, err := svc.Wait(res.Handle, res.CookieSecret)
	require.NoError(t, err)
	_, err = svc.ApproveByCode(context.Background(), admin, "", w.UserCode)
	require.NoError(t, err)
	w, err = svc.Wait(res.Handle, res.CookieSecret)
	require.NoError(t, err)
	cb, err := url.Parse(w.Redirect)
	require.NoError(t, err)
	code := cb.Query().Get("code")
	require.NotEmpty(t, code)

	token := func(form url.Values) (int, map[string]any) {
		r := httptest.NewRequest(http.MethodPost, remoteTestOrigin+"/oauth/token", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		srv.remoteToken(rec, r, remoteingress.Result{})
		var body map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
		return rec.Code, body
	}
	exchange := url.Values{"grant_type": {"authorization_code"}, "client_id": {regID}, "code": {code},
		"redirect_uri": {remoteRepeatRedirect}, "code_verifier": {verifier}}

	bad := url.Values{}
	for k, v := range exchange {
		bad[k] = v
	}
	bad["code_verifier"] = []string{verifier, "other"}
	status, body := token(bad)
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, "invalid_request", body["error"])

	status, body = token(exchange)
	require.Equal(t, http.StatusOK, status, "the refused request must not use up the code: %v", body)
	refresh, _ := body["refresh_token"].(string)
	require.NotEmpty(t, refresh)

	status, body = token(url.Values{"grant_type": {"refresh_token"}, "client_id": {regID}, "refresh_token": {refresh, "other"}})
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, "invalid_request", body["error"])

	status, body = token(url.Values{"grant_type": {"refresh_token"}, "client_id": {regID}, "refresh_token": {refresh}})
	require.Equal(t, http.StatusOK, status, "the refused request must not rotate the refresh token: %v", body)
}

// A repeated resource is answered the same whichever value comes first, and a
// parameter sent once well-formed and once malformed is a repeat (#2220).
func TestRemoteOAuthHTTP_RepeatedParameterOrderAndMalformedPairs(t *testing.T) {
	on := true
	srv := newOAuthLoginTestServer(t, func(c *config.Config) {
		c.MCPOAuthEnabled = true
		c.RemoteOAuth = &config.RemoteOAuthConfig{Enabled: true, PublicOrigin: remoteTestOrigin}
		c.Profiles = append(c.Profiles, config.ProfileConfig{Name: "phone", MaxTier: "read", AllowRemote: &on})
	})
	svc := srv.remoteSvc()
	require.NotNil(t, svc)
	_, err := svc.CreateClient(context.Background(), runtime.Actor{Kind: "admin", Name: "test"}, "chatgpt", "ChatGPT", "phone")
	require.NoError(t, err)
	resp, regErr, err := svc.Register(context.Background(), mcplogin.RegistrationRequest{RedirectURIs: []string{remoteRepeatRedirect}, ClientName: "ChatGPT"})
	require.NoError(t, err)
	require.Nil(t, regErr)
	regID, _ := resp["client_id"].(string)
	require.NotEmpty(t, regID)
	_, challenge := pkce()
	d := remoteDecision{classify: true, serve: true, origin: remoteTestOrigin}

	authorize := func(q url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, remoteTestOrigin+"/oauth/authorize?"+q.Encode(), http.NoBody)
		rec := httptest.NewRecorder()
		srv.remoteAuthorize(rec, r, d, remoteingress.Result{})
		return rec
	}
	query := func() url.Values {
		return url.Values{
			"response_type": {"code"}, "client_id": {regID}, "redirect_uri": {remoteRepeatRedirect},
			"code_challenge": {challenge}, "code_challenge_method": {"S256"},
			"resource": {remoteTestOrigin + "/mcp/oauth/chatgpt"}, "state": {"st"},
		}
	}

	// A repeated resource is invalid_target whichever value comes first, an
	// eligible client or one that does not exist (#2220).
	for _, order := range [][]string{
		{remoteTestOrigin + "/mcp/oauth/chatgpt", remoteTestOrigin + "/mcp/oauth/no-such-client"},
		{remoteTestOrigin + "/mcp/oauth/no-such-client", remoteTestOrigin + "/mcp/oauth/chatgpt"},
	} {
		q := query()
		q["resource"] = order
		rec := authorize(q)
		require.Equal(t, http.StatusFound, rec.Code, "%v: %s", order, rec.Body.String())
		loc, err := url.Parse(rec.Header().Get("Location"))
		require.NoError(t, err)
		assert.Equal(t, "invalid_target", loc.Query().Get("error"), order)
	}

	// One well-formed and one malformed occurrence is still a repeat (#2220).
	r0 := httptest.NewRequest(http.MethodGet, remoteTestOrigin+"/oauth/authorize?"+query().Encode()+"&client_id=%zz", http.NoBody)
	rec := httptest.NewRecorder()
	srv.remoteAuthorize(rec, r0, d, remoteingress.Result{})
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Empty(t, rec.Header().Get("Location"))
	assert.Contains(t, rec.Body.String(), "client_id must not be repeated")

	// A repeated state is not echoed even when another repeated parameter
	// decides the error.
	q := query()
	q.Add("response_type", "code")
	q.Add("state", "other")
	rec = authorize(q)
	require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
	loc, err := url.Parse(rec.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "invalid_request", loc.Query().Get("error"))
	assert.False(t, loc.Query().Has("state"), "a repeated state is not echoed: %s", loc)
}
