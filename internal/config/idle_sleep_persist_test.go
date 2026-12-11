package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// idleSleepV077Config is shaped like a v0.77 mcp_config.json: no idle-sleep
// key at the top level or on any server (Spec 144 FR-038).
const idleSleepV077Config = `{
  "$schema": "https://raw.githubusercontent.com/smart-mcp-proxy/mcpproxy-go/v0.77.0/schema/mcp_config.schema.json",
  "listen": "127.0.0.1:8080",
  "mcpServers": [
    {
      "name": "gh",
      "url": "https://example.com/mcp",
      "protocol": "http",
      "enabled": true,
      "created": "2026-01-01T00:00:00Z"
    },
    {
      "name": "local",
      "command": "npx",
      "args": ["-y", "pkg"],
      "protocol": "stdio",
      "enabled": true,
      "created": "2026-01-01T00:00:00Z"
    }
  ]
}
`

// assertNoIdleSleepKeys fails if any idle-sleep key was persisted. The raw key
// is checked (not a struct field) because that is what a user would see in the
// file.
func assertNoIdleSleepKeys(t *testing.T, got string) {
	t.Helper()
	if strings.Contains(got, "idle_sleep") {
		t.Errorf("save wrote an idle-sleep key the user never set:\n%s", got)
	}
}

// TestIdleSleepNoDefaultWrite is the FR-034/FR-038 upgrade proof at the save
// layer: a v0.77 config loaded and saved (unchanged, after an unrelated edit,
// after a server add, and through the fresh-file fallback) gains no idle-sleep
// key.
func TestIdleSleepNoDefaultWrite(t *testing.T) {
	writeV077 := func(t *testing.T) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "mcp_config.json")
		if err := os.WriteFile(path, []byte(idleSleepV077Config), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	t.Run("unchanged save", func(t *testing.T) {
		path := writeV077(t)
		cfg, err := DecodeConfigFile(path)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		assertNoIdleSleepKeys(t, saveAndRead(t, path, cfg))
	})

	t.Run("unrelated edit", func(t *testing.T) {
		path := writeV077(t)
		cfg, err := DecodeConfigFile(path)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		cfg.ToolsLimit = 30
		got := saveAndRead(t, path, cfg)
		assertNoIdleSleepKeys(t, got)
		if !strings.Contains(got, `"tools_limit": 30`) {
			t.Errorf("the unrelated edit was not saved:\n%s", got)
		}
	})

	t.Run("server add", func(t *testing.T) {
		path := writeV077(t)
		cfg, err := DecodeConfigFile(path)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		cfg.Servers = append(cfg.Servers, &ServerConfig{
			Name: "new", Command: "uvx", Protocol: "stdio", Enabled: true,
			Created: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		})
		got := saveAndRead(t, path, cfg)
		assertNoIdleSleepKeys(t, got)
		if !strings.Contains(got, `"name": "new"`) {
			t.Errorf("the added server was not saved:\n%s", got)
		}
	})

	t.Run("fresh-file fallback", func(t *testing.T) {
		path := writeV077(t)
		cfg, err := DecodeConfigFile(path)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		// The file becomes unpatchable after it was loaded (a repeated key),
		// so the save rewrites it from scratch: the fallback case FR-034 names.
		broken := strings.Replace(idleSleepV077Config, `"listen": "127.0.0.1:8080",`, `"listen": "127.0.0.1:8080", "listen": "127.0.0.1:8081",`, 1)
		if err := os.WriteFile(path, []byte(broken), 0o600); err != nil {
			t.Fatal(err)
		}
		assertNoIdleSleepKeys(t, saveAndRead(t, path, cfg))
	})

	t.Run("explicit values round-trip and clear", func(t *testing.T) {
		path := writeV077(t)
		cfg, err := DecodeConfigFile(path)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		cfg.IdleSleepTimeout = idleSleepDur(15 * time.Minute)
		cfg.Servers[1].IdleSleepTimeout = idleSleepDur(0)
		got := saveAndRead(t, path, cfg)
		if !strings.Contains(got, `"idle_sleep_timeout": "15m0s"`) || !strings.Contains(got, `"idle_sleep_timeout": "0s"`) {
			t.Fatalf("explicit values were not written distinctly:\n%s", got)
		}

		cfg.IdleSleepTimeout = nil
		cfg.Servers[1].IdleSleepTimeout = nil
		assertNoIdleSleepKeys(t, saveAndRead(t, path, cfg))
	})
}

// TestIdleSleepDefaultFlip is the FR-039 proof: with the built-in default
// flipped to on, an unset server follows it, a server under a global value
// follows the global, and an explicit 0s stays off. The save that follows does
// not materialize the flipped default into the file.
func TestIdleSleepDefaultFlip(t *testing.T) {
	prev := defaultIdleSleepTimeout
	t.Cleanup(func() { defaultIdleSleepTimeout = prev })

	global := idleSleepDur(15 * time.Minute)
	off := idleSleepDur(0)
	unset := &ServerConfig{Name: "unset", Enabled: true}
	explicitOff := &ServerConfig{Name: "off", Enabled: true, IdleSleepTimeout: off}
	noGlobal := &Config{}
	withGlobal := &Config{IdleSleepTimeout: global}

	defaultIdleSleepTimeout = 0
	if got := noGlobal.ResolveIdleSleepTimeout(unset); got != 0 {
		t.Errorf("default off: unset = %v, want 0", got)
	}
	if got := withGlobal.ResolveIdleSleepTimeout(unset); got != 15*time.Minute {
		t.Errorf("default off: global = %v, want 15m", got)
	}
	if got := withGlobal.ResolveIdleSleepTimeout(explicitOff); got != 0 {
		t.Errorf("default off: explicit 0s = %v, want 0", got)
	}

	defaultIdleSleepTimeout = time.Hour
	if got := noGlobal.ResolveIdleSleepTimeout(unset); got != time.Hour {
		t.Errorf("default on: unset = %v, want 1h", got)
	}
	if got := withGlobal.ResolveIdleSleepTimeout(unset); got != 15*time.Minute {
		t.Errorf("default on: global = %v, want 15m", got)
	}
	if got := withGlobal.ResolveIdleSleepTimeout(explicitOff); got != 0 {
		t.Errorf("default on: explicit 0s = %v, want 0 (must stay off)", got)
	}

	// The flipped default is resolved, never persisted: the file keeps only the
	// global value and the explicit opt-out.
	cfg := DefaultConfig()
	cfg.IdleSleepTimeout = global
	cfg.Servers = []*ServerConfig{
		{Name: "unset", Enabled: true},
		explicitOff,
	}
	path := filepath.Join(t.TempDir(), "mcp_config.json")
	got := saveAndRead(t, path, cfg)
	if strings.Count(got, "idle_sleep_timeout") != 2 {
		t.Fatalf("want exactly the global and the explicit 0s keys, got:\n%s", got)
	}
	if strings.Contains(got, `"name": "unset"`) && !strings.Contains(got, `"idle_sleep_timeout": "0s"`) {
		t.Errorf("explicit off was lost:\n%s", got)
	}
}
