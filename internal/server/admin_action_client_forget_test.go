//go:build !server

package server

// Spec 133 PR-1b: forgetting a client, revoking all of it, and the legacy
// token-name doors on a client-<id> record.

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// useTempHome keeps the connect doors away from the developer's own client
// config files.
func useTempHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

func TestAdminActionDoors_ForgetAndRevokeClient(t *testing.T) {
	home := useTempHome(t)
	e := newAdminE2E(t)
	seen := 0
	mint := func(id string) (prefix, ref string) {
		t.Helper()
		code, body := e.rest(http.MethodPost, "/api/v1/clients", "", map[string]any{"id": id, "profile": "ro"})
		require.Less(t, code, 300, string(body))
		lines := e.adminLines(&seen)
		require.Len(t, lines, 1)
		return auth.TokenPrefix(responseCredential(t, body)), lines[0]["target"].(map[string]interface{})["ref"].(string)
	}
	one := func(action, id, ref, prefix string) map[string]interface{} {
		t.Helper()
		lines := e.adminLines(&seen)
		require.Len(t, lines, 1, action)
		require.Equal(t, action, lines[0]["action"])
		require.Equal(t, map[string]interface{}{"kind": "client", "name": id, "ref": ref}, lines[0]["target"])
		require.Equal(t, prefix, auditChanges(lines[0])["/token_prefix"]["before"])
		return lines[0]
	}

	prefix, ref := mint("dev-laptop")
	code, body := e.rest(http.MethodDelete, "/api/v1/clients/dev-laptop", "req-f1", nil)
	require.Less(t, code, 300, string(body))
	l := one("client.forget", "dev-laptop", ref, prefix)
	require.Equal(t, "req-f1", l["request_id"])
	require.Equal(t, true, auditChanges(l)["/revoked"]["after"])
	require.NotContains(t, auditChanges(l), "/logins", "it had no browser login")
	_, _ = e.rest(http.MethodDelete, "/api/v1/clients/dev-laptop", "", nil)
	require.Empty(t, e.adminLines(&seen), "forgetting a forgotten client changes nothing")

	// Disconnecting a supported client forgets it too. Connect mints its key;
	// mint it in storage here, without writing a config file.
	raw, err := auth.GenerateClientToken()
	require.NoError(t, err)
	cur, err := e.env.proxyServer.runtime.StorageManager().MintClientCredentialWith("cursor", raw,
		[]byte("0123456789abcdef0123456789abcdef"), storage.ClientMintOptions{
			Mode: auth.ProfileModeLocked, Pin: "ro", ExpiresAt: adminClientExpiry(), IDTyped: true})
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".cursor"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".cursor", "mcp.json"),
		[]byte(`{"mcpServers":{"mcpproxy":{"url":"`+e.base+`/mcp"}}}`), 0o600))
	code, body = e.rest(http.MethodDelete, "/api/v1/connect/cursor", "req-f2", nil)
	require.Less(t, code, 300, string(body))
	l = one("client.forget", "cursor", cur.AuditRef, auth.TokenPrefix(raw))
	require.Equal(t, "req-f2", l["request_id"])

	// The legacy token-name doors act on the client's record.
	prefix, ref = mint("legacy-door")
	code, body = e.rest(http.MethodDelete, "/api/v1/tokens/client-legacy-door", "", nil)
	require.Less(t, code, 300, string(body))
	one("client.key_revoke", "legacy-door", ref, prefix)
	code, _ = e.rest(http.MethodDelete, "/api/v1/tokens/client-legacy-door", "", nil)
	require.Less(t, code, 300)
	require.Empty(t, e.adminLines(&seen), "already revoked")
	code, body = e.rest(http.MethodDelete, "/api/v1/tokens/client-legacy-door/permanent", "req-legacy-delete", nil)
	require.Less(t, code, 300, string(body))
	one("token.delete", "legacy-door", ref, prefix)
	require.Equal(t, 1, e.activityRequestIDs("req-legacy-delete"), "token.delete joins its activity row")

	// MCP credentials revoke with client.
	prefix, ref = mint("worker-box")
	tr, err := transport.NewStreamableHTTP(e.base+"/mcp", transport.WithHTTPHeaders(map[string]string{"X-API-Key": adminE2EAPIKey}))
	require.NoError(t, err)
	c := client.NewClient(tr)
	e.env.ConnectClient(c)
	t.Cleanup(func() { _ = c.Close() })
	for i := 0; i < 2; i++ {
		res, err := c.CallTool(context.Background(), callReq("credentials", map[string]any{"operation": "revoke", "client": "worker-box"}))
		require.NoError(t, err)
		require.False(t, res.IsError, getToolResultText(res))
		if i == 0 {
			l := one("client.key_revoke", "worker-box", ref, prefix)
			require.Equal(t, "mcp", l["source"])
		} else {
			require.Empty(t, e.adminLines(&seen), "a retried revoke writes nothing")
		}
	}
}

// A client's browser logins are counted on its forget line; a client-wide
// revoke names the key it revoked and nothing for a client without one.
func TestAdminActionDoors_ForgetClientWithLogins(t *testing.T) {
	e := newAdminE2E(t)
	seen := 0
	login := func(client, grant string, first bool) { t.Helper(); seedLogin(t, e, client, grant, first) }

	// One login, on both doors; a repeat changes nothing.
	login("two", "grant-t1", true)
	login("two", "grant-t2", false)
	code, body := e.rest(http.MethodDelete, "/api/v1/clients/two/logins/grant-t1", "req-l1", nil)
	require.Less(t, code, 300, string(body))
	lines := e.adminLines(&seen)
	require.Len(t, lines, 1)
	require.Equal(t, "login.revoke", lines[0]["action"])
	require.Equal(t, "req-l1", lines[0]["request_id"])
	target := lines[0]["target"].(map[string]interface{})
	require.Equal(t, "grant-t1", target["grant_id"])
	require.Equal(t, true, target["client_id_withheld"], "nobody typed this id")
	require.NotContains(t, target, "client_id")
	code, _ = e.rest(http.MethodDelete, "/api/v1/clients/two/logins/grant-t1", "", nil)
	require.Less(t, code, 300)
	require.Empty(t, e.adminLines(&seen), "already revoked")
	tr, err := transport.NewStreamableHTTP(e.base+"/mcp", transport.WithHTTPHeaders(map[string]string{"X-API-Key": adminE2EAPIKey}))
	require.NoError(t, err)
	c := client.NewClient(tr)
	e.env.ConnectClient(c)
	t.Cleanup(func() { _ = c.Close() })
	res, err := c.CallTool(context.Background(), callReq("credentials", map[string]any{"operation": "revoke", "client": "two", "grant": "grant-t2"}))
	require.NoError(t, err)
	require.False(t, res.IsError, getToolResultText(res))
	lines = e.adminLines(&seen)
	require.Len(t, lines, 1)
	require.Equal(t, "login.revoke", lines[0]["action"])
	require.Equal(t, "mcp", lines[0]["source"])
	require.Equal(t, "grant-t2", lines[0]["target"].(map[string]interface{})["grant_id"])
	require.Equal(t, target["client_ref"], lines[0]["target"].(map[string]interface{})["client_ref"])

	// Only a browser login: no key entries, and the id's origin is unknown.
	login("webonly", "grant-w1", true)
	code, body = e.rest(http.MethodDelete, "/api/v1/clients/webonly", "", nil)
	require.Less(t, code, 300, string(body))
	lines = e.adminLines(&seen)
	require.Len(t, lines, 1)
	require.Equal(t, "client.forget", lines[0]["action"])
	require.Equal(t, true, lines[0]["target"].(map[string]interface{})["name_withheld"])
	ch := auditChanges(lines[0])
	require.Len(t, ch, 1)
	require.EqualValues(t, 1, ch["/logins"]["before"])
	require.EqualValues(t, 0, ch["/logins"]["after"])

	// A key and a login: the legacy door takes the client-wide revoke.
	code, body = e.rest(http.MethodPost, "/api/v1/clients", "", map[string]any{"id": "both", "profile": "ro"})
	require.Less(t, code, 300, string(body))
	login("both", "grant-b1", false)
	code, body = e.rest(http.MethodPost, "/api/v1/clients/both/rotate", "", nil)
	require.Less(t, code, 300, string(body))
	staged := auth.TokenPrefix(responseCredential(t, body))
	e.adminLines(&seen)
	code, body = e.rest(http.MethodDelete, "/api/v1/tokens/client-both", "", nil)
	require.Less(t, code, 300, string(body))
	lines = e.adminLines(&seen)
	require.Len(t, lines, 2, "the key and the login it revoked")
	require.Equal(t, "client.key_revoke", lines[0]["action"])
	require.Equal(t, staged, auditChanges(lines[0])["/pending_token_prefix"]["before"])
	bothRef := lines[0]["target"].(map[string]interface{})["ref"]
	require.Equal(t, "login.revoke", lines[1]["action"])
	require.Equal(t, map[string]interface{}{
		"kind": "login", "grant_id": "grant-b1", "client_id": "both", "client_ref": bothRef,
	}, lines[1]["target"])
	require.Equal(t, true, auditChanges(lines[1])["/revoked"]["after"])
	require.Equal(t, lines[0]["request_id"], lines[1]["request_id"])

	// Forgetting it afterwards deletes the revoked login record.
	code, body = e.rest(http.MethodDelete, "/api/v1/clients/both", "", nil)
	require.Less(t, code, 300, string(body))
	lines = e.adminLines(&seen)
	require.Len(t, lines, 1)
	require.Equal(t, "client.forget", lines[0]["action"])
	require.EqualValues(t, 1, auditChanges(lines[0])["/logins"]["before"])
	require.NotContains(t, auditChanges(lines[0]), "/token_prefix", "the key was already revoked")
}

// seedLogin commits one browser login of client, as the token exchange does.
func seedLogin(t *testing.T, e *adminE2E, client, grant string, first bool) {
	t.Helper()
	sm := e.env.proxyServer.runtime.StorageManager()
	now := time.Now().UTC()
	require.NoError(t, sm.CreateOAuthRegistration(storage.OAuthRegistration{
		ClientID: "reg-" + grant, ReportedName: "Test Client", RedirectURIs: []string{"http://127.0.0.1:9999/cb"},
		TokenEndpointAuthMethod: "none", GrantTypes: []string{"authorization_code", "refresh_token"}, CreatedAt: now,
	}))
	in := storage.CommitLoginInput{Client: client, Now: now, Grant: storage.OAuthGrant{
		GrantID: grant, RegistrationID: "reg-" + grant, Client: client,
		RedirectURI: "http://127.0.0.1:9999/cb", Resource: e.base + "/mcp/oauth", Issuer: e.base,
		RefreshHash: "rh-" + grant, RefreshPrefix: "mcp_ort_x", AccessHash: "ah-" + grant, DisplayPrefix: "mcp_oat_x",
		AccessExpiresAt: now.Add(time.Hour), RefreshExpiresAt: now.Add(24 * time.Hour), ApprovedAt: now,
		ApprovedBy: storage.OAuthActor{Kind: "admin"},
	}}
	if first {
		in.NewClient, in.Mode, in.ExpectedBindingRevision = true, auth.ProfileModeSwitchable, storage.OAuthBindingAbsent
	} else {
		rev, err := sm.ClientBindingRevision(client)
		require.NoError(t, err)
		in.ExpectedBindingRevision = rev
	}
	_, err := sm.CommitOAuthLogin(in)
	require.NoError(t, err)
}
