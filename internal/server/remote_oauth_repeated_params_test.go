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
	resp, regErr, err := svc.Register(mcplogin.RegistrationRequest{RedirectURIs: []string{remoteRepeatRedirect}, ClientName: "ChatGPT"})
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
	assert.Equal(t, "st", loc.Query().Get("state"))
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
