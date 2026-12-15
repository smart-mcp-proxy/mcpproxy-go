//go:build e2e

package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// Spec 149 T032 (FR-064, SC-006): a data directory migrated by this version,
// run by the last release before it, is never wider. The older binary is
// named by MCPPROXY_DOWNGRADE_BINARY (an installed release, e.g.
// /Applications/mcpproxy.app/Contents/Resources/bin/mcpproxy); without it the
// test is skipped. It runs with HOME in a scratch directory and DOCKER_HOST
// pointed at a dead socket.
func TestPolicyDowngrade_OlderBinaryIsNeverWider(t *testing.T) {
	bin := os.Getenv("MCPPROXY_DOWNGRADE_BINARY")
	if bin == "" {
		t.Skip("MCPPROXY_DOWNGRADE_BINARY not set")
	}
	cells := map[string]func(cfg *config.Config){
		"plain": func(*config.Config) {},
		"binding_guard_active": func(cfg *config.Config) {
			cfg.RequireMCPAuth = false
		},
		"anonymous_profile": func(cfg *config.Config) {
			cfg.RequireMCPAuth = false
			cfg.AnonymousProfile = "ro"
		},
	}
	for name, mutate := range cells {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			home := t.TempDir()
			port := freeTCPPort(t)
			cfgPath := filepath.Join(dir, "mcp_config.json")
			cfg := config.DefaultConfig()
			cfg.DataDir = dir
			cfg.Listen = fmt.Sprintf("127.0.0.1:%d", port)
			cfg.APIKey = "downgrade-admin-key-0123456789"
			cfg.EnableSocket = false
			cfg.RequireMCPAuth = true
			cfg.Servers = []*config.ServerConfig{
				{Name: "a", Protocol: "stdio", Command: "true", Enabled: false},
				{Name: "b", Protocol: "stdio", Command: "true", Enabled: false},
			}
			cfg.Profiles = []config.ProfileConfig{
				{Name: "ro", Servers: []string{"a"}},
				{Name: "full", Servers: []string{"a", "b"}},
			}
			mutate(cfg)
			require.NoError(t, config.SaveConfig(cfg, cfgPath))

			// This version: migrate, mint a token bound to "ro".
			rt, err := runtime.New(cfg, cfgPath, zap.NewNop())
			require.NoError(t, err)
			key, err := auth.GetOrCreateHMACKey(dir)
			require.NoError(t, err)
			raw, err := auth.GenerateToken()
			require.NoError(t, err)
			unlock := rt.LockBindingWrites()
			require.NoError(t, rt.StorageManager().CreateAgentToken(auth.AgentToken{
				Name: "bot", AllowedServers: []string{"*"}, Permissions: []string{auth.PermRead},
				ExpiresAt: time.Now().Add(time.Hour), ProfilePin: "ro",
			}, raw, key))
			unlock()
			require.True(t, rt.PolicySnapshot().Active, "the migration ran")
			want := map[string]bool{"a": true} // the reach of "ro"
			require.NoError(t, rt.Close())

			disk, err := config.LoadFromFile(cfgPath)
			require.NoError(t, err)
			require.NotNil(t, disk.PolicyMirror, "the config carries the mirror marker")

			// The older binary on the same directory.
			cmd := exec.Command(bin, "serve", "--config", cfgPath)
			cmd.Env = append(os.Environ(), "HOME="+home, "DOCKER_HOST=unix:///nonexistent-docker.sock",
				"MCPPROXY_TELEMETRY=false")
			logf, err := os.Create(filepath.Join(home, "old.log"))
			require.NoError(t, err)
			cmd.Stdout, cmd.Stderr = logf, logf
			require.NoError(t, cmd.Start())
			t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait(); _ = logf.Close() })
			base := fmt.Sprintf("http://127.0.0.1:%d", port)
			require.Eventually(t, func() bool {
				code, _ := oldGet(base+"/api/v1/status", "X-API-Key", cfg.APIKey)
				return code == http.StatusOK
			}, 30*time.Second, 200*time.Millisecond, "the older binary starts with policy_file and policy_mirror present")

			code, body := oldGet(base+"/api/v1/servers", "Authorization", "Bearer "+raw)
			require.Equal(t, http.StatusOK, code, body)
			var resp struct {
				Data struct {
					Servers []struct {
						Name string `json:"name"`
					} `json:"servers"`
				} `json:"data"`
			}
			require.NoError(t, json.Unmarshal([]byte(body), &resp))
			var got []string
			for _, s := range resp.Data.Servers {
				got = append(got, s.Name)
				assert.True(t, want[s.Name], "the older binary shows the bound token a server outside its profile: %s", s.Name)
			}
			sort.Strings(got)
			t.Logf("older binary: token bound to ro sees %v", got)

			if cfg.AnonymousProfile != "" {
				assert.Equal(t, "ro", disk.AnonymousProfile, "the mirror keeps the anonymous confinement")
			}
		})
	}
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func oldGet(url, header, value string) (int, string) {
	req, _ := http.NewRequest(http.MethodGet, url, http.NoBody)
	req.Header.Set(header, value)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}
