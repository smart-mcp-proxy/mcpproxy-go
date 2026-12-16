package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/qapilot"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// Spec 149 T088: every qapilot policy scenario on a real proxy with a
// counting upstream. The model (qapilot.PolicyBlockReason) says whether the
// call dispatches and which block reason its row carries.
func TestQAPilot_PolicyScenarios(t *testing.T) {
	const prof = "qp"
	for _, sc := range qapilot.PolicyScenarios {
		t.Run(sc.ID, func(t *testing.T) {
			qapilot.Track(t, "policy/"+sc.ID, sc.Requirements...)
			proxy, rt, up := newPolicyRuleProxy(t, prof, sc)
			ctx := withDirectRequestKindBox(agentCtx([]string{"*"}, []string{auth.PermRead, auth.PermWrite}, prof))
			wrapper := mustJSON(t, map[string]any{"name": "github:tool", "args_json": sc.Args})
			handler, name := proxy.handleCallToolRead, "call_tool_read"
			if sc.ToolTier == "write" {
				handler, name = proxy.handleCallToolWrite, "call_tool_write"
			}
			before := len(up.argsOf("tool"))
			res, err := handler(ctx, callRequest(t, name, wrapper))
			out := toolResultOutcome(t, res, err)
			after := len(up.argsOf("tool"))

			want := qapilot.PolicyBlockReason(sc.Effect, sc.Outcome)
			if want == "" {
				require.False(t, out.refused, "%s: %s", sc.ID, out.text)
				require.Equal(t, before+1, after, "%s dispatches once", sc.ID)
				return
			}
			require.True(t, out.refused, "%s must refuse", sc.ID)
			require.Equal(t, before, after, "%s: a refused call reaches the upstream zero times", sc.ID)
			id := decisionIDFromText(out.text)
			require.NotEmpty(t, id, out.text)
			rec, err := rt.StorageManager().GetActivity(id)
			require.NoError(t, err)
			require.Equal(t, want, rec.BlockReason, "%s block reason", sc.ID)
			require.NotNil(t, rec.PolicyRule)
			require.Equal(t, "rule-"+strings.ToLower(sc.ID), rec.PolicyRule.RuleID)
		})
	}
}

// newPolicyRuleProxy starts a proxy whose profile prof reaches one github
// tool ("tool", of the scenario's tier) under the scenario's one rule.
func newPolicyRuleProxy(t testing.TB, prof string, sc qapilot.PolicyScenario) (*MCPProxyServer, *runtime.Runtime, *countingUpstream) {
	t.Helper()
	proxy, rt := createTestProxyWithRuntimeCfg(t, nil, func(cfg *config.Config) {
		cfg.Servers = []*config.ServerConfig{{Name: "github", Enabled: true}}
		cfg.Profiles = []config.ProfileConfig{{Name: prof, Servers: []string{"github"}, MaxTier: "read"}}
	})
	spec := readSpec("tool")
	if sc.ToolTier == "write" {
		spec = writeSpec("tool")
	}
	up := startCountingUpstream(t, proxy, rt, "github", spec)
	if snap := rt.PolicySnapshot(); snap == nil || !snap.Active {
		_, err := rt.RunPolicyMigration()
		require.NoError(t, err)
	}
	_, err := rt.MutatePolicy(context.Background(), runtime.Actor{Kind: "api_key"}, runtime.PolicySourceREST, rt.PolicySnapshot().Revision,
		func(doc *policydoc.Document) (runtime.ChangeHint, error) {
			doc.Requires = []string{policydoc.FeatureArgs}
			var m policydoc.Matcher
			if err := json.Unmarshal([]byte(sc.Matcher), &m); err != nil {
				return runtime.ChangeHint{}, err
			}
			p := doc.Profiles[prof]
			p.Rules = &[]policydoc.Rule{{ID: "rule-" + strings.ToLower(sc.ID), Effect: sc.Effect,
				Tools: []string{"github:tool"}, Args: map[string]policydoc.Matcher{sc.Path: m}}}
			doc.Profiles[prof] = p
			return runtime.ChangeHint{Kind: profile.ChangeUpdate, Profile: prof}, nil
		})
	require.NoError(t, err)
	proxy.mainServer.profileIndexes.warmCurrent(rt.Config())

	return proxy, rt, up
}
