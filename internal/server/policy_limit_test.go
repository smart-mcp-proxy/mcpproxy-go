package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 T130 (FR-055, US8): the `limit` effect at every dispatching door.
// One budget store per core, keyed by (caller identity, profile, rule id):
// the sixth call inside a minute under `per_minute: 5` is refused
// `rate_limited` with the rule id and retry_after_seconds on every door and
// reaches the upstream zero times; switching door grants no fresh unit; two
// tokens have two budgets; a restart starts empty; a call another gate
// refuses after the policy admitted it gives its unit back, while a call the
// upstream itself fails keeps its charge. The clock is the fixture's: no
// test sleeps.

const (
	limDoorProfile = "limdoor"
	limDoorRule    = "five-a-minute"
)

// limClock is a settable clock for the budget store.
type limClock struct{ ns atomic.Int64 }

func newLimClock() *limClock {
	c := &limClock{}
	c.ns.Store(time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC).UnixNano())
	return c
}

func (c *limClock) Now() time.Time          { return time.Unix(0, c.ns.Load()).UTC() }
func (c *limClock) Advance(d time.Duration) { c.ns.Add(int64(d)) }

type limDoorFixture struct {
	proxy *MCPProxyServer
	rt    *runtime.Runtime
	up    *countingUpstream
	clock *limClock
}

// limDoorTools: "act" (read) is what the doors call; "edit" (write) is for the
// token-permission gate; "held" is pending approval; "off" is disabled on the
// server; "strict" has an argument schema that requires "x".
func limDoorTools() []toolSpec {
	held := readSpec("held")
	held.Approval = storage.ToolApprovalStatusPending
	return []toolSpec{readSpec("act"), writeSpec("edit"), held, readSpec("off"), readSpec("strict")}
}

// newLimDoorFixture builds a core over dataDir ("" = a fresh one) whose
// profile limdoor carries `limit: {per_minute: 5}` on every github tool.
func newLimDoorFixture(t *testing.T, dataDir string) *limDoorFixture {
	t.Helper()
	proxy, rt := createTestProxyWithRuntimeCfg(t, nil, func(cfg *config.Config) {
		if dataDir != "" {
			cfg.DataDir = dataDir
		}
		// "off" is disabled by the server config.
		cfg.Servers = []*config.ServerConfig{{Name: "github", Enabled: true, DisabledTools: []string{"off"}}}
		cfg.Profiles = []config.ProfileConfig{{
			Name: limDoorProfile, Servers: []string{"github"}, MaxTier: "destructive",
			CodeExecution: boolPtr(true),
		}}
	})
	up := startCountingUpstream(t, proxy, rt, "github", limDoorTools()...)
	require.NoError(t, proxy.index.IndexTool(&config.ToolMetadata{
		Name: "github:strict", ServerName: "github", Description: "strict",
		ParamsJSON: `{"type":"object","properties":{"x":{"type":"string"}},"required":["x"]}`,
	}))
	if !hasLimitRule(rt) { // a restarted core keeps the rule in force
		setLimitRule(t, rt, policydoc.Limit{PerMinute: 5})
	}
	proxy.mainServer.profileIndexes.warmCurrent(rt.Config())
	proxy.RefreshDirectModeTools()
	clock := newLimClock()
	proxy.policyLimits.setClock(clock.Now)
	return &limDoorFixture{proxy: proxy, rt: rt, up: up, clock: clock}
}

// hasLimitRule reports whether the document in force already has the rule.
func hasLimitRule(rt *runtime.Runtime) bool {
	snap := rt.PolicySnapshot()
	if snap == nil || !snap.Active || snap.Document == nil {
		return false
	}
	p, ok := snap.Document.Profiles[limDoorProfile]
	if !ok || p.Rules == nil {
		return false
	}
	for _, r := range *p.Rules {
		if r.ID == limDoorRule {
			return true
		}
	}
	return false
}

// setLimitRule makes limDoorRule the profile's only rule, with limit l.
func setLimitRule(t *testing.T, rt *runtime.Runtime, l policydoc.Limit) {
	t.Helper()
	if snap := rt.PolicySnapshot(); snap == nil || !snap.Active {
		_, err := rt.RunPolicyMigration()
		require.NoError(t, err)
	}
	snap := rt.PolicySnapshot()
	_, err := rt.MutatePolicy(context.Background(), runtime.Actor{Kind: "api_key"}, runtime.PolicySourceREST, snap.Revision,
		func(doc *policydoc.Document) (runtime.ChangeHint, error) {
			doc.Requires = []string{policydoc.FeatureLimit}
			p := doc.Profiles[limDoorProfile]
			lim := l
			p.Rules = &[]policydoc.Rule{{ID: limDoorRule, Effect: policydoc.EffectLimit, Tools: []string{"github:*"}, Limit: &lim}}
			doc.Profiles[limDoorProfile] = p
			return runtime.ChangeHint{Kind: profile.ChangeUpdate, Profile: limDoorProfile}, nil
		})
	require.NoError(t, err)
}

// limToken is an agent token pinned (bound) to limdoor.
func limToken(name string, perms ...string) context.Context {
	if len(perms) == 0 {
		perms = []string{auth.PermRead, auth.PermWrite, auth.PermDestructive}
	}
	return withDirectRequestKindBox(auth.WithAuthContext(context.Background(), &auth.AuthContext{
		Type: auth.AuthTypeAgent, AgentName: name, TokenPrefix: "mcp_agt_lim",
		AllowedServers: []string{"*"}, Permissions: perms, ProfilePin: limDoorProfile,
	}))
}

// limURLToken is an unpinned agent token that selects limdoor by URL.
func (f *limDoorFixture) limURLToken(name string) context.Context {
	ctx := auth.WithAuthContext(context.Background(), &auth.AuthContext{
		Type: auth.AuthTypeAgent, AgentName: name, TokenPrefix: "mcp_agt_url",
		AllowedServers: []string{"*"}, Permissions: []string{auth.PermRead, auth.PermWrite, auth.PermDestructive},
	})
	return withDirectRequestKindBox(profile.WithProfileScope(ctx, f.proxy.profileScopeForSlug(limDoorProfile)))
}

// limOutcome is what a door answered.
type limOutcome struct {
	refused bool
	text    string
	body    map[string]any
}

type limDoor struct {
	name string
	call func(t *testing.T, f *limDoorFixture, ctx context.Context, tool string, args map[string]any) limOutcome
}

func limCallTool(variant string) func(t *testing.T, f *limDoorFixture, ctx context.Context, tool string, args map[string]any) limOutcome {
	return func(t *testing.T, f *limDoorFixture, ctx context.Context, tool string, args map[string]any) limOutcome {
		raw, err := json.Marshal(args)
		require.NoError(t, err)
		wrapper := mustJSON(t, map[string]any{"name": "github:" + tool, "args_json": string(raw)})
		var res *mcp.CallToolResult
		switch variant {
		case "write":
			res, err = f.proxy.handleCallToolWrite(ctx, callRequest(t, "call_tool_write", wrapper))
		default:
			res, err = f.proxy.handleCallToolRead(ctx, callRequest(t, "call_tool_read", wrapper))
		}
		o := toolResultOutcome(t, res, err)
		return limOutcome(o)
	}
}

func limDoors() []limDoor {
	return []limDoor{
		{name: "call_tool_read", call: limCallTool("read")},
		{name: "direct", call: func(t *testing.T, f *limDoorFixture, ctx context.Context, tool string, args map[string]any) limOutcome {
			name := FormatDirectToolName("github", tool)
			st := f.proxy.directServer.GetTool(name)
			require.NotNil(t, st, "direct tool %s", name)
			setDirectRequestKind(ctx, directRequestKindCall)
			res, err := st.Handler(ctx, callRequest(t, name, mustJSON(t, args)))
			o := toolResultOutcome(t, res, err)
			return limOutcome(o)
		}},
		{name: "single_server", call: func(t *testing.T, f *limDoorFixture, ctx context.Context, tool string, args map[string]any) limOutcome {
			single := f.proxy.SingleServerMCP("github")
			require.NotNil(t, single)
			st := single.GetTool(tool)
			require.NotNil(t, st, "single-server tool %s", tool)
			setDirectRequestKind(ctx, directRequestKindCall)
			res, err := st.Handler(ctx, callRequest(t, tool, mustJSON(t, args)))
			o := toolResultOutcome(t, res, err)
			return limOutcome(o)
		}},
		{name: "code_execution", call: func(t *testing.T, f *limDoorFixture, ctx context.Context, tool string, args map[string]any) limOutcome {
			code := fmt.Sprintf(`var r = call_tool("github", %q, %s); r`, tool, mustJSON(t, args))
			res, err := f.proxy.handleCodeExecution(ctx, callRequest(t, "code_execution", mustJSON(t, map[string]any{"code": code})))
			require.NoError(t, err)
			require.NotNil(t, res)
			text := ""
			if len(res.Content) > 0 {
				if tc, ok := res.Content[0].(mcp.TextContent); ok {
					text = tc.Text
				}
			}
			var env struct {
				Value struct {
					OK    bool `json:"ok"`
					Error struct {
						Message string `json:"message"`
					} `json:"error"`
				} `json:"value"`
			}
			require.NoError(t, json.Unmarshal([]byte(text), &env), text)
			return limOutcome{refused: !env.Value.OK, text: env.Value.Error.Message}
		}},
	}
}

// requireRateLimited checks a refusal by the limit rule.
func requireRateLimited(t *testing.T, door string, out limOutcome) {
	t.Helper()
	require.True(t, out.refused, "%s: the sixth call was admitted", door)
	require.Contains(t, out.text, fmt.Sprintf("%q", limDoorRule), "%s: refusal names the rule: %s", door, out.text)
	require.NotContains(t, out.text, limDoorProfile, "%s: refusal never names the profile", door)
	require.Contains(t, out.text, "retry in", "%s: refusal says when to retry: %s", door, out.text)
	if out.body != nil {
		require.Equal(t, policydoc.ReasonRateLimited, out.body["reason"], door)
		rule, _ := out.body["rule"].(map[string]any)
		require.Equal(t, limDoorRule, rule["id"], door)
		require.Equal(t, policydoc.EffectLimit, rule["effect"], door)
		retry, ok := out.body["retry_after_seconds"].(int)
		require.True(t, ok, "%s: retry_after_seconds missing: %v", door, out.body)
		require.Greater(t, retry, 0)
		require.LessOrEqual(t, retry, 3600)
	}
}

// TestPolicyLimit_SixthCallRefusedOnEveryDoor: five calls pass, the sixth is
// refused rate_limited and never reaches the upstream, on every door.
func TestPolicyLimit_SixthCallRefusedOnEveryDoor(t *testing.T) {
	f := newLimDoorFixture(t, "")
	for _, door := range limDoors() {
		t.Run(door.name, func(t *testing.T) {
			f.clock.Advance(2 * time.Minute) // a fresh window for this door
			ctx := limToken("lim-" + door.name)
			for i := 0; i < 5; i++ {
				before := f.calls("act")
				out := door.call(t, f, ctx, "act", map[string]any{})
				require.False(t, out.refused, "%s: call %d refused: %s", door.name, i+1, out.text)
				require.Equal(t, before+1, f.calls("act"), "%s: call %d must dispatch once", door.name, i+1)
				f.clock.Advance(time.Second)
			}
			before := f.calls("act")
			out := door.call(t, f, ctx, "act", map[string]any{})
			requireRateLimited(t, door.name, out)
			require.Equal(t, before, f.calls("act"), "%s: the refused call reached the upstream", door.name)
			if id := decisionIDFromText(out.text); id != "" {
				rec, err := f.rt.StorageManager().GetActivity(id)
				require.NoError(t, err)
				require.NotNil(t, rec.PolicyRule)
				require.Equal(t, limDoorRule, rec.PolicyRule.RuleID)
				require.Equal(t, policydoc.ReasonRateLimited, rec.PolicyRule.Reason)
			} else {
				require.Equal(t, "code_execution", door.name, "%s: refusal carries a decision id: %s", door.name, out.text)
			}
			// The window slides: once the first call leaves it, one more passes.
			f.clock.Advance(56 * time.Second)
			out = door.call(t, f, ctx, "act", map[string]any{})
			require.False(t, out.refused, "%s: a unit freed by the sliding window: %s", door.name, out.text)
		})
	}

	t.Run("rest_replay", func(t *testing.T) {
		f.clock.Advance(2 * time.Minute)
		mainSrv := f.proxy.mainServer
		mainSrv.mcpProxy = f.proxy
		seedReplayableCallWithID(t, f.proxy, mainSrv, "lim-seed", "github", "act", f.up.URL, readSpec("act").Annotations)
		ctx := limToken("lim-replay")
		for i := 0; i < 6; i++ {
			id := fmt.Sprintf("lim-replay-%d", i)
			recordLimReplayable(t, f, id, "act")
			before := f.calls("act")
			_, err := mainSrv.ReplayToolCall(ctx, id, nil)
			if i < 5 {
				require.NoError(t, err, "replay %d", i+1)
				require.Equal(t, before+1, f.calls("act"))
				continue
			}
			require.Error(t, err, "the sixth replay was admitted")
			require.Equal(t, before, f.calls("act"), "the refused replay reached the upstream")
			var blocked *profile.ToolBlockedError
			require.ErrorAs(t, err, &blocked)
			require.NotNil(t, blocked.Policy)
			require.Equal(t, policydoc.ReasonRateLimited, blocked.Policy["reason"])
			rule, _ := blocked.Policy["rule"].(map[string]any)
			require.Equal(t, limDoorRule, rule["id"])
			require.Greater(t, blocked.Policy["retry_after_seconds"], 0)
		}
	})
}

func recordLimReplayable(t *testing.T, f *limDoorFixture, id, tool string) {
	t.Helper()
	sm := f.rt.StorageManager()
	identity, err := sm.RegisterServerIdentity(&config.ServerConfig{Name: "github", URL: f.up.URL, Protocol: "streamable-http", Enabled: true}, "")
	require.NoError(t, err)
	require.NoError(t, sm.RecordToolCall(&storage.ToolCallRecord{
		ID: id, ServerID: identity.ID, ServerName: "github", ToolName: tool,
		Arguments: map[string]any{}, Timestamp: time.Now(), Annotations: readSpec(tool).Annotations,
	}))
}

// TestPolicyLimit_DoorsShareOneBudget: switching door grants no fresh unit.
func TestPolicyLimit_DoorsShareOneBudget(t *testing.T) {
	f := newLimDoorFixture(t, "")
	ctx := limToken("lim-shared")
	doors := limDoors()
	for i := 0; i < 5; i++ {
		d := doors[i%len(doors)]
		out := d.call(t, f, ctx, "act", map[string]any{})
		require.False(t, out.refused, "%s: call %d refused: %s", d.name, i+1, out.text)
	}
	for _, d := range doors {
		before := f.calls("act")
		requireRateLimited(t, d.name, d.call(t, f, ctx, "act", map[string]any{}))
		require.Equal(t, before, f.calls("act"))
	}
}

// TestPolicyLimit_SeparateBudgets: a bound (pinned) token and a token that
// selects the profile by URL each have their own budget (FR-019).
func TestPolicyLimit_SeparateBudgets(t *testing.T) {
	f := newLimDoorFixture(t, "")
	door := limDoors()[0]
	bound := limToken("lim-bound")
	byURL := f.limURLToken("lim-url")
	for i := 0; i < 5; i++ {
		require.False(t, door.call(t, f, bound, "act", map[string]any{}).refused)
	}
	requireRateLimited(t, "bound", door.call(t, f, bound, "act", map[string]any{}))
	for i := 0; i < 5; i++ {
		out := door.call(t, f, byURL, "act", map[string]any{})
		require.False(t, out.refused, "URL-selected token call %d: %s", i+1, out.text)
	}
	requireRateLimited(t, "url", door.call(t, f, byURL, "act", map[string]any{}))
}

// TestPolicyLimit_RestartResets: budgets live in memory, never in the data
// directory: a new core over a copy of the spent core's data directory (its
// database and policy file, the same revision in force) starts with every
// budget empty.
func TestPolicyLimit_RestartResets(t *testing.T) {
	dir := t.TempDir()
	f := newLimDoorFixture(t, dir)
	door := limDoors()[0]
	ctx := limToken("lim-restart")
	for i := 0; i < 5; i++ {
		require.False(t, door.call(t, f, ctx, "act", map[string]any{}).refused)
	}
	requireRateLimited(t, "before restart", door.call(t, f, ctx, "act", map[string]any{}))

	copyDir := t.TempDir()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		src := filepath.Join(dir, e.Name())
		dst := filepath.Join(copyDir, e.Name())
		if e.Name() == "config.db" {
			// A consistent snapshot of the open database.
			require.NoError(t, f.rt.StorageManager().GetDB().View(func(tx *bbolt.Tx) error { return tx.CopyFile(dst, 0o600) }))
			continue
		}
		raw, err := os.ReadFile(src)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(dst, raw, 0o600))
	}
	rev := f.rt.PolicySnapshot().Revision

	g := newLimDoorFixture(t, copyDir)
	require.Equal(t, rev, g.rt.PolicySnapshot().Revision, "the restarted core has the same revision in force")
	g.clock.ns.Store(f.clock.ns.Load()) // same instant: only the restart differs
	for i := 0; i < 5; i++ {
		out := door.call(t, g, ctx, "act", map[string]any{})
		require.False(t, out.refused, "after restart call %d: %s", i+1, out.text)
	}
	requireRateLimited(t, "after restart", door.call(t, g, ctx, "act", map[string]any{}))
}

// TestPolicyLimit_LaterGateGivesTheUnitBack: a call the policy admitted and a
// later gate refused (token permission, tool approval, disabled tool,
// argument schema) does not spend a unit; a call the upstream itself fails
// was dispatched and keeps its charge.
func TestPolicyLimit_LaterGateGivesTheUnitBack(t *testing.T) {
	f := newLimDoorFixture(t, "")
	readOnly := limToken("lim-later", auth.PermRead)
	full := limToken("lim-later")
	read := limCallTool("read")
	for i := 0; i < 4; i++ {
		require.False(t, read(t, f, full, "act", map[string]any{}).refused)
	}
	refusedLater := []struct {
		name string
		call func() limOutcome
	}{
		{"token permission", func() limOutcome { return limCallTool("write")(t, f, readOnly, "edit", map[string]any{}) }},
		{"tool approval", func() limOutcome { return read(t, f, full, "held", map[string]any{}) }},
		{"disabled tool", func() limOutcome { return read(t, f, full, "off", map[string]any{}) }},
		{"argument schema", func() limOutcome { return read(t, f, full, "strict", map[string]any{}) }},
		{"nested token permission", func() limOutcome { return limDoors()[3].call(t, f, readOnly, "edit", map[string]any{}) }},
	}
	for _, c := range refusedLater {
		for i := 0; i < 3; i++ {
			out := c.call()
			require.True(t, out.refused, "%s: must be refused", c.name)
			require.NotContains(t, out.text, limDoorRule, "%s: refused by its own gate, not the limit: %s", c.name, out.text)
		}
	}
	for _, tool := range []string{"edit", "held", "off", "strict"} {
		require.Zero(t, f.calls(tool), "%s reached the upstream", tool)
	}
	// Four units spent, so one is left.
	require.False(t, read(t, f, full, "act", map[string]any{}).refused, "a later gate's refusal kept its unit")
	requireRateLimited(t, "after the fifth", read(t, f, full, "act", map[string]any{}))

	// A dispatched call the upstream fails keeps its charge.
	f.clock.Advance(2 * time.Minute)
	failing := "upstream says no"
	f.up.errBody.Store(&failing)
	for i := 0; i < 5; i++ {
		out := read(t, f, full, "act", map[string]any{})
		require.True(t, out.refused)
		require.Contains(t, out.text, failing)
	}
	f.up.errBody.Store(nil)
	before := f.calls("act")
	requireRateLimited(t, "after upstream failures", read(t, f, full, "act", map[string]any{}))
	require.Equal(t, before, f.calls("act"))
}

// TestPolicyLimit_ConcurrentLastUnit: with one unit left, concurrent calls
// dispatch exactly one (run under -race; one clock instant, no sleeps).
func TestPolicyLimit_ConcurrentLastUnit(t *testing.T) {
	f := newLimDoorFixture(t, "")
	read := limCallTool("read")
	for i := 0; i < 4; i++ {
		require.False(t, read(t, f, limToken("lim-race"), "act", map[string]any{}).refused)
	}
	before := f.calls("act")
	const n = 12
	wrapper := mustJSON(t, map[string]any{"name": "github:act", "args_json": "{}"})
	direct := f.proxy.directServer.GetTool(FormatDirectToolName("github", "act"))
	require.NotNil(t, direct)
	results := make([]*mcp.CallToolResult, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx := limToken("lim-race")
			<-start
			if i%2 == 0 {
				results[i], errs[i] = f.proxy.handleCallToolRead(ctx, callRequest(t, "call_tool_read", wrapper))
				return
			}
			setDirectRequestKind(ctx, directRequestKindCall)
			results[i], errs[i] = direct.Handler(ctx, callRequest(t, "github__act", []byte("{}")))
		}(i)
	}
	close(start)
	wg.Wait()
	admitted, limited := 0, 0
	for i := range results {
		out := toolResultOutcome(t, results[i], errs[i])
		switch {
		case !out.refused:
			admitted++
		case strings.Contains(out.text, limDoorRule):
			limited++
		}
	}
	require.Equal(t, 1, admitted, "exactly one call takes the last unit")
	require.Equal(t, n-1, limited)
	require.Equal(t, before+1, f.calls("act"))
}

// TestPolicyLimit_NeverWidens: a limit rule does not admit what another gate
// refuses (tier cap, a deny rule), and such a refusal takes no unit.
func TestPolicyLimit_NeverWidens(t *testing.T) {
	f := newLimDoorFixture(t, "")
	snap := f.rt.PolicySnapshot()
	_, err := f.rt.MutatePolicy(context.Background(), runtime.Actor{Kind: "api_key"}, runtime.PolicySourceREST, snap.Revision,
		func(doc *policydoc.Document) (runtime.ChangeHint, error) {
			p := doc.Profiles[limDoorProfile]
			p.MaxTier = "read"
			rules := append([]policydoc.Rule{}, *p.Rules...)
			rules = append(rules, policydoc.Rule{ID: "no-off", Effect: policydoc.EffectDeny, Tools: []string{"github:strict"}})
			p.Rules = &rules
			doc.Profiles[limDoorProfile] = p
			return runtime.ChangeHint{Kind: profile.ChangeUpdate, Profile: limDoorProfile}, nil
		})
	require.NoError(t, err)
	f.proxy.mainServer.profileIndexes.warmCurrent(f.rt.Config())
	f.proxy.RefreshDirectModeTools()
	ctx := limToken("lim-widen")
	write := limCallTool("write")
	read := limCallTool("read")
	for i := 0; i < 8; i++ {
		out := write(t, f, ctx, "edit", map[string]any{})
		require.True(t, out.refused, "above the tier cap")
		require.NotContains(t, out.text, limDoorRule)
		out = read(t, f, ctx, "strict", map[string]any{"x": "y"})
		require.True(t, out.refused, "denied by rule")
		require.NotContains(t, out.text, limDoorRule)
	}
	require.Zero(t, f.calls("edit"))
	require.Zero(t, f.calls("strict"))
	for i := 0; i < 5; i++ {
		require.False(t, read(t, f, ctx, "act", map[string]any{}).refused, "refusals by other gates took units")
	}
	requireRateLimited(t, "sixth", read(t, f, ctx, "act", map[string]any{}))
}

// TestPolicyLimit_RevisionChangeSyncs: changing the rule's unit starts its
// budget spent for one window of the new unit; lowering the limit keeps the
// calls counted; removing the rule drops its budget.
func TestPolicyLimit_RevisionChangeSyncs(t *testing.T) {
	f := newLimDoorFixture(t, "")
	ctx := limToken("lim-sync")
	read := limCallTool("read")
	for i := 0; i < 2; i++ {
		require.False(t, read(t, f, ctx, "act", map[string]any{}).refused)
	}
	setLimitRule(t, f.rt, policydoc.Limit{PerMinute: 2})
	requireRateLimited(t, "lowered to 2", read(t, f, ctx, "act", map[string]any{}))

	setLimitRule(t, f.rt, policydoc.Limit{PerHour: 100})
	out := read(t, f, ctx, "act", map[string]any{})
	requireRateLimited(t, "unit changed", out)
	f.clock.Advance(59 * time.Minute)
	requireRateLimited(t, "still inside the new window", read(t, f, ctx, "act", map[string]any{}))
	f.clock.Advance(2 * time.Minute)
	require.False(t, read(t, f, ctx, "act", map[string]any{}).refused, "the spent window ended")

	// Removing the rule drops its budget: a rule added back under the same
	// id starts empty (the revision in between is synced by any call).
	setLimitRule(t, f.rt, policydoc.Limit{PerHour: 1})
	requireRateLimited(t, "spent at 1 an hour", read(t, f, ctx, "act", map[string]any{}))
	snap := f.rt.PolicySnapshot()
	_, err := f.rt.MutatePolicy(context.Background(), runtime.Actor{Kind: "api_key"}, runtime.PolicySourceREST, snap.Revision,
		func(doc *policydoc.Document) (runtime.ChangeHint, error) {
			p := doc.Profiles[limDoorProfile]
			p.Rules = &[]policydoc.Rule{}
			doc.Profiles[limDoorProfile] = p
			return runtime.ChangeHint{Kind: profile.ChangeUpdate, Profile: limDoorProfile}, nil
		})
	require.NoError(t, err)
	require.False(t, read(t, f, ctx, "act", map[string]any{}).refused, "no rule, no limit")
	setLimitRule(t, f.rt, policydoc.Limit{PerHour: 1})
	require.False(t, read(t, f, ctx, "act", map[string]any{}).refused, "the re-added rule starts with a fresh budget")
	requireRateLimited(t, "re-added rule spent", read(t, f, ctx, "act", map[string]any{}))
}

// TestPolicyLimit_PreviewsNeverCharge: explain (EvaluateCall) and a
// suggestion's verification preview the live budget and take no unit.
func TestPolicyLimit_PreviewsNeverCharge(t *testing.T) {
	f := newLimDoorFixture(t, "")
	// The profile subject explains as the anonymous caller; the door calls
	// below are anonymous calls that select the profile by URL.
	anon := withDirectRequestKindBox(profile.WithProfileScope(context.Background(), f.proxy.profileScopeForSlug(limDoorProfile)))
	ev := func() CallEvaluation {
		e, err := f.proxy.NewAccessEvaluator(profile.AccessSubject{Kind: profile.AccessSubjectProfile, Profile: limDoorProfile})
		require.NoError(t, err)
		return e.EvaluateCall(f.rt.PolicySnapshot().Compiled, "github", "act", map[string]any{})
	}
	for i := 0; i < 10; i++ {
		ce := ev()
		require.True(t, ce.Callable, "explain %d: %+v", i, ce)
	}
	read := limCallTool("read")
	for i := 0; i < 5; i++ {
		out := read(t, f, anon, "act", map[string]any{})
		require.False(t, out.refused, "explain took units: call %d: %s", i+1, out.text)
	}
	out := read(t, f, anon, "act", map[string]any{})
	requireRateLimited(t, "anonymous sixth", out)

	// Explain now previews the spent budget.
	ce := ev()
	require.False(t, ce.Callable)
	require.Equal(t, CallGatePolicy, ce.Gate)
	require.NotNil(t, ce.Decision)
	require.Equal(t, policydoc.ReasonRateLimited, ce.Decision.Reason)

	// A suggestion for the refusal raises the limit, verified against the
	// live budget (and charging nothing).
	id := decisionIDFromText(out.text)
	require.NotEmpty(t, id)
	sug, err := f.proxy.SuggestFromRefusal(auth.WithAuthContext(context.Background(), auth.AdminContext()), id)
	require.NoError(t, err)
	require.NotNil(t, sug)
	raw, _ := json.Marshal(sug)
	require.Contains(t, string(raw), `"per_minute":10`, "a raise-the-limit candidate: %s", raw)
	requireRateLimited(t, "after suggest", read(t, f, anon, "act", map[string]any{}))
}

// calls is how many calls of github:tool reached the upstream.
func (f *limDoorFixture) calls(tool string) int { return len(f.up.argsOf(tool)) }

// TestPolicyLimit_UnitChangeWindowStartsAtPublication: the spent window of a
// unit change starts when the revision is put in force, not at the rule's
// next call (the store syncs on every publish).
func TestPolicyLimit_UnitChangeWindowStartsAtPublication(t *testing.T) {
	f := newLimDoorFixture(t, "")
	ctx := limToken("lim-publish")
	read := limCallTool("read")
	require.False(t, read(t, f, ctx, "act", map[string]any{}).refused)
	setLimitRule(t, f.rt, policydoc.Limit{PerHour: 100})
	f.clock.Advance(61 * time.Minute) // no call in between
	out := read(t, f, ctx, "act", map[string]any{})
	require.False(t, out.refused, "the window began at publication and has ended: %s", out.text)
}

// TestPolicyLimit_CallToolsBatch: a call_tools batch of seven charges each
// element: five dispatch, two are refused rate_limited.
func TestPolicyLimit_CallToolsBatch(t *testing.T) {
	f := newLimDoorFixture(t, "")
	elems := make([]string, 7)
	for i := range elems {
		elems[i] = `{server: "github", tool: "act", args: {}}`
	}
	code := "call_tools([" + strings.Join(elems, ",") + "])"
	res, err := f.proxy.handleCodeExecution(limToken("lim-batch"), callRequest(t, "code_execution", mustJSON(t, map[string]any{"code": code})))
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Len(t, res.Content, 1)
	text := res.Content[0].(mcp.TextContent).Text
	var env struct {
		Value []struct {
			OK    bool `json:"ok"`
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"value"`
	}
	require.NoError(t, json.Unmarshal([]byte(text), &env), text)
	require.Len(t, env.Value, 7)
	ok, limited := 0, 0
	for _, v := range env.Value {
		switch {
		case v.OK:
			ok++
		case strings.Contains(v.Error.Message, limDoorRule):
			limited++
		}
	}
	require.Equal(t, 5, ok, text)
	require.Equal(t, 2, limited, text)
	require.Equal(t, 5, f.calls("act"))
}

// TestPolicyLimit_SuggestVerifiesTheCallersBudget: a suggestion for an
// administrator's rate-limited call verifies against the administrator's
// budget, not the anonymous one, so it still offers the raise.
func TestPolicyLimit_SuggestVerifiesTheCallersBudget(t *testing.T) {
	f := newLimDoorFixture(t, "")
	admin := withDirectRequestKindBox(profile.WithProfileScope(auth.WithAuthContext(context.Background(), auth.AdminContext()), f.proxy.profileScopeForSlug(limDoorProfile)))
	read := limCallTool("read")
	var out limOutcome
	for i := 0; i < 6; i++ {
		out = read(t, f, admin, "act", map[string]any{})
	}
	requireRateLimited(t, "admin sixth", out)
	id := decisionIDFromText(out.text)
	require.NotEmpty(t, id)
	rec, err := f.rt.StorageManager().GetActivity(id)
	require.NoError(t, err)
	require.Equal(t, "admin", rec.PolicyRule.CallerKind)
	sug, err := f.proxy.SuggestFromRefusal(auth.WithAuthContext(context.Background(), auth.AdminContext()), id)
	require.NoError(t, err)
	raw, _ := json.Marshal(sug)
	require.Contains(t, string(raw), `"per_minute":10`, "a raise-the-limit candidate for the administrator: %s", raw)
}

// TestPolicyLimit_ReplayPlaceholderKeepsNoUnit: a replay of a record whose
// stored arguments were cut, without replacement arguments, is refused by
// the runtime before dispatch and gives its unit back.
func TestPolicyLimit_ReplayPlaceholderKeepsNoUnit(t *testing.T) {
	f := newLimDoorFixture(t, "")
	mainSrv := f.proxy.mainServer
	mainSrv.mcpProxy = f.proxy
	seedReplayableCallWithID(t, f.proxy, mainSrv, "lim-cut-seed", "github", "act", f.up.URL, readSpec("act").Annotations)
	ctx := limToken("lim-cut")
	sm := f.rt.StorageManager()
	identity, err := sm.RegisterServerIdentity(&config.ServerConfig{Name: "github", URL: f.up.URL, Protocol: "streamable-http", Enabled: true}, "")
	require.NoError(t, err)
	require.NoError(t, sm.RecordToolCall(&storage.ToolCallRecord{
		ID: "lim-cut", ServerID: identity.ID, ServerName: "github", ToolName: "act",
		Arguments: map[string]any{"_truncated": true}, ArgumentsTruncated: true,
		Timestamp: time.Now(), Annotations: readSpec("act").Annotations,
	}))
	for i := 0; i < 4; i++ {
		recordLimReplayable(t, f, fmt.Sprintf("lim-ok-%d", i), "act")
		_, err := mainSrv.ReplayToolCall(ctx, fmt.Sprintf("lim-ok-%d", i), nil)
		require.NoError(t, err)
	}
	before := f.calls("act")
	for i := 0; i < 3; i++ {
		_, err := mainSrv.ReplayToolCall(ctx, "lim-cut", nil)
		require.Error(t, err, "a cut record without replacement arguments is refused")
		require.NotContains(t, err.Error(), limDoorRule)
	}
	require.Equal(t, before, f.calls("act"))
	recordLimReplayable(t, f, "lim-ok-5", "act")
	_, err = mainSrv.ReplayToolCall(ctx, "lim-ok-5", nil)
	require.NoError(t, err, "the refused placeholders kept units")
	recordLimReplayable(t, f, "lim-ok-6", "act")
	_, err = mainSrv.ReplayToolCall(ctx, "lim-ok-6", nil)
	var blocked *profile.ToolBlockedError
	require.ErrorAs(t, err, &blocked)
	require.Equal(t, policydoc.ReasonRateLimited, blocked.Policy["reason"])
}

// TestPolicyLimit_UnitCountsFromDispatch: the unit of an admitted call
// counts from the moment it is sent upstream, not from its decision. The
// clock steps 10 s on every read (one read to decide, one to dispatch).
func TestPolicyLimit_UnitCountsFromDispatch(t *testing.T) {
	f := newLimDoorFixture(t, "")
	setLimitRule(t, f.rt, policydoc.Limit{PerMinute: 1})
	var reads atomic.Int64
	base := f.clock.Now()
	f.proxy.policyLimits.setClock(func() time.Time {
		return base.Add(time.Duration(reads.Add(1)-1) * 10 * time.Second)
	})
	read := limCallTool("read")
	ctx := limToken("lim-stamp")
	// Decided at 0, past the door's gates at 10, handed to the upstream
	// connection at 20 (after any admission queue).
	require.False(t, read(t, f, ctx, "act", map[string]any{}).refused)
	require.EqualValues(t, 3, reads.Load(), "decision, door dispatch and transport hand-off each read the clock")
	f.proxy.policyLimits.setClock(func() time.Time { return base.Add(40 * time.Second) })
	out := read(t, f, ctx, "act", map[string]any{})
	requireRateLimited(t, "second", out)
	require.Contains(t, out.text, "retry in 40 s", "the unit counts from the hand-off at 20: %s", out.text)
}

// TestPolicyLimit_StaleSyncNeverGoesBack: a request that read an older
// revision (one without the limit rule) and syncs it late must not drop the
// budgets the current revision charged.
func TestPolicyLimit_StaleSyncNeverGoesBack(t *testing.T) {
	f := newLimDoorFixture(t, "")
	cur := f.rt.PolicySnapshot()
	var old *policydoc.Compiled
	for rev := cur.Revision - 1; rev > 0 && old == nil; rev-- {
		if snap := f.rt.PolicySnapshotAt(rev); snap != nil && snap.Active && snap.Compiled != nil {
			old = snap.Compiled
		}
	}
	require.NotNil(t, old, "an older revision without the limit rule")
	require.Empty(t, old.Profiles[limDoorProfile].Limit)
	ctx := limToken("lim-stale")
	read := limCallTool("read")
	for i := 0; i < 5; i++ {
		require.False(t, read(t, f, ctx, "act", map[string]any{}).refused)
	}
	f.proxy.policyLimits.catchUp(old, f.clock.Now())
	f.proxy.policyLimits.sync(old, f.clock.Now()) // an out-of-order publish callback
	requireRateLimited(t, "after a stale sync", read(t, f, ctx, "act", map[string]any{}))
}

// TestPolicyLimit_UnknownToolAndExplainChargeNothing: a call to a tool the
// proxy does not know is refused before dispatch and keeps no unit, and
// explain (the call view, with and without sample arguments, of a known and
// an unknown tool, for a caller with no bound profile) never takes one.
func TestPolicyLimit_UnknownToolAndExplainChargeNothing(t *testing.T) {
	f := newLimDoorFixture(t, "")
	anon := withDirectRequestKindBox(profile.WithProfileScope(context.Background(), f.proxy.profileScopeForSlug(limDoorProfile)))
	read := limCallTool("read")
	for i := 0; i < 4; i++ {
		require.False(t, read(t, f, anon, "act", map[string]any{}).refused)
	}
	for i := 0; i < 3; i++ {
		out := read(t, f, anon, "nosuch", map[string]any{})
		require.True(t, out.refused, "an unknown tool is refused")
		require.NotContains(t, out.text, limDoorRule, "refused before the limit: %s", out.text)
	}
	compiled := f.rt.PolicySnapshot().Compiled
	ev, err := f.proxy.NewAccessEvaluator(profile.AccessSubject{Kind: profile.AccessSubjectProfile, Profile: limDoorProfile})
	require.NoError(t, err)
	withArgs := runtime.WithExplainArguments(context.Background(), map[string]any{})
	for i := 0; i < 10; i++ {
		for _, tool := range []string{"github:act", "github:nosuch"} {
			require.NotNil(t, f.proxy.explainCall(context.Background(), ev, compiled, tool), "call view for %s", tool)
			require.NotNil(t, f.proxy.explainCall(withArgs, ev, compiled, tool), "call view for %s with arguments", tool)
		}
	}
	// One unit left: the unknown-tool refusals and explain took none.
	require.False(t, read(t, f, anon, "act", map[string]any{}).refused, "a pre-dispatch refusal or explain kept a unit")
	requireRateLimited(t, "after the fifth", read(t, f, anon, "act", map[string]any{}))
	require.Zero(t, f.calls("nosuch"))
}

// TestPolicyLimit_ScopedExplainPreviewsItsOwnBudget: a scoped caller that
// explains its own call previews its own budget, never another caller's:
// the anonymous callers of a profile spent their budget, a token on the same
// profile explains the tool as allowed and its call passes.
func TestPolicyLimit_ScopedExplainPreviewsItsOwnBudget(t *testing.T) {
	f := newLimDoorFixture(t, "")
	anon := withDirectRequestKindBox(profile.WithProfileScope(context.Background(), f.proxy.profileScopeForSlug(limDoorProfile)))
	read := limCallTool("read")
	for i := 0; i < 5; i++ {
		require.False(t, read(t, f, anon, "act", map[string]any{}).refused)
	}
	requireRateLimited(t, "anonymous sixth", read(t, f, anon, "act", map[string]any{}))

	compiled := f.rt.PolicySnapshot().Compiled
	ev, err := f.proxy.NewAccessEvaluator(profile.AccessSubject{Kind: profile.AccessSubjectProfile, Profile: limDoorProfile})
	require.NoError(t, err)
	args := runtime.WithExplainArguments(context.Background(), map[string]any{})
	require.Equal(t, policydoc.ReasonRateLimited, f.proxy.explainCall(args, ev, compiled, "github:act").Reason,
		"an administrator explaining the profile subject previews the anonymous budget")

	tok := limToken("lim-explain-self")
	ev, err = f.proxy.NewAccessEvaluator(profile.AccessSubject{Kind: profile.AccessSubjectProfile, Profile: limDoorProfile})
	require.NoError(t, err)
	selfArgs := runtime.WithExplainArguments(tok, map[string]any{})
	view := f.proxy.explainCall(selfArgs, ev, compiled, "github:act")
	require.NotEqual(t, policydoc.ReasonRateLimited, view.Reason, "the token's own budget is unused: %+v", view)
	require.Equal(t, "allowed", view.Decision, "%+v", view)
	require.False(t, read(t, f, tok, "act", map[string]any{}).refused)
}
