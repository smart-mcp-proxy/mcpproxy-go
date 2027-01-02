//go:build !server

package server

// Spec 133 PR-1b: logins the public token endpoint stores, replaces and
// revokes, and approved codes a failed exchange burns. The proxy decides all
// of them, so every line is `internal` and names its policy.

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

type tokenAnswer struct {
	Status  int
	Refresh string `json:"refresh_token"`
	Error   string `json:"error"`
}

func postToken(t *testing.T, e *adminE2E, form url.Values) tokenAnswer {
	t.Helper()
	resp, err := http.PostForm(e.base+"/oauth/token", form)
	require.NoError(t, err)
	defer resp.Body.Close()
	a := tokenAnswer{Status: resp.StatusCode}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&a))
	return a
}

func (s signIn) codeForm(code string) url.Values {
	return url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {oauthTestRedirect},
		"client_id": {s.registration}, "code_verifier": {s.verifier}, "resource": {s.resource},
	}
}

func approveSignIn(t *testing.T, e *adminE2E, s signIn, body map[string]any) (code string) {
	t.Helper()
	status, raw := e.rest(http.MethodPost, "/api/v1/oauth/authorizations/"+s.request+"/approve", "", body)
	require.Less(t, status, 300, string(raw))
	var r struct {
		Data struct {
			RedirectURL string `json:"redirect_url"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(raw, &r))
	u, err := url.Parse(r.Data.RedirectURL)
	require.NoError(t, err)
	require.NotEmpty(t, u.Query().Get("code"), string(raw))
	return u.Query().Get("code")
}

func TestAdminActionDoors_TokenEndpoint(t *testing.T) {
	useTempHome(t)
	e := newAdminE2E(t, func(c *config.Config) { c.MCPOAuthEnabled = true })
	reg := registerSignInClient(t, e)
	seen := 0
	require.Len(t, e.adminLines(&seen), 1, "the registration's own line")
	revision := func(id string) string {
		t.Helper()
		rev, err := e.env.proxyServer.runtime.StorageManager().ClientBindingRevision(id)
		require.NoError(t, err)
		return rev
	}
	// start approves one sign-in and returns its approval line's target.
	start := func(path string, body map[string]any) (signIn, string, map[string]interface{}) {
		t.Helper()
		s := beginSignIn(t, e, reg, path)
		code := approveSignIn(t, e, s, body)
		lines := e.adminLines(&seen)
		require.Len(t, lines, 1)
		require.Equal(t, "login.approve", lines[0]["action"])
		return s, code, lines[0]["target"].(map[string]interface{})
	}
	// lines returns the new lines by action, after checking who decided.
	lines := func(policies map[string]string) map[string]map[string]interface{} {
		t.Helper()
		got := e.adminLines(&seen)
		require.Len(t, got, len(policies))
		out := map[string]map[string]interface{}{}
		for _, l := range got {
			action := l["action"].(string)
			require.Equal(t, map[string]interface{}{"kind": "internal"}, l["caller"], action)
			require.Equal(t, "policy", l["trigger"], action)
			require.Equal(t, policies[action], l["policy"], action)
			require.Equal(t, "api", l["source"], action)
			require.NotEmpty(t, l["request_id"], action)
			require.Equal(t, got[0]["request_id"], l["request_id"], "one exchange, one request id")
			out[action] = l
		}
		return out
	}
	target := func(l map[string]interface{}) map[string]interface{} {
		return l["target"].(map[string]interface{})
	}

	// A new client: its login and its first binding.
	s, code, approved := start("/mcp/oauth", map[string]any{
		"client": map[string]any{"new": map[string]any{"id": "box-a", "display_name": "Box"}}, "profile": "ro"})
	first := postToken(t, e, s.codeForm(code))
	require.Equal(t, http.StatusOK, first.Status)
	got := lines(map[string]string{"login.issue": "login_exchange", "client.bind": "login_exchange"})
	issue := got["login.issue"]
	require.Equal(t, s.request, target(issue)["authorization_id"])
	require.Equal(t, approved["client_ref"], target(issue)["client_ref"])
	require.Equal(t, true, target(issue)["client_id_withheld"])
	require.NotContains(t, issue, "changes")
	grantA, _ := target(issue)["grant_id"].(string)
	require.NotEmpty(t, grantA)
	require.Equal(t, approved["client_ref"], target(got["client.bind"])["ref"])
	require.Equal(t, []interface{}{
		map[string]interface{}{"field": "/profile_mode", "withheld": "value"},
		map[string]interface{}{"field": "/profile_pin", "withheld": "value"},
	}, got["client.bind"]["changes"])
	require.Equal(t, 1, e.activityRequestIDs(issue["request_id"].(string)), "the activity row joins the line")
	raw, _ := json.Marshal(issue)
	require.NotContains(t, string(raw), code)

	// Refreshing a login is bookkeeping.
	refresh := func(tok string) tokenAnswer {
		return postToken(t, e, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok}, "client_id": {reg}})
	}
	second := refresh(first.Refresh)
	require.Equal(t, http.StatusOK, second.Status)
	require.Empty(t, e.adminLines(&seen))

	// A second login that replaces the first one.
	s, code, _ = start("/mcp/oauth/box-a", map[string]any{"binding_revision": revision("box-a"), "replace_grant": grantA})
	require.Equal(t, http.StatusOK, postToken(t, e, s.codeForm(code)).Status)
	got = lines(map[string]string{"login.issue": "login_exchange", "login.revoke": "login_replaced"})
	require.Equal(t, grantA, target(got["login.revoke"])["grant_id"])
	grantB := target(got["login.issue"])["grant_id"]
	require.NotEqual(t, grantA, grantB)

	// Presenting that code again revokes the login it produced, once.
	require.Equal(t, "invalid_grant", postToken(t, e, s.codeForm(code)).Error)
	got = lines(map[string]string{"login.revoke": "login_replay"})
	require.Equal(t, grantB, target(got["login.revoke"])["grant_id"])
	require.Equal(t, approved["client_ref"], target(got["login.revoke"])["client_ref"])
	require.Equal(t, "invalid_grant", postToken(t, e, s.codeForm(code)).Error)
	require.Empty(t, e.adminLines(&seen))

	// A failed exchange burns the approved code; presenting it again changes nothing.
	s, code, approved = start("/mcp/oauth/box-a", map[string]any{"binding_revision": revision("box-a")})
	wrong := s.codeForm(code)
	wrong.Set("code_verifier", "not-the-verifier-not-the-verifier-not-the-verifier")
	require.Equal(t, "invalid_grant", postToken(t, e, wrong).Error)
	got = lines(map[string]string{"login.cancel": "login_exchange"})
	require.Equal(t, approved, target(got["login.cancel"]))
	require.Equal(t, "invalid_grant", postToken(t, e, s.codeForm(code)).Error)
	require.Empty(t, e.adminLines(&seen))

	// A client that already has an API key keeps its binding: no client.bind.
	// Its replayed refresh token revokes the login.
	status, body := e.rest(http.MethodPost, "/api/v1/clients", "", map[string]any{"id": "box-b", "profile": "ro"})
	require.Less(t, status, 300, string(body))
	require.Len(t, e.adminLines(&seen), 1)
	s, code, _ = start("/mcp/oauth", map[string]any{"client": map[string]any{"id": "box-b"}, "binding_revision": revision("box-b")})
	first = postToken(t, e, s.codeForm(code))
	require.Equal(t, http.StatusOK, first.Status)
	got = lines(map[string]string{"login.issue": "login_exchange"})
	require.Equal(t, "box-b", target(got["login.issue"])["client_id"])
	grantC := target(got["login.issue"])["grant_id"]
	require.Equal(t, http.StatusOK, refresh(first.Refresh).Status)
	require.Equal(t, "invalid_grant", refresh(first.Refresh).Error)
	got = lines(map[string]string{"login.revoke": "login_replay"})
	require.Equal(t, grantC, target(got["login.revoke"])["grant_id"])

	// Unknown codes and tokens write nothing.
	require.Equal(t, "invalid_grant", postToken(t, e, s.codeForm("mcp_code_unknown")).Error)
	require.Equal(t, "invalid_grant", refresh("mcp_ort_unknown").Error)
	require.Empty(t, e.adminLines(&seen))
}
