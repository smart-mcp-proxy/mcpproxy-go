package configimport

import (
	"strings"
	"testing"
	"time"
)

func TestMapToServerConfig(t *testing.T) {
	now := time.Date(2026, 1, 17, 12, 0, 0, 0, time.UTC)

	t.Run("basic_stdio_server", func(t *testing.T) {
		parsed := &ParsedServer{
			Name:         "github",
			SourceFormat: FormatClaudeDesktop,
			Fields: map[string]interface{}{
				"command":  "uvx",
				"args":     []string{"mcp-server-github"},
				"env":      map[string]string{"GITHUB_TOKEN": "token"},
				"protocol": "stdio",
			},
		}

		server, skipped, warnings := MapToServerConfig(parsed, now)

		if server.Name != "github" {
			t.Errorf("Name = %s, want github", server.Name)
		}
		if server.Command != "uvx" {
			t.Errorf("Command = %s, want uvx", server.Command)
		}
		if len(server.Args) != 1 || server.Args[0] != "mcp-server-github" {
			t.Errorf("Args = %v, want [mcp-server-github]", server.Args)
		}
		if server.Protocol != "stdio" {
			t.Errorf("Protocol = %s, want stdio", server.Protocol)
		}
		if !server.Quarantined {
			t.Error("server should be quarantined by default")
		}
		if !server.Enabled {
			t.Error("server should be enabled by default")
		}
		if server.Created != now {
			t.Errorf("Created = %v, want %v", server.Created, now)
		}
		if len(skipped) != 0 {
			t.Errorf("skipped = %v, want empty", skipped)
		}
		if len(warnings) != 0 {
			t.Errorf("warnings = %v, want empty", warnings)
		}
	})

	t.Run("http_server_with_headers", func(t *testing.T) {
		parsed := &ParsedServer{
			Name:         "api-server",
			SourceFormat: FormatClaudeCode,
			Fields: map[string]interface{}{
				"url":      "http://localhost:8080/mcp",
				"headers":  map[string]string{"Authorization": "Bearer token"},
				"protocol": "http",
			},
		}

		server, _, _ := MapToServerConfig(parsed, now)

		if server.URL != "http://localhost:8080/mcp" {
			t.Errorf("URL = %s, want http://localhost:8080/mcp", server.URL)
		}
		if server.Headers["Authorization"] != "Bearer token" {
			t.Errorf("Headers[Authorization] = %s, want Bearer token", server.Headers["Authorization"])
		}
		if server.Protocol != "http" {
			t.Errorf("Protocol = %s, want http", server.Protocol)
		}
	})

	t.Run("server_with_cwd", func(t *testing.T) {
		// An absolute path of this platform: "/home/..." is not absolute on Windows.
		dir := t.TempDir()
		parsed := &ParsedServer{
			Name:         "local",
			SourceFormat: FormatCursor,
			Fields: map[string]interface{}{
				"command":  "python",
				"args":     []string{"-m", "server"},
				"cwd":      dir,
				"protocol": "stdio",
			},
		}

		server, _, _ := MapToServerConfig(parsed, now)

		if server.WorkingDir != dir {
			t.Errorf("WorkingDir = %s, want %s", server.WorkingDir, dir)
		}
	})

	t.Run("disabled_server", func(t *testing.T) {
		parsed := &ParsedServer{
			Name:         "disabled",
			SourceFormat: FormatCodex,
			Fields: map[string]interface{}{
				"command":  "node",
				"args":     []string{"server.js"},
				"protocol": "stdio",
				"enabled":  false,
			},
		}

		server, _, _ := MapToServerConfig(parsed, now)

		if server.Enabled {
			t.Error("server should be disabled")
		}
	})

	t.Run("cursor_oauth", func(t *testing.T) {
		parsed := &ParsedServer{
			Name:         "oauth-server",
			SourceFormat: FormatCursor,
			Fields: map[string]interface{}{
				"url":      "http://localhost:8080",
				"protocol": "sse",
				"auth": &CursorAuthConfig{
					ClientID:     "client-id",
					ClientSecret: "client-secret",
					Scopes:       []string{"read", "write"},
				},
			},
		}

		server, _, warnings := MapToServerConfig(parsed, now)

		if server.OAuth == nil {
			t.Fatal("OAuth should be set")
		}
		if server.OAuth.ClientID != "client-id" {
			t.Errorf("OAuth.ClientID = %s, want client-id", server.OAuth.ClientID)
		}
		if len(server.OAuth.Scopes) != 2 {
			t.Errorf("OAuth.Scopes length = %d, want 2", len(server.OAuth.Scopes))
		}

		// Should have OAuth warning
		hasOAuthWarning := false
		for _, w := range warnings {
			if w == "OAuth credentials imported; you may need to reconfigure" {
				hasOAuthWarning = true
				break
			}
		}
		if !hasOAuthWarning {
			t.Error("should have OAuth warning")
		}
	})

	t.Run("gemini_oauth", func(t *testing.T) {
		parsed := &ParsedServer{
			Name:         "oauth-server",
			SourceFormat: FormatGemini,
			Fields: map[string]interface{}{
				"url":      "http://localhost:8080",
				"protocol": "http",
				"oauth": &GeminiOAuth{
					Enabled:      true,
					ClientID:     "gemini-client",
					ClientSecret: "gemini-secret",
					Scopes:       []string{"scope1"},
					RedirectURI:  "http://192.168.1.5:3000/callback",
				},
			},
		}

		server, _, warnings := MapToServerConfig(parsed, now)

		if server.OAuth == nil {
			t.Fatal("OAuth should be set")
		}
		if server.OAuth.ClientID != "gemini-client" {
			t.Errorf("OAuth.ClientID = %s, want gemini-client", server.OAuth.ClientID)
		}
		// A non-loopback host is genuinely unusable (issue #1304 only lifted the
		// path restriction; host/port/scheme rules still apply). Since
		// oauth.redirect_uri became load-bearing it PINS the callback URL, so
		// copying such a value verbatim turns an importable server into a
		// permanent connect failure ("must use a loopback host"). Drop it and let
		// mcpproxy allocate its own callback URL instead.
		if server.OAuth.RedirectURI != "" {
			t.Errorf("OAuth.RedirectURI = %s, want it dropped as unusable", server.OAuth.RedirectURI)
		}
		var warned bool
		for _, w := range warnings {
			if strings.Contains(w, "redirect_uri") && strings.Contains(w, "dropped") {
				warned = true
			}
		}
		if !warned {
			t.Errorf("dropping redirect_uri must be warned about, got %v", warnings)
		}
	})

	t.Run("claude_code_oauth", func(t *testing.T) {
		parsed := &ParsedServer{
			Name:         "oauth-server",
			SourceFormat: FormatClaudeCode,
			Fields: map[string]interface{}{
				"url":      "https://example.com/mcp",
				"protocol": "http",
				"oauth": &ClaudeCodeOAuthConfig{
					ClientID:              "claude-client",
					Scopes:                "read write",
					CallbackPort:          8080,
					AuthServerMetadataURL: "https://auth.example.com/.well-known/oauth-authorization-server",
				},
			},
		}

		server, _, warnings := MapToServerConfig(parsed, now)

		if server.OAuth == nil {
			t.Fatal("OAuth should be set")
		}
		if server.OAuth.ClientID != "claude-client" {
			t.Errorf("OAuth.ClientID = %s, want claude-client", server.OAuth.ClientID)
		}
		// Claude Code writes scopes as a space-separated string; mcpproxy wants []string.
		if len(server.OAuth.Scopes) != 2 || server.OAuth.Scopes[0] != "read" || server.OAuth.Scopes[1] != "write" {
			t.Errorf("OAuth.Scopes = %v, want [read write]", server.OAuth.Scopes)
		}
		if server.OAuth.AuthServerMetadataURL != "https://auth.example.com/.well-known/oauth-authorization-server" {
			t.Errorf("OAuth.AuthServerMetadataURL = %s", server.OAuth.AuthServerMetadataURL)
		}
		// callbackPort has no mcpproxy equivalent: mcpproxy pins redirects with
		// redirect_uri (full URL), and half a pin would fail validation.
		var portWarned bool
		for _, w := range warnings {
			if strings.Contains(w, "callbackPort") && strings.Contains(w, "dropped") {
				portWarned = true
			}
		}
		if !portWarned {
			t.Errorf("dropping callbackPort must be warned about, got %v", warnings)
		}
		if !strings.Contains(strings.Join(warnings, "\n"), "oauth.client_secret") {
			t.Errorf("the missing client secret must be warned about, got %v", warnings)
		}
	})

	t.Run("claude_code_oauth_callback_port_only", func(t *testing.T) {
		parsed := &ParsedServer{
			Name:         "oauth-server",
			SourceFormat: FormatClaudeCode,
			Fields: map[string]interface{}{
				"url":      "https://example.com/mcp",
				"protocol": "http",
				"oauth":    &ClaudeCodeOAuthConfig{CallbackPort: 8080},
			},
		}

		server, _, warnings := MapToServerConfig(parsed, now)

		if server.OAuth != nil {
			t.Errorf("OAuth = %+v, want nil", server.OAuth)
		}
		if len(warnings) != 1 || !strings.Contains(warnings[0], "callbackPort 8080") {
			t.Errorf("warnings = %v, want only the dropped callbackPort", warnings)
		}
	})

	t.Run("claude_code_oauth_invalid_metadata_url_dropped", func(t *testing.T) {
		for _, bad := range []string{"http://auth.example.com/meta", "https://user:hunter2@auth.example.com/meta", "https://auth.example.com/meta?token=hunter2"} {
			parsed := &ParsedServer{
				Name:         "oauth-server",
				SourceFormat: FormatClaudeCode,
				Fields: map[string]interface{}{
					"url":      "https://example.com/mcp",
					"protocol": "http",
					"oauth":    &ClaudeCodeOAuthConfig{ClientID: "claude-client", AuthServerMetadataURL: bad},
				},
			}

			server, _, warnings := MapToServerConfig(parsed, now)

			if server.OAuth == nil || server.OAuth.ClientID != "claude-client" || server.OAuth.AuthServerMetadataURL != "" {
				t.Errorf("%s: OAuth = %+v, want client id without metadata URL", bad, server.OAuth)
			}
			joined := strings.Join(warnings, "\n")
			if !strings.Contains(joined, "authServerMetadataUrl") {
				t.Errorf("%s: no warning about the dropped URL: %v", bad, warnings)
			}
			if strings.Contains(joined, "hunter2") {
				t.Errorf("%s: warning echoes the URL: %v", bad, warnings)
			}
		}
	})

	t.Run("claude_code_oauth_without_client_id", func(t *testing.T) {
		parsed := &ParsedServer{
			Name:         "oauth-server",
			SourceFormat: FormatClaudeCode,
			Fields: map[string]interface{}{
				"url":      "https://example.com/mcp",
				"protocol": "http",
				"oauth": &ClaudeCodeOAuthConfig{
					AuthServerMetadataURL: "https://auth.example.com/.well-known/oauth-authorization-server",
				},
			},
		}

		server, _, _ := MapToServerConfig(parsed, now)

		if server.OAuth == nil {
			t.Fatal("OAuth should be set even without a client_id; mcpproxy falls back to DCR or public-client PKCE")
		}
		if server.OAuth.ClientID != "" {
			t.Errorf("OAuth.ClientID = %s, want empty", server.OAuth.ClientID)
		}
	})

	t.Run("gemini_oauth_usable_redirect_uri_preserved", func(t *testing.T) {
		parsed := &ParsedServer{
			Name:         "oauth-server",
			SourceFormat: FormatGemini,
			Fields: map[string]interface{}{
				"url":      "http://localhost:8080",
				"protocol": "http",
				"oauth": &GeminiOAuth{
					Enabled:     true,
					ClientID:    "gemini-client",
					RedirectURI: "http://127.0.0.1:54108/oauth/callback",
				},
			},
		}

		server, _, _ := MapToServerConfig(parsed, now)
		if server.OAuth == nil {
			t.Fatal("OAuth should be set")
		}
		// A value mcpproxy CAN honor is a deliberate pin and must survive import.
		if server.OAuth.RedirectURI != "http://127.0.0.1:54108/oauth/callback" {
			t.Errorf("OAuth.RedirectURI = %s, want it preserved", server.OAuth.RedirectURI)
		}
	})

	// TestGeminiOAuth_CustomCallbackPathPreserved covers issue #1304 directly:
	// Gemini CLI's real-world redirect_uri (http://localhost:7777/oauth2callback)
	// uses a callback path mcpproxy did not used to allow. It is a loopback host
	// with an explicit port, so it is now a usable pin and must survive import
	// instead of being dropped.
	t.Run("gemini_oauth_custom_callback_path_preserved", func(t *testing.T) {
		parsed := &ParsedServer{
			Name:         "oauth-server",
			SourceFormat: FormatGemini,
			Fields: map[string]interface{}{
				"url":      "http://localhost:8080",
				"protocol": "http",
				"oauth": &GeminiOAuth{
					Enabled:     true,
					ClientID:    "gemini-client",
					RedirectURI: "http://localhost:7777/oauth2callback",
				},
			},
		}

		server, _, warnings := MapToServerConfig(parsed, now)
		if server.OAuth == nil {
			t.Fatal("OAuth should be set")
		}
		if server.OAuth.RedirectURI != "http://localhost:7777/oauth2callback" {
			t.Errorf("OAuth.RedirectURI = %s, want it preserved", server.OAuth.RedirectURI)
		}
		for _, w := range warnings {
			if strings.Contains(w, "redirect_uri") && strings.Contains(w, "dropped") {
				t.Errorf("a usable custom-path pin must not be reported as dropped, got %v", warnings)
			}
		}
	})

	t.Run("skipped_fields", func(t *testing.T) {
		parsed := &ParsedServer{
			Name:         "test",
			SourceFormat: FormatCursor,
			Fields: map[string]interface{}{
				"command":  "node",
				"args":     []string{"server.js"},
				"protocol": "stdio",
				"envFile":  ".env",
			},
		}

		_, skipped, _ := MapToServerConfig(parsed, now)

		hasEnvFile := false
		for _, s := range skipped {
			if s == "envFile" {
				hasEnvFile = true
				break
			}
		}
		if !hasEnvFile {
			t.Error("envFile should be in skipped list")
		}
	})

	t.Run("propagate_warnings", func(t *testing.T) {
		parsed := &ParsedServer{
			Name:         "test",
			SourceFormat: FormatCodex,
			Fields: map[string]interface{}{
				"command":  "node",
				"protocol": "stdio",
			},
			Warnings: []string{"existing warning"},
		}

		_, _, warnings := MapToServerConfig(parsed, now)

		hasWarning := false
		for _, w := range warnings {
			if w == "existing warning" {
				hasWarning = true
				break
			}
		}
		if !hasWarning {
			t.Error("should propagate existing warnings")
		}
	})
}
