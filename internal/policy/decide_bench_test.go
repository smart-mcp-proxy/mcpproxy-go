package policy

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// benchDoc is a 200-rule document (FR-016): 50 servers, and per server one
// conditional deny, one require, one conditional allow and one CEL deny.
// With allSelect every rule selects every tool (the worst case: all 200
// rules are evaluated for one call).
func benchDoc(allSelect bool) string {
	var b strings.Builder
	b.WriteString("version: mcpproxy.policy/v1\nrequires: [args, cel]\nprofiles:\n  ops:\n    max_tier: write\n    servers: [")
	for i := 0; i < 50; i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "s%d", i)
	}
	b.WriteString("]\n    rules:\n")
	for i := 0; i < 50; i++ {
		srv := fmt.Sprintf("s%d", i)
		if allSelect {
			srv = "*"
		}
		fmt.Fprintf(&b, "      - {id: deny-%d, effect: deny, tools: [\"%s:delete_*\"], args: {force: {equals: true}}}\n", i, srv)
		fmt.Fprintf(&b, "      - {id: req-%d, effect: require, tools: [\"%s:*\"], args: {path: {path_prefix: [\"/work\", \"/tmp/%d\"]}, \"options.mode\": {one_of: [a, b, c], optional: true}}}\n", i, srv, i)
		fmt.Fprintf(&b, "      - {id: allow-%d, effect: allow, tools: [\"%s:delete_*\"], args: {repo: {matches: \"acme/[a-z]+\"}}}\n", i, srv)
		fmt.Fprintf(&b, "      - {id: cel-%d, effect: deny, tools: [\"%s:*\"], when: 'has(args.amount) && args.amount > 500.0 && subject.kind != \"admin\"'}\n", i, srv)
	}
	return b.String()
}

func benchInput() CallInput {
	return CallInput{
		Profile: "ops", Server: "s25", Tool: "delete_repo", Tier: profile.TierDestructive,
		Args:   map[string]any{"path": "/work/25/x/y.txt", "repo": "acme/web", "amount": 10.0, "options": map[string]any{"mode": "a"}, "force": false},
		Caller: Identity{Kind: "token", Name: "ci-bot"},
	}
}

func BenchmarkDecideCall200Rules(b *testing.B) {
	for _, all := range []bool{false, true} {
		b.Run(fmt.Sprintf("allSelect=%v", all), func(b *testing.B) { benchDecide(b, all) })
	}
}

func benchDecide(b *testing.B, allSelect bool) {
	c := mustCompile(b, benchDoc(allSelect))
	in := benchInput()
	if d := DecideCall(c, in); !d.Admitted {
		b.Fatalf("benchmark call is refused: %s", describe(d))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		DecideCall(c, in)
	}
}

// TestDecideCall_LatencyBudget checks FR-016 (median <= 1 ms, p99 <= 5 ms
// for 200 rules). It is opt-in because shared CI runners make wall-clock
// assertions flaky; run it on the reference laptop with
//
//	MCPPROXY_POLICY_BUDGET=1 go test ./internal/policy -run TestDecideCall_LatencyBudget -v
func TestDecideCall_LatencyBudget(t *testing.T) {
	if os.Getenv("MCPPROXY_POLICY_BUDGET") == "" {
		t.Skip("set MCPPROXY_POLICY_BUDGET=1 to measure the FR-016 budget")
	}
	c := mustCompile(t, benchDoc(true)) // worst case: every rule selects the tool
	in := benchInput()
	const n = 5000
	durs := make([]time.Duration, n)
	for i := 0; i < n; i++ {
		start := time.Now()
		DecideCall(c, in)
		durs[i] = time.Since(start)
	}
	sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
	p50, p99 := durs[n/2], durs[n*99/100]
	t.Logf("DecideCall, 200 rules: p50 %v, p99 %v", p50, p99)
	if p50 > time.Millisecond || p99 > 5*time.Millisecond {
		t.Fatalf("FR-016 budget exceeded: p50 %v (<= 1ms), p99 %v (<= 5ms)", p50, p99)
	}
}
