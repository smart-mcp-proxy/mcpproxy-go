//go:build e2e

package server

import (
	"context"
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
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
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
	// T089: cells whose policy gains argument rules after the migration, on
	// the bound profile and on the anonymous one. The mirror an older binary
	// reads must stay closed: a narrowing conditional rule denies its tools
	// outright, a conditional allow is dropped.
	argumentRules := map[string]bool{"argument_rules": true, "argument_rules_anonymous": true}
	cells["argument_rules"] = func(*config.Config) {}
	cells["argument_rules_anonymous"] = func(cfg *config.Config) {
		cfg.RequireMCPAuth = false
		cfg.AnonymousProfile = "ro"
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
			if argumentRules[name] {
				_, err := rt.MutatePolicy(context.Background(), runtime.Actor{Kind: "api_key"}, runtime.PolicySourceREST, rt.PolicySnapshot().Revision,
					func(doc *policydoc.Document) (runtime.ChangeHint, error) {
						doc.Requires = []string{policydoc.FeatureArgs}
						var force, branch policydoc.Matcher
						if err := json.Unmarshal([]byte(`{"equals": true}`), &force); err != nil {
							return runtime.ChangeHint{}, err
						}
						if err := json.Unmarshal([]byte(`{"equals": "main"}`), &branch); err != nil {
							return runtime.ChangeHint{}, err
						}
						ro := doc.Profiles["ro"]
						ro.Rules = &[]policydoc.Rule{
							{ID: "no-force", Effect: policydoc.EffectDeny, Tools: []string{"a:push"}, Args: map[string]policydoc.Matcher{"force": force}},
							{ID: "b-on-main", Effect: policydoc.EffectAllow, Tools: []string{"b:deploy"}, Args: map[string]policydoc.Matcher{"branch": branch}},
						}
						doc.Profiles["ro"] = ro
						return runtime.ChangeHint{Kind: profile.ChangeUpdate, Profile: "ro"}, nil
					})
				require.NoError(t, err)
			}
			want := map[string]bool{"a": true} // the reach of "ro"
			// Boot as serve does: the first start's mirror is written after
			// boot, once the config service is up.
			rt.StartBackgroundInitialization()
			require.Eventually(t, func() bool { return rt.CurrentPhase() == runtime.PhaseReady }, 30*time.Second, 50*time.Millisecond)
			require.NoError(t, rt.Close())

			disk, err := config.LoadFromFile(cfgPath)
			require.NoError(t, err)
			require.NotNil(t, disk.PolicyMirror, "the config carries the mirror marker")
			if argumentRules[name] {
				var ro *config.ProfileConfig
				for i := range disk.Profiles {
					if disk.Profiles[i].Name == "ro" {
						ro = &disk.Profiles[i]
					}
				}
				require.NotNil(t, ro)
				require.NotNil(t, ro.Tools, "the mirror carries the narrowing rule")
				assert.Contains(t, ro.Tools.Deny, "a:push", "a conditional deny is an outright deny in the mirror")
				assert.NotContains(t, ro.Servers, "b", "a conditional allow grants nothing in the mirror")
				assert.NotContains(t, ro.Tools.Allow, "b:deploy")
			}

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
				if argumentRules[name] {
					// "ro" carries a conditional allow the older binary cannot
					// read: anonymous callers are held to the closed profile.
					assert.Equal(t, policydoc.ClosedProfileName, disk.AnonymousProfile, "the mirror confines anonymous callers closed")
				} else {
					assert.Equal(t, "ro", disk.AnonymousProfile, "the mirror keeps the anonymous confinement")
				}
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
