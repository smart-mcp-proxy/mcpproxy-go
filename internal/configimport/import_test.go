package configimport

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestImport(t *testing.T) {
	now := time.Date(2026, 1, 17, 12, 0, 0, 0, time.UTC)

	t.Run("import_claude_desktop", func(t *testing.T) {
		content, err := os.ReadFile("testdata/claude_desktop.json")
		if err != nil {
			t.Fatalf("failed to read test file: %v", err)
		}

		result, err := Import(content, &ImportOptions{Now: now})
		if err != nil {
			t.Fatalf("Import() error = %v", err)
		}

		if result.Format != FormatClaudeDesktop {
			t.Errorf("Format = %v, want %v", result.Format, FormatClaudeDesktop)
		}
		if result.Summary.Imported != 3 {
			t.Errorf("Summary.Imported = %d, want 3", result.Summary.Imported)
		}
		if result.Summary.Total != 3 {
			t.Errorf("Summary.Total = %d, want 3", result.Summary.Total)
		}

		// All servers should be quarantined
		for _, s := range result.Imported {
			if !s.Server.Quarantined {
				t.Errorf("server %s should be quarantined", s.Server.Name)
			}
		}
	})

	t.Run("import_codex_toml", func(t *testing.T) {
		content, err := os.ReadFile("testdata/codex.toml")
		if err != nil {
			t.Fatalf("failed to read test file: %v", err)
		}

		result, err := Import(content, &ImportOptions{Now: now})
		if err != nil {
			t.Fatalf("Import() error = %v", err)
		}

		if result.Format != FormatCodex {
			t.Errorf("Format = %v, want %v", result.Format, FormatCodex)
		}
		// The fixture's `filesystem` entry has cwd=/home/user, which fails the
		// same working_dir-exists check config.Load applies when that directory
		// is absent on the machine running the test, so it may be Failed.
		if got := result.Summary.Imported + result.Summary.Failed; got != 5 {
			t.Errorf("Summary.Imported+Failed = %d, want 5", got)
		}
		if result.Summary.Imported < 4 {
			t.Errorf("Summary.Imported = %d, want at least 4", result.Summary.Imported)
		}
	})

	t.Run("import_with_format_hint", func(t *testing.T) {
		content, err := os.ReadFile("testdata/claude_desktop.json")
		if err != nil {
			t.Fatalf("failed to read test file: %v", err)
		}

		result, err := Import(content, &ImportOptions{
			FormatHint: FormatClaudeDesktop,
			Now:        now,
		})
		if err != nil {
			t.Fatalf("Import() error = %v", err)
		}

		if result.Format != FormatClaudeDesktop {
			t.Errorf("Format = %v, want %v", result.Format, FormatClaudeDesktop)
		}
	})

	t.Run("skip_existing_servers", func(t *testing.T) {
		content, err := os.ReadFile("testdata/claude_desktop.json")
		if err != nil {
			t.Fatalf("failed to read test file: %v", err)
		}

		result, err := Import(content, &ImportOptions{
			ExistingServers: []string{"github"},
			Now:             now,
		})
		if err != nil {
			t.Fatalf("Import() error = %v", err)
		}

		if result.Summary.Imported != 2 {
			t.Errorf("Summary.Imported = %d, want 2", result.Summary.Imported)
		}
		if result.Summary.Skipped != 1 {
			t.Errorf("Summary.Skipped = %d, want 1", result.Summary.Skipped)
		}

		// Check skipped reason
		for _, s := range result.Skipped {
			if s.Name == "github" {
				if s.Reason != "already_exists" {
					t.Errorf("skipped reason = %s, want already_exists", s.Reason)
				}
				return
			}
		}
		t.Error("github should be in skipped list")
	})

	t.Run("filter_servers", func(t *testing.T) {
		content, err := os.ReadFile("testdata/claude_desktop.json")
		if err != nil {
			t.Fatalf("failed to read test file: %v", err)
		}

		result, err := Import(content, &ImportOptions{
			ServerNames: []string{"github"},
			Now:         now,
		})
		if err != nil {
			t.Fatalf("Import() error = %v", err)
		}

		if result.Summary.Imported != 1 {
			t.Errorf("Summary.Imported = %d, want 1", result.Summary.Imported)
		}
		if result.Summary.Skipped != 2 {
			t.Errorf("Summary.Skipped = %d, want 2 (filtered out)", result.Summary.Skipped)
		}

		if result.Imported[0].Server.Name != "github" {
			t.Errorf("imported server name = %s, want github", result.Imported[0].Server.Name)
		}
	})

	t.Run("filter_nonexistent_server", func(t *testing.T) {
		content, err := os.ReadFile("testdata/claude_desktop.json")
		if err != nil {
			t.Fatalf("failed to read test file: %v", err)
		}

		result, err := Import(content, &ImportOptions{
			ServerNames: []string{"nonexistent"},
			Now:         now,
		})
		if err != nil {
			t.Fatalf("Import() error = %v", err)
		}

		// Should have warning about nonexistent server
		hasWarning := false
		for _, w := range result.Warnings {
			if w == "requested server 'nonexistent' not found in config" {
				hasWarning = true
				break
			}
		}
		if !hasWarning {
			t.Error("should have warning about nonexistent server")
		}
	})

	t.Run("invalid_json", func(t *testing.T) {
		content, _ := os.ReadFile("testdata/invalid.json")
		_, err := Import(content, nil)
		if err == nil {
			t.Error("Import() should return error for invalid JSON")
		}
	})

	t.Run("empty_servers", func(t *testing.T) {
		content, _ := os.ReadFile("testdata/empty.json")
		_, err := Import(content, nil)
		if err == nil {
			t.Error("Import() should return error for empty servers")
		}
	})

	t.Run("default_options", func(t *testing.T) {
		content, err := os.ReadFile("testdata/claude_desktop.json")
		if err != nil {
			t.Fatalf("failed to read test file: %v", err)
		}

		result, err := Import(content, nil)
		if err != nil {
			t.Fatalf("Import() error = %v", err)
		}

		if result.Summary.Imported != 3 {
			t.Errorf("Summary.Imported = %d, want 3", result.Summary.Imported)
		}

		// Created time should be set
		for _, s := range result.Imported {
			if s.Server.Created.IsZero() {
				t.Errorf("server %s should have Created time set", s.Server.Name)
			}
		}
	})
}

func TestPreview(t *testing.T) {
	content, err := os.ReadFile("testdata/claude_desktop.json")
	if err != nil {
		t.Fatalf("failed to read test file: %v", err)
	}

	result, err := Preview(content, nil)
	if err != nil {
		t.Fatalf("Preview() error = %v", err)
	}

	if result.Summary.Imported != 3 {
		t.Errorf("Summary.Imported = %d, want 3", result.Summary.Imported)
	}
}

func TestGetAvailableServerNames(t *testing.T) {
	content, err := os.ReadFile("testdata/claude_desktop.json")
	if err != nil {
		t.Fatalf("failed to read test file: %v", err)
	}

	names, err := GetAvailableServerNames(content, FormatUnknown)
	if err != nil {
		t.Fatalf("GetAvailableServerNames() error = %v", err)
	}

	if len(names) != 3 {
		t.Errorf("got %d names, want 3", len(names))
	}

	// Check that expected names are present
	nameSet := make(map[string]bool)
	for _, n := range names {
		nameSet[n] = true
	}

	expected := []string{"github", "filesystem", "memory"}
	for _, e := range expected {
		if !nameSet[e] {
			t.Errorf("expected server %s not found", e)
		}
	}
}

func TestImport_SkipQuarantine(t *testing.T) {
	now := time.Date(2026, 1, 17, 12, 0, 0, 0, time.UTC)

	t.Run("default_quarantined", func(t *testing.T) {
		content, err := os.ReadFile("testdata/claude_desktop.json")
		if err != nil {
			t.Fatalf("failed to read test file: %v", err)
		}

		result, err := Import(content, &ImportOptions{Now: now})
		if err != nil {
			t.Fatalf("Import() error = %v", err)
		}

		for _, s := range result.Imported {
			if !s.Server.Quarantined {
				t.Errorf("server %s should be quarantined by default", s.Server.Name)
			}
		}
	})

	t.Run("skip_quarantine", func(t *testing.T) {
		content, err := os.ReadFile("testdata/claude_desktop.json")
		if err != nil {
			t.Fatalf("failed to read test file: %v", err)
		}

		result, err := Import(content, &ImportOptions{
			SkipQuarantine: true,
			Now:            now,
		})
		if err != nil {
			t.Fatalf("Import() error = %v", err)
		}

		if result.Summary.Imported == 0 {
			t.Fatal("expected at least one imported server")
		}

		for _, s := range result.Imported {
			if s.Server.Quarantined {
				t.Errorf("server %s should NOT be quarantined when SkipQuarantine=true", s.Server.Name)
			}
			// RC-UPG-001 follow-up: the stated value must persist as an
			// operator statement, or the boot gate re-holds the server after
			// a restart when its tools were never discovered.
			if !s.Server.QuarantineExplicitlySet() {
				t.Errorf("server %s: SkipQuarantine must be recorded as an explicit quarantine statement", s.Server.Name)
			}
		}
	})
}

func TestImport_DuplicateWithinSameImport(t *testing.T) {
	// Create a config with duplicate names that would result after sanitization
	content := []byte(`{
		"mcpServers": {
			"server-a": {
				"command": "cmd1"
			},
			"server-b": {
				"command": "cmd2"
			}
		}
	}`)

	result, err := Import(content, nil)
	if err != nil {
		t.Fatalf("Import() error = %v", err)
	}

	// Both should be imported since they have different names
	if result.Summary.Imported != 2 {
		t.Errorf("Summary.Imported = %d, want 2", result.Summary.Imported)
	}
}

// TestImport_PasteFallbackRequiresOptIn pins review round 4 F-E: a plain
// one-line, non-JSON/TOML input (a typo, or simply the wrong file) must
// return ErrUnknownFormat by default — DetectFormat's URL/command-line guess
// (FR-064) is only for the interactive Paste tab, which previews the guess
// before Add ever mutates anything. Every other import surface (CLI
// `upstream import`, a direct REST import call, canonical-path import)
// leaves AllowPasteFallback unset and must keep getting a clear error
// instead of silently adding a phantom stdio server.
func TestImport_PasteFallbackRequiresOptIn(t *testing.T) {
	content := []byte("hello world")

	if _, err := Import(content, nil); !errors.Is(err, ErrUnknownFormat) {
		t.Fatalf("Import() with AllowPasteFallback unset: error = %v, want ErrUnknownFormat", err)
	}
	if _, err := Import(content, &ImportOptions{AllowPasteFallback: false}); !errors.Is(err, ErrUnknownFormat) {
		t.Fatalf("Import() with AllowPasteFallback=false: error = %v, want ErrUnknownFormat", err)
	}

	result, err := Import(content, &ImportOptions{AllowPasteFallback: true, Preview: true})
	if err != nil {
		t.Fatalf("Import() with AllowPasteFallback=true: unexpected error = %v", err)
	}
	if result.Format != FormatCommand {
		t.Errorf("Format = %q, want %q", result.Format, FormatCommand)
	}
}

// TestImport_FilterMatchesSanitizedName reproduces the two-step preview -> import
// flow used by the Web UI for a server whose name needs sanitizing (a space).
// The preview surfaces the sanitized name ("Figma_Desktop"), so the actual
// import call carries that sanitized name in ServerNames. The filter must match
// it; previously it compared against the un-sanitized "Figma Desktop" and the
// server was silently dropped ("0 servers added").
func TestImport_FilterMatchesSanitizedName(t *testing.T) {
	now := time.Date(2026, 1, 17, 12, 0, 0, 0, time.UTC)
	content := []byte(`{
		"mcpServers": {
			"Figma Desktop": {
				"url": "http://127.0.0.1:3845/mcp"
			}
		}
	}`)

	// Step 1: preview (no filter) — this is what the UI shows as "Will import 1".
	preview, err := Import(content, &ImportOptions{Now: now})
	if err != nil {
		t.Fatalf("preview Import() error = %v", err)
	}
	if preview.Summary.Imported != 1 {
		t.Fatalf("preview Summary.Imported = %d, want 1", preview.Summary.Imported)
	}
	previewedName := preview.Imported[0].Server.Name
	if previewedName != "Figma_Desktop" {
		t.Fatalf("previewed server name = %q, want %q", previewedName, "Figma_Desktop")
	}

	// OriginalName must carry the raw source name (the httpapi rename map keys
	// off it), not the sanitized name.
	if got := preview.Imported[0].OriginalName; got != "Figma Desktop" {
		t.Errorf("preview OriginalName = %q, want %q", got, "Figma Desktop")
	}

	// Step 2a: Web UI path — filter by the sanitized name the UI selected.
	// Step 2b: CLI path — filter by the raw source name passed to `--server`.
	// Both must import the server.
	for _, tc := range []struct {
		name   string
		filter string
	}{
		{"webui_sanitized_name", previewedName}, // "Figma_Desktop"
		{"cli_raw_name", "Figma Desktop"},       // verbatim --server value
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := Import(content, &ImportOptions{
				ServerNames: []string{tc.filter},
				Now:         now,
			})
			if err != nil {
				t.Fatalf("Import() error = %v", err)
			}

			if result.Summary.Imported != 1 {
				t.Errorf("Summary.Imported = %d, want 1 (regression: server dropped despite filter match on %q)", result.Summary.Imported, tc.filter)
			}
			if result.Summary.Skipped != 0 {
				t.Errorf("Summary.Skipped = %d, want 0", result.Summary.Skipped)
			}
			// No spurious "requested server not found" warning.
			for _, w := range result.Warnings {
				if w == fmt.Sprintf("requested server '%s' not found in config", tc.filter) {
					t.Errorf("unexpected not-found warning for filter %q", tc.filter)
				}
			}
			if len(result.Imported) != 1 {
				t.Fatalf("len(Imported) = %d, want 1", len(result.Imported))
			}
			if result.Imported[0].Server.Name != "Figma_Desktop" {
				t.Errorf("imported server name = %q, want %q", result.Imported[0].Server.Name, "Figma_Desktop")
			}
			if result.Imported[0].OriginalName != "Figma Desktop" {
				t.Errorf("imported OriginalName = %q, want %q", result.Imported[0].OriginalName, "Figma Desktop")
			}
			if result.Imported[0].Server.URL != "http://127.0.0.1:3845/mcp" {
				t.Errorf("imported server URL = %q, want the Figma URL", result.Imported[0].Server.URL)
			}
		})
	}
}

// A file is detected as Claude Desktop or Claude Code by what its servers have
// in common, so a Cursor or Gemini CLI file can end up there. The server must
// not start in another directory because of that.
func TestImport_KeepsCwdOfAutoDetectedFile(t *testing.T) {
	dir := t.TempDir()
	quoted, err := json.Marshal(dir)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name       string
		content    string
		wantFormat ConfigFormat
		wantDir    string
	}{
		{
			name:       "stdio_only",
			content:    `{"mcpServers": {"local": {"command": "python", "args": ["-m", "my_mcp_server"], "cwd": ` + string(quoted) + `, "timeout": 15000}}}`,
			wantFormat: FormatClaudeDesktop,
			wantDir:    dir,
		},
		{
			name:       "next_to_http_server",
			content:    `{"mcpServers": {"local": {"command": "python", "cwd": ` + string(quoted) + `}, "remote": {"type": "http", "url": "https://example.com/mcp"}}}`,
			wantFormat: FormatClaudeCode,
			wantDir:    dir,
		},
		{
			name:       "cwd_of_another_type_does_not_fail_the_file",
			content:    `{"mcpServers": {"local": {"command": "python", "cwd": false}}}`,
			wantFormat: FormatClaudeDesktop,
			wantDir:    "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Import([]byte(tt.content), nil)
			if err != nil {
				t.Fatalf("Import() error = %v", err)
			}
			if result.Format != tt.wantFormat {
				t.Errorf("Format = %v, want %v", result.Format, tt.wantFormat)
			}
			for _, s := range result.Imported {
				if s.Server.Name != "local" {
					continue
				}
				if s.Server.WorkingDir != tt.wantDir {
					t.Errorf("WorkingDir = %q, want %q", s.Server.WorkingDir, tt.wantDir)
				}
				return
			}
			t.Fatalf("server local was not imported: %+v", result.Failed)
		})
	}
}

// A relative cwd means "relative to the project the file came from", which the
// importer does not know. Saved as is, it is resolved against whatever
// directory the core starts in, and a directory missing there fails the whole
// configuration at load. So it is left out, with a warning that names it.
func TestImport_LeavesOutARelativeCwd(t *testing.T) {
	tests := []struct {
		name    string
		content string
		hint    *ImportOptions
	}{
		{name: "auto_detected", content: `{"mcpServers": {"local": {"command": "python", "cwd": "./backend"}}}`},
		{name: "cursor", content: `{"mcpServers": {"local": {"command": "python", "cwd": "backend"}}}`, hint: &ImportOptions{FormatHint: FormatCursor}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Import([]byte(tt.content), tt.hint)
			if err != nil {
				t.Fatalf("Import() error = %v", err)
			}
			if len(result.Imported) != 1 {
				t.Fatalf("imported %d servers, want 1 (failed: %+v)", len(result.Imported), result.Failed)
			}
			s := result.Imported[0]
			if s.Server.WorkingDir != "" {
				t.Errorf("WorkingDir = %q, want it left out", s.Server.WorkingDir)
			}
			found := false
			for _, w := range s.Warnings {
				if strings.Contains(w, "backend") && strings.Contains(w, "working_dir") {
					found = true
				}
			}
			if !found {
				t.Errorf("no warning names the relative cwd: %v", s.Warnings)
			}
		})
	}
}

func TestImport_NonStringCwdIgnoredInCursorAndGemini(t *testing.T) {
	dir := t.TempDir()
	dirJSON, err := json.Marshal(dir)
	if err != nil {
		t.Fatalf("json.Marshal(%q): %v", dir, err)
	}
	content := []byte(fmt.Sprintf(`{"mcpServers": {
		"bad": {"command": "python", "cwd": 123},
		"good": {"command": "node", "cwd": %s}
	}}`, dirJSON))

	for _, format := range []ConfigFormat{FormatCursor, FormatGemini} {
		t.Run(string(format), func(t *testing.T) {
			result, err := Import(content, &ImportOptions{FormatHint: format})
			if err != nil {
				t.Fatalf("Import() error = %v", err)
			}
			if len(result.Imported) != 2 {
				t.Fatalf("imported %d servers, want 2 (failed: %+v)", len(result.Imported), result.Failed)
			}
			byName := map[string]*ImportedServer{}
			for _, s := range result.Imported {
				byName[s.Server.Name] = s
			}
			if got := byName["bad"].Server.WorkingDir; got != "" {
				t.Errorf("bad.WorkingDir = %q, want empty", got)
			}
			if got := byName["good"].Server.WorkingDir; got != dir {
				t.Errorf("good.WorkingDir = %q, want %q", got, dir)
			}
		})
	}
}

func TestImport_RejectsRegularFileAsCwd(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(filePath, []byte("hello"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	pathJSON, err := json.Marshal(filePath)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	content := []byte(fmt.Sprintf(`{"mcpServers": {"local": {"command": "python", "cwd": %s}}}`, pathJSON))

	result, err := Import(content, nil)
	if err != nil {
		t.Fatalf("Import() error = %v", err)
	}
	if len(result.Imported) != 0 {
		t.Fatalf("expected 0 imported servers, got %d", len(result.Imported))
	}
	if len(result.Failed) != 1 {
		t.Fatalf("expected 1 failed server, got %d", len(result.Failed))
	}
	if !strings.Contains(result.Failed[0].Details, "not a directory") {
		t.Errorf("Failed[0].Details = %q, want mention of not a directory", result.Failed[0].Details)
	}
}
