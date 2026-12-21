package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 T081 (FR-017): a rule never widens another gate. A conditional
// allow whose conditions hold lifts the profile's tier cap, and nothing
// else: token permissions, tool approval, disabled_tools / enabled_tools,
// quarantine and a disabled server still refuse, with zero upstream calls.

const neverWiderProfile = "readonly-plus"

func newNeverWiderFixture(t *testing.T, specs ...toolSpec) (*MCPProxyServer, *runtime.Runtime, *countingUpstream) {
	t.Helper()
	return newNeverWiderFixtureCfg(t, nil, specs...)
}

// newNeverWiderFixtureCfg edits the server's configuration (the runtime's
// copy, which the enabled_tools / disabled_tools gate reads).
func newNeverWiderFixtureCfg(t *testing.T, edit func(*config.ServerConfig), specs ...toolSpec) (*MCPProxyServer, *runtime.Runtime, *countingUpstream) {
	t.Helper()
	proxy, rt := createTestProxyWithRuntimeCfg(t, nil, func(cfg *config.Config) {
		sc := &config.ServerConfig{Name: "github", Enabled: true}
		if edit != nil {
			edit(sc)
		}
		cfg.Servers = []*config.ServerConfig{sc}
		cfg.Profiles = []config.ProfileConfig{{Name: neverWiderProfile, Servers: []string{"github"}, MaxTier: "read"}}
	})
	up := startCountingUpstream(t, proxy, rt, "github", specs...)
	if snap := rt.PolicySnapshot(); snap == nil || !snap.Active {
		_, err := rt.RunPolicyMigration()
		require.NoError(t, err)
	}
	snap := rt.PolicySnapshot()
	_, err := rt.MutatePolicy(context.Background(), runtime.Actor{Kind: "api_key"}, runtime.PolicySourceREST, snap.Revision,
		func(doc *policydoc.Document) (runtime.ChangeHint, error) {
			doc.Requires = []string{policydoc.FeatureArgs}
			p := doc.Profiles[neverWiderProfile]
			var m policydoc.Matcher
			if err := json.Unmarshal([]byte(`{"equals": "acme/web"}`), &m); err != nil {
				return runtime.ChangeHint{}, err
			}
			rules := []policydoc.Rule{{
				ID: "issues-on-web", Effect: policydoc.EffectAllow,
				Tools: []string{"github:create_issue"},
				Args:  map[string]policydoc.Matcher{"repo": m},
			}}
			p.Rules = &rules
			doc.Profiles[neverWiderProfile] = p
			return runtime.ChangeHint{Kind: profile.ChangeUpdate, Profile: neverWiderProfile}, nil
		})
	require.NoError(t, err)
	proxy.mainServer.profileIndexes.warmCurrent(rt.Config())
	return proxy, rt, up
}

func neverWiderCall(t *testing.T, proxy *MCPProxyServer, ctx context.Context, repo string) *mcp.CallToolResult {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"name": "github:create_issue", "args": map[string]any{"repo": repo}})
	require.NoError(t, err)
	res, err := proxy.handleCallToolWrite(ctx, callRequest(t, "call_tool_write", raw))
	require.NoError(t, err)
	return res
}

func neverWiderCtx(perms ...string) context.Context {
	return agentCtx([]string{"*"}, perms, neverWiderProfile)
}

func TestPolicyConditionalAllow_LiftsOnlyTheTierCap(t *testing.T) {
	all := []string{auth.PermRead, auth.PermWrite, auth.PermDestructive}

	t.Run("conditions hold: the tier cap is lifted", func(t *testing.T) {
		proxy, _, up := newNeverWiderFixture(t, writeSpec("create_issue"))
		res := neverWiderCall(t, proxy, neverWiderCtx(all...), "acme/web")
		require.False(t, res.IsError, "%v", res.Content)
		require.Equal(t, int64(1), up.count.Load())
	})
	t.Run("conditions fail: the tier cap refuses", func(t *testing.T) {
		proxy, _, up := newNeverWiderFixture(t, writeSpec("create_issue"))
		res := neverWiderCall(t, proxy, neverWiderCtx(all...), "acme/api")
		require.True(t, res.IsError)
		require.Zero(t, up.count.Load())
	})
	t.Run("token permissions still refuse", func(t *testing.T) {
		proxy, _, up := newNeverWiderFixture(t, writeSpec("create_issue"))
		res := neverWiderCall(t, proxy, neverWiderCtx(auth.PermRead), "acme/web")
		require.True(t, res.IsError)
		require.Zero(t, up.count.Load())
	})
	t.Run("tool approval still refuses", func(t *testing.T) {
		spec := writeSpec("create_issue")
		spec.Approval = storage.ToolApprovalStatusPending
		proxy, _, up := newNeverWiderFixture(t, spec)
		res := neverWiderCall(t, proxy, neverWiderCtx(all...), "acme/web")
		require.True(t, res.IsError)
		require.Zero(t, up.count.Load())
	})
	for name, edit := range map[string]func(sc *config.ServerConfig){
		"disabled_tools still refuses": func(sc *config.ServerConfig) { sc.DisabledTools = []string{"create_issue"} },
		"enabled_tools still refuses":  func(sc *config.ServerConfig) { sc.EnabledTools = []string{"other"} },
	} {
		t.Run(name, func(t *testing.T) {
			proxy, _, up := newNeverWiderFixtureCfg(t, edit, writeSpec("create_issue"), readSpec("other"))
			res := neverWiderCall(t, proxy, neverWiderCtx(all...), "acme/web")
			require.True(t, res.IsError, "%v", res.Content)
			require.Zero(t, up.count.Load())
		})
	}
	for name, edit := range map[string]func(sc *config.ServerConfig){
		"quarantine still refuses":      func(sc *config.ServerConfig) { sc.Quarantined = true },
		"a disabled server still fails": func(sc *config.ServerConfig) { sc.Enabled = false },
	} {
		t.Run(name, func(t *testing.T) {
			proxy, _, up := newNeverWiderFixture(t, writeSpec("create_issue"))
			sc, err := proxy.storage.GetUpstreamServer("github")
			require.NoError(t, err)
			edit(sc)
			require.NoError(t, proxy.storage.SaveUpstreamServer(sc))
			res := neverWiderCall(t, proxy, neverWiderCtx(all...), "acme/web")
			require.True(t, res.IsError, "%v", res.Content)
			require.Zero(t, up.count.Load())
		})
	}
}
