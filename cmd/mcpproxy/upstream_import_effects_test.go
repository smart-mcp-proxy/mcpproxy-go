package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cliclient"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/configimport"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func importScratch(t *testing.T, source string) (string, string) {
	t.Helper()
	home := sandboxHome(t)
	configPath := filepath.Join(home, "config.json")
	require.NoError(t, os.WriteFile(configPath, []byte(`{"listen":"127.0.0.1:19998","mcpServers":[]}`), 0600))
	sourcePath := filepath.Join(home, "source.json")
	require.NoError(t, os.WriteFile(sourcePath, []byte(source), 0600))
	oldConfig, oldLocal := configFile, upstreamConfigPath
	oldDry, oldFormat, oldServer, oldNoQuarantine := upstreamImportDryRun, upstreamImportFormat, upstreamImportServer, upstreamImportNoQuarantine
	t.Cleanup(func() {
		configFile, upstreamConfigPath = oldConfig, oldLocal
		upstreamImportDryRun, upstreamImportFormat, upstreamImportServer, upstreamImportNoQuarantine = oldDry, oldFormat, oldServer, oldNoQuarantine
	})
	configFile, upstreamConfigPath = configPath, ""
	upstreamImportDryRun, upstreamImportFormat, upstreamImportServer, upstreamImportNoQuarantine = false, "", "", false
	return configPath, sourcePath
}

func captureImport(t *testing.T, sourcePath string) ([]byte, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err)
	os.Stdout = w
	defer func() { os.Stdout = old; _ = r.Close() }()
	runErr := runUpstreamImport(nil, []string{sourcePath})
	require.NoError(t, w.Close())
	out, err := io.ReadAll(r)
	require.NoError(t, err)
	return out, runErr
}

func TestUpstreamImportJSONAppliesBeforeReportingSuccess(t *testing.T) {
	setOutputGlobals(t, "json", false)
	configPath, sourcePath := importScratch(t, `{"mcpServers":{"new-one":{"command":"echo","args":["hello"]}}}`)
	out, err := captureImport(t, sourcePath)
	require.NoError(t, err)
	var payload map[string]any
	require.NoError(t, json.Unmarshal(out, &payload))
	cfg, err := config.LoadFromFile(configPath)
	require.NoError(t, err)
	require.Len(t, cfg.Servers, 1, "JSON success must persist its imported server")
	require.Equal(t, "new-one", cfg.Servers[0].Name)
	require.Equal(t, map[string]any{"total": float64(1), "imported": float64(1), "planned": float64(1), "applied": float64(1), "skipped": float64(0), "failed": float64(0)}, payload["summary"])
	require.Equal(t, false, payload["dry_run"])
}

func TestUpstreamImportTableAndYAMLApply(t *testing.T) {
	for _, format := range []string{"table", "yaml"} {
		t.Run(format, func(t *testing.T) {
			setOutputGlobals(t, format, false)
			configPath, sourcePath := importScratch(t, `{"mcpServers":{"new-one":{"command":"echo"}}}`)
			out, err := captureImport(t, sourcePath)
			require.NoError(t, err)
			cfg, err := config.LoadFromFile(configPath)
			require.NoError(t, err)
			require.Len(t, cfg.Servers, 1)
			if format == "yaml" {
				var payload struct {
					DryRun  bool                                   `yaml:"dry_run"`
					Summary struct{ Planned, Applied, Failed int } `yaml:"summary"`
				}
				require.NoError(t, yaml.Unmarshal(out, &payload))
				require.False(t, payload.DryRun)
				require.Equal(t, 1, payload.Summary.Planned)
				require.Equal(t, 1, payload.Summary.Applied)
			} else {
				require.Contains(t, string(out), "Applied:            1")
			}
		})
	}
}

func TestUpstreamImportDryRunAndDuplicateCounts(t *testing.T) {
	setOutputGlobals(t, "json", false)
	configPath, sourcePath := importScratch(t, `{"mcpServers":{"new-one":{"command":"echo"}}}`)
	upstreamImportDryRun = true
	out, err := captureImport(t, sourcePath)
	require.NoError(t, err)
	var payload struct {
		DryRun  bool                                              `json:"dry_run"`
		Summary struct{ Planned, Applied, Imported, Skipped int } `json:"summary"`
	}
	require.NoError(t, json.Unmarshal(out, &payload))
	require.True(t, payload.DryRun)
	require.Equal(t, 1, payload.Summary.Planned)
	require.Zero(t, payload.Summary.Applied)
	// The legacy imported count continues to mean preview candidates in dry-run.
	require.Equal(t, 1, payload.Summary.Imported)
	cfg, err := config.LoadFromFile(configPath)
	require.NoError(t, err)
	require.Empty(t, cfg.Servers)

	upstreamImportDryRun = false
	_, err = captureImport(t, sourcePath)
	require.NoError(t, err)
	out, err = captureImport(t, sourcePath)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(out, &payload))
	require.Zero(t, payload.Summary.Planned)
	require.Zero(t, payload.Summary.Applied)
	require.Equal(t, 1, payload.Summary.Skipped)
	cfg, err = config.LoadFromFile(configPath)
	require.NoError(t, err)
	require.Len(t, cfg.Servers, 1)
}

func TestUpstreamImportDaemonPartialFailureReportsAppliedAndFailed(t *testing.T) {
	setOutputGlobals(t, "json", false)
	_, sourcePath := importScratch(t, `{"mcpServers":{"good":{"command":"echo"},"bad":{"command":"echo"}}}`)
	var added []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/status":
			_, _ = w.Write([]byte(`{"success":true,"data":{"status":"running"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/servers":
			var req struct {
				Name string `json:"name"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			added = append(added, req.Name)
			if req.Name == "bad" {
				w.WriteHeader(http.StatusConflict)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"success":true,"data":{"name":"good"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	t.Setenv("MCPPROXY_TRAY_ENDPOINT", server.URL)
	t.Setenv("MCPPROXY_API_KEY", "scratch-key")
	upstreamImportDryRun = true
	preview, err := captureImport(t, sourcePath)
	require.NoError(t, err)
	require.Empty(t, added, "dry-run may probe the daemon but must not add servers")
	var previewPayload struct {
		DryRun  bool                           `json:"dry_run"`
		Summary struct{ Planned, Applied int } `json:"summary"`
	}
	require.NoError(t, json.Unmarshal(preview, &previewPayload))
	require.True(t, previewPayload.DryRun)
	require.Equal(t, 2, previewPayload.Summary.Planned)
	require.Zero(t, previewPayload.Summary.Applied)
	upstreamImportDryRun = false
	out, err := captureImport(t, sourcePath)
	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to import 1 of 2")
	var payload struct {
		Summary  struct{ Planned, Applied, Imported, Failed int } `json:"summary"`
		Imported []struct {
			Name string `json:"name"`
		} `json:"imported"`
		Failed []struct{ Name, Error string } `json:"failed"`
	}
	require.NoError(t, json.Unmarshal(out, &payload))
	require.Equal(t, 2, payload.Summary.Planned)
	require.Equal(t, 1, payload.Summary.Applied)
	require.Equal(t, 1, payload.Summary.Imported)
	require.Equal(t, 1, payload.Summary.Failed)
	require.Equal(t, "good", payload.Imported[0].Name)
	require.Equal(t, "bad", payload.Failed[0].Name)
	require.ElementsMatch(t, []string{"good", "bad"}, added)

	setOutputGlobals(t, "table", false)
	table, tableErr := captureImport(t, sourcePath)
	require.Error(t, tableErr)
	require.Contains(t, string(table), "Applied:            1")
	require.Contains(t, string(table), "Failed:             1")
	require.Contains(t, string(table), "Failed servers:")
	require.Contains(t, string(table), "bad:")
	require.Contains(t, string(table), "New servers are quarantined by default")
}

func TestUpstreamImportParseFailureRetainsSuccessfulWrites(t *testing.T) {
	setOutputGlobals(t, "json", false)
	configPath, sourcePath := importScratch(t, `{"mcpServers":{"broken":{"url":"https://example.invalid/mcp"},"good":{"command":"echo"}}}`)
	upstreamImportFormat = "claude-desktop"
	out, err := captureImport(t, sourcePath)
	require.Error(t, err)
	var payload struct {
		Summary struct{ Planned, Applied, Failed int } `json:"summary"`
		Failed  []struct{ Name, Error string }         `json:"failed"`
	}
	require.NoError(t, json.Unmarshal(out, &payload))
	require.Equal(t, 1, payload.Summary.Planned)
	require.Equal(t, 1, payload.Summary.Applied)
	require.Equal(t, 1, payload.Summary.Failed)
	require.Equal(t, "broken", payload.Failed[0].Name)
	cfg, loadErr := config.LoadFromFile(configPath)
	require.NoError(t, loadErr)
	require.Len(t, cfg.Servers, 1)
	require.Equal(t, "good", cfg.Servers[0].Name)
}

func TestUpstreamImportDryRunInvalidSourceReportsValidationOnly(t *testing.T) {
	setOutputGlobals(t, "json", false)
	configPath, sourcePath := importScratch(t, `{"mcpServers":{"broken":{"url":"https://example.invalid/mcp"},"good":{"command":"echo"}}}`)
	upstreamImportFormat = "claude-desktop"
	upstreamImportDryRun = true
	out, err := captureImport(t, sourcePath)
	require.Error(t, err)
	require.Contains(t, err.Error(), "validation failed for 1 of 2 source servers; no changes made")
	var payload struct {
		DryRun  bool                                   `json:"dry_run"`
		Summary struct{ Planned, Applied, Failed int } `json:"summary"`
	}
	require.NoError(t, json.Unmarshal(out, &payload))
	require.True(t, payload.DryRun)
	require.Equal(t, 1, payload.Summary.Planned)
	require.Zero(t, payload.Summary.Applied)
	require.Equal(t, 1, payload.Summary.Failed)
	cfg, loadErr := config.LoadFromFile(configPath)
	require.NoError(t, loadErr)
	require.Empty(t, cfg.Servers)
}

func TestUpstreamImportConfigSaveFailureRendersZeroApplied(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permission bits are not enforced here")
	}
	setOutputGlobals(t, "json", false)
	configPath, sourcePath := importScratch(t, `{"mcpServers":{"first":{"command":"echo"},"second":{"command":"echo"}}}`)
	blockedDir := filepath.Join(filepath.Dir(configPath), "blocked")
	require.NoError(t, os.Mkdir(blockedDir, 0700))
	blockedPath := filepath.Join(blockedDir, "config.json")
	contents, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(blockedPath, contents, 0600))
	configFile = blockedPath
	require.NoError(t, os.Chmod(blockedDir, 0500))
	t.Cleanup(func() { _ = os.Chmod(blockedDir, 0700) })
	out, runErr := captureImport(t, sourcePath)
	require.Error(t, runErr)
	require.Contains(t, runErr.Error(), "failed to save config")
	var payload struct {
		Summary struct{ Planned, Applied, Failed int } `json:"summary"`
		Failed  []struct{ Name, Error string }         `json:"failed"`
	}
	require.NoError(t, json.Unmarshal(out, &payload))
	require.Equal(t, 2, payload.Summary.Planned)
	require.Zero(t, payload.Summary.Applied)
	require.Equal(t, 2, payload.Summary.Failed)
	require.ElementsMatch(t, []string{"first", "second"}, []string{payload.Failed[0].Name, payload.Failed[1].Name})
	for _, item := range payload.Failed {
		require.Equal(t, "apply_failed", item.Error)
	}
	stored, readErr := os.ReadFile(blockedPath)
	require.NoError(t, readErr)
	require.Equal(t, contents, stored)
}

func TestApplyImportedServersConfigModeFailureReportsNoWrites(t *testing.T) {
	home := sandboxHome(t)
	parent := filepath.Join(home, "parent-file")
	require.NoError(t, os.WriteFile(parent, []byte("sentinel"), 0600))
	oldConfig, oldLocal := configFile, upstreamConfigPath
	t.Cleanup(func() { configFile, upstreamConfigPath = oldConfig, oldLocal })
	configFile, upstreamConfigPath = filepath.Join(parent, "config.json"), ""
	items := []*configimport.ImportedServer{{Server: &config.ServerConfig{Name: "first", Command: "echo"}}, {Server: &config.ServerConfig{Name: "second", Command: "echo"}}}
	cfg := &config.Config{DataDir: home}
	applied, failed, err := applyImportedServers(items, cfg)
	require.Error(t, err)
	require.Empty(t, applied)
	require.Len(t, failed, 2)
	require.Equal(t, "first", failed[0].Name)
	require.Equal(t, "second", failed[1].Name)
	contents, readErr := os.ReadFile(parent)
	require.NoError(t, readErr)
	require.Equal(t, "sentinel", string(contents))
}

func TestApplyImportedServersDaemonModeCarriesOauth(t *testing.T) {
	var gotOAuth *config.OAuthConfig
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req cliclient.AddServerRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		gotOAuth = req.OAuth
		_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
	}))
	defer server.Close()
	client := cliclient.NewClientWithAPIKey(server.URL, "scratch-key", nil)
	oauth := &config.OAuthConfig{
		ClientID:              "example-client",
		Scopes:                []string{"example-scope"},
		AuthServerMetadataURL: "https://auth.example.com/.well-known/oauth-authorization-server",
	}
	items := []*configimport.ImportedServer{{Server: &config.ServerConfig{Name: "example", Protocol: "http", URL: "https://example.com/mcp", OAuth: oauth}}}
	applied, failed, err := applyImportedServersDaemonMode(context.Background(), client, items)
	require.NoError(t, err)
	require.Empty(t, failed)
	require.Len(t, applied, 1)
	require.NotNil(t, gotOAuth)
	require.Equal(t, "example-client", gotOAuth.ClientID)
	require.Equal(t, []string{"example-scope"}, gotOAuth.Scopes)
	require.Equal(t, "https://auth.example.com/.well-known/oauth-authorization-server", gotOAuth.AuthServerMetadataURL)
}

// The whole reason #1972 carried oauth on this path: a Claude Code import
// against a running daemon must reach REST with the mapped block, not print
// "OAuth credentials imported" while the daemon drops it.
func TestUpstreamImportDaemonModeCarriesClaudeCodeOauth(t *testing.T) {
	var gotOAuth *config.OAuthConfig
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req cliclient.AddServerRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		gotOAuth = req.OAuth
		_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
	}))
	defer server.Close()

	content := []byte(`{
		"mcpServers": {
			"figma": {
				"type": "http",
				"url": "https://mcp.figma.com/mcp",
				"oauth": {
					"clientId": "6a0c2f8e-9c1d-4a5a-bd3d-0a4b9a2b1c44",
					"scopes": "profile email",
					"callbackPort": 54545,
					"authServerMetadataUrl": "https://auth.figma.com/.well-known/oauth-authorization-server"
				}
			}
		}
	}`)
	result, err := configimport.Import(content, &configimport.ImportOptions{})
	require.NoError(t, err)
	require.Len(t, result.Failed, 0)
	require.Len(t, result.Imported, 1)
	require.False(t, result.Imported[0].Server.OAuth == nil, "the import must map the oauth block onto the server")

	client := cliclient.NewClientWithAPIKey(server.URL, "scratch-key", nil)
	applied, failed, err := applyImportedServersDaemonMode(context.Background(), client, result.Imported)
	require.NoError(t, err)
	require.Empty(t, failed)
	require.Len(t, applied, 1)

	require.NotNil(t, gotOAuth, "the daemon request must carry the oauth block")
	require.Equal(t, "6a0c2f8e-9c1d-4a5a-bd3d-0a4b9a2b1c44", gotOAuth.ClientID)
	require.Equal(t, []string{"profile", "email"}, gotOAuth.Scopes, "Claude Code scopes are space-separated and must arrive split")
	require.Equal(t, "https://auth.figma.com/.well-known/oauth-authorization-server", gotOAuth.AuthServerMetadataURL)
	require.Empty(t, gotOAuth.RedirectURI, "callbackPort has no mcpproxy equivalent, so nothing pins the callback URL")
	require.Contains(t, strings.Join(result.Imported[0].Warnings, "\n"), "oauth.callbackPort 54545")
}

func TestApplyImportedServersDaemonModeContinuesAfterFailure(t *testing.T) {
	var added []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		added = append(added, req.Name)
		if req.Name == "bad" {
			w.WriteHeader(http.StatusConflict)
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
	}))
	defer server.Close()
	client := cliclient.NewClientWithAPIKey(server.URL, "scratch-key", nil)
	items := []*configimport.ImportedServer{{Server: &config.ServerConfig{Name: "bad"}}, {Server: &config.ServerConfig{Name: "good"}}}
	applied, failed, err := applyImportedServersDaemonMode(context.Background(), client, items)
	require.Error(t, err)
	require.Equal(t, []string{"bad", "good"}, added)
	require.Len(t, applied, 1)
	require.Equal(t, "good", applied[0].Server.Name)
	require.Len(t, failed, 1)
	require.Equal(t, "bad", failed[0].Name)
	require.True(t, strings.Contains(failed[0].Details, "already exists"))
}

// GH #2060: a pack in mcpproxy's own shape keeps its oauth block, as written,
// in both standalone and daemon mode.
const nativeImportPack = `{"mcpServers":{
	"local": {"command":"echo","args":["hi"]},
	"ha": {
		"url":"https://ha.example.com/api/mcp",
		"oauth":{"client_id":"http://127.0.0.1:8765/","client_secret":"pack-secret","redirect_uri":"http://127.0.0.1:8765/oauth/callback","scopes":["read","write"]}
	}
}}`

func requireNativePackOAuth(t *testing.T, got *config.OAuthConfig) {
	t.Helper()
	require.NotNil(t, got, "the oauth block must be stored")
	require.Equal(t, &config.OAuthConfig{
		ClientID:     "http://127.0.0.1:8765/",
		ClientSecret: "pack-secret",
		RedirectURI:  "http://127.0.0.1:8765/oauth/callback",
		Scopes:       []string{"read", "write"},
	}, got)
}

func TestUpstreamImportNativeFormatStandaloneKeepsOauth(t *testing.T) {
	setOutputGlobals(t, "json", false)
	configPath, sourcePath := importScratch(t, nativeImportPack)
	_, err := captureImport(t, sourcePath)
	require.NoError(t, err)
	cfg, err := config.LoadFromFile(configPath)
	require.NoError(t, err)
	require.Len(t, cfg.Servers, 2)
	for _, s := range cfg.Servers {
		if s.Name == "local" {
			require.Nil(t, s.OAuth)
		} else {
			require.Equal(t, "ha", s.Name)
			requireNativePackOAuth(t, s.OAuth)
		}
	}
}

func TestUpstreamImportNativeFormatDaemonModeKeepsOauth(t *testing.T) {
	got := map[string]*config.OAuthConfig{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req cliclient.AddServerRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		got[req.Name] = req.OAuth
		_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
	}))
	defer server.Close()

	result, err := configimport.Import([]byte(nativeImportPack), &configimport.ImportOptions{})
	require.NoError(t, err)
	require.Equal(t, configimport.FormatMCPProxy, result.Format)
	client := cliclient.NewClientWithAPIKey(server.URL, "scratch-key", nil)
	applied, failed, err := applyImportedServersDaemonMode(context.Background(), client, result.Imported)
	require.NoError(t, err)
	require.Empty(t, failed)
	require.Len(t, applied, 2)
	require.Contains(t, got, "local")
	require.Nil(t, got["local"])
	requireNativePackOAuth(t, got["ha"])
}

// The daemon turns on a server whose add request does not say it is off.
func TestUpstreamImportDaemonKeepsServerOff(t *testing.T) {
	got := map[string]any{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		got[req["name"].(string)] = req["enabled"]
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"data":{}}`))
	}))
	defer server.Close()

	result, err := configimport.Import([]byte(`{"mcpServers":{"off":{"command":"echo","disabled":true},"on":{"command":"echo"}}}`), nil)
	require.NoError(t, err)
	client := cliclient.NewClient(server.URL, nil)
	applied, failed, err := applyImportedServersDaemonMode(context.Background(), client, result.Imported)
	require.NoError(t, err)
	require.Empty(t, failed)
	require.Len(t, applied, 2)
	require.Equal(t, map[string]any{"off": false, "on": true}, got)
}
