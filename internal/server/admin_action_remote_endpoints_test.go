//go:build !server

package server

// Spec 133 PR-1b: what a remote client does itself at the public addresses of
// remote sign-in (Spec 145): registering, storing a login, burning an approved
// code and replaying an old refresh token.

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

func TestAdminActionDoors_RemotePublicEndpoints(t *testing.T) {
	useTempHome(t)
	const origin = "https://mcp.example.com"
	const redirect = "https://chatgpt.com/connector_platform_oauth_redirect"
	on := true
	e := newAdminE2E(t, func(c *config.Config) {
		c.MCPOAuthEnabled = true
		c.RemoteOAuth = &config.RemoteOAuthConfig{Enabled: true, PublicOrigin: origin}
		c.Profiles = append(c.Profiles, config.ProfileConfig{Name: "remote-a", Servers: []string{"*"}, AllowRemote: &on})
	})
	svc := e.env.proxyServer.runtime.RemoteOAuthService()
	seen := 0
	var secrets []string
	lines := func(actions ...string) []map[string]interface{} {
		t.Helper()
		got := e.adminLines(&seen)
		var names []string
		for _, l := range got {
			names = append(names, l["action"].(string))
			raw, _ := json.Marshal(l)
			for _, hidden := range append([]string{"remote-a", "forged", "Private Reported Name", redirect}, secrets...) {
				require.NotContains(t, string(raw), hidden)
			}
		}
		require.Equal(t, actions, names)
		return got
	}
	target := func(l map[string]interface{}) map[string]interface{} { return l["target"].(map[string]interface{}) }
	post := func(path, contentType, body string) (int, map[string]any) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, e.base+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Host = "mcp.example.com"
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("X-MCPProxy-Client", "webui/forged")
		req.Header.Set("X-MCPProxy-Surface", "web")
		req.Header.Set("X-Forwarded-For", "198.51.100.23")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		out := map[string]any{}
		require.NoError(t, json.Unmarshal(raw, &out), string(raw))
		return resp.StatusCode, out
	}
	token := func(form url.Values) (int, map[string]any) {
		t.Helper()
		status, out := post("/oauth/token", "application/x-www-form-urlencoded", form.Encode())
		for _, k := range []string{"access_token", "refresh_token"} {
			if v, _ := out[k].(string); v != "" {
				secrets = append(secrets, v)
			}
		}
		return status, out
	}
	internal := func(l map[string]interface{}, policy string) {
		t.Helper()
		require.Equal(t, map[string]interface{}{"kind": "internal"}, l["caller"])
		require.Equal(t, "policy", l["trigger"])
		require.Equal(t, policy, l["policy"])
		require.Equal(t, "api", l["source"])
		require.NotEmpty(t, l["request_id"])
	}

	// Registering.
	status, body := post("/oauth/register", "application/json", `{"client_name":"Private Reported Name","redirect_uris":["`+redirect+`"]}`)
	require.Equal(t, http.StatusCreated, status, body)
	registration := body["client_id"].(string)
	l := lines("login.register")[0]
	require.Equal(t, map[string]interface{}{"kind": "anonymous"}, l["caller"])
	require.Equal(t, "api", l["source"])
	require.NotEmpty(t, l["request_id"])
	// The peer is not in trusted_proxies, and an anonymous caller's own claims
	// about its surface and name are not recorded.
	require.Equal(t, map[string]interface{}{"ip": "127.0.0.1", "surface": "api"}, l["client"])
	require.Equal(t, map[string]interface{}{"kind": "login_registration", "name": registration}, target(l))
	status, _ = post("/oauth/register", "application/json", `{"redirect_uris":["https://evil.example/cb"]}`)
	require.Equal(t, http.StatusBadRequest, status)
	require.Empty(t, e.adminLines(&seen), "a refused registration stores nothing")

	status, raw := e.rest(http.MethodPost, "/api/v1/oauth/remote/clients", "", map[string]any{"client_id": "dot", "profile": "remote-a"})
	require.Less(t, status, 300, string(raw))
	ref := target(lines("client.bind")[0])["ref"]

	verifier := strings.Repeat("v", 43)
	sum := sha256.Sum256([]byte(verifier))
	approved := func() (handle string, form url.Values) {
		t.Helper()
		res, aerr := svc.BeginAuthorization(runtime.RemoteAuthorizeInput{
			RegistrationID: registration, RedirectURI: redirect, State: "st", Method: "S256", ResponseType: "code",
			CodeChallenge: base64.RawURLEncoding.EncodeToString(sum[:]), Resource: origin + "/mcp/oauth/dot",
		})
		require.Nil(t, aerr)
		v, err := svc.Wait(res.Handle, res.CookieSecret)
		require.NoError(t, err)
		status, raw := e.rest(http.MethodPost, "/api/v1/oauth/remote/requests/approve", "", map[string]any{"code": v.UserCode})
		require.Less(t, status, 300, string(raw))
		lines("login.approve")
		v, err = svc.Wait(res.Handle, res.CookieSecret)
		require.NoError(t, err)
		u, err := url.Parse(v.Redirect)
		require.NoError(t, err)
		code := u.Query().Get("code")
		require.NotEmpty(t, code)
		secrets = append(secrets, code)
		return res.Handle, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect},
			"client_id": {registration}, "code_verifier": {verifier}}
	}
	refresh := func(tok string) (int, map[string]any) {
		return token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok}, "client_id": {registration}})
	}

	// Storing a login.
	handle, form := approved()
	status, tok := token(form)
	require.Equal(t, http.StatusOK, status, tok)
	l = lines("login.issue")[0]
	internal(l, "login_exchange")
	require.NotContains(t, l, "changes")
	grant := target(l)["grant_id"]
	require.NotEmpty(t, grant)
	require.Equal(t, map[string]interface{}{"kind": "login", "grant_id": grant, "authorization_id": handle, "client_id": "dot", "client_ref": ref}, target(l))
	require.Equal(t, 1, e.activityRequestIDs(l["request_id"].(string)), "the activity row joins the line")
	status, _ = token(form)
	require.Equal(t, http.StatusBadRequest, status)
	require.Empty(t, e.adminLines(&seen), "a used remote code is refused and revokes nothing")

	// Refreshing writes nothing; the old refresh token again revokes the login once.
	old := tok["refresh_token"].(string)
	status, next := refresh(old)
	require.Equal(t, http.StatusOK, status, next)
	require.Empty(t, e.adminLines(&seen))
	status, _ = refresh(old)
	require.Equal(t, http.StatusBadRequest, status)
	l = lines("login.revoke")[0]
	internal(l, "login_replay")
	require.Equal(t, map[string]interface{}{"kind": "login", "grant_id": grant, "client_id": "dot", "client_ref": ref}, target(l))
	require.Equal(t, true, auditChanges(l)["/revoked"]["after"])
	require.NotEmpty(t, auditChanges(l)["/revoked_at"]["after"])
	require.Equal(t, 1, e.activityRequestIDs(l["request_id"].(string)), "the activity row joins the line")
	for _, r := range []string{old, next["refresh_token"].(string), "mcp_ort_unknown"} {
		status, _ = refresh(r)
		require.Equal(t, http.StatusBadRequest, status)
	}
	require.Empty(t, e.adminLines(&seen), "already revoked, or unknown")

	// The forwarded address is recorded once its peer is a trusted proxy.
	rt := e.env.proxyServer.runtime
	trusting := *rt.Config()
	trusting.TrustedProxies = []string{"127.0.0.1/32"}
	rt.UpdateConfig(&trusting, "")
	e.adminLines(&seen)
	status, _ = post("/oauth/register", "application/json", `{"redirect_uris":["`+redirect+`"]}`)
	require.Equal(t, http.StatusCreated, status)
	require.Equal(t, map[string]interface{}{"ip": "198.51.100.23", "surface": "api"}, lines("login.register")[0]["client"])

	// A failed exchange burns the approved code.
	handle, form = approved()
	form.Set("code_verifier", strings.Repeat("w", 43))
	status, _ = token(form)
	require.Equal(t, http.StatusBadRequest, status)
	l = lines("login.cancel")[0]
	internal(l, "login_exchange")
	require.Equal(t, map[string]interface{}{"kind": "login", "authorization_id": handle, "client_id": "dot", "client_ref": ref}, target(l))
	form.Set("code_verifier", verifier)
	status, _ = token(form)
	require.Equal(t, http.StatusBadRequest, status)
	require.Empty(t, e.adminLines(&seen))
}
