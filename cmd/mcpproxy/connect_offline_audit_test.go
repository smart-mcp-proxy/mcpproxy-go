package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/connect"
)

// offlineAuditEnv is connectTestEnv with an audit file; warnings collects what
// the command prints about it on stderr.
func offlineAuditEnv(t *testing.T, block *config.AuditLogConfig) (home string, cfg *config.Config, warnings *bytes.Buffer) {
	t.Helper()
	home, cfg = connectTestEnv(t, true)
	cfg.AuditLog = block
	require.NoError(t, config.SaveConfig(cfg, configFile))
	t.Cleanup(resetConnectFlagValues)
	warnings = &bytes.Buffer{}
	old := offlineAuditWarnings
	offlineAuditWarnings = warnings
	t.Cleanup(func() { offlineAuditWarnings = old })
	return home, cfg, warnings
}

func auditFileLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	var out []map[string]any
	for _, l := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		if len(l) == 0 {
			continue
		}
		var m map[string]any
		require.NoError(t, json.Unmarshal(l, &m), string(l))
		out = append(out, m)
	}
	return out
}

func auditActions(lines []map[string]any) []string {
	out := []string{}
	for _, l := range lines {
		out = append(out, l["action"].(string))
	}
	return out
}

func requireOfflineCaller(t *testing.T, lines []map[string]any) {
	t.Helper()
	for _, l := range lines {
		require.Equal(t, "admin_action", l["event"])
		require.Equal(t, map[string]any{"kind": "cli_offline"}, l["caller"])
		require.Equal(t, "internal", l["source"])
		for _, k := range []string{"request_id", "trigger", "policy", "client", "client_ip"} {
			require.NotContains(t, l, k)
		}
	}
}

// Spec 133 FR-021: with the core stopped the command is the only process that
// can record what it did, so it appends to the configured audit file itself.
func TestConnectOffline_AuditsEachStep(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	home, _, warnings := offlineAuditEnv(t, &config.AuditLogConfig{Path: path})
	seedCursor(t, home)

	out, err := runConnectArgs(t, "cursor", "--profile", "ro")
	require.NoError(t, err, out)
	resetConnectFlagValues()
	out, err = runConnectArgs(t, "cursor", "--force", "--profile", "all")
	require.NoError(t, err, out)
	resetConnectFlagValues()
	out, err = runDisconnectArgs(t, "cursor")
	require.NoError(t, err, out)

	lines := auditFileLines(t, path)
	require.Equal(t, []string{
		"client.create",
		"client.rotate_stage", "client.bind", "client.rotate_finalize",
		"client.forget",
	}, auditActions(lines))
	requireOfflineCaller(t, lines)
	require.Empty(t, warnings.String())
}

// A rotation an interrupted connect left behind is resolved by the proxy's own
// policy, not by the person running the next command.
func TestConnectOffline_AuditsThePreflightReconcileAsThePolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	home, cfg, _ := offlineAuditEnv(t, &config.AuditLogConfig{Path: path})
	cursor := seedCursor(t, home)
	backend, err := newOfflineConnectBackend(cfg)
	require.NoError(t, err)
	defer backend.close()
	_, err = backend.connect("cursor", "", false, connect.CredentialIntent{})
	require.NoError(t, err)
	m := backend.clients.ConnectMinter()
	issued, err := m.Issue("cursor", connect.CredentialIntent{})
	require.NoError(t, err)
	m.Release("cursor", issued)
	require.NoError(t, os.WriteFile(cursor, []byte(`{"mcpServers":{"mcpproxy":{"url":"http://127.0.0.1:1/mcp","headers":{"X-API-Key":"`+issued.Secret+`"}}}}`), 0o600))
	before := len(auditFileLines(t, path))

	// Without --force the connect itself changes nothing.
	_, _ = backend.connect("cursor", "", false, connect.CredentialIntent{})
	lines := auditFileLines(t, path)[before:]
	require.Equal(t, []string{"client.rotate_finalize"}, auditActions(lines))
	require.Equal(t, map[string]any{"kind": "internal"}, lines[0]["caller"])
	require.Equal(t, "policy", lines[0]["trigger"])
	require.Equal(t, "rotation_reconcile", lines[0]["policy"])
	require.NotContains(t, lines[0], "request_id")
}

// No file, no line: the stdout sink belongs to the daemon, and the command's
// own stdout stays its answer.
func TestConnectOffline_NoAuditFileConfigured(t *testing.T) {
	on, off := true, false
	unused := filepath.Join(t.TempDir(), "audit.jsonl")
	for name, block := range map[string]*config.AuditLogConfig{
		"no block": nil,
		"stdout":   {Stdout: &on},
		"disabled": {Enabled: &off, Path: unused},
	} {
		t.Run(name, func(t *testing.T) {
			home, _, warnings := offlineAuditEnv(t, block)
			seedCursor(t, home)
			out, err := runConnectArgs(t, "cursor", "--profile", "ro")
			require.NoError(t, err, out)
			require.NotContains(t, out, "admin_action")
			require.Empty(t, warnings.String())
			require.NoFileExists(t, unused)
		})
	}
}

// A command that changes no access does not create the audit file.
func TestConnectOffline_RefusedConnectLeavesNoAuditFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	home, _, warnings := offlineAuditEnv(t, &config.AuditLogConfig{Path: path})
	seedCursor(t, home)
	_, err := runConnectArgs(t, "cursor", "--profile", "no-such-profile")
	require.Error(t, err)
	require.NoFileExists(t, path)
	require.Empty(t, warnings.String())
}

// An audit file that cannot be opened costs one warning, never the command.
func TestConnectOffline_UnwritableAuditFileWarnsOnce(t *testing.T) {
	path := t.TempDir() // a directory cannot be appended to
	home, cfg, warnings := offlineAuditEnv(t, &config.AuditLogConfig{Path: path})
	seedCursor(t, home)
	out, err := runConnectArgs(t, "cursor", "--profile", "ro")
	require.NoError(t, err, out)
	resetConnectFlagValues()
	require.Equal(t, 1, bytes.Count(warnings.Bytes(), []byte("\n")), warnings.String())
	require.Contains(t, warnings.String(), "not recorded in the audit log")

	warnings.Reset()
	out, err = runConnectArgs(t, "cursor", "--force", "--profile", "all") // three steps
	require.NoError(t, err, out)
	require.Equal(t, 1, bytes.Count(warnings.Bytes(), []byte("\n")), warnings.String())
	require.False(t, clientCredentialRevoked(t, cfg.DataDir))
}

// The core resolves a relative path from its own directory. The command does
// not guess: no stray file where it runs, and a warning that says what to set.
func TestConnectOffline_RelativeAuditPathIsRefusedOutLoud(t *testing.T) {
	home, _, warnings := offlineAuditEnv(t, &config.AuditLogConfig{Path: "audit.jsonl"})
	seedCursor(t, home)
	work := t.TempDir()
	t.Chdir(work)
	out, err := runConnectArgs(t, "cursor", "--profile", "ro")
	require.NoError(t, err, out)
	require.NoFileExists(t, filepath.Join(work, "audit.jsonl"))
	require.Equal(t, 1, bytes.Count(warnings.Bytes(), []byte("\n")), warnings.String())
	require.Contains(t, warnings.String(), "set an absolute path")
}

// A write that fails after the file was opened is warned about too.
func TestConnectOffline_FailedWriteWarnsOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	home, cfg, warnings := offlineAuditEnv(t, &config.AuditLogConfig{Path: path})
	seedCursor(t, home)
	backend, err := newOfflineConnectBackend(cfg)
	require.NoError(t, err)
	defer backend.close()
	_, err = backend.connect("cursor", "", false, connect.CredentialIntent{})
	require.NoError(t, err)
	require.Len(t, auditFileLines(t, path), 1)
	require.NoError(t, backend.audit.sink.Close()) // every later write fails
	res, err := backend.connect("cursor", "", true, connect.CredentialIntent{})
	require.NoError(t, err)
	require.True(t, res.Success)
	require.Equal(t, 1, bytes.Count(warnings.Bytes(), []byte("\n")), warnings.String())
	require.Contains(t, warnings.String(), "cannot write to")
}
