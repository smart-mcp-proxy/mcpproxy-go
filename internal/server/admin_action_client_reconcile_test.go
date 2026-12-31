//go:build !server

package server

// Spec 133 PR-1b: a staged rotation the proxy resolves by itself writes one
// line with caller `internal`, whichever read or startup pass triggered it.

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

type stubConfigReader struct{ secret string }

func (s *stubConfigReader) ClientSecret(string) (string, bool, error) {
	return s.secret, s.secret != "", nil
}

// backdateRotation makes a client's staged rotation look 25 hours old.
func (e *adminE2E) backdateRotation(clientID string) {
	e.t.Helper()
	db := e.env.proxyServer.runtime.StorageManager().GetDB()
	require.NoError(e.t, db.Update(func(tx *bbolt.Tx) error {
		b := tx.Bucket([]byte(storage.AgentTokensBucket))
		var key, val []byte
		if err := b.ForEach(func(k, v []byte) error {
			var tok auth.AgentToken
			if err := json.Unmarshal(v, &tok); err != nil {
				return err
			}
			if tok.ClientID != clientID {
				return nil
			}
			at := time.Now().Add(-25 * time.Hour)
			tok.RotationStartedAt = &at
			key = append([]byte(nil), k...)
			var err error
			val, err = json.Marshal(tok)
			return err
		}); err != nil {
			return err
		}
		require.NotNil(e.t, key)
		return b.Put(key, val)
	}))
}

func requireInternalLine(t *testing.T, l map[string]interface{}, action, trigger string) {
	t.Helper()
	require.Equal(t, action, l["action"])
	require.Equal(t, map[string]interface{}{"kind": "internal"}, l["caller"])
	require.Equal(t, trigger, l["trigger"])
	if trigger == "policy" {
		require.Equal(t, "rotation_reconcile", l["policy"])
	} else {
		require.NotContains(t, l, "policy")
	}
}

func TestAdminActionDoors_ReconcileSupportedClient(t *testing.T) {
	useTempHome(t)
	e := newAdminE2E(t)
	seen := 0
	svc := e.env.proxyServer.runtime.ClientsService()
	reader := &stubConfigReader{}
	svc.SetConfigReader(reader)
	code, body := e.rest(http.MethodPost, "/api/v1/clients", "", map[string]any{"id": "acme-bot", "profile": "ro"})
	require.Less(t, code, 300, string(body))
	// A supported client's key is minted by Connect; the storage effect is
	// the same, so mint it there without writing a config file.
	sm := e.env.proxyServer.runtime.StorageManager()
	key := []byte("0123456789abcdef0123456789abcdef")
	oldRaw, err := auth.GenerateClientToken()
	require.NoError(t, err)
	_, err = sm.MintClientCredentialWith("cursor", oldRaw, key, storage.ClientMintOptions{
		Mode: auth.ProfileModeLocked, Pin: "ro", ExpiresAt: adminClientExpiry(), IDTyped: true})
	require.NoError(t, err)

	for _, step := range []struct{ path, rid string }{
		{"/api/v1/clients/cursor", "req-r1"},
		{"/api/v1/connect/cursor", "req-r2"},
		{"/api/v1/connect/cursor/preview", "req-r3"},
	} {
		raw, _, err := svc.Rotate(adminTestContext(), runtimeAPIActor(), "cursor")
		require.NoError(t, err)
		e.adminLines(&seen)
		reader.secret = raw // the client's config holds the new key
		_, _ = e.rest(http.MethodGet, step.path, step.rid, nil)
		lines := e.adminLines(&seen)
		require.Len(t, lines, 1, step.path)
		l := lines[0]
		requireInternalLine(t, l, "client.rotate_finalize", "policy")
		require.Equal(t, step.rid, l["request_id"], "joined to the read that caused it")
		require.Equal(t, "api", l["source"])
		require.Equal(t, auth.TokenPrefix(raw), auditChanges(l)["/token_prefix"]["after"])
		require.Equal(t, "cursor", l["target"].(map[string]interface{})["name"])
	}

	// The config still holds the active key: the staged one is dropped.
	active := reader.secret
	dropped, _, err := svc.Rotate(adminTestContext(), runtimeAPIActor(), "cursor")
	require.NoError(t, err)
	e.adminLines(&seen)
	reader.secret = active
	_, _ = e.rest(http.MethodGet, "/api/v1/clients/cursor", "req-r4", nil)
	lines := e.adminLines(&seen)
	require.Len(t, lines, 1)
	requireInternalLine(t, lines[0], "client.rotate_rollback", "policy")
	ch := auditChanges(lines[0])
	require.Equal(t, auth.TokenPrefix(dropped), ch["/pending_token_prefix"]["before"])
	require.NotContains(t, ch["/pending_token_prefix"], "after")
	require.NotContains(t, ch, "/token_prefix", "the active key is unchanged")

	_, _ = e.rest(http.MethodGet, "/api/v1/clients/cursor", "", nil)
	require.Empty(t, e.adminLines(&seen), "nothing staged, nothing written")
}

func TestAdminActionDoors_ReconcileCustomClientAfterTheOverlap(t *testing.T) {
	e := newAdminE2E(t)
	seen := 0
	code, body := e.rest(http.MethodPost, "/api/v1/clients", "", map[string]any{"id": "acme-bot", "profile": "ro"})
	require.Less(t, code, 300, string(body))
	stage := func() {
		t.Helper()
		code, body := e.rest(http.MethodPost, "/api/v1/clients/acme-bot/rotate", "", nil)
		require.Less(t, code, 300, string(body))
		e.adminLines(&seen)
	}

	stage()
	_, _ = e.rest(http.MethodGet, "/api/v1/clients", "", nil)
	require.Empty(t, e.adminLines(&seen), "both keys still work inside the overlap")
	e.backdateRotation("acme-bot")
	_, _ = e.rest(http.MethodGet, "/api/v1/clients", "req-t1", nil)
	lines := e.adminLines(&seen)
	require.Len(t, lines, 1)
	requireInternalLine(t, lines[0], "client.rotate_finalize", "policy")
	require.Equal(t, "req-t1", lines[0]["request_id"])

	// MCP profiles list_clients runs the same pass.
	stage()
	e.backdateRotation("acme-bot")
	tr, err := transport.NewStreamableHTTP(e.base+"/mcp", transport.WithHTTPHeaders(map[string]string{"X-API-Key": adminE2EAPIKey}))
	require.NoError(t, err)
	c := client.NewClient(tr)
	e.env.ConnectClient(c)
	t.Cleanup(func() { _ = c.Close() })
	res, err := c.CallTool(context.Background(), callReq("profiles", map[string]any{"operation": "list_clients"}))
	require.NoError(t, err)
	require.False(t, res.IsError, getToolResultText(res))
	lines = e.adminLines(&seen)
	require.Len(t, lines, 1)
	requireInternalLine(t, lines[0], "client.rotate_finalize", "policy")
	require.Equal(t, "mcp", lines[0]["source"])
	rid, _ := lines[0]["request_id"].(string)
	require.NotEmpty(t, rid)
	require.Eventually(t, func() bool { return e.activityRequestIDs(rid) >= 1 },
		10*time.Second, 50*time.Millisecond, "the line joins its profile_change row")
	require.Eventually(t, func() bool {
		rows, _, err := e.env.proxyServer.runtime.StorageManager().ListActivities(storage.ActivityFilter{RequestID: rid, Limit: 100})
		if err != nil {
			return false
		}
		for _, r := range rows {
			if r.Type == storage.ActivityTypeInternalToolCall && r.ToolName == "profiles" {
				return true
			}
		}
		return false
	}, 10*time.Second, 50*time.Millisecond, "and the tool call's own row")
	require.NotEmpty(t, lines[0]["client"].(map[string]interface{})["name"], "the session's clientInfo")

	// The startup pass has no request at all.
	stage()
	e.backdateRotation("acme-bot")
	require.NoError(t, e.env.proxyServer.runtime.ClientsService().Reconcile(context.Background()))
	lines = e.adminLines(&seen)
	require.Len(t, lines, 1)
	requireInternalLine(t, lines[0], "client.rotate_finalize", "startup")
	require.Equal(t, "internal", lines[0]["source"])
	require.NotContains(t, lines[0], "request_id")
}

func runtimeAPIActor() runtime.Actor {
	return runtime.Actor{Kind: "api_key", Surface: profile.SurfaceAPI}
}
