package connect

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func TestConnect_OpenCode_AllowsTrailingCommaJSON(t *testing.T) {
	svc, home := testService(t)
	cfgPath := ConfigPath("opencode", home)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(`{
	  "theme": "dark",
	  "mcp": {
	  },
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := svc.Connect("opencode", "mcpproxy", false)
	if err != nil {
		t.Fatalf("expected OpenCode JSONC-style config to parse, got %v", err)
	}
	if !res.Success {
		t.Fatalf("expected success, got %+v", res)
	}

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var data map[string]interface{}
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("expected normalized strict JSON output, got %v", err)
	}
	if data["theme"] != "dark" {
		t.Fatalf("expected theme preserved, got %v", data["theme"])
	}
	servers, ok := data["mcp"].(map[string]interface{})
	if !ok {
		t.Fatal("expected mcp object")
	}
	if _, ok := servers["mcpproxy"]; !ok {
		t.Fatal("expected mcpproxy entry")
	}
}

// helper to create a service pointing at a temp home directory
func testService(t *testing.T) (*Service, string) {
	t.Helper()
	homeDir := t.TempDir()
	// On Windows, ConfigPath reads %LOCALAPPDATA% (opencode) and %APPDATA%
	// (claude-desktop, vscode) from the real environment, ignoring homeDir,
	// and only falls back to homeDir when those env vars are unset. Pin both
	// under the test temp dir so every client's config path is isolated
	// per-test regardless of CI runner state. No-op on macOS/Linux.
	t.Setenv("LOCALAPPDATA", filepath.Join(homeDir, "AppData", "Local"))
	t.Setenv("APPDATA", filepath.Join(homeDir, "AppData", "Roaming"))
	svc := NewServiceWithHome("127.0.0.1:8080", "", homeDir)
	return svc, homeDir
}

func testServiceWithKey(t *testing.T) (*Service, string) {
	t.Helper()
	homeDir := t.TempDir()
	t.Setenv("LOCALAPPDATA", filepath.Join(homeDir, "AppData", "Local"))
	t.Setenv("APPDATA", filepath.Join(homeDir, "AppData", "Roaming"))
	svc := NewServiceWithHome("127.0.0.1:8080", "test-key-123", homeDir)
	return svc, homeDir
}

func TestFindClient_OpenCode(t *testing.T) {
	client := FindClient("opencode")
	if client == nil {
		t.Fatal("expected opencode client definition")
	}
	if client.Format != "json" {
		t.Fatalf("expected json format, got %s", client.Format)
	}
	if client.ServerKey != "mcp" {
		t.Fatalf("expected mcp key, got %s", client.ServerKey)
	}
}

func TestConfigPath_OpenCode_GlobalConfigPath(t *testing.T) {
	home := "/tmp/home"
	path := ConfigPath("opencode", home)
	if runtime.GOOS == "windows" {
		expected := filepath.Join(home, "AppData", "Local", "opencode", "opencode.json")
		if os.Getenv("LOCALAPPDATA") != "" {
			expected = filepath.Join(os.Getenv("LOCALAPPDATA"), "opencode", "opencode.json")
		}
		if path != expected {
			t.Fatalf("expected %s, got %s", expected, path)
		}
		return
	}
	expected := filepath.Join(home, ".config", "opencode", "opencode.json")
	if path != expected {
		t.Fatalf("expected %s, got %s", expected, path)
	}
}

func TestConnect_OpenCode_RequiresExistingConfigFile(t *testing.T) {
	svc, _ := testService(t)

	_, err := svc.Connect("opencode", "", false)
	if err == nil {
		t.Fatal("expected missing-config error for OpenCode")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "no opencode config found") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestConnect_OpenCode_PreservesNonMCPRootKeys(t *testing.T) {
	svc, home := testService(t)
	cfgPath := ConfigPath("opencode", home)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(`{"theme":"dark","mcp":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := svc.Connect("opencode", "mcpproxy", false)
	if err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var data map[string]interface{}
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	if data["theme"] != "dark" {
		t.Fatalf("expected theme preserved, got %v", data["theme"])
	}
}

func TestConnect_OpenCode_AdoptsEquivalentEntryWithoutForce(t *testing.T) {
	svc, home := testService(t)
	cfgPath := ConfigPath("opencode", home)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(`{
	  "mcp": {
	    "proxy-alt": {"type":"remote","url":"http://127.0.0.1:8080/mcp"}
	  }
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := svc.Connect("opencode", "mcpproxy", false)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Success || res.Action != "already_exists" {
		t.Fatalf("expected idempotent already_exists success, got %+v", res)
	}
	if res.ServerName != "proxy-alt" {
		t.Fatalf("expected adopted name proxy-alt, got %s", res.ServerName)
	}
}

func TestConnect_OpenCode_ForceNormalizesAdoptedName(t *testing.T) {
	svc, home := testService(t)
	cfgPath := ConfigPath("opencode", home)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(`{
	  "mcp": {
	    "proxy-alt": {"type":"remote","url":"http://127.0.0.1:8080/mcp"}
	  }
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := svc.Connect("opencode", "mcpproxy", true)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Success || res.Action != "updated" {
		t.Fatalf("expected updated success, got %+v", res)
	}

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "proxy-alt") {
		t.Fatal("expected alias removed after normalization")
	}
	if !strings.Contains(string(raw), "mcpproxy") {
		t.Fatal("expected canonical entry written after normalization")
	}
}

func TestDisconnect_OpenCode_RemovesAdoptedAliasWhenSpecified(t *testing.T) {
	svc, home := testService(t)
	cfgPath := ConfigPath("opencode", home)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(`{
	  "mcp": {
	    "proxy-alt": {"type":"remote","url":"http://127.0.0.1:8080/mcp"}
	  }
	}`), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := svc.Disconnect("opencode", "proxy-alt")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Success {
		t.Fatalf("expected success, got %+v", res)
	}
}

// ---------- JSON client tests ----------

func TestConnect_ClaudeCode_NewFile(t *testing.T) {
	svc, _ := testService(t)

	result, err := svc.Connect("claude-code", "", false)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if !result.Success {
		t.Fatalf("Expected success, got: %s", result.Message)
	}
	if result.Action != "created" {
		t.Errorf("Expected action=created, got %s", result.Action)
	}
	if result.ServerName != "mcpproxy" {
		t.Errorf("Expected serverName=mcpproxy, got %s", result.ServerName)
	}
	if result.BackupPath != "" {
		t.Errorf("Expected no backup for new file, got %s", result.BackupPath)
	}

	// Verify the file was written correctly
	raw, err := os.ReadFile(result.ConfigPath)
	if err != nil {
		t.Fatalf("Read config failed: %v", err)
	}

	var data map[string]interface{}
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("Parse config failed: %v", err)
	}

	servers, ok := data["mcpServers"].(map[string]interface{})
	if !ok {
		t.Fatal("Missing mcpServers key")
	}

	entry, ok := servers["mcpproxy"].(map[string]interface{})
	if !ok {
		t.Fatal("Missing mcpproxy entry")
	}

	if entry["type"] != "http" {
		t.Errorf("Expected type=http, got %v", entry["type"])
	}
	if entry["url"] != "http://127.0.0.1:8080/mcp" {
		t.Errorf("Expected url=http://127.0.0.1:8080/mcp, got %v", entry["url"])
	}
}

// Spec 078 security fix: with require_mcp_auth off (default), claude-code gets a
// clean, keyless entry — the REST-admin key is NOT leaked into the config.
func TestConnect_ClaudeCode_AuthOff_NoKeyWritten(t *testing.T) {
	svc, _ := testServiceWithKey(t) // key set but require_mcp_auth off

	result, err := svc.Connect("claude-code", "", false)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if !result.Success {
		t.Fatalf("Expected success, got: %s", result.Message)
	}

	raw, err := os.ReadFile(result.ConfigPath)
	if err != nil {
		t.Fatalf("Read config failed: %v", err)
	}
	if strings.Contains(string(raw), "apikey") || strings.Contains(string(raw), "test-key-123") || strings.Contains(string(raw), "headers") {
		t.Fatalf("auth-off connect must not embed a credential, got: %s", raw)
	}

	var data map[string]interface{}
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("Parse config failed: %v", err)
	}
	entry := data["mcpServers"].(map[string]interface{})["mcpproxy"].(map[string]interface{})
	if entry["url"] != "http://127.0.0.1:8080/mcp" {
		t.Errorf("Expected clean url, got %v", entry["url"])
	}
}

// With require_mcp_auth on, claude-code carries the credential in an X-API-Key
// header (its config schema supports one) and the URL stays clean.
func TestConnect_ClaudeCode_AuthOn_UsesHeader(t *testing.T) {
	svc, _ := testServiceWithKey(t)
	svc.WithRequireMCPAuth(true)
	minter := withFakeMinter(svc)

	result, err := svc.Connect("claude-code", "", false)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}

	raw, err := os.ReadFile(result.ConfigPath)
	if err != nil {
		t.Fatalf("Read config failed: %v", err)
	}
	var data map[string]interface{}
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("Parse config failed: %v", err)
	}
	entry := data["mcpServers"].(map[string]interface{})["mcpproxy"].(map[string]interface{})
	if entry["url"] != "http://127.0.0.1:8080/mcp" {
		t.Errorf("Expected clean url with header carrier, got %v", entry["url"])
	}
	headers, ok := entry["headers"].(map[string]interface{})
	if !ok {
		t.Fatalf("Expected headers object, got %T", entry["headers"])
	}
	if headers["X-API-Key"] != minter.lastSecret() || headers["X-API-Key"] == "test-key-123" {
		t.Errorf("Expected the minted client credential in X-API-Key (never the admin key), got %v", headers["X-API-Key"])
	}
}

// TestConnect_TopLevelJSONNullDoesNotPanic reproduces a config file whose
// entire content is the 4-byte JSON literal `null` (e.g. a corrupted or
// half-written file). json.Unmarshal accepts this without error but leaves
// the destination map nil, and every write path in this package used to
// assume a non-nil map — `data[serversKey] = serversMap` and the nested
// setServersMap both panic with "assignment to entry in nil map" on a nil
// map. This is not client-specific (both the flat-key and nested-key paths
// route through the same unmarshalLenientJSON), so it's exercised once per
// path shape.
func TestConnect_TopLevelJSONNullDoesNotPanic(t *testing.T) {
	for _, clientID := range []string{"cursor", "zcode"} {
		t.Run(clientID, func(t *testing.T) {
			svc, home := testService(t)
			cfgPath := ConfigPath(clientID, home)
			if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cfgPath, []byte("null"), 0o644); err != nil {
				t.Fatal(err)
			}

			res, err := svc.Connect(clientID, "", false)
			if err != nil {
				t.Fatalf("Connect panicked or errored on a top-level null config: %v", err)
			}
			if !res.Success || res.Action != "created" {
				t.Fatalf("expected created success, got %+v", res)
			}

			raw, err := os.ReadFile(cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			var data map[string]interface{}
			if err := json.Unmarshal(raw, &data); err != nil {
				t.Fatal(err)
			}
			if data == nil {
				t.Fatal("expected a real config object written, got null-equivalent")
			}
		})
	}
}

func TestConfigPath_ZCode(t *testing.T) {
	homeDir := t.TempDir()
	got := ConfigPath("zcode", homeDir)
	want := filepath.Join(homeDir, ".zcode", "cli", "config.json")
	if got != want {
		t.Errorf("ConfigPath(zcode) = %q, want %q", got, want)
	}
}

// TestConnect_ZCode_NestedServersKey verifies ZCode's entry is written under
// the nested {"mcp":{"servers":{...}}} path its own config schema requires
// (~/.zcode/cli/config.json, per the diagnosing-mcp skill doc) rather than a
// flat top-level key like every other client, and that an unrelated
// pre-existing root key survives the write untouched.
func TestConnect_ZCode_NestedServersKey(t *testing.T) {
	svc, home := testService(t)
	cfgPath := ConfigPath("zcode", home)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(`{"logging":{"level":"info"}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := svc.Connect("zcode", "", false)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if !res.Success || res.Action != "created" {
		t.Fatalf("expected created success, got %+v", res)
	}

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var data map[string]interface{}
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	if logging, ok := data["logging"].(map[string]interface{}); !ok || logging["level"] != "info" {
		t.Fatalf("expected sibling logging key preserved, got %v", data["logging"])
	}
	mcp, ok := data["mcp"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected top-level mcp object, got %T", data["mcp"])
	}
	servers, ok := mcp["servers"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected mcp.servers object, got %T", mcp["servers"])
	}
	entry, ok := servers["mcpproxy"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected mcp.servers.mcpproxy entry, got %v", servers["mcpproxy"])
	}
	if entry["type"] != "http" || entry["url"] != "http://127.0.0.1:8080/mcp" {
		t.Errorf("unexpected entry shape: %v", entry)
	}
}

// TestConnect_ZCode_PreservesSiblingServer verifies an unrelated server
// already registered under mcp.servers survives a connect alongside the new
// mcpproxy entry.
func TestConnect_ZCode_PreservesSiblingServer(t *testing.T) {
	svc, home := testService(t)
	cfgPath := ConfigPath("zcode", home)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(`{"mcp":{"servers":{"other":{"type":"stdio","command":"foo"}}}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.Connect("zcode", "", false); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var data map[string]interface{}
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	servers := data["mcp"].(map[string]interface{})["servers"].(map[string]interface{})
	if _, ok := servers["other"]; !ok {
		t.Fatalf("expected sibling server 'other' preserved, got %v", servers)
	}
	if _, ok := servers["mcpproxy"]; !ok {
		t.Fatalf("expected mcpproxy entry added, got %v", servers)
	}
}

func TestConnect_ZCode_AuthOn_UsesHeader(t *testing.T) {
	svc, _ := testServiceWithKey(t)
	svc.WithRequireMCPAuth(true)
	minter := withFakeMinter(svc)

	result, err := svc.Connect("zcode", "", false)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}

	raw, err := os.ReadFile(result.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	var data map[string]interface{}
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	entry := data["mcp"].(map[string]interface{})["servers"].(map[string]interface{})["mcpproxy"].(map[string]interface{})
	if entry["url"] != "http://127.0.0.1:8080/mcp" {
		t.Errorf("expected clean url with header carrier, got %v", entry["url"])
	}
	headers, ok := entry["headers"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected headers object, got %T", entry["headers"])
	}
	if headers["X-API-Key"] != minter.lastSecret() || headers["X-API-Key"] == "test-key-123" {
		t.Errorf("expected the minted client credential in X-API-Key, got %v", headers["X-API-Key"])
	}
}

// TestDisconnect_ZCode_RemovesNestedEntryOnly verifies disconnect removes just
// the mcpproxy entry from the nested mcp.servers map, leaving the sibling
// server and unrelated root keys intact, and that GetStatus correctly reports
// Connected=false afterward (round-tripping through the same nested lookup
// GetStatus/entryAccess uses).
func TestDisconnect_ZCode_RemovesNestedEntryOnly(t *testing.T) {
	svc, home := testService(t)
	cfgPath := ConfigPath("zcode", home)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(`{"logging":{"level":"info"},"mcp":{"servers":{"other":{"type":"stdio","command":"foo"}}}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.Connect("zcode", "", false); err != nil {
		t.Fatalf("Connect failed: %v", err)
	}

	status, err := svc.GetStatus("zcode")
	if err != nil {
		t.Fatal(err)
	}
	if !status.Connected {
		t.Fatalf("expected Connected=true after connect, got %+v", status)
	}

	res, err := svc.Disconnect("zcode", "")
	if err != nil {
		t.Fatalf("Disconnect failed: %v", err)
	}
	if !res.Success || res.Action != "removed" {
		t.Fatalf("expected removed success, got %+v", res)
	}

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var data map[string]interface{}
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	if logging, ok := data["logging"].(map[string]interface{}); !ok || logging["level"] != "info" {
		t.Fatalf("expected sibling logging key preserved, got %v", data["logging"])
	}
	servers := data["mcp"].(map[string]interface{})["servers"].(map[string]interface{})
	if _, ok := servers["mcpproxy"]; ok {
		t.Fatalf("expected mcpproxy entry removed, got %v", servers)
	}
	if _, ok := servers["other"]; !ok {
		t.Fatalf("expected sibling server 'other' preserved, got %v", servers)
	}

	status, err = svc.GetStatus("zcode")
	if err != nil {
		t.Fatal(err)
	}
	if status.Connected {
		t.Fatalf("expected Connected=false after disconnect, got %+v", status)
	}
}

func TestConnect_ExistingFile_PreservesOtherEntries(t *testing.T) {
	svc, homeDir := testService(t)

	// Create an existing config with another server
	cfgPath := filepath.Join(homeDir, ".claude.json")
	existingConfig := map[string]interface{}{
		"mcpServers": map[string]interface{}{
			"github": map[string]interface{}{
				"type": "http",
				"url":  "https://api.github.com/mcp",
			},
		},
		"someOtherKey": "preserved",
	}
	data, _ := json.MarshalIndent(existingConfig, "", "  ")
	if err := os.WriteFile(cfgPath, data, 0o644); err != nil {
		t.Fatal(err)
	}

	result, err := svc.Connect("claude-code", "", false)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if !result.Success {
		t.Fatalf("Expected success, got: %s", result.Message)
	}

	// Verify both entries exist and other keys are preserved
	raw, _ := os.ReadFile(cfgPath)
	var config map[string]interface{}
	json.Unmarshal(raw, &config)

	servers := config["mcpServers"].(map[string]interface{})
	if _, ok := servers["github"]; !ok {
		t.Error("github entry was lost")
	}
	if _, ok := servers["mcpproxy"]; !ok {
		t.Error("mcpproxy entry was not added")
	}
	if config["someOtherKey"] != "preserved" {
		t.Error("someOtherKey was not preserved")
	}
}

func TestConnect_AlreadyExists_NoForce(t *testing.T) {
	svc, _ := testService(t)

	// First connect succeeds
	_, err := svc.Connect("claude-code", "", false)
	if err != nil {
		t.Fatalf("First connect failed: %v", err)
	}

	// Second connect without force returns already_exists
	result, err := svc.Connect("claude-code", "", false)
	if err != nil {
		t.Fatalf("Second connect failed unexpectedly: %v", err)
	}
	if result.Success {
		t.Error("Expected failure for duplicate entry without force")
	}
	if result.Action != "already_exists" {
		t.Errorf("Expected action=already_exists, got %s", result.Action)
	}
}

func TestConnect_AlreadyExists_WithForce(t *testing.T) {
	svc, _ := testService(t)

	// First connect
	_, err := svc.Connect("claude-code", "", false)
	if err != nil {
		t.Fatalf("First connect failed: %v", err)
	}

	// Second connect with force updates
	result, err := svc.Connect("claude-code", "", true)
	if err != nil {
		t.Fatalf("Force connect failed: %v", err)
	}
	if !result.Success {
		t.Fatalf("Expected success for force connect, got: %s", result.Message)
	}
	if result.Action != "updated" {
		t.Errorf("Expected action=updated, got %s", result.Action)
	}
	if result.BackupPath == "" {
		t.Error("Expected backup path for update of existing file")
	}
}

func TestConnect_Backup_Created(t *testing.T) {
	svc, homeDir := testService(t)

	// Create an existing config
	cfgPath := filepath.Join(homeDir, ".claude.json")
	if err := os.WriteFile(cfgPath, []byte(`{"mcpServers":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	result, err := svc.Connect("claude-code", "", false)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if !result.Success {
		t.Fatalf("Expected success, got: %s", result.Message)
	}
	if result.BackupPath == "" {
		t.Fatal("Expected backup path")
	}

	// Verify backup file exists
	if _, err := os.Stat(result.BackupPath); err != nil {
		t.Errorf("Backup file does not exist: %s", result.BackupPath)
	}

	// Verify backup has the original content
	backupData, _ := os.ReadFile(result.BackupPath)
	if string(backupData) != `{"mcpServers":{}}` {
		t.Errorf("Backup content mismatch: %s", string(backupData))
	}
}

func TestConnect_VSCode_ServersKey(t *testing.T) {
	svc, homeDir := testService(t)

	// For VS Code, we need to create the directory structure
	// ConfigPath returns OS-specific path; let's directly test the connect logic
	cfgPath := ConfigPath("vscode", homeDir)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}

	result, err := svc.Connect("vscode", "", false)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if !result.Success {
		t.Fatalf("Expected success, got: %s", result.Message)
	}

	// Verify uses "servers" key (not "mcpServers")
	raw, _ := os.ReadFile(result.ConfigPath)
	var data map[string]interface{}
	json.Unmarshal(raw, &data)

	if _, ok := data["servers"]; !ok {
		t.Error("Expected 'servers' key for VS Code, not found")
	}
	if _, ok := data["mcpServers"]; ok {
		t.Error("Unexpected 'mcpServers' key for VS Code")
	}

	servers := data["servers"].(map[string]interface{})
	entry := servers["mcpproxy"].(map[string]interface{})
	if entry["type"] != "http" {
		t.Errorf("Expected type=http for VS Code, got %v", entry["type"])
	}
}

func TestConnect_Cursor_SSEType(t *testing.T) {
	svc, _ := testService(t)

	result, err := svc.Connect("cursor", "", false)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if !result.Success {
		t.Fatalf("Expected success, got: %s", result.Message)
	}

	raw, _ := os.ReadFile(result.ConfigPath)
	var data map[string]interface{}
	json.Unmarshal(raw, &data)

	servers := data["mcpServers"].(map[string]interface{})
	entry := servers["mcpproxy"].(map[string]interface{})
	// mcpproxy serves Streamable HTTP only; "sse" makes Cursor hang on GET /mcp
	// and "http" makes the config importer misdetect the file as Claude Code.
	if _, has := entry["type"]; has {
		t.Errorf("Expected no type for Cursor, got %v", entry["type"])
	}
}

func TestConnect_Windsurf_ServerUrl(t *testing.T) {
	svc, homeDir := testService(t)

	cfgPath := ConfigPath("windsurf", homeDir)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}

	result, err := svc.Connect("windsurf", "", false)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if !result.Success {
		t.Fatalf("Expected success, got: %s", result.Message)
	}

	raw, _ := os.ReadFile(result.ConfigPath)
	var data map[string]interface{}
	json.Unmarshal(raw, &data)

	servers := data["mcpServers"].(map[string]interface{})
	entry := servers["mcpproxy"].(map[string]interface{})
	if entry["serverUrl"] != "http://127.0.0.1:8080/mcp" {
		t.Errorf("Expected serverUrl for Windsurf, got %v", entry["serverUrl"])
	}
	if entry["type"] != "sse" {
		t.Errorf("Expected type=sse for Windsurf, got %v", entry["type"])
	}
}

func TestConnect_Gemini_HttpUrl(t *testing.T) {
	svc, homeDir := testService(t)

	cfgPath := ConfigPath("gemini", homeDir)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}

	result, err := svc.Connect("gemini", "", false)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if !result.Success {
		t.Fatalf("Expected success, got: %s", result.Message)
	}

	raw, _ := os.ReadFile(result.ConfigPath)
	var data map[string]interface{}
	json.Unmarshal(raw, &data)

	servers := data["mcpServers"].(map[string]interface{})
	entry := servers["mcpproxy"].(map[string]interface{})
	if entry["httpUrl"] != "http://127.0.0.1:8080/mcp" {
		t.Errorf("Expected httpUrl for Gemini, got %v", entry["httpUrl"])
	}
}

// ---------- TOML client tests (Codex) ----------

func TestConnect_Codex_NewFile(t *testing.T) {
	svc, homeDir := testService(t)

	cfgPath := ConfigPath("codex", homeDir)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}

	result, err := svc.Connect("codex", "", false)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if !result.Success {
		t.Fatalf("Expected success, got: %s", result.Message)
	}
	if result.Action != "created" {
		t.Errorf("Expected action=created, got %s", result.Action)
	}

	// Verify TOML content
	raw, _ := os.ReadFile(result.ConfigPath)
	var data map[string]interface{}
	if _, err := toml.Decode(string(raw), &data); err != nil {
		t.Fatalf("Parse TOML failed: %v", err)
	}

	servers, ok := data["mcp_servers"].(map[string]interface{})
	if !ok {
		t.Fatal("Missing mcp_servers section")
	}

	entry, ok := servers["mcpproxy"].(map[string]interface{})
	if !ok {
		t.Fatal("Missing mcpproxy entry")
	}

	if entry["url"] != "http://127.0.0.1:8080/mcp" {
		t.Errorf("Expected url=http://127.0.0.1:8080/mcp, got %v", entry["url"])
	}
}

func TestConnect_Codex_ExistingFile(t *testing.T) {
	svc, homeDir := testService(t)

	cfgPath := ConfigPath("codex", homeDir)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}

	// Write existing TOML config
	existing := `[mcp_servers.other-server]
url = "http://other.server/mcp"
`
	if err := os.WriteFile(cfgPath, []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}

	result, err := svc.Connect("codex", "", false)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if !result.Success {
		t.Fatalf("Expected success, got: %s", result.Message)
	}

	// Verify both entries exist
	raw, _ := os.ReadFile(cfgPath)
	var data map[string]interface{}
	toml.Decode(string(raw), &data)

	servers := data["mcp_servers"].(map[string]interface{})
	if _, ok := servers["other-server"]; !ok {
		t.Error("other-server entry was lost")
	}
	if _, ok := servers["mcpproxy"]; !ok {
		t.Error("mcpproxy entry was not added")
	}
}

func TestConnect_Codex_AlreadyExists(t *testing.T) {
	svc, homeDir := testService(t)

	cfgPath := ConfigPath("codex", homeDir)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}

	// First connect
	_, err := svc.Connect("codex", "", false)
	if err != nil {
		t.Fatal(err)
	}

	// Second without force
	result, err := svc.Connect("codex", "", false)
	if err != nil {
		t.Fatalf("Second connect error: %v", err)
	}
	if result.Success {
		t.Error("Expected failure for duplicate without force")
	}
	if result.Action != "already_exists" {
		t.Errorf("Expected already_exists, got %s", result.Action)
	}
}

// ---------- Disconnect tests ----------

func TestDisconnect_JSON(t *testing.T) {
	svc, _ := testService(t)

	// Connect first
	_, err := svc.Connect("claude-code", "", false)
	if err != nil {
		t.Fatal(err)
	}

	// Disconnect
	result, err := svc.Disconnect("claude-code", "")
	if err != nil {
		t.Fatalf("Disconnect failed: %v", err)
	}
	if !result.Success {
		t.Fatalf("Expected success, got: %s", result.Message)
	}
	if result.Action != "removed" {
		t.Errorf("Expected action=removed, got %s", result.Action)
	}
	if result.BackupPath == "" {
		t.Error("Expected backup for disconnect")
	}

	// Verify entry is gone
	raw, _ := os.ReadFile(result.ConfigPath)
	var data map[string]interface{}
	json.Unmarshal(raw, &data)

	servers := data["mcpServers"].(map[string]interface{})
	if _, ok := servers["mcpproxy"]; ok {
		t.Error("mcpproxy entry should have been removed")
	}
}

func TestDisconnect_NotFound(t *testing.T) {
	svc, _ := testService(t)

	// Try to disconnect without connecting first — file doesn't exist
	result, err := svc.Disconnect("claude-code", "")
	if err != nil {
		t.Fatalf("Disconnect error: %v", err)
	}
	if result.Success {
		t.Error("Expected failure when disconnecting non-existent entry")
	}
	if result.Action != "not_found" {
		t.Errorf("Expected action=not_found, got %s", result.Action)
	}
}

func TestDisconnect_TOML(t *testing.T) {
	svc, homeDir := testService(t)

	cfgPath := ConfigPath("codex", homeDir)
	os.MkdirAll(filepath.Dir(cfgPath), 0o755)

	// Connect first
	_, err := svc.Connect("codex", "", false)
	if err != nil {
		t.Fatal(err)
	}

	// Disconnect
	result, err := svc.Disconnect("codex", "")
	if err != nil {
		t.Fatalf("Disconnect failed: %v", err)
	}
	if !result.Success {
		t.Fatalf("Expected success, got: %s", result.Message)
	}
	if result.Action != "removed" {
		t.Errorf("Expected action=removed, got %s", result.Action)
	}
}

// ---------- Claude Desktop stdio-bridge tests (MCP-2479) ----------

// Claude Desktop only speaks stdio, so mcpproxy connects via an mcp-remote
// stdio bridge instead of a direct HTTP/SSE URL. It must be a supported,
// one-click client.
func TestZCode_NoteWarnsAboutAgentsFallbackShadowing(t *testing.T) {
	client := FindClient("zcode")
	if client == nil {
		t.Fatal("expected zcode client definition")
	}
	if client.Note == "" {
		t.Error("zcode should carry a note explaining the .agents/mcp.json shadowing caveat")
	}
	if !strings.Contains(client.Note, ".agents/mcp.json") {
		t.Errorf("zcode note should mention .agents/mcp.json, got: %q", client.Note)
	}
}

func TestClaudeDesktop_SupportedWithBridgeNote(t *testing.T) {
	client := FindClient("claude-desktop")
	if client == nil {
		t.Fatal("expected claude-desktop client definition")
	}
	if !client.Supported {
		t.Error("claude-desktop should be supported via the mcp-remote stdio bridge")
	}
	if client.Note == "" {
		t.Error("claude-desktop should carry a note explaining the mcp-remote bridge")
	}
	if !strings.Contains(strings.ToLower(client.Note), "mcp-remote") {
		t.Errorf("claude-desktop note should mention mcp-remote, got: %q", client.Note)
	}
	// Bridge clients can be connected even when no config file exists yet
	// (Connect creates it), so the frontend must offer the button on fresh
	// installs.
	if !client.Bridge {
		t.Error("claude-desktop should be flagged as a bridge client")
	}
}

func TestBuildServerEntry_ClaudeDesktop_StdioBridge(t *testing.T) {
	entry := buildServerEntry("claude-desktop", serverEntryParams{baseURL: "http://127.0.0.1:8080/mcp"})

	if entry["command"] != "npx" {
		t.Errorf("expected command=npx, got %v", entry["command"])
	}
	args, ok := entry["args"].([]string)
	if !ok {
		t.Fatalf("expected args []string, got %T", entry["args"])
	}
	want := []string{"-y", "mcp-remote", "http://127.0.0.1:8080/mcp"}
	if len(args) != len(want) {
		t.Fatalf("expected args %v, got %v", want, args)
	}
	for i := range want {
		if args[i] != want[i] {
			t.Errorf("args[%d]=%q, want %q", i, args[i], want[i])
		}
	}
	// A stdio bridge has no direct URL/type fields.
	if _, ok := entry["url"]; ok {
		t.Error("stdio-bridge entry should not contain a url field")
	}
}

func TestConnect_ClaudeDesktop_WritesStdioBridge(t *testing.T) {
	svc, homeDir := testService(t)

	cfgPath := ConfigPath("claude-desktop", homeDir)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}

	result, err := svc.Connect("claude-desktop", "", false)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if !result.Success {
		t.Fatalf("Expected success, got: %s", result.Message)
	}

	raw, _ := os.ReadFile(result.ConfigPath)
	var data map[string]interface{}
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("Parse config failed: %v", err)
	}

	servers, ok := data["mcpServers"].(map[string]interface{})
	if !ok {
		t.Fatal("Missing mcpServers key")
	}
	entry, ok := servers["mcpproxy"].(map[string]interface{})
	if !ok {
		t.Fatal("Missing mcpproxy entry")
	}
	if entry["command"] != "npx" {
		t.Errorf("Expected command=npx, got %v", entry["command"])
	}
	args, ok := entry["args"].([]interface{})
	if !ok {
		t.Fatalf("Expected args array, got %T", entry["args"])
	}
	want := []string{"-y", "mcp-remote", "http://127.0.0.1:8080/mcp"}
	if len(args) != len(want) {
		t.Fatalf("Expected args %v, got %v", want, args)
	}
	for i := range want {
		if args[i] != want[i] {
			t.Errorf("args[%d]=%v, want %q", i, args[i], want[i])
		}
	}
}

// With require_mcp_auth on, the Claude Desktop bridge forwards the credential
// via an mcp-remote --header arg (no space after the colon), and the URL arg
// stays clean. With auth off it embeds no credential at all.
func TestConnect_ClaudeDesktop_BridgeCredentialCarrier(t *testing.T) {
	for _, authOn := range []bool{false, true} {
		authOn := authOn
		t.Run(map[bool]string{true: "auth-on", false: "auth-off"}[authOn], func(t *testing.T) {
			svc, homeDir := testServiceWithKey(t)
			svc.WithRequireMCPAuth(authOn)
			var minter *fakeMinter
			if authOn {
				minter = withFakeMinter(svc)
			}

			cfgPath := ConfigPath("claude-desktop", homeDir)
			if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
				t.Fatal(err)
			}

			result, err := svc.Connect("claude-desktop", "", false)
			if err != nil {
				t.Fatalf("Connect failed: %v", err)
			}

			raw, _ := os.ReadFile(result.ConfigPath)
			var data map[string]interface{}
			if err := json.Unmarshal(raw, &data); err != nil {
				t.Fatal(err)
			}
			entry := data["mcpServers"].(map[string]interface{})["mcpproxy"].(map[string]interface{})
			args := entry["args"].([]interface{})
			// The mcpproxy URL arg (index 2) is always the clean base URL.
			if args[2] != "http://127.0.0.1:8080/mcp" {
				t.Errorf("Expected clean bridge URL arg, got %v", args[2])
			}
			if authOn {
				lastArg, _ := args[len(args)-1].(string)
				if lastArg != "X-API-Key:"+minter.lastSecret() {
					t.Errorf("Expected --header X-API-Key:<minted client credential>, got %v", lastArg)
				}
				if strings.Contains(string(raw), "test-key-123") {
					t.Errorf("the admin API key must never be written, got: %s", raw)
				}
				if args[len(args)-2] != "--header" {
					t.Errorf("Expected --header flag before value, got %v", args[len(args)-2])
				}
			} else if strings.Contains(string(raw), "test-key-123") || strings.Contains(string(raw), "--header") {
				t.Errorf("auth-off bridge must embed no credential, got: %s", raw)
			}
		})
	}
}

func TestGetAllStatus_ClaudeDesktop_DetectsBridgeConnection(t *testing.T) {
	svc, homeDir := testService(t)

	cfgPath := ConfigPath("claude-desktop", homeDir)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Connect("claude-desktop", "", false); err != nil {
		t.Fatal(err)
	}

	// Spec 075: bridge-connected detection is now resolved on demand.
	st, err := svc.GetStatus("claude-desktop")
	if err != nil {
		t.Fatalf("GetStatus: %v", err)
	}
	if !st.Connected {
		t.Error("expected claude-desktop connected=true after bridge connect")
	}
}

// Gap 2 (Codex review): a bridge written under a custom server_name has no
// URL field and a non-"mcpproxy" key, so it must be detected by inspecting
// the entry's args (mcp-remote + mcpURL).
func TestGetAllStatus_ClaudeDesktop_DetectsBridgeUnderCustomName(t *testing.T) {
	svc, homeDir := testService(t)

	cfgPath := ConfigPath("claude-desktop", homeDir)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Connect("claude-desktop", "my-bridge", false); err != nil {
		t.Fatal(err)
	}

	// Spec 075: resolved on demand rather than from the overall listing.
	st, err := svc.GetStatus("claude-desktop")
	if err != nil {
		t.Fatalf("GetStatus: %v", err)
	}
	if !st.Connected {
		t.Error("expected claude-desktop connected via bridge args under a custom name")
	}
	if st.ServerName != "my-bridge" {
		t.Errorf("expected server_name=my-bridge, got %q", st.ServerName)
	}
}

func TestConnect_UnknownClient(t *testing.T) {
	svc, _ := testService(t)

	_, err := svc.Connect("nonexistent", "", false)
	if err == nil {
		t.Fatal("Expected error for unknown client")
	}
	if !strings.Contains(err.Error(), "unknown client") {
		t.Errorf("Expected 'unknown client' in error, got: %v", err)
	}
}

// ---------- Custom server name tests ----------

func TestConnect_CustomServerName(t *testing.T) {
	svc, _ := testService(t)

	result, err := svc.Connect("claude-code", "my-proxy", false)
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if !result.Success {
		t.Fatalf("Expected success, got: %s", result.Message)
	}
	if result.ServerName != "my-proxy" {
		t.Errorf("Expected serverName=my-proxy, got %s", result.ServerName)
	}

	raw, _ := os.ReadFile(result.ConfigPath)
	var data map[string]interface{}
	json.Unmarshal(raw, &data)

	servers := data["mcpServers"].(map[string]interface{})
	if _, ok := servers["my-proxy"]; !ok {
		t.Error("Expected entry under custom name 'my-proxy'")
	}
}

// ---------- GetAllStatus tests ----------

func TestGetAllStatus(t *testing.T) {
	svc, _ := testService(t)

	statuses := svc.GetAllStatus()
	if len(statuses) != len(allClients) {
		t.Errorf("Expected %d statuses, got %d", len(allClients), len(statuses))
	}

	// Verify claude-desktop is supported via the mcp-remote stdio bridge and
	// surfaces a note explaining the bridge.
	for _, s := range statuses {
		if s.ID == "claude-desktop" {
			if !s.Supported {
				t.Error("claude-desktop should be supported via the mcp-remote bridge")
			}
			if s.Note == "" {
				t.Error("claude-desktop should expose a bridge note")
			}
			if !s.Bridge {
				t.Error("claude-desktop status should expose bridge=true")
			}
		}
	}
}

func TestGetAllStatus_AfterConnect(t *testing.T) {
	svc, _ := testService(t)

	// Connect to claude-code
	_, err := svc.Connect("claude-code", "", false)
	if err != nil {
		t.Fatal(err)
	}

	// Spec 075: GetAllStatus is content-read-free, so Connected is resolved via
	// the on-demand GetStatus path rather than the overall listing.
	overall := svc.GetAllStatus()
	for _, s := range overall {
		if s.ID == "claude-code" {
			if !s.Exists {
				t.Error("Expected exists=true for claude-code after connect")
			}
			if s.Connected {
				t.Error("Expected overall status Connected=false (content-read-free) for claude-code")
			}
			if s.AccessState != accessUnknown {
				t.Errorf("Expected overall access_state=unknown, got %q", s.AccessState)
			}
			break
		}
	}

	st, err := svc.GetStatus("claude-code")
	if err != nil {
		t.Fatalf("GetStatus: %v", err)
	}
	if !st.Exists {
		t.Error("Expected exists=true for claude-code after connect")
	}
	if !st.Connected {
		t.Error("Expected connected=true for claude-code after connect (on-demand)")
	}
}

// ---------- Backup utility tests ----------

func TestBackupFile(t *testing.T) {
	dir := t.TempDir()
	original := filepath.Join(dir, "test.json")

	content := []byte(`{"test": true}`)
	if err := os.WriteFile(original, content, 0o644); err != nil {
		t.Fatal(err)
	}

	backupPath, err := backupFile(original)
	if err != nil {
		t.Fatalf("backupFile failed: %v", err)
	}
	if backupPath == "" {
		t.Fatal("Expected non-empty backup path")
	}

	// Verify backup content
	backupContent, _ := os.ReadFile(backupPath)
	if string(backupContent) != string(content) {
		t.Error("Backup content mismatch")
	}
}

func TestBackupFile_NonExistent(t *testing.T) {
	backupPath, err := backupFile("/nonexistent/file.json")
	if err != nil {
		t.Fatalf("Expected nil error for non-existent file, got: %v", err)
	}
	if backupPath != "" {
		t.Errorf("Expected empty backup path for non-existent file, got: %s", backupPath)
	}
}

func TestAtomicWriteFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "subdir", "test.json")

	content := []byte(`{"atomic": true}`)
	if err := atomicWriteFile(path, content, 0o644, nil); err != nil {
		t.Fatalf("atomicWriteFile failed: %v", err)
	}

	// Verify content
	read, _ := os.ReadFile(path)
	if string(read) != string(content) {
		t.Error("Content mismatch")
	}

	// Verify directory was created
	if _, err := os.Stat(filepath.Dir(path)); err != nil {
		t.Error("Directory was not created")
	}
}

// ---------- ConfigPath tests ----------

func TestConfigPath_AllClients(t *testing.T) {
	homeDir := t.TempDir()
	for _, c := range allClients {
		path := ConfigPath(c.ID, homeDir)
		if path == "" {
			t.Errorf("Empty path for client %s", c.ID)
		}
		// On Windows, some clients (claude-desktop, vscode) use APPDATA
		// instead of homeDir, so only check that the path is non-empty and absolute.
		if !filepath.IsAbs(path) {
			t.Errorf("Path for %s is not absolute: %s", c.ID, path)
		}
	}
}

func TestConfigPath_UnknownClient(t *testing.T) {
	path := ConfigPath("unknown", "/test/home")
	if path != "" {
		t.Errorf("Expected empty path for unknown client, got: %s", path)
	}
}

// ---------- baseURL / credential-carrier tests ----------

func TestBaseURL_NoQuery(t *testing.T) {
	// The endpoint anchor is always credential-free, regardless of api key.
	svc := NewService("127.0.0.1:8080", "my-secret")
	if got := svc.baseURL(); got != "http://127.0.0.1:8080/mcp" {
		t.Errorf("Expected clean base URL, got %s", got)
	}
}

// Spec 108 FR-024: connect never embeds the admin API key. planCredential
// decides whether a write mints a client credential at all (plan D9/D10).
func TestPlanCredential(t *testing.T) {
	strp := func(s string) *string { return &s }
	tests := []struct {
		name    string
		auth    bool
		minter  bool
		intent  CredentialIntent
		wantErr error
		wantMnt bool
	}{
		{name: "auth off, no minter: legacy keyless entry", auth: false, minter: false},
		{name: "auth on, no minter: refused, never the admin key", auth: true, minter: false, wantErr: ErrNoCredentialMinter},
		{name: "auth off with a minter still mints (identity + binding)", auth: false, minter: true, wantMnt: true},
		{name: "auth on with a minter mints", auth: true, minter: true, wantMnt: true},
		{name: "keyless with auth on is refused", auth: true, minter: true, intent: CredentialIntent{Keyless: true}, wantErr: ErrKeylessRequiresAuthOff},
		{name: "keyless with auth off is credential-less", auth: false, minter: true, intent: CredentialIntent{Keyless: true}},
		{name: "keyless with a profile is refused", auth: false, minter: true, intent: CredentialIntent{Keyless: true, Profile: strp("ro")}, wantErr: ErrKeylessWithProfile},
		{name: "keyless with a mode is refused", auth: false, minter: true, intent: CredentialIntent{Keyless: true, Mode: strp("locked")}, wantErr: ErrKeylessWithProfile},
		{name: "keyless with All servers (empty profile) is allowed", auth: false, minter: true, intent: CredentialIntent{Keyless: true, Profile: strp("")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := NewService("127.0.0.1:8080", "admin-secret").WithRequireMCPAuth(tt.auth)
			if tt.minter {
				withFakeMinter(svc)
			}
			mint, err := svc.planCredential(tt.intent)
			if err != tt.wantErr {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if mint != tt.wantMnt {
				t.Fatalf("mint = %v, want %v", mint, tt.wantMnt)
			}
		})
	}
}

// Codex writes a plain url plus a literal http_headers table (documented Codex
// MCP key); the generic fallback writes a headers object. Neither carries the
// credential in the URL, which mcp_reject_query_apikey refuses.
func TestBuildServerEntry_CodexAndGenericUseHeaders(t *testing.T) {
	base := "http://127.0.0.1:8080/mcp"
	for _, credential := range []string{"mcp_cli_abc", maskClientCredential, pendingCredential} {
		codex := buildServerEntry("codex", serverEntryParams{baseURL: base, credential: credential})
		wantCodex := map[string]interface{}{
			"url":          base,
			"http_headers": map[string]interface{}{"X-API-Key": credential},
		}
		if !reflect.DeepEqual(codex, wantCodex) {
			t.Errorf("codex entry = %v, want %v", codex, wantCodex)
		}
		generic := buildServerEntry("some-future-client", serverEntryParams{baseURL: base, credential: credential})
		wantGeneric := map[string]interface{}{
			"type":    "http",
			"url":     base,
			"headers": map[string]interface{}{"X-API-Key": credential},
		}
		if !reflect.DeepEqual(generic, wantGeneric) {
			t.Errorf("generic entry = %v, want %v", generic, wantGeneric)
		}
	}
	for _, id := range []string{"codex", "some-future-client"} {
		e := buildServerEntry(id, serverEntryParams{baseURL: base})
		if _, ok := e["http_headers"]; ok {
			t.Errorf("%s: keyless entry must carry no http_headers: %v", id, e)
		}
		if _, ok := e["headers"]; ok {
			t.Errorf("%s: keyless entry must carry no headers: %v", id, e)
		}
		if u, _ := e["url"].(string); u != base {
			t.Errorf("%s: keyless url = %q, want %q", id, u, base)
		}
	}
}

// Golden: the exact config.toml Connect writes for Codex.
func TestConnect_CodexWritesHTTPHeadersTOML(t *testing.T) {
	svc, home := testServiceWithKey(t)
	svc.WithRequireMCPAuth(true)
	minter := withFakeMinter(svc)
	seedClientConfig(t, home, "codex")

	if _, err := svc.Connect("codex", "mcpproxy", true); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	raw, err := os.ReadFile(ConfigPath("codex", home))
	if err != nil {
		t.Fatal(err)
	}
	want := "[mcp_servers]\n" +
		"  [mcp_servers.mcpproxy]\n" +
		"    url = \"http://127.0.0.1:8080/mcp\"\n" +
		"    [mcp_servers.mcpproxy.http_headers]\n" +
		"      X-API-Key = \"" + minter.lastSecret() + "\"\n"
	if string(raw) != want {
		t.Fatalf("codex config.toml mismatch\n got:\n%s\nwant:\n%s", raw, want)
	}
	if bytes.Contains(raw, []byte("apikey")) {
		t.Fatalf("codex config must not carry ?apikey=:\n%s", raw)
	}
}

// ---------- Client definitions tests ----------

func TestFindClient(t *testing.T) {
	c := FindClient("cursor")
	if c == nil {
		t.Fatal("Expected to find cursor client")
	}
	if c.Name != "Cursor" {
		t.Errorf("Expected name=Cursor, got %s", c.Name)
	}

	c = FindClient("nonexistent")
	if c != nil {
		t.Error("Expected nil for nonexistent client")
	}
}

func TestGetAllClients(t *testing.T) {
	clients := GetAllClients()
	if len(clients) != 10 {
		t.Errorf("Expected 10 clients, got %d", len(clients))
	}

	// Verify all have non-empty IDs and names
	for _, c := range clients {
		if c.ID == "" {
			t.Error("Client with empty ID")
		}
		if c.Name == "" {
			t.Errorf("Client %s has empty name", c.ID)
		}
	}
}

// ---------- Edge case tests ----------

func TestConnect_FilePermissionsPreserved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix file permissions not supported on Windows")
	}

	svc, homeDir := testService(t)

	cfgPath := filepath.Join(homeDir, ".claude.json")
	if err := os.WriteFile(cfgPath, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := svc.Connect("claude-code", "", false)
	if err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("Expected permissions 0600, got %o", info.Mode().Perm())
	}
}

// --- Spec 091: precondition-token guarded writes (FR-005, contracts §2) ---

// backupCount reports how many timestamped backups exist beside a config, so a
// refusal can be proven to happen BEFORE the backup step rather than after it.
func backupCount(t *testing.T, cfgPath string) int {
	t.Helper()
	matches, err := filepath.Glob(cfgPath + ".bak.*")
	if err != nil {
		t.Fatalf("glob backups: %v", err)
	}
	return len(matches)
}

func readConfigT(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}

// TestConnectWithPrecondition_ValidTokenWrites covers every change kind: a
// create (absent file), an add (file present, no entry), a replace (same key)
// and an adopted-entry replace (OpenCode, entry under a different key).
func TestConnectWithPrecondition_ValidTokenWrites(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		svc, home := testService(t)
		preview, err := svc.Preview("claude-code", "mcpproxy")
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		res, err := svc.ConnectWithPrecondition("claude-code", "mcpproxy", false, preview.PreconditionToken)
		if err != nil {
			t.Fatalf("ConnectWithPrecondition: %v", err)
		}
		if !res.Success || res.Action != "created" {
			t.Fatalf("expected a successful create, got %+v", res)
		}
		if _, err := os.Stat(ConfigPath("claude-code", home)); err != nil {
			t.Fatalf("config should have been created: %v", err)
		}
	})

	t.Run("add", func(t *testing.T) {
		svc, home := testService(t)
		seedClientConfig(t, home, "claude-code")
		preview, err := svc.Preview("claude-code", "mcpproxy")
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		res, err := svc.ConnectWithPrecondition("claude-code", "mcpproxy", false, preview.PreconditionToken)
		if err != nil {
			t.Fatalf("ConnectWithPrecondition: %v", err)
		}
		if !res.Success {
			t.Fatalf("expected success, got %+v", res)
		}
	})

	t.Run("replace", func(t *testing.T) {
		svc, home := testService(t)
		cfgPath := ConfigPath("claude-code", home)
		writeFileT(t, cfgPath, `{"mcpServers":{"mcpproxy":{"type":"http","url":"http://127.0.0.1:9999/mcp"}}}`)
		preview, err := svc.Preview("claude-code", "mcpproxy")
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		if !preview.EntryExists {
			t.Fatal("fixture should classify as replace")
		}
		// A replace sends force=true TOGETHER with the token: the token, not the
		// absence of force, is the overwrite safety (contracts §2).
		res, err := svc.ConnectWithPrecondition("claude-code", "mcpproxy", true, preview.PreconditionToken)
		if err != nil {
			t.Fatalf("ConnectWithPrecondition: %v", err)
		}
		if !res.Success || res.Action != "updated" {
			t.Fatalf("expected a successful replace, got %+v", res)
		}
		if strings.Contains(readConfigT(t, cfgPath), "9999") {
			t.Fatal("stale entry should have been overwritten")
		}
	})

	t.Run("adopted replace", func(t *testing.T) {
		svc, home := testService(t)
		cfgPath := ConfigPath("opencode", home)
		writeFileT(t, cfgPath, `{"mcp":{"proxy-alt":{"type":"remote","url":"http://127.0.0.1:8080/mcp"}}}`)
		preview, err := svc.Preview("opencode", "mcpproxy")
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		res, err := svc.ConnectWithPrecondition("opencode", "mcpproxy", true, preview.PreconditionToken)
		if err != nil {
			t.Fatalf("ConnectWithPrecondition: %v", err)
		}
		if !res.Success {
			t.Fatalf("expected success, got %+v", res)
		}
		if strings.Contains(readConfigT(t, cfgPath), "proxy-alt") {
			t.Fatal("the adopted entry should have been replaced")
		}
	})
}

// TestConnectWithPrecondition_StaleResultCarriesDisplayPathAndReloadHint closes
// the coverage gap the DisplayPath/ReloadHint deferred fill-in (Connect's
// named-return + defer, see the comment above its declaration) exists for: a
// precondition_failed result is a real branch that returns EARLY, before the
// bottom `return res, ...` a naive reading might assume is the only exit, so
// this pins that the deferred fill-in still runs on it.
func TestConnectWithPrecondition_StaleResultCarriesDisplayPathAndReloadHint(t *testing.T) {
	svc, home := testService(t)
	cfgPath := ConfigPath("claude-code", home)
	preview, err := svc.Preview("claude-code", "mcpproxy")
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}

	// Drift the file after the preview so the write hits precondition_failed.
	const drifted = `{"mcpServers":{"other":{"type":"http","url":"http://127.0.0.1:7000/mcp"}}}`
	writeFileT(t, cfgPath, drifted)

	res, err := svc.ConnectWithPrecondition("claude-code", "mcpproxy", false, preview.PreconditionToken)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res == nil || res.Success || res.Action != "precondition_failed" {
		t.Fatalf("expected a precondition refusal, got %+v", res)
	}
	assertHintAndPath(t, res, home)
}

// TestDisconnect_OpenCodeAlternateCandidateCarriesDisplayPathAndReloadHint
// closes the coverage gap for Disconnect's OpenCode alternate-candidate
// branch (#922 drift): it returns directly (`return altRes, nil`) instead of
// falling through to the bottom `return res, ...` the deferred
// DisplayPath/ReloadHint fill-in sits above — this pins that the deferred
// fill-in still runs on THIS early return too.
func TestDisconnect_OpenCodeAlternateCandidateCarriesDisplayPathAndReloadHint(t *testing.T) {
	svc, home := testService(t)

	// Entry lives in opencode.json, but opencode.jsonc now exists too, so the
	// resolver targets the .jsonc (higher precedence) while the entry is only
	// in the .json — the exact drift #922 fixed.
	candidates := opencodeConfigCandidates(home)
	jsoncPath, jsonPath := candidates[0], candidates[1]
	writeFileT(t, jsonPath, `{"mcp":{"mcpproxy":{"type":"remote","url":"http://127.0.0.1:8080/mcp"}}}`)
	writeFileT(t, jsoncPath, `{"mcp":{}}`)

	res, err := svc.Disconnect("opencode", "mcpproxy")
	if err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	if res == nil || !res.Success {
		t.Fatalf("expected the alternate-candidate retry to find and remove the entry, got %+v", res)
	}
	assertHintAndPath(t, res, home)
}

// TestConnectWithPrecondition_StaleTokenRefuses walks every drift class the
// token exists to catch, and proves each refusal is inert: no write, no backup.
func TestConnectWithPrecondition_StaleTokenRefuses(t *testing.T) {
	t.Run("file appeared after an absent-file preview", func(t *testing.T) {
		svc, home := testService(t)
		cfgPath := ConfigPath("claude-code", home)
		preview, err := svc.Preview("claude-code", "mcpproxy")
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}

		const drifted = `{"mcpServers":{"other":{"type":"http","url":"http://127.0.0.1:7000/mcp"}}}`
		writeFileT(t, cfgPath, drifted)

		res, err := svc.ConnectWithPrecondition("claude-code", "mcpproxy", false, preview.PreconditionToken)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertPreconditionRefusal(t, res, cfgPath, drifted)
	})

	t.Run("file disappeared after an add preview", func(t *testing.T) {
		svc, home := testService(t)
		cfgPath := ConfigPath("claude-code", home)
		seedClientConfig(t, home, "claude-code")
		preview, err := svc.Preview("claude-code", "mcpproxy")
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}

		if err := os.Remove(cfgPath); err != nil {
			t.Fatal(err)
		}

		res, err := svc.ConnectWithPrecondition("claude-code", "mcpproxy", false, preview.PreconditionToken)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Success || res.Action != "precondition_failed" {
			t.Fatalf("expected a precondition refusal, got %+v", res)
		}
		if _, statErr := os.Stat(cfgPath); statErr == nil {
			t.Fatal("a refused write must not create the config file")
		}
	})

	t.Run("existing entry changed in a way the summary hides", func(t *testing.T) {
		svc, home := testService(t)
		cfgPath := ConfigPath("claude-code", home)
		writeFileT(t, cfgPath, `{"mcpServers":{"mcpproxy":{"type":"http","url":"http://127.0.0.1:8080/mcp","headers":{"X-API-Key":"first"}}}}`)
		preview, err := svc.Preview("claude-code", "mcpproxy")
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}

		// Only a header VALUE changes — the sanitized summary is byte-identical,
		// so nothing but the token can catch this.
		const drifted = `{"mcpServers":{"mcpproxy":{"type":"http","url":"http://127.0.0.1:8080/mcp","headers":{"X-API-Key":"second"}}}}`
		writeFileT(t, cfgPath, drifted)

		// force=true must NOT rescue a stale token.
		res, err := svc.ConnectWithPrecondition("claude-code", "mcpproxy", true, preview.PreconditionToken)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertPreconditionRefusal(t, res, cfgPath, drifted)
	})

	t.Run("adopted entry changed under its own key", func(t *testing.T) {
		svc, home := testService(t)
		cfgPath := ConfigPath("opencode", home)
		writeFileT(t, cfgPath, `{"mcp":{"proxy-alt":{"type":"remote","url":"http://127.0.0.1:8080/mcp","headers":{"X-API-Key":"first"}}}}`)
		preview, err := svc.Preview("opencode", "mcpproxy")
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}

		const drifted = `{"mcp":{"proxy-alt":{"type":"remote","url":"http://127.0.0.1:8080/mcp","headers":{"X-API-Key":"second"}}}}`
		writeFileT(t, cfgPath, drifted)

		res, err := svc.ConnectWithPrecondition("opencode", "mcpproxy", true, preview.PreconditionToken)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertPreconditionRefusal(t, res, cfgPath, drifted)
	})

	t.Run("proxy-side drift changes what would be written", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
		t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
		cfgPath := ConfigPath("claude-code", home)
		const unchanged = `{"mcpServers":{}}`
		writeFileT(t, cfgPath, unchanged)

		apiKey, requireAuth := "key-one", false
		svc := NewServiceWithHome("127.0.0.1:8080", apiKey, home).
			WithConfigProvider(func() (string, string, bool) { return "127.0.0.1:8080", apiKey, requireAuth })
		withFakeMinter(svc)

		preview, err := svc.Preview("claude-code", "mcpproxy")
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		if preview.ContainsAPIKey {
			t.Fatal("fixture should never preview the admin key")
		}

		// The user is looking at a preview taken with auth off; auth is toggled
		// on behind their back. The token binds the auth toggle, so it must
		// refuse even though the FILE is untouched.
		requireAuth = true

		res, err := svc.ConnectWithPrecondition("claude-code", "mcpproxy", false, preview.PreconditionToken)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		assertPreconditionRefusal(t, res, cfgPath, unchanged)
	})
}

// TestConnectWithPrecondition_AbsentTokenIsLegacyBehavior keeps the delta
// backward compatible: without a token, the Web UI/CLI path behaves exactly as
// before (contracts §2).
func TestConnectWithPrecondition_AbsentTokenIsLegacyBehavior(t *testing.T) {
	svc, home := testService(t)
	cfgPath := ConfigPath("claude-code", home)
	writeFileT(t, cfgPath, `{"mcpServers":{"mcpproxy":{"type":"http","url":"http://127.0.0.1:9999/mcp"}}}`)

	res, err := svc.ConnectWithPrecondition("claude-code", "mcpproxy", false, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Success || res.Action != "already_exists" {
		t.Fatalf("expected the legacy already_exists refusal, got %+v", res)
	}

	// And Connect() itself is still the tokenless entry point.
	forced, err := svc.Connect("claude-code", "mcpproxy", true)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if !forced.Success || forced.Action != "updated" {
		t.Fatalf("expected a forced update, got %+v", forced)
	}
}

// assertPreconditionRefusal pins the refusal contract: a discriminated action
// distinct from already_exists, a byte-identical config, and no backup — the
// refusal happens BEFORE the backup step.
func assertPreconditionRefusal(t *testing.T, res *ConnectResult, cfgPath, wantContent string) {
	t.Helper()
	if res == nil {
		t.Fatal("expected a result, got nil")
	}
	if res.Success {
		t.Fatalf("expected refusal, got success: %+v", res)
	}
	if res.Action != "precondition_failed" {
		t.Fatalf("expected action precondition_failed (distinct from already_exists), got %q", res.Action)
	}
	if got := readConfigT(t, cfgPath); got != wantContent {
		t.Fatalf("config must be byte-identical after a refusal:\n got:  %s\n want: %s", got, wantContent)
	}
	if n := backupCount(t, cfgPath); n != 0 {
		t.Fatalf("a refused write must not create a backup, found %d", n)
	}
}

// TestConnectWithPrecondition_OpenCodeFileVanished pins the drift contract for
// the one client that also has a force-proof refusal. Spec 091 FR-005 lists
// "the file disappearing after an add/replace preview" as a drift class for ALL
// change kinds: the caller echoed a token that described an existing file, so it
// must get the discriminated conflict and re-preview — not OpenCode's flat
// "no config found" refusal, which reads as a permanent "not connectable" and
// leaves the form in a dead-end failure state.
func TestConnectWithPrecondition_OpenCodeFileVanished(t *testing.T) {
	svc, home := testService(t)
	cfgPath := ConfigPath("opencode", home)
	writeFileT(t, cfgPath, `{"mcp":{}}`)

	preview, err := svc.Preview("opencode", "mcpproxy")
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if preview.ConnectRefusal != "" {
		t.Fatalf("a present OpenCode config is connectable, got refusal %q", preview.ConnectRefusal)
	}
	if preview.PreconditionToken == "" {
		t.Fatal("expected a precondition token")
	}

	if err := os.Remove(cfgPath); err != nil {
		t.Fatal(err)
	}

	res, err := svc.ConnectWithPrecondition("opencode", "mcpproxy", false, preview.PreconditionToken)
	if err != nil {
		t.Fatalf("a drifted write must be reported as a conflict, not an error: %v", err)
	}
	if res == nil || res.Success || res.Action != "precondition_failed" {
		t.Fatalf("expected action precondition_failed, got %+v", res)
	}
	if _, statErr := os.Stat(cfgPath); statErr == nil {
		t.Fatal("a refused write must not create the config file")
	}
}

// Without a token the refusal is the whole answer: nothing described a
// pre-write state, so there is no drift to report.
func TestConnect_OpenCodeAbsentConfigStillRefuses(t *testing.T) {
	svc, _ := testService(t)
	if _, err := svc.Connect("opencode", "mcpproxy", false); err == nil {
		t.Fatal("expected the absent-config refusal for a tokenless connect")
	} else if !strings.Contains(err.Error(), "no OpenCode config found") {
		t.Fatalf("expected the OpenCode refusal, got %v", err)
	}
}
