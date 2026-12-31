//go:build !server

package server

// Spec 133 PR-1b door table test, custom clients: POST /clients, rotate,
// finalize, the API-key revoke and MCP create_client each write exactly one
// admin_action line per committed effect, and nothing for a no-op or refusal.

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

func auditChanges(l map[string]interface{}) map[string]map[string]interface{} {
	out := map[string]map[string]interface{}{}
	list, _ := l["changes"].([]interface{})
	for _, c := range list {
		m := c.(map[string]interface{})
		out[m["field"].(string)] = m
	}
	return out
}

func responseCredential(t *testing.T, body []byte) string {
	t.Helper()
	var r struct {
		Data struct {
			Credential string `json:"credential"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(body, &r))
	require.NotEmpty(t, r.Data.Credential, string(body))
	return r.Data.Credential
}

func TestAdminActionDoors_CustomClientLifecycle(t *testing.T) {
	e := newAdminE2E(t)
	seen := 0
	one := func(code int, body []byte, action, rid string) map[string]interface{} {
		t.Helper()
		require.Less(t, code, 300, string(body))
		lines := e.adminLines(&seen)
		require.Len(t, lines, 1, action)
		l := lines[0]
		require.Equal(t, action, l["action"])
		require.Equal(t, rid, l["request_id"])
		require.Equal(t, "api", l["source"])
		require.Equal(t, map[string]interface{}{"kind": "api_key"}, l["caller"])
		tgt := l["target"].(map[string]interface{})
		require.Equal(t, "client", tgt["kind"])
		require.Equal(t, "dev-laptop", tgt["name"], "an id typed by the administrator is shown")
		return l
	}

	code, body := e.rest(http.MethodPost, "/api/v1/clients", "req-c1", map[string]any{
		"id": "dev-laptop", "profile": "ro", "display_name": "Private Name", "purpose": "private purpose"})
	l := one(code, body, "client.create", "req-c1")
	first := responseCredential(t, body)
	ref := l["target"].(map[string]interface{})["ref"]
	require.Regexp(t, `^cli_`, ref)
	ch := auditChanges(l)
	require.Equal(t, auth.TokenPrefix(first), ch["/token_prefix"]["after"])
	require.NotContains(t, ch["/token_prefix"], "before")
	require.Equal(t, "value", ch["/profile_pin"]["withheld"])
	raw, _ := json.Marshal(l)
	for _, private := range []string{first, "Private Name", "private purpose"} {
		require.NotContains(t, string(raw), private)
	}
	require.Equal(t, 1, e.activityRequestIDs("req-c1"))

	// A second create of an active client is refused: no line.
	code, _ = e.rest(http.MethodPost, "/api/v1/clients", "", map[string]any{"id": "dev-laptop", "profile": "ro"})
	require.Equal(t, http.StatusBadRequest, code)
	require.Empty(t, e.adminLines(&seen))

	code, body = e.rest(http.MethodPost, "/api/v1/clients/dev-laptop/rotate", "req-c2", nil)
	l = one(code, body, "client.rotate_stage", "req-c2")
	second := responseCredential(t, body)
	require.Equal(t, ref, l["target"].(map[string]interface{})["ref"])
	ch = auditChanges(l)
	require.Equal(t, auth.TokenPrefix(second), ch["/pending_token_prefix"]["after"])
	require.NotContains(t, ch["/pending_token_prefix"], "before")
	require.NotContains(t, ch, "/token_prefix", "the active key did not change")
	stagedAt := ch["/rotation_started_at"]["after"]

	// Staging again replaces the pending secret.
	code, body = e.rest(http.MethodPost, "/api/v1/clients/dev-laptop/rotate", "req-c3", nil)
	l = one(code, body, "client.rotate_stage", "req-c3")
	third := responseCredential(t, body)
	restarted := auditChanges(l)["/rotation_started_at"]
	require.NotEmpty(t, stagedAt)
	require.Equal(t, stagedAt, restarted["before"], "restaging replaces the start time")
	require.NotEqual(t, stagedAt, restarted["after"])
	require.Equal(t, auth.TokenPrefix(second), auditChanges(l)["/pending_token_prefix"]["before"])

	code, body = e.rest(http.MethodPost, "/api/v1/clients/dev-laptop/rotate/finalize", "req-c4", nil)
	l = one(code, body, "client.rotate_finalize", "req-c4")
	ch = auditChanges(l)
	require.Equal(t, auth.TokenPrefix(first), ch["/token_prefix"]["before"])
	require.Equal(t, auth.TokenPrefix(third), ch["/token_prefix"]["after"])
	code, _ = e.rest(http.MethodPost, "/api/v1/clients/dev-laptop/rotate/finalize", "", nil)
	require.Equal(t, http.StatusOK, code)
	require.Empty(t, e.adminLines(&seen), "a finalize with nothing staged writes no line")

	// Revoking during a staged rotation names both secrets it cut off.
	code, body = e.rest(http.MethodPost, "/api/v1/clients/dev-laptop/rotate", "req-c5", nil)
	one(code, body, "client.rotate_stage", "req-c5")
	fourth := responseCredential(t, body)
	code, body = e.rest(http.MethodDelete, "/api/v1/clients/dev-laptop/api-key", "req-c6", nil)
	l = one(code, body, "client.key_revoke", "req-c6")
	require.Equal(t, ref, l["target"].(map[string]interface{})["ref"])
	ch = auditChanges(l)
	require.Equal(t, auth.TokenPrefix(third), ch["/token_prefix"]["before"])
	require.Equal(t, auth.TokenPrefix(fourth), ch["/pending_token_prefix"]["before"])
	require.Equal(t, false, ch["/revoked"]["before"])
	require.Equal(t, true, ch["/revoked"]["after"])
	code, _ = e.rest(http.MethodDelete, "/api/v1/clients/dev-laptop/api-key", "", nil)
	require.Equal(t, http.StatusNotFound, code)
	require.Empty(t, e.adminLines(&seen), "an already revoked key writes no line")

	// Issuing again over the revoked record keeps the client's ref.
	code, body = e.rest(http.MethodPost, "/api/v1/clients", "req-c7", map[string]any{"id": "dev-laptop", "profile": "ro"})
	l = one(code, body, "client.create", "req-c7")
	require.Equal(t, ref, l["target"].(map[string]interface{})["ref"])
}

// A client whose id origin was never recorded has its name withheld, also when
// a key is issued for it again, and keeps one ref on every line.
func TestAdminActionDoors_ClientOfUnknownOriginIsWithheld(t *testing.T) {
	e := newAdminE2E(t)
	seen := 0
	sm := e.env.proxyServer.runtime.StorageManager()
	key := []byte("0123456789abcdef0123456789abcdef")
	raw, err := auth.GenerateClientToken()
	require.NoError(t, err)
	// The storage mint without a recorded origin, as an older version left it.
	_, err = sm.MintClientCredentialWith("legacy-one", raw, key, storage.ClientMintOptions{
		Mode: auth.ProfileModeLocked, Pin: "ro", ExpiresAt: adminClientExpiry()})
	require.NoError(t, err)

	var ref interface{}
	for _, step := range []struct {
		method, path, action string
		body                 any
	}{
		{http.MethodDelete, "/api/v1/clients/legacy-one/api-key", "client.key_revoke", nil},
		{http.MethodPost, "/api/v1/clients", "client.create", map[string]any{"id": "legacy-one", "profile": "ro"}},
	} {
		code, body := e.rest(step.method, step.path, "", step.body)
		require.Less(t, code, 300, string(body))
		lines := e.adminLines(&seen)
		require.Len(t, lines, 1)
		require.Equal(t, step.action, lines[0]["action"])
		tgt := lines[0]["target"].(map[string]interface{})
		require.Equal(t, true, tgt["name_withheld"])
		require.NotContains(t, tgt, "name")
		b, _ := json.Marshal(lines[0])
		require.NotContains(t, string(b), "legacy-one")
		if ref != nil {
			require.Equal(t, ref, tgt["ref"])
		}
		ref = tgt["ref"]
	}
}

func TestAdminActionDoors_MCPCreateClient(t *testing.T) {
	e := newAdminE2E(t)
	seen := 0
	tr, err := transport.NewStreamableHTTP(e.base+"/mcp", transport.WithHTTPHeaders(map[string]string{"X-API-Key": adminE2EAPIKey}))
	require.NoError(t, err)
	c := client.NewClient(tr)
	e.env.ConnectClient(c)
	t.Cleanup(func() { _ = c.Close() })
	args := map[string]any{"operation": "create_client", "client": "worker-box", "profile": "ro", "expires_in": "1h"}
	res, err := c.CallTool(context.Background(), callReq("credentials", args))
	require.NoError(t, err)
	require.False(t, res.IsError, getToolResultText(res))
	lines := e.adminLines(&seen)
	require.Len(t, lines, 1)
	require.Equal(t, "client.create", lines[0]["action"])
	require.Equal(t, "mcp", lines[0]["source"])
	require.Equal(t, "worker-box", lines[0]["target"].(map[string]interface{})["name"])
	require.NotEmpty(t, lines[0]["request_id"])

	res, err = c.CallTool(context.Background(), callReq("credentials", args))
	require.NoError(t, err)
	require.True(t, res.IsError, "the id exists")
	require.Empty(t, e.adminLines(&seen))
}

func adminClientExpiry() time.Time { return time.Now().Add(time.Hour) }
