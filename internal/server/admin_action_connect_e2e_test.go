//go:build !server

package server

// Spec 133 PR-1b: Connect is a multi-step writer. Each step that persists
// writes its own admin_action line with the request's caller and id.

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	goruntime "runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/connect"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// actionsOf returns the lines' actions and checks that each came from the REST
// administrator's request rid.
func actionsOf(t *testing.T, lines []map[string]interface{}, rid string) []string {
	t.Helper()
	out := []string{}
	for _, l := range lines {
		out = append(out, l["action"].(string))
		require.Equal(t, rid, l["request_id"], l["action"])
		require.Equal(t, "api", l["source"])
		require.Equal(t, map[string]interface{}{"kind": "api_key"}, l["caller"], l["action"])
		require.NotContains(t, l, "trigger")
	}
	return out
}

func connectBackupName(t *testing.T, body []byte) string {
	t.Helper()
	var r struct {
		Data struct {
			BackupPath string `json:"backup_path"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(body, &r))
	if r.Data.BackupPath == "" {
		return ""
	}
	return filepath.Base(r.Data.BackupPath)
}

func TestAdminActionDoors_Connect(t *testing.T) {
	useTempHome(t)
	e := newAdminE2E(t)
	seen := 0
	ok := func(rid, method, path string, body any) []byte {
		t.Helper()
		code, raw := e.rest(method, path, rid, body)
		require.Less(t, code, 300, string(raw))
		return raw
	}

	// A fresh mint. The binding is part of the new client, not a change.
	ok("req-k1", http.MethodPost, "/api/v1/connect/cursor", map[string]any{"profile": "ro"})
	lines := e.adminLines(&seen)
	require.Equal(t, []string{"client.create"}, actionsOf(t, lines, "req-k1"))
	target := lines[0]["target"].(map[string]interface{})
	require.Equal(t, "cursor", target["name"], "a registry id is shown")
	first := auditChanges(lines[0])["/token_prefix"]["after"]
	require.Equal(t, 1, e.activityRequestIDs("req-k1"), "the activity row joins by the same id")

	// A reconnect to another profile: staged, rebound, finalized.
	undoable := ok("req-k2", http.MethodPost, "/api/v1/connect/cursor", map[string]any{"profile": "", "force": true})
	lines = e.adminLines(&seen)
	require.Equal(t, []string{"client.rotate_stage", "client.bind", "client.rotate_finalize"}, actionsOf(t, lines, "req-k2"))
	for _, l := range lines {
		require.Equal(t, target, l["target"])
	}
	staged := auditChanges(lines[0])["/pending_token_prefix"]["after"]
	require.Equal(t, "value", auditChanges(lines[1])["/profile_pin"]["withheld"])
	require.Equal(t, first, auditChanges(lines[2])["/token_prefix"]["before"])
	require.Equal(t, staged, auditChanges(lines[2])["/token_prefix"]["after"])
	require.Equal(t, 2, e.activityRequestIDs("req-k2"))

	// Undo puts back a config holding the old key, so the new one is revoked.
	ok("req-k3", http.MethodPost, "/api/v1/connect/cursor/undo", map[string]any{"backup_name": connectBackupName(t, undoable)})
	lines = e.adminLines(&seen)
	require.Equal(t, []string{"client.key_revoke"}, actionsOf(t, lines, "req-k3"), "an undo never forgets the client")
	require.Equal(t, staged, auditChanges(lines[0])["/token_prefix"]["before"])
	require.Equal(t, 1, e.activityRequestIDs("req-k3"))

	// A refused connect changes no access.
	code, _ := e.rest(http.MethodPost, "/api/v1/connect/cursor", "", map[string]any{"profile": "no-such", "force": true})
	require.GreaterOrEqual(t, code, 400)
	code, _ = e.rest(http.MethodPost, "/api/v1/connect/cursor", "", map[string]any{"keyless": true, "force": true})
	require.GreaterOrEqual(t, code, 400, "keyless is refused while /mcp requires a key")
	require.Empty(t, e.adminLines(&seen))

	// Rotating a supported client goes through Connect.
	ok("", http.MethodPost, "/api/v1/connect/cursor", map[string]any{"force": true})
	e.adminLines(&seen)
	ok("req-k4", http.MethodPost, "/api/v1/clients/cursor/rotate", nil)
	require.Equal(t, []string{"client.rotate_stage", "client.rotate_finalize"}, actionsOf(t, e.adminLines(&seen), "req-k4"))

	ok("req-k5", http.MethodDelete, "/api/v1/connect/cursor", nil)
	require.Equal(t, []string{"client.forget"}, actionsOf(t, e.adminLines(&seen), "req-k5"))
}

// A client with browser logins already has a binding: a connect that moves it
// says so, and an undo says that it put it back.
func TestAdminActionDoors_ConnectOverLogins(t *testing.T) {
	useTempHome(t)
	e := newAdminE2E(t, func(c *config.Config) { c.MCPOAuthEnabled = true })
	seen := 0
	seedLogin(t, e, "cursor", "grant-c1", true)
	code, raw := e.rest(http.MethodPost, "/api/v1/connect/cursor", "req-o1", map[string]any{"profile": "ro"})
	require.Less(t, code, 300, string(raw))
	require.Equal(t, []string{"client.create", "client.bind"}, actionsOf(t, e.adminLines(&seen), "req-o1"))

	// An approved sign-in is cancelled by the undo, first.
	s := beginSignIn(t, e, registerSignInClient(t, e), "/mcp/oauth/cursor")
	rev, err := e.env.proxyServer.runtime.StorageManager().ClientBindingRevision("cursor")
	require.NoError(t, err)
	approveSignIn(t, e, s, map[string]any{"binding_revision": rev})
	e.adminLines(&seen)
	code, raw = e.rest(http.MethodPost, "/api/v1/connect/cursor/undo", "req-o2", map[string]any{"backup_name": connectBackupName(t, raw)})
	require.Less(t, code, 300, string(raw))
	lines := e.adminLines(&seen)
	require.Equal(t, []string{"login.cancel", "client.key_revoke", "client.bind"}, actionsOf(t, lines, "req-o2"))
	require.Contains(t, auditChanges(lines[2]), "/profile_pin")
}

// The config write fails after the key was minted: the mint and its revoke are
// both on record, although the operator sees only a failed connect.
func TestAdminActionDoors_ConnectConfigWriteFails(t *testing.T) {
	if goruntime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs a directory the process cannot write to")
	}
	home := useTempHome(t)
	e := newAdminE2E(t)
	seen := 0
	dir := filepath.Dir(connect.ConfigPath("cursor", home))
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.Chmod(dir, 0o555)) //nolint:gosec // a directory needs its execute bit
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	code, _ := e.rest(http.MethodPost, "/api/v1/connect/cursor", "req-w1", map[string]any{"profile": "ro"})
	require.GreaterOrEqual(t, code, 400)
	require.Equal(t, []string{"client.create", "client.key_revoke"}, actionsOf(t, e.adminLines(&seen), "req-w1"))
	require.Zero(t, e.activityRequestIDs("req-w1"))
}

func TestAdminActionDoors_UpgradeAdminKeyHolders(t *testing.T) {
	home := useTempHome(t)
	e := newAdminE2E(t)
	seen := 0
	cfgPath := connect.ConfigPath("cursor", home)
	require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o755))
	holdAdminKey := func() {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"mcpServers": map[string]any{"mcpproxy": map[string]any{
			"url": e.base + "/mcp", "headers": map[string]any{"X-API-Key": adminE2EAPIKey}}}})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(cfgPath, raw, 0o600))
	}
	upgrade := func(rid string) {
		t.Helper()
		code, raw := e.rest(http.MethodPost, "/api/v1/clients/upgrade-admin-key-holders", rid, map[string]any{"apply": true})
		require.Less(t, code, 300, string(raw))
		require.Contains(t, string(raw), `"upgraded":["cursor"]`)
	}
	holdAdminKey()
	upgrade("req-u1")
	require.Equal(t, []string{"client.create"}, actionsOf(t, e.adminLines(&seen), "req-u1"))

	// The config went back to the admin key while the client's own is active.
	holdAdminKey()
	upgrade("req-u2")
	require.Equal(t, []string{"client.rotate_stage", "client.rotate_finalize"}, actionsOf(t, e.adminLines(&seen), "req-u2"))
}

// An entry without a key changes the client's own file and no access rule.
func TestAdminActionDoors_ConnectKeyless(t *testing.T) {
	useTempHome(t)
	e := newAdminE2E(t, func(c *config.Config) { c.RequireMCPAuth = false })
	seen := 0
	code, raw := e.rest(http.MethodPost, "/api/v1/connect/cursor", "", map[string]any{"keyless": true})
	require.Less(t, code, 300, string(raw))
	require.Empty(t, e.adminLines(&seen))
}

// afterIssueMinter runs afterIssue between the mint and the config write.
type afterIssueMinter struct {
	connect.CredentialMinter
	afterIssue func()
}

func (m afterIssueMinter) Issue(clientID string, intent connect.CredentialIntent) (*connect.IssuedCredential, error) {
	issued, err := m.CredentialMinter.Issue(clientID, intent)
	if err == nil {
		m.afterIssue()
	}
	return issued, err
}

// The caller hanging up mid-connect cancels the request context. Every step and
// every cleanup still runs, and is stored and recorded exactly as for a caller
// that stays.
func TestAdminActionDoors_ConnectWithCancelledRequest(t *testing.T) {
	type step struct {
		Actions  []string
		Activity []string
		Pin      string
		Mode     string
		Revoked  bool
		Staged   bool
	}
	run := func(t *testing.T, cancelled bool) []step {
		home := useTempHome(t)
		e := newAdminE2E(t)
		seen := 0
		minter := e.env.proxyServer.runtime.ClientsService().ConnectMinter()
		svc := connect.NewServiceWithHome("127.0.0.1:8080", "admin-key", home).WithRequireMCPAuth(true).WithCredentialMinter(minter)
		sm := e.env.proxyServer.runtime.StorageManager()
		intent := func(rid, profile string) connect.CredentialIntent {
			ctx := reqcontext.WithRequestID(adminTestContext(), rid)
			if cancelled {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			return connect.CredentialIntent{Profile: &profile, ActorKind: "api_key", Surface: "api", Context: ctx}
		}
		after := func(rid string) step {
			out := step{Actions: []string{}, Activity: []string{}}
			for _, l := range e.adminLines(&seen) {
				require.Equal(t, rid, l["request_id"])
				require.Equal(t, map[string]interface{}{"kind": "api_key"}, l["caller"])
				out.Actions = append(out.Actions, l["action"].(string))
			}
			rows, _, err := sm.ListActivities(storage.ActivityFilter{RequestID: rid, Limit: 100})
			require.NoError(t, err)
			for _, r := range rows {
				out.Activity = append(out.Activity, r.Metadata["change"].(string))
			}
			tok, err := sm.GetAgentTokenByName("client-cursor")
			require.NoError(t, err)
			out.Pin, out.Mode, out.Revoked, out.Staged = tok.ProfilePin, tok.ProfileMode, tok.Revoked, tok.PendingHash != ""
			return out
		}
		cfgPath := connect.ConfigPath("cursor", home)
		// A directory where the config file belongs makes the write fail.
		blocked := afterIssueMinter{CredentialMinter: minter, afterIssue: func() {
			require.NoError(t, os.RemoveAll(cfgPath))
			require.NoError(t, os.MkdirAll(cfgPath, 0o755))
		}}
		var steps []step

		_, err := svc.ConnectWithOptions("cursor", "", connect.ConnectOptions{Intent: intent("first", "ro")})
		require.NoError(t, err)
		steps = append(steps, after("first"))

		res, err := svc.ConnectWithOptions("cursor", "", connect.ConnectOptions{Force: true, Intent: intent("again", "")})
		require.NoError(t, err)
		steps = append(steps, after("again"))

		saved, err := os.ReadFile(cfgPath)
		require.NoError(t, err)
		_, err = svc.WithCredentialMinter(blocked).ConnectWithOptions("cursor", "", connect.ConnectOptions{Force: true, Intent: intent("staged-fails", "ro")})
		require.Error(t, err)
		steps = append(steps, after("staged-fails"))

		require.NoError(t, os.RemoveAll(cfgPath))
		require.NoError(t, os.WriteFile(cfgPath, saved, 0o600))
		_, err = svc.WithCredentialMinter(minter).UndoWithIntent("cursor", "", filepath.Base(res.BackupPath), intent("undo", ""))
		require.NoError(t, err)
		steps = append(steps, after("undo"))

		_, err = svc.WithCredentialMinter(blocked).ConnectWithOptions("cursor", "", connect.ConnectOptions{Force: true, Intent: intent("fresh-fails", "ro")})
		require.Error(t, err)
		return append(steps, after("fresh-fails"))
	}

	var live, gone []step
	t.Run("caller stays", func(t *testing.T) { live = run(t, false) })
	t.Run("caller gone", func(t *testing.T) { gone = run(t, true) })
	require.Equal(t, live, gone)
	var actions [][]string
	for _, s := range gone {
		actions = append(actions, s.Actions)
		require.False(t, s.Staged, "no staged key is left behind")
	}
	require.Equal(t, [][]string{
		{"client.create"},
		{"client.rotate_stage", "client.bind", "client.rotate_finalize"},
		{"client.rotate_stage", "client.rotate_rollback"},
		{"client.key_revoke"},
		{"client.create", "client.key_revoke"},
	}, actions)
}
