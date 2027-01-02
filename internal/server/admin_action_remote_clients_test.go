//go:build !server

package server

// Spec 133 PR-1b: the administrator doors of remote sign-in (Spec 145).

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/mcplogin"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

func TestAdminActionDoors_RemoteSignIn(t *testing.T) {
	useTempHome(t)
	const origin = "https://mcp.example.com"
	const redirect = "https://chatgpt.com/connector_platform_oauth_redirect"
	on := true
	e := newAdminE2E(t, func(c *config.Config) {
		c.MCPOAuthEnabled = true
		c.RemoteOAuth = &config.RemoteOAuthConfig{Enabled: true, PublicOrigin: origin}
		c.Profiles = append(c.Profiles,
			config.ProfileConfig{Name: "remote-a", Servers: []string{"*"}, AllowRemote: &on},
			config.ProfileConfig{Name: "remote-b", Servers: []string{"*"}, AllowRemote: &on})
	})
	svc := e.env.proxyServer.runtime.RemoteOAuthService()
	seen := 0
	const clients = "/api/v1/oauth/remote/clients"
	call := func(method, path, requestID string, body any) {
		t.Helper()
		status, raw := e.rest(method, path, requestID, body)
		require.Less(t, status, 300, string(raw))
	}
	lines := func(requestID string, actions ...string) []map[string]interface{} {
		t.Helper()
		got := e.adminLines(&seen)
		var names []string
		for _, l := range got {
			names = append(names, l["action"].(string))
			require.Equal(t, requestID, l["request_id"])
			require.Equal(t, map[string]interface{}{"kind": "api_key"}, l["caller"])
			require.Equal(t, "api", l["source"])
			raw, _ := json.Marshal(l)
			for _, hidden := range []string{"remote-a", "remote-b", "Private Name", "Private Reported Name", redirect} {
				require.NotContains(t, string(raw), hidden)
			}
		}
		require.Equal(t, actions, names)
		return got
	}
	target := func(l map[string]interface{}) map[string]interface{} {
		return l["target"].(map[string]interface{})
	}

	// Creating a client gives its id a binding; no key exists.
	call(http.MethodPost, clients, "req-c", map[string]any{"client_id": "dot", "display_name": "Private Name", "profile": "remote-a", "native": true})
	l := lines("req-c", "client.bind")[0]
	require.Equal(t, "dot", target(l)["name"], "an administrator typed this id")
	ref := target(l)["ref"]
	require.Regexp(t, `^cli_`, ref)
	ch := auditChanges(l)
	require.Len(t, ch, 5)
	require.NotEmpty(t, ch["/created_at"]["after"])
	require.Equal(t, true, ch["/native"]["after"])
	for _, f := range []string{"/profile_pin", "/profile_mode", "/display_name"} {
		require.Equal(t, "value", ch[f]["withheld"], f)
	}
	status, _ := e.rest(http.MethodPost, clients, "", map[string]any{"client_id": "dot", "profile": "remote-a"})
	require.Equal(t, http.StatusConflict, status)
	status, _ = e.rest(http.MethodPost, clients, "", map[string]any{"client_id": "other", "profile": "ro"})
	require.Equal(t, http.StatusConflict, status)
	require.Empty(t, e.adminLines(&seen), "a refused create changes nothing")

	// Binding and the desktop flag: one line per real change.
	call(http.MethodPut, clients+"/dot/binding", "req-b", map[string]any{"profile": "remote-b"})
	l = lines("req-b", "client.bind")[0]
	require.Equal(t, ref, target(l)["ref"])
	require.Len(t, auditChanges(l), 1)
	require.Contains(t, auditChanges(l), "/profile_pin")
	call(http.MethodPut, clients+"/dot/binding", "", map[string]any{"profile": "remote-b"})
	require.Empty(t, e.adminLines(&seen), "the same profile")
	call(http.MethodPut, clients+"/dot/native", "req-n", map[string]any{"native": false})
	l = lines("req-n", "client.bind")[0]
	require.Equal(t, map[string]map[string]interface{}{"/native": {"field": "/native", "before": true, "after": false}}, auditChanges(l))
	call(http.MethodPut, clients+"/dot/native", "", map[string]any{"native": false})
	require.Empty(t, e.adminLines(&seen))

	reg, regErr, err := svc.Register(context.Background(), mcplogin.RegistrationRequest{RedirectURIs: []string{redirect}, ClientName: "Private Reported Name"})
	require.NoError(t, err)
	require.Nil(t, regErr)
	e.adminLines(&seen)
	registration := reg["client_id"].(string)
	verifier := strings.Repeat("v", 43)
	sum := sha256.Sum256([]byte(verifier))
	begin := func() *runtime.RemoteAuthorizeResult {
		t.Helper()
		res, aerr := svc.BeginAuthorization(runtime.RemoteAuthorizeInput{
			RegistrationID: registration, RedirectURI: redirect, State: "st", Method: "S256", ResponseType: "code",
			CodeChallenge: base64.RawURLEncoding.EncodeToString(sum[:]), Resource: origin + "/mcp/oauth/dot",
		})
		require.Nil(t, aerr)
		return res
	}
	decision := func(action, requestID, handle string) {
		t.Helper()
		l := lines(requestID, action)[0]
		require.Equal(t, map[string]interface{}{"kind": "login", "authorization_id": handle, "client_id": "dot", "client_ref": ref}, target(l))
		require.NotContains(t, l, "changes")
	}
	approve := func(requestID string) *runtime.RemoteAuthorizeResult {
		t.Helper()
		res := begin()
		v, err := svc.Wait(res.Handle, res.CookieSecret)
		require.NoError(t, err)
		call(http.MethodPost, "/api/v1/oauth/remote/requests/approve", requestID, map[string]any{"code": v.UserCode})
		decision("login.approve", requestID, res.Handle)
		return res
	}
	signIn := func() {
		t.Helper()
		res := approve("req-a")
		v, err := svc.Wait(res.Handle, res.CookieSecret)
		require.NoError(t, err)
		u, err := url.Parse(v.Redirect)
		require.NoError(t, err)
		_, terr := svc.Exchange(context.Background(), runtime.RemoteTokenInput{Code: u.Query().Get("code"), RedirectURI: redirect, ClientID: registration, CodeVerifier: verifier})
		require.Nil(t, terr)
		e.adminLines(&seen) // the login itself: TestAdminActionDoors_RemotePublicEndpoints
	}

	// Deciding a request.
	res := begin()
	status, _ = e.rest(http.MethodPost, "/api/v1/oauth/remote/requests/approve", "", map[string]any{"code": "AAAA-AAAA", "request_id": res.Handle})
	require.Equal(t, http.StatusUnprocessableEntity, status)
	require.Empty(t, e.adminLines(&seen), "a wrong code decides nothing")
	call(http.MethodPost, "/api/v1/oauth/remote/requests/"+res.Handle+"/deny", "req-d", nil)
	decision("login.deny", "req-d", res.Handle)
	status, _ = e.rest(http.MethodPost, "/api/v1/oauth/remote/requests/"+res.Handle+"/deny", "", nil)
	require.GreaterOrEqual(t, status, 400)
	require.Empty(t, e.adminLines(&seen))

	// Revoking: one line per login, and one for the approval whose code stopped
	// working. A request still waiting for a decision gets none.
	signIn()
	signIn()
	res = approve("req-a")
	begin()
	call(http.MethodPost, clients+"/dot/revoke", "req-r", nil)
	got := lines("req-r", "login.cancel", "login.revoke", "login.revoke")
	require.Equal(t, res.Handle, target(got[0])["authorization_id"])
	grants := map[interface{}]bool{}
	for _, l := range got[1:] {
		grants[target(l)["grant_id"]] = true
		require.Equal(t, ref, target(l)["client_ref"])
		require.Equal(t, "dot", target(l)["client_id"])
		require.Equal(t, true, auditChanges(l)["/revoked"]["after"])
		require.NotEmpty(t, auditChanges(l)["/revoked_at"]["after"])
	}
	require.Len(t, grants, 2)
	status, raw := e.rest(http.MethodGet, "/api/v1/activity?type=profile_change&request_id=req-r", "", nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var rows struct {
		Data struct {
			Activities []map[string]interface{} `json:"activities"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(raw, &rows))
	require.Len(t, rows.Data.Activities, 2, "the activity rows join the lines by request id")
	call(http.MethodPost, clients+"/dot/revoke", "", nil)
	require.Empty(t, e.adminLines(&seen), "nothing left to revoke")

	// A rebind cancels an approval made for the old profile.
	res = approve("req-a")
	call(http.MethodPut, clients+"/dot/binding", "req-b2", map[string]any{"profile": "remote-a"})
	got = lines("req-b2", "login.cancel", "client.bind")
	require.Equal(t, res.Handle, target(got[0])["authorization_id"])
	call(http.MethodPut, clients+"/dot/native", "req-n2", map[string]any{"native": true})
	lines("req-n2", "client.bind")
	approve("req-a")
	call(http.MethodPut, clients+"/dot/native", "req-n3", map[string]any{"native": false})
	lines("req-n3", "login.cancel", "client.bind")

	// Removing the client covers its logins in one line.
	signIn()
	approve("req-a")
	call(http.MethodDelete, clients+"/dot", "req-f", nil)
	got = lines("req-f", "login.cancel", "client.forget")
	require.Equal(t, map[string]interface{}{"kind": "client", "name": "dot", "ref": ref}, target(got[1]))
	require.Equal(t, map[string]map[string]interface{}{"/logins": {"field": "/logins", "before": float64(1), "after": float64(0)}}, auditChanges(got[1]))
	status, _ = e.rest(http.MethodDelete, clients+"/dot", "", nil)
	require.Equal(t, http.StatusNotFound, status)
	require.Empty(t, e.adminLines(&seen))

	// The same id again is the same client; reset removes every client.
	call(http.MethodPost, clients, "req-c2", map[string]any{"client_id": "dot", "profile": "remote-a"})
	require.Equal(t, ref, target(lines("req-c2", "client.bind")[0])["ref"])
	signIn()
	call(http.MethodPost, clients, "req-c3", map[string]any{"client_id": "ant", "profile": "remote-a"})
	lines("req-c3", "client.bind")
	status, _ = e.rest(http.MethodPost, "/api/v1/oauth/remote/reset", "", nil)
	require.Equal(t, http.StatusConflict, status, "remote mode is on")
	require.Empty(t, e.adminLines(&seen))
	rt := e.env.proxyServer.runtime
	off := *rt.Config()
	off.RemoteOAuth = nil
	rt.UpdateConfig(&off, "")
	e.adminLines(&seen)
	call(http.MethodPost, "/api/v1/oauth/remote/reset", "req-x", nil)
	got = lines("req-x", "client.forget", "client.forget")
	require.Equal(t, "ant", target(got[0])["name"])
	require.NotContains(t, got[0], "changes", "it had no login")
	require.Equal(t, "dot", target(got[1])["name"])
	require.Equal(t, float64(1), auditChanges(got[1])["/logins"]["before"])
	call(http.MethodPost, "/api/v1/oauth/remote/reset", "", nil)
	require.Empty(t, e.adminLines(&seen))
	list, err := svc.ListClients()
	require.NoError(t, err)
	require.Empty(t, list)
}
