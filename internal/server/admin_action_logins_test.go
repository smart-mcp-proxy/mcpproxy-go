//go:build !server

package server

// Spec 133 PR-1b: approving, denying and cancelling a browser sign-in.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// signIn is one browser sign-in started over the public endpoints.
type signIn struct{ request, registration, verifier, resource string }

// registerSignInClient registers once: the public endpoint is rate limited.
func registerSignInClient(t *testing.T, e *adminE2E) string {
	t.Helper()
	resp, err := http.Post(e.base+"/oauth/register", "application/json",
		strings.NewReader(`{"redirect_uris":["`+oauthTestRedirect+`"],"client_name":"Private Reported Name"}`))
	require.NoError(t, err)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.Equal(t, http.StatusCreated, resp.StatusCode, string(raw))
	var reg struct {
		ClientID string `json:"client_id"`
	}
	require.NoError(t, json.Unmarshal(raw, &reg))
	return reg.ClientID
}

func beginSignIn(t *testing.T, e *adminE2E, registration, resourcePath string) signIn {
	t.Helper()
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	verifier, challenge := pkce()
	s := signIn{registration: registration, verifier: verifier, resource: e.base + resourcePath}
	resp, err := hc.Get(e.base + (&oauthFlow{}).authorizeQuery(registration, oauthTestRedirect, challenge, s.resource, "st"))
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusFound, resp.StatusCode)
	loc, err := url.Parse(resp.Header.Get("Location"))
	require.NoError(t, err)
	s.request = loc.Query().Get("request")
	require.NotEmpty(t, s.request, loc.String())
	return s
}

func (s signIn) exchangeStatus(t *testing.T, e *adminE2E, code string) int {
	t.Helper()
	resp, err := http.PostForm(e.base+"/oauth/token", url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {oauthTestRedirect},
		"client_id": {s.registration}, "code_verifier": {s.verifier}, "resource": {s.resource},
	})
	require.NoError(t, err)
	resp.Body.Close()
	return resp.StatusCode
}

func TestAdminActionDoors_LoginDecisions(t *testing.T) {
	useTempHome(t)
	e := newAdminE2E(t, func(c *config.Config) { c.MCPOAuthEnabled = true })
	reg := registerSignInClient(t, e)
	seen := 0
	require.Len(t, e.adminLines(&seen), 1, "the registration's own line")
	one := func(action, request string) (line, target map[string]interface{}) {
		t.Helper()
		lines := e.adminLines(&seen)
		require.Len(t, lines, 1, action)
		require.Equal(t, action, lines[0]["action"])
		target = lines[0]["target"].(map[string]interface{})
		require.Equal(t, "login", target["kind"])
		require.Equal(t, request, target["authorization_id"])
		require.NotContains(t, target, "grant_id")
		raw, _ := json.Marshal(lines[0])
		require.NotContains(t, string(raw), "Private Reported Name")
		return lines[0], target
	}
	approve := func(s signIn, requestID string, body map[string]any) (code string) {
		t.Helper()
		status, raw := e.rest(http.MethodPost, "/api/v1/oauth/authorizations/"+s.request+"/approve", requestID, body)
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
	tr, err := transport.NewStreamableHTTP(e.base+"/mcp", transport.WithHTTPHeaders(map[string]string{"X-API-Key": adminE2EAPIKey}))
	require.NoError(t, err)
	c := client.NewClient(tr)
	e.env.ConnectClient(c)
	t.Cleanup(func() { _ = c.Close() })
	revoke := func(id string) (failed bool) {
		t.Helper()
		res, err := c.CallTool(context.Background(), callReq("credentials", map[string]any{"operation": "revoke", "client": id}))
		require.NoError(t, err)
		return res.IsError
	}
	newClient := func(id string) map[string]any {
		return map[string]any{"client": map[string]any{"new": map[string]any{"id": id, "display_name": "Box"}}, "profile": "ro"}
	}

	// A sign-in at the generic address, denied: no client was resolved.
	s := beginSignIn(t, e, reg, "/mcp/oauth")
	status, raw := e.rest(http.MethodPost, "/api/v1/oauth/authorizations/"+s.request+"/deny", "req-d1", nil)
	require.Less(t, status, 300, string(raw))
	l, target := one("login.deny", s.request)
	require.Equal(t, "req-d1", l["request_id"])
	require.Equal(t, map[string]interface{}{"kind": "api_key"}, l["caller"])
	require.Len(t, target, 2, "only the authorization is known")
	status, _ = e.rest(http.MethodPost, "/api/v1/oauth/authorizations/"+s.request+"/deny", "", nil)
	require.GreaterOrEqual(t, status, 400)
	require.Empty(t, e.adminLines(&seen), "already decided")

	// On a client's own address the denied client is known.
	s = beginSignIn(t, e, reg, "/mcp/oauth/cursor")
	status, raw = e.rest(http.MethodPost, "/api/v1/oauth/authorizations/"+s.request+"/deny", "", nil)
	require.Less(t, status, 300, string(raw))
	_, target = one("login.deny", s.request)
	require.Regexp(t, `^cli_`, target["client_ref"])

	// An incomplete approval is refused; a complete one is one line, and a
	// client-wide revoke cancels the code it handed out. Nothing is stored for
	// the client yet, so the cancelled approval is the only change.
	s = beginSignIn(t, e, reg, "/mcp/oauth")
	status, _ = e.rest(http.MethodPost, "/api/v1/oauth/authorizations/"+s.request+"/approve", "", map[string]any{"client": map[string]any{}})
	require.GreaterOrEqual(t, status, 400)
	require.Empty(t, e.adminLines(&seen))
	code := approve(s, "req-a1", newClient("box-a"))
	l, target = one("login.approve", s.request)
	require.Equal(t, "req-a1", l["request_id"])
	require.Equal(t, true, target["client_id_withheld"], "the id may come from the name the client reported")
	ref := target["client_ref"]
	require.Regexp(t, `^cli_`, ref)
	require.True(t, revoke("box-a"), "no such client is stored")
	l, target = one("login.cancel", s.request)
	require.Equal(t, "mcp", l["source"])
	require.Equal(t, ref, target["client_ref"])
	require.Equal(t, http.StatusBadRequest, s.exchangeStatus(t, e, code), "the code stopped working")
	require.Empty(t, e.adminLines(&seen))

	// A pending sign-in that a revoke cancels is not an effect.
	beginSignIn(t, e, reg, "/mcp/oauth/cursor")
	require.True(t, revoke("cursor"))
	require.Empty(t, e.adminLines(&seen))

	// MCP client-wide revoke, and the legacy token-name door on a client whose
	// key is already revoked: the cancelled approval is written either way.
	status, raw = e.rest(http.MethodPost, "/api/v1/clients", "", map[string]any{"id": "box-b", "profile": "ro"})
	require.Less(t, status, 300, string(raw))
	created := e.adminLines(&seen)
	require.Len(t, created, 1)
	revision := func(id string) string {
		t.Helper()
		rev, err := e.env.proxyServer.runtime.StorageManager().ClientBindingRevision(id)
		require.NoError(t, err)
		return rev
	}
	existing := func() map[string]any {
		return map[string]any{"client": map[string]any{"id": "box-b"}, "binding_revision": revision("box-b")}
	}
	s = beginSignIn(t, e, reg, "/mcp/oauth")
	approve(s, "", existing())
	_, target = one("login.approve", s.request)
	require.Equal(t, "box-b", target["client_id"], "an administrator typed this id")
	require.Equal(t, created[0]["target"].(map[string]interface{})["ref"], target["client_ref"])

	require.False(t, revoke("box-b"))
	lines := e.adminLines(&seen)
	require.Len(t, lines, 2)
	require.Equal(t, "login.cancel", lines[0]["action"])
	require.Equal(t, target, lines[0]["target"])
	require.Equal(t, "mcp", lines[0]["source"])
	require.Equal(t, "client.key_revoke", lines[1]["action"])
	require.Equal(t, lines[0]["request_id"], lines[1]["request_id"])

	s = beginSignIn(t, e, reg, "/mcp/oauth")
	approve(s, "", existing())
	one("login.approve", s.request)
	status, raw = e.rest(http.MethodDelete, "/api/v1/tokens/client-box-b", "req-x2", nil)
	require.Less(t, status, 300, string(raw))
	l, _ = one("login.cancel", s.request)
	require.Equal(t, "req-x2", l["request_id"])

	// Forgetting a client that has nothing stored: refused, and the cancelled
	// approval is the only change.
	s = beginSignIn(t, e, reg, "/mcp/oauth")
	code = approve(s, "", newClient("box-d"))
	_, target = one("login.approve", s.request)
	status, raw = e.rest(http.MethodDelete, "/api/v1/clients/box-d", "req-f2", nil)
	require.Equal(t, http.StatusConflict, status, string(raw))
	l, cancelled := one("login.cancel", s.request)
	require.Equal(t, target["client_ref"], cancelled["client_ref"])
	require.Equal(t, "req-f2", l["request_id"])
	require.Equal(t, http.StatusBadRequest, s.exchangeStatus(t, e, code))
	status, _ = e.rest(http.MethodDelete, "/api/v1/clients/box-d", "", nil)
	require.Equal(t, http.StatusConflict, status)
	require.Empty(t, e.adminLines(&seen), "nothing left to cancel")

	// Disconnecting a client whose key is already revoked.
	status, raw = e.rest(http.MethodPost, "/api/v1/connect/cursor", "", map[string]any{})
	require.Less(t, status, 300, string(raw))
	status, raw = e.rest(http.MethodDelete, "/api/v1/clients/cursor/api-key", "", nil)
	require.Less(t, status, 300, string(raw))
	e.adminLines(&seen)
	s = beginSignIn(t, e, reg, "/mcp/oauth/cursor")
	approve(s, "", map[string]any{"binding_revision": revision("cursor")})
	one("login.approve", s.request)
	status, raw = e.rest(http.MethodDelete, "/api/v1/connect/cursor", "req-c1", nil)
	require.Less(t, status, 300, string(raw))
	l, _ = one("login.cancel", s.request)
	require.Equal(t, "req-c1", l["request_id"])

	// An exchanged code is no longer an approval that can be cancelled.
	s = beginSignIn(t, e, reg, "/mcp/oauth")
	code = approve(s, "", newClient("box-c"))
	one("login.approve", s.request)
	require.Equal(t, http.StatusOK, s.exchangeStatus(t, e, code))
	require.Len(t, e.adminLines(&seen), 2, "login.issue and the client's first binding")

	// Forgetting that client while a second sign-in is approved. Last: it also
	// deletes the registration.
	s = beginSignIn(t, e, reg, "/mcp/oauth/box-c")
	approve(s, "", map[string]any{"binding_revision": revision("box-c")})
	_, target = one("login.approve", s.request)
	status, raw = e.rest(http.MethodDelete, "/api/v1/clients/box-c", "req-f1", nil)
	require.Less(t, status, 300, string(raw))
	lines = e.adminLines(&seen)
	require.Len(t, lines, 2)
	require.Equal(t, "login.cancel", lines[0]["action"])
	require.Equal(t, target, lines[0]["target"])
	require.Equal(t, "client.forget", lines[1]["action"])
	require.Equal(t, target["client_ref"], lines[1]["target"].(map[string]interface{})["ref"])
	require.Equal(t, "req-f1", lines[0]["request_id"])
	require.Equal(t, "req-f1", lines[1]["request_id"])
}

// A registration is stored before anyone signed in: its caller is anonymous,
// and nothing the caller wrote about itself reaches the line.
func TestAdminActionDoors_LoginRegister(t *testing.T) {
	useTempHome(t)
	e := newAdminE2E(t, func(c *config.Config) { c.MCPOAuthEnabled = true })
	seen := 0
	post := func(body string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, e.base+"/oauth/register", strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Request-Id", "chosen-by-the-caller")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		return resp.StatusCode
	}

	// Refused registrations store nothing and write nothing.
	require.Equal(t, http.StatusBadRequest, post(`{"redirect_uris":[]}`))
	require.Equal(t, http.StatusBadRequest, post(`not json`))
	require.Empty(t, e.adminLines(&seen))

	// The public endpoint does not take its request id from the caller.
	require.Equal(t, http.StatusCreated, post(`{"redirect_uris":["`+oauthTestRedirect+`"]}`))
	lines := e.adminLines(&seen)
	require.Len(t, lines, 1)
	require.NotEqual(t, "chosen-by-the-caller", lines[0]["request_id"])

	ids := map[string]bool{}
	for range 2 {
		id := registerSignInClient(t, e)
		lines := e.adminLines(&seen)
		require.Len(t, lines, 1)
		l := lines[0]
		require.Equal(t, "login.register", l["action"])
		require.Equal(t, map[string]interface{}{"kind": "anonymous"}, l["caller"])
		require.Equal(t, map[string]interface{}{"kind": "login_registration", "name": id}, l["target"])
		require.Equal(t, "api", l["source"])
		require.NotContains(t, l, "trigger")
		require.NotContains(t, l, "policy")
		require.NotContains(t, l, "changes")
		requestID, _ := l["request_id"].(string)
		require.NotEmpty(t, requestID)
		require.False(t, ids[requestID], "each request has its own id")
		ids[requestID] = true
		raw, _ := json.Marshal(l)
		require.NotContains(t, string(raw), "Private Reported Name")
		require.NotContains(t, string(raw), oauthTestRedirect)
		stored, err := e.env.proxyServer.runtime.StorageManager().GetOAuthRegistration(id)
		require.NoError(t, err)
		require.Equal(t, stored.CreatedAt.Format("2006-01-02T15:04:05.000000000Z"), l["ts"], "the stored time")
	}
}
