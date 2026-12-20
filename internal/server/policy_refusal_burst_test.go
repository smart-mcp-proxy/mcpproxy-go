package server

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/qapilot"
)

// policyBurstScenario is the failed requirement (qapilot P03).
func policyBurstScenario() qapilot.PolicyScenario {
	for _, sc := range qapilot.PolicyScenarios {
		if sc.ID == "P03" {
			return sc
		}
	}
	panic("P03 missing")
}

// Spec 149 T100 (FR-016): refusal rows are written synchronously, so a
// subscriber that never reads (its channel full) neither blocks a refusal
// nor loses its row. 5,000 refusals from 8 callers; every decision id the
// callers got back resolves to a stored row; none reached the upstream.
func TestPolicyRefusals_BurstWithBlockedSubscriber(t *testing.T) {
	if testing.Short() {
		t.Skip("burst test")
	}
	const prof, total, workers = "qp", 5000, 8
	sc := policyBurstScenario()
	proxy, rt, up := newPolicyRuleProxy(t, prof, sc)
	blocked := rt.SubscribeEvents() // never read
	t.Cleanup(func() { rt.UnsubscribeEvents(blocked) })

	wrapper := mustJSON(t, map[string]any{"name": "github:tool", "args_json": sc.Args})
	ids := make(chan string, total)
	var wg sync.WaitGroup
	done := make(chan struct{})
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			ctx := withDirectRequestKindBox(agentCtx([]string{"*"}, []string{auth.PermRead}, prof))
			for i := 0; i < n; i++ {
				res, err := proxy.handleCallToolRead(ctx, callRequest(t, "call_tool_read", wrapper))
				if err != nil || res == nil || !res.IsError {
					t.Errorf("call %d was not refused: %v", i, err)
					return
				}
				out := toolResultOutcome(t, res, err)
				ids <- decisionIDFromText(out.text)
			}
		}(total / workers)
	}
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Minute):
		t.Fatal("refusals blocked behind a subscriber that does not read")
	}
	close(ids)

	seen := map[string]bool{}
	for id := range ids {
		require.NotEmpty(t, id)
		require.False(t, seen[id], "decision id %s returned twice", id)
		seen[id] = true
		rec, err := rt.StorageManager().GetActivity(id)
		require.NoError(t, err, "decision id %s resolves", id)
		require.Equal(t, qapilot.BlockPolicyRequire, rec.BlockReason)
	}
	require.Len(t, seen, total)
	require.Empty(t, up.argsOf("tool"), "a refused call reached the upstream")
}

// BenchmarkPolicyRefusalPath measures one refused call_tool_read end to end:
// decision, synchronous row, refusal text.
func BenchmarkPolicyRefusalPath(b *testing.B) {
	const prof = "qp"
	sc := policyBurstScenario()
	proxy, _, _ := newPolicyRuleProxy(b, prof, sc)
	raw, _ := json.Marshal(map[string]any{"name": "github:tool", "args_json": sc.Args})
	ctx := withDirectRequestKindBox(agentCtx([]string{"*"}, []string{auth.PermRead}, prof))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := proxy.handleCallToolRead(ctx, callRequest(b, "call_tool_read", raw))
		if err != nil || !res.IsError {
			b.Fatal("not refused")
		}
	}
}
