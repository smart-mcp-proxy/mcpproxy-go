package server

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
)

// Spec 149 FR-021b: the tool_call row of a dispatched call names what the
// policy let it through by, on every dispatching door that writes one.

func startActivityService(t *testing.T, rt *runtime.Runtime) {
	t.Helper()
	go rt.ActivityService().Start(rt.AppContext(), rt)
	require.Eventually(t, rt.ActivityService().Started, 5*time.Second, time.Millisecond)
}

func toolCallRows(t *testing.T, rt *runtime.Runtime, tool string) []*storage.ActivityRecord {
	t.Helper()
	rows, _, err := rt.StorageManager().ListActivities(storage.ActivityFilter{
		Types: []string{string(storage.ActivityTypeToolCall)}, Tool: tool, Limit: 100,
	})
	require.NoError(t, err)
	return rows
}

// newestToolCallRow waits for the n-th tool_call row of tool.
func newestToolCallRow(t *testing.T, rt *runtime.Runtime, tool string, n int) *storage.ActivityRecord {
	t.Helper()
	var rows []*storage.ActivityRecord
	require.Eventually(t, func() bool {
		rows = toolCallRows(t, rt, tool)
		return len(rows) >= n
	}, 5*time.Second, 5*time.Millisecond, "tool_call row %d of %s", n, tool)
	require.Len(t, rows, n)
	return rows[0]
}

func TestPolicyAdmission_EveryDoorRecordsWhatLetTheCallThrough(t *testing.T) {
	// case_000 is within the read cap; case_001 is a write tool that only a
	// conditional allow rule admits.
	cases := []argDoorCase{
		{Name: "tier", Args: json.RawMessage(`{"branch":"main"}`)},
		{Name: "rule", Args: json.RawMessage(`{"branch":"main"}`)},
	}
	proxy, rt := createTestProxyWithRuntimeCfg(t, nil, func(cfg *config.Config) {
		cfg.Servers = []*config.ServerConfig{{Name: "github", Enabled: true}}
		cfg.Profiles = []config.ProfileConfig{{
			Name: argDoorProfile, Servers: []string{"github"}, MaxTier: "read", CodeExecution: boolPtr(true),
		}}
	})
	up := startCountingUpstream(t, proxy, rt, "github", readSpec("case_000"), writeSpec("case_001"))
	if snap := rt.PolicySnapshot(); snap == nil || !snap.Active {
		_, err := rt.RunPolicyMigration()
		require.NoError(t, err)
	}
	_, err := rt.MutatePolicy(context.Background(), runtime.Actor{Kind: "api_key"}, runtime.PolicySourceREST, rt.PolicySnapshot().Revision,
		func(doc *policydoc.Document) (runtime.ChangeHint, error) {
			doc.Requires = []string{policydoc.FeatureArgs}
			var m policydoc.Matcher
			if err := json.Unmarshal([]byte(`{"equals":"main"}`), &m); err != nil {
				return runtime.ChangeHint{}, err
			}
			p := doc.Profiles[argDoorProfile]
			p.Rules = &[]policydoc.Rule{{
				ID: "push-main", Effect: policydoc.EffectAllow, Tools: []string{"github:case_001"},
				Args: map[string]policydoc.Matcher{"branch": m},
			}}
			doc.Profiles[argDoorProfile] = p
			return runtime.ChangeHint{Kind: profile.ChangeUpdate, Profile: argDoorProfile}, nil
		})
	require.NoError(t, err)
	proxy.mainServer.profileIndexes.warmCurrent(rt.Config())
	proxy.RefreshDirectModeTools()
	startActivityService(t, rt)
	revision := rt.PolicySnapshot().Revision

	f := &argDoorFixture{proxy: proxy, rt: rt, up: up, cases: cases}
	wantDoor := map[string]string{
		"call_tool_read": storage.PolicyDoorCallTool, "direct": storage.PolicyDoorDirect,
		"single_server": storage.PolicyDoorSingleServer, "code_execution": storage.PolicyDoorCodeExecution,
	}
	for n, door := range argDoors() {
		t.Run(door.name, func(t *testing.T) {
			for i, c := range cases {
				if out := door.call(t, f, i, c); out.refused {
					t.Fatalf("case %s refused: %s", c.Name, out.text)
				}
			}
			tier := newestToolCallRow(t, rt, "case_000", n+1)
			require.Equal(t, &storage.PolicyAdmissionRef{
				Profile: argDoorProfile, Step: policydoc.StepAdmission, Reason: storage.PolicyAdmittedByTier,
				Revision: revision, Tier: "read", MaxTier: "read", Door: wantDoor[door.name],
			}, tier.PolicyAdmission)
			require.Nil(t, tier.PolicyRule, "an admitted call is not a refusal")

			rule := newestToolCallRow(t, rt, "case_001", n+1)
			require.NotNil(t, rule.PolicyAdmission)
			require.Equal(t, "push-main", rule.PolicyAdmission.RuleID)
			require.Equal(t, policydoc.EffectAllow, rule.PolicyAdmission.Effect)
			require.Equal(t, storage.PolicyAdmittedByRule, rule.PolicyAdmission.Reason)
			require.Equal(t, revision, rule.PolicyAdmission.Revision)
			require.Equal(t, "write", rule.PolicyAdmission.Tier)
			require.Equal(t, "branch", rule.PolicyAdmission.ArgPath)
			require.Equal(t, "equals", rule.PolicyAdmission.MatcherKind)
			require.Equal(t, wantDoor[door.name], rule.PolicyAdmission.Door)
		})
	}

	// The rule filter finds the calls the rule admitted.
	rows, _, err := rt.StorageManager().ListActivities(storage.ActivityFilter{RuleID: "push-main", Limit: 100})
	require.NoError(t, err)
	require.Len(t, rows, len(argDoors()))
}

// A call a person approved names the ask rule: it decided last.
func TestPolicyAdmission_ApprovedCallNamesTheAskRule(t *testing.T) {
	f := newAskFixture(t)
	startActivityService(t, f.rt)
	sess := &fakeElicitSession{id: "adm", name: "claude-code", caps: formCaps(), answer: answering(approveTrue)}
	res := f.askCall(t, legacy(f.clientCtx(t, "claude-code"), sess), "act", map[string]any{"note": "private-value"}, mcp.MultiRoundTripParams{})
	require.False(t, res.IsError, askText(res))
	got := newestToolCallRow(t, f.rt, "act", 1).PolicyAdmission
	require.NotNil(t, got)
	require.Equal(t, askRule, got.RuleID)
	require.Equal(t, policydoc.EffectAsk, got.Effect)
	require.Equal(t, policydoc.StepAsk, got.Step)
	require.Equal(t, storage.PolicyAdmittedByApproval, got.Reason)
	raw, _ := json.Marshal(got)
	require.NotContains(t, string(raw), "private-value")
}

// Only a dispatched, admitted decision is an admission.
func TestPolicyAdmission_NothingToSay(t *testing.T) {
	admitted := func() *callPolicyResult {
		return &callPolicyResult{dispatched: true, Decision: policydoc.Decision{Admitted: true, Revision: 3}}
	}
	require.NotNil(t, admitted().admission())
	var none *callPolicyResult
	require.Nil(t, none.admission())
	waiting := admitted()
	waiting.dispatched = false
	require.Nil(t, waiting.admission(), "refused by a later gate or still waiting for approval")
	refused := admitted()
	refused.Refused = true
	require.Nil(t, refused.admission())
	// Marked, but the transport was never handed the call: shed by the
	// limiter, or cancelled while it waited for a slot.
	ctx, _ := transport.WithCallRecorder(context.Background())
	unsent := admitted()
	unsent.settleDispatch(ctx)
	require.Nil(t, unsent.admission(), "never handed to the transport")
	transport.MarkDispatched(ctx)
	sent := admitted()
	sent.settleDispatch(ctx)
	require.NotNil(t, sent.admission())
	undecided := &callPolicyResult{dispatched: true}
	require.Nil(t, undecided.admission(), "no profile in effect: the policy decided nothing")
}
