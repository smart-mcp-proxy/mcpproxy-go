//go:build !server

package server

// Spec 133 PR-1b (T039): approved sign-ins and remote logins that end because
// the configuration changed.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/mcplogin"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

func TestAdminActionDoors_ConfigChangeEndsSignIns(t *testing.T) {
	useTempHome(t)
	const origin = "https://mcp.example.com"
	const redirect = "https://chatgpt.com/connector_platform_oauth_redirect"
	on := true
	e := newAdminE2E(t, func(c *config.Config) {
		c.CallToolTimeout = config.Duration(time.Minute) // PATCH /config validates the whole file
		c.MCPOAuthEnabled = true
		c.RemoteOAuth = &config.RemoteOAuthConfig{Enabled: true, PublicOrigin: origin}
		c.Profiles = append(c.Profiles, config.ProfileConfig{Name: "remote-a", Servers: []string{"*"}, AllowRemote: &on})
	})
	rt := e.env.proxyServer.runtime
	svc := rt.RemoteOAuthService()
	seen := 0
	call := func(method, path, requestID string, body any) []byte {
		t.Helper()
		status, raw := e.rest(method, path, requestID, body)
		require.Less(t, status, 300, string(raw))
		return raw
	}
	target := func(l map[string]interface{}) map[string]interface{} { return l["target"].(map[string]interface{}) }
	// lines also checks who the lines name: the request's caller, or the proxy
	// acting on an edited file (requestID "").
	lines := func(requestID string, actions ...string) []map[string]interface{} {
		t.Helper()
		got := e.adminLines(&seen)
		var names []string
		for _, l := range got {
			names = append(names, l["action"].(string))
			raw, _ := json.Marshal(l)
			for _, hidden := range []string{"remote-a", "example.com", redirect} {
				require.NotContains(t, string(raw), hidden)
			}
			if requestID != "" {
				require.Equal(t, requestID, l["request_id"])
				require.Equal(t, map[string]interface{}{"kind": "api_key"}, l["caller"])
				require.Equal(t, "api", l["source"])
				require.NotContains(t, l, "trigger")
				continue
			}
			require.NotContains(t, l, "request_id")
			require.Equal(t, map[string]interface{}{"kind": "internal"}, l["caller"])
			require.Equal(t, "internal", l["source"])
			require.Equal(t, "config_file", l["trigger"])
			require.NotContains(t, l, "policy")
		}
		require.Equal(t, actions, names)
		return got
	}

	call(http.MethodPost, "/api/v1/oauth/remote/clients", "", map[string]any{"client_id": "dot", "profile": "remote-a"})
	remoteRef := target(e.adminLines(&seen)[0])["ref"]
	reg, regErr, err := svc.Register(context.Background(), mcplogin.RegistrationRequest{RedirectURIs: []string{redirect}})
	require.NoError(t, err)
	require.Nil(t, regErr)
	registration := reg["client_id"].(string)
	verifier := strings.Repeat("v", 43)
	sum := sha256.Sum256([]byte(verifier))
	remoteApproved := func(publicOrigin string) (handle string, in runtime.RemoteTokenInput) {
		t.Helper()
		res, aerr := svc.BeginAuthorization(runtime.RemoteAuthorizeInput{
			RegistrationID: registration, RedirectURI: redirect, State: "st", Method: "S256", ResponseType: "code",
			CodeChallenge: base64.RawURLEncoding.EncodeToString(sum[:]), Resource: publicOrigin + "/mcp/oauth/dot",
		})
		require.Nil(t, aerr)
		v, err := svc.Wait(res.Handle, res.CookieSecret)
		require.NoError(t, err)
		call(http.MethodPost, "/api/v1/oauth/remote/requests/approve", "", map[string]any{"code": v.UserCode})
		v, err = svc.Wait(res.Handle, res.CookieSecret)
		require.NoError(t, err)
		u, err := url.Parse(v.Redirect)
		require.NoError(t, err)
		require.NotEmpty(t, u.Query().Get("code"))
		return res.Handle, runtime.RemoteTokenInput{Code: u.Query().Get("code"), RedirectURI: redirect, ClientID: registration, CodeVerifier: verifier}
	}
	localReg := registerSignInClient(t, e)
	localApproved := func() string {
		t.Helper()
		s := beginSignIn(t, e, localReg, "/mcp/oauth")
		call(http.MethodPost, "/api/v1/oauth/authorizations/"+s.request+"/approve", "",
			map[string]any{"client": map[string]any{"new": map[string]any{"id": "laptop", "display_name": "Box"}}, "profile": "ro"})
		return s.request
	}
	remoteTarget := func(handle string) map[string]interface{} {
		return map[string]interface{}{"kind": "login", "authorization_id": handle, "client_id": "dot", "client_ref": remoteRef}
	}
	editFile := func(edit func(doc map[string]any)) {
		t.Helper()
		path := rt.ConfigPath()
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		doc := map[string]any{}
		require.NoError(t, json.Unmarshal(raw, &doc))
		edit(doc)
		raw, err = json.Marshal(doc)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, raw, 0o600))
		require.NoError(t, rt.ReloadConfiguration())
	}
	remoteOn := func(o string) map[string]any {
		return map[string]any{"mcp_oauth_enabled": true, "remote_oauth": map[string]any{"enabled": true, "public_origin": o}}
	}
	off := map[string]any{"mcp_oauth_enabled": false, "remote_oauth": map[string]any{"enabled": false, "public_origin": origin}}

	// A change that ends nothing, and one that ends only undecided requests,
	// write no line.
	beginSignIn(t, e, localReg, "/mcp/oauth")
	e.adminLines(&seen)
	call(http.MethodPatch, "/api/v1/config", "", map[string]any{"tools_limit": 7})
	call(http.MethodPatch, "/api/v1/config", "", off)
	require.Empty(t, e.adminLines(&seen))
	call(http.MethodPatch, "/api/v1/config", "", remoteOn(origin))
	require.Empty(t, e.adminLines(&seen))

	// PATCH: browser login and remote mode off, one line per approved sign-in.
	local := localApproved()
	handle, _ := remoteApproved(origin)
	e.adminLines(&seen)
	call(http.MethodPatch, "/api/v1/config", "req-off", off)
	l := lines("req-off", "login.cancel", "login.cancel")
	require.Equal(t, local, target(l[0])["authorization_id"])
	require.Regexp(t, `^cli_`, target(l[0])["client_ref"])
	require.Equal(t, remoteTarget(handle), target(l[1]))
	call(http.MethodPatch, "/api/v1/config", "", off)
	require.Empty(t, e.adminLines(&seen), "already off")
	call(http.MethodPatch, "/api/v1/config", "", remoteOn(origin))

	// The whole-config apply, which also changes a profile (the policy path).
	local = localApproved()
	handle, _ = remoteApproved(origin)
	e.adminLines(&seen)
	whole := map[string]any{}
	raw, err := os.ReadFile(rt.ConfigPath())
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &whole))
	for k, v := range off {
		whole[k] = v
	}
	whole["profiles"] = append(whole["profiles"].([]any), map[string]any{"name": "extra", "servers": []string{"*"}})
	call(http.MethodPost, "/api/v1/config/apply", "req-apply", whole)
	l = lines("req-apply", "login.cancel", "login.cancel")
	require.Equal(t, local, target(l[0])["authorization_id"])
	require.Equal(t, handle, target(l[1])["authorization_id"])
	call(http.MethodPatch, "/api/v1/config", "", remoteOn(origin))

	// Another public origin ends the stored remote logins too.
	_, in := remoteApproved(origin)
	_, terr := svc.Exchange(context.Background(), in)
	require.Nil(t, terr)
	grants := e.adminLines(&seen)
	grant := target(grants[len(grants)-1])["grant_id"]
	handle, _ = remoteApproved(origin)
	e.adminLines(&seen)
	call(http.MethodPatch, "/api/v1/config", "req-origin", remoteOn("https://second.example.com"))
	l = lines("req-origin", "login.cancel", "login.revoke")
	require.Equal(t, remoteTarget(handle), target(l[0]))
	require.Equal(t, map[string]interface{}{"kind": "login", "grant_id": grant, "client_id": "dot", "client_ref": remoteRef}, target(l[1]))
	require.Equal(t, true, auditChanges(l[1])["/revoked"]["after"])

	// The same by editing the file: the proxy acts on the edit.
	_, in = remoteApproved("https://second.example.com")
	_, terr = svc.Exchange(context.Background(), in)
	require.Nil(t, terr)
	local = localApproved()
	e.adminLines(&seen)
	editFile(func(doc map[string]any) { doc["remote_oauth"].(map[string]any)["public_origin"] = origin })
	lines("", "login.revoke")
	handle, _ = remoteApproved(origin)
	e.adminLines(&seen)
	editFile(func(doc map[string]any) {
		doc["mcp_oauth_enabled"] = false
		doc["remote_oauth"].(map[string]any)["enabled"] = false
	})
	l = lines("", "login.cancel", "login.cancel")
	require.Equal(t, local, target(l[0])["authorization_id"])
	require.Equal(t, handle, target(l[1])["authorization_id"])
}
