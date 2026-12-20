package server

import (
	"context"
	"fmt"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
)

// Issue #2283: retrieve_tools' session_risk must describe what THIS caller
// can invoke — the profile's tool rules, its unannotated handling and its
// max_tier, and an agent token's own permissions — not every tool of the
// servers in reach.

// sessionRiskCallerFixture is a proxy with two connected servers populated
// straight into the state view (no upstream processes):
//
//   - "web": read_tool (read-only, open world), write_tool (write, closed
//     world), del_tool (destructive), bare_tool (no annotations: every risk
//     flag by the MCP defaults);
//   - "annotated": the same three annotated tools plus upd_tool
//     (readOnlyHint=false, destructiveHint unset), no bare tool.
func sessionRiskCallerFixture(t *testing.T) (*MCPProxyServer, *runtime.Runtime) {
	t.Helper()
	asRead, asWrite := config.ProfileUnannotatedAsRead, config.ProfileUnannotatedAsWrite
	proxy, rt := createTestProxyWithRuntimeCfg(t, nil, func(cfg *config.Config) {
		cfg.Servers = []*config.ServerConfig{{Name: "web", Enabled: true}, {Name: "annotated", Enabled: true}}
		cfg.Profiles = []config.ProfileConfig{
			{Name: "legacy", Servers: []string{"web"}},
			{Name: "ro", Servers: []string{"web"}, MaxTier: config.ProfileTierRead},
			{Name: "rw", Servers: []string{"web"}, MaxTier: config.ProfileTierWrite},
			{Name: "ro-as-read", Servers: []string{"web"}, MaxTier: config.ProfileTierRead, Unannotated: asRead},
			{Name: "rw-as-write", Servers: []string{"web"}, MaxTier: config.ProfileTierWrite, Unannotated: asWrite},
			{Name: "deny-rules", Servers: []string{"web"}, Tools: &config.ProfileToolRules{Deny: []string{"web:del_tool", "web:bare_tool"}}},
			{Name: "ro-allow-del", Servers: []string{"web"}, MaxTier: config.ProfileTierRead, Tools: &config.ProfileToolRules{Allow: []string{"web:del_tool"}}},
		}
	})

	f, tr := boolPtr(false), boolPtr(true)
	annotatedTools := []stateview.ToolInfo{
		{Name: "read_tool", Annotations: &config.ToolAnnotations{ReadOnlyHint: tr, OpenWorldHint: tr}},
		{Name: "write_tool", Annotations: &config.ToolAnnotations{ReadOnlyHint: f, DestructiveHint: f, OpenWorldHint: f}},
		{Name: "del_tool", Annotations: &config.ToolAnnotations{ReadOnlyHint: f, DestructiveHint: tr, OpenWorldHint: f}},
	}
	sv := rt.Supervisor().StateView()
	sv.UpdateServer("web", func(s *stateview.ServerStatus) {
		s.Name, s.Connected, s.ToolsDiscovered = "web", true, true
		s.Tools = append(append([]stateview.ToolInfo{}, annotatedTools...), stateview.ToolInfo{Name: "bare_tool"})
	})
	sv.UpdateServer("annotated", func(s *stateview.ServerStatus) {
		s.Name, s.Connected, s.ToolsDiscovered = "annotated", true, true
		s.Tools = append(append([]stateview.ToolInfo{}, annotatedTools...),
			stateview.ToolInfo{Name: "upd_tool", Annotations: &config.ToolAnnotations{ReadOnlyHint: f}})
	})
	for _, srv := range []string{"web", "annotated"} {
		require.NoError(t, proxy.storage.SaveUpstreamServer(&config.ServerConfig{Name: srv, Enabled: true}))
	}
	return proxy, rt
}

func sessionRiskFor(t *testing.T, proxy *MCPProxyServer, ctx context.Context) map[string]interface{} {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]interface{}{"query": "tool"}
	result, err := proxy.handleRetrieveToolsWithMode(ctx, req, config.RoutingModeRetrieveTools)
	require.NoError(t, err)
	return sessionRiskOf(t, result)
}

type wantRisk struct {
	level                         string
	openWorld, destructive, write bool
	lethalTrifecta                bool
}

func assertRisk(t *testing.T, got map[string]interface{}, want wantRisk) {
	t.Helper()
	assert.Equal(t, want.level, got["level"], "level")
	assert.Equal(t, want.openWorld, got["has_open_world_tools"], "has_open_world_tools")
	assert.Equal(t, want.destructive, got["has_destructive_tools"], "has_destructive_tools")
	assert.Equal(t, want.write, got["has_write_tools"], "has_write_tools")
	assert.Equal(t, want.lethalTrifecta, got["lethal_trifecta"], "lethal_trifecta")
}

var riskHigh = wantRisk{level: "high", openWorld: true, destructive: true, write: true, lethalTrifecta: true}

// TestRetrieveTools_SessionRisk_ReadCapProfile is the test the issue
// suggests: a max_tier: read profile over a server with unannotated and
// write-annotated tools reports no write, no destructive, no trifecta.
func TestRetrieveTools_SessionRisk_ReadCapProfile(t *testing.T) {
	proxy, _ := sessionRiskCallerFixture(t)
	assertRisk(t, sessionRiskFor(t, proxy, urlProfileCtx(proxy, "ro")),
		wantRisk{level: "low", openWorld: true})
}

func TestRetrieveTools_SessionRisk_WriteCapProfile(t *testing.T) {
	proxy, _ := sessionRiskCallerFixture(t)
	assertRisk(t, sessionRiskFor(t, proxy, urlProfileCtx(proxy, "rw")),
		wantRisk{level: "medium", openWorld: true, write: true})
}

// TestRetrieveTools_SessionRisk_UnannotatedPolicy: an unannotated tool the
// profile admits counts at the tier the profile gives it (as_read / as_write),
// which the cap then bounds.
func TestRetrieveTools_SessionRisk_UnannotatedPolicy(t *testing.T) {
	proxy, _ := sessionRiskCallerFixture(t)
	assertRisk(t, sessionRiskFor(t, proxy, urlProfileCtx(proxy, "ro-as-read")),
		wantRisk{level: "low", openWorld: true})
	assertRisk(t, sessionRiskFor(t, proxy, urlProfileCtx(proxy, "rw-as-write")),
		wantRisk{level: "medium", openWorld: true, write: true})
}

// TestRetrieveTools_SessionRisk_DenyRules: tools a deny rule hides do not
// count, even without a tier cap.
func TestRetrieveTools_SessionRisk_DenyRules(t *testing.T) {
	proxy, _ := sessionRiskCallerFixture(t)
	assertRisk(t, sessionRiskFor(t, proxy, urlProfileCtx(proxy, "deny-rules")),
		wantRisk{level: "medium", openWorld: true, write: true})
}

// TestRetrieveTools_SessionRisk_AllowRuleAboveCap: an allow rule admits a
// tool above the cap (Spec 108 FR-010 step 3), so the caller CAN invoke it
// and it counts in full: read_tool (open world) + del_tool is the trifecta.
// The issue's "at most low under read" does not hold with an allow rule.
func TestRetrieveTools_SessionRisk_AllowRuleAboveCap(t *testing.T) {
	proxy, _ := sessionRiskCallerFixture(t)
	assertRisk(t, sessionRiskFor(t, proxy, urlProfileCtx(proxy, "ro-allow-del")),
		riskHigh)
}

// TestRetrieveTools_SessionRisk_AgentTokenPermissions: a token's own
// permissions refuse tools above them, and bound the tier of the rest.
func TestRetrieveTools_SessionRisk_AgentTokenPermissions(t *testing.T) {
	proxy, _ := sessionRiskCallerFixture(t)

	full := agentCtx([]string{"annotated"}, []string{auth.PermRead, auth.PermWrite, auth.PermDestructive}, "")
	assertRisk(t, sessionRiskFor(t, proxy, full), riskHigh)

	readOnly := agentCtx([]string{"annotated"}, []string{auth.PermRead}, "")
	assertRisk(t, sessionRiskFor(t, proxy, readOnly), wantRisk{level: "low", openWorld: true})

	// upd_tool (readOnlyHint=false, destructiveHint unset) dispatches as
	// write: a read+write token can call it, as a write.
	readWrite := agentCtx([]string{"annotated"}, []string{auth.PermRead, auth.PermWrite}, "")
	assertRisk(t, sessionRiskFor(t, proxy, readWrite), wantRisk{level: "medium", openWorld: true, write: true})

	// A token cap does not make an unannotated tool safe: the dispatch
	// sends it as read, but what it does is unknown.
	readOnlyWeb := agentCtx([]string{"web"}, []string{auth.PermRead}, "")
	assertRisk(t, sessionRiskFor(t, proxy, readOnlyWeb), riskHigh)
}

// TestRetrieveTools_SessionRisk_NoLimitsUnchanged: an administrator with no
// profile, and a legacy profile, get exactly the whole-reach verdict.
func TestRetrieveTools_SessionRisk_NoLimitsUnchanged(t *testing.T) {
	proxy, rt := sessionRiskCallerFixture(t)
	want := buildSessionRiskResponse(analyzeSessionRisk(rt.Supervisor().StateView().Snapshot()), false)
	assert.Equal(t, want, sessionRiskFor(t, proxy, adminCtx()))
	assertRisk(t, sessionRiskFor(t, proxy, adminCtx()), riskHigh)
	assertRisk(t, sessionRiskFor(t, proxy, urlProfileCtx(proxy, "legacy")), riskHigh)
}

// TestRetrieveTools_SessionRisk_ConditionalAllowCounts: with a policy
// document in force, a conditional allow rule can admit a call above the
// cap (decideCallPolicy), so the tool it names counts as invocable even
// though discovery's unconditional projection hides it.
func TestRetrieveTools_SessionRisk_ConditionalAllowCounts(t *testing.T) {
	proxy, rt := sessionRiskCallerFixture(t)
	ctx := urlProfileCtx(proxy, "ro")
	assertRisk(t, sessionRiskFor(t, proxy, ctx), wantRisk{level: "low", openWorld: true})

	if snap := rt.PolicySnapshot(); snap == nil || !snap.Active {
		_, err := rt.RunPolicyMigration()
		require.NoError(t, err)
	}
	snap := rt.PolicySnapshot()
	repo := "acme/web"
	_, err := rt.MutatePolicy(context.Background(), runtime.Actor{Kind: "api_key"}, runtime.PolicySourceREST, snap.Revision,
		func(doc *policydoc.Document) (runtime.ChangeHint, error) {
			doc.Requires = []string{policydoc.FeatureArgs}
			p := doc.Profiles["ro"]
			rules := []policydoc.Rule{{
				ID: "del-in-web", Effect: policydoc.EffectAllow,
				Tools: []string{"web:del_tool"},
				Args:  map[string]policydoc.Matcher{"repo": {Prefix: &repo}},
			}}
			p.Rules = &rules
			doc.Profiles["ro"] = p
			return runtime.ChangeHint{Kind: profile.ChangeUpdate, Profile: "ro"}, nil
		})
	require.NoError(t, err)
	proxy.mainServer.profileIndexes.warmCurrent(rt.Config())

	assertRisk(t, sessionRiskFor(t, proxy, ctx), riskHigh)
}

// BenchmarkAnalyzeSessionRiskForCaller: the per-request cost on a fleet of
// 3,000 tools (30 servers x 100) under a read-capped profile with rules and a
// read-only token. In-memory only: no storage read per tool.
func BenchmarkAnalyzeSessionRiskForCaller(b *testing.B) {
	f, tr := boolPtr(false), boolPtr(true)
	snap := &stateview.ServerStatusSnapshot{Servers: map[string]*stateview.ServerStatus{}}
	servers := make([]string, 0, 30)
	for s := 0; s < 30; s++ {
		name := fmt.Sprintf("srv%02d", s)
		servers = append(servers, name)
		st := &stateview.ServerStatus{Name: name, Connected: true}
		for i := 0; i < 100; i++ {
			var ann *config.ToolAnnotations
			switch i % 4 {
			case 1:
				ann = &config.ToolAnnotations{ReadOnlyHint: tr}
			case 2:
				ann = &config.ToolAnnotations{ReadOnlyHint: f, DestructiveHint: f}
			case 3:
				ann = &config.ToolAnnotations{ReadOnlyHint: f, DestructiveHint: tr}
			}
			st.Tools = append(st.Tools, stateview.ToolInfo{Name: fmt.Sprintf("tool_%03d", i), Annotations: ann})
		}
		snap.Servers[name] = st
	}
	pol := profile.Compile(&config.ProfileConfig{
		Name: "ro", Servers: servers, MaxTier: config.ProfileTierRead,
		Tools: &config.ProfileToolRules{Allow: []string{"srv01:tool_00*"}, Deny: []string{"srv02:*", "*:tool_09*"}},
	})
	ac := &auth.AuthContext{Type: auth.AuthTypeAgent, Permissions: []string{auth.PermRead}}
	caller := sessionRiskCaller{policy: pol, permits: ac.HasPermission}
	all := func(string) bool { return true }
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = analyzeSessionRiskForCaller(snap, all, caller)
	}
}

// TestRetrieveTools_SessionRisk_ScopeWithoutPolicy: a profile scope with no
// compiled policy (an anonymous caller whose anonymous_profile no longer
// exists: deny-all) bounds the verdict too; it must not describe servers
// the caller cannot reach.
func TestRetrieveTools_SessionRisk_ScopeWithoutPolicy(t *testing.T) {
	proxy, _ := sessionRiskCallerFixture(t)
	proxy.currentConfig().AnonymousProfile = "missing-profile"
	assertRisk(t, sessionRiskFor(t, proxy, anonCtx()), wantRisk{level: "low"})
}
