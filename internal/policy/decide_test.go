package policy

import (
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// decideDoc is the document the decision tests run against. Profile "ops"
// caps at write; github:delete_repo is destructive, github:push is write.
const decideDoc = `version: mcpproxy.policy/v1
requires: [args, cel]
profiles:
  ops:
    servers: [github, fs, stripe]
    max_tier: write
    unannotated: deny
    rules:
      - {id: no-secret-tools, effect: deny, tools: ["github:*secret*"]}
      - id: no-force-push
        effect: deny
        tools: ["github:push"]
        args: {force: {equals: true}}
      - id: fs-stays-in-workspace
        effect: require
        tools: ["fs:*"]
        args: {path: {path_prefix: ["/work/"]}}
      - id: issues-in-one-repo
        effect: allow
        tools: ["github:delete_repo"]
        args: {repo: {equals: "acme/sandbox"}}
      - {id: refunds, effect: allow, tools: ["stripe:refund"]}
      - id: big-refunds
        effect: deny
        tools: ["stripe:refund"]
        when: 'args.amount > 500'
      - id: writes-need-a-reason
        effect: require
        match: {tier: write}
        args: {reason: {present: true}}
`

func mustCompile(t testing.TB, src string) *Compiled {
	t.Helper()
	// Parse + Compile, not Load: Validate keeps args and cel out of force
	// until the doors enforce them (TestValidate_DecidableButNotEnforced).
	doc, issues := Parse([]byte(src))
	if len(issues) > 0 {
		t.Fatalf("parse: %v", issues)
	}
	c, err := Compile(doc, 7, "")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func call(server, tool string, tier profile.Tier, args map[string]any) CallInput {
	return CallInput{Profile: "ops", Server: server, Tool: tool, Tier: tier, Args: args, Caller: Identity{Kind: "token", Name: "t"}}
}

type wantDecision struct {
	admitted bool
	step     string
	reason   string
	rule     string // "" = no rule
	argPath  string
	kind     string
	cond     bool
}

func checkDecision(t *testing.T, d Decision, w wantDecision) {
	t.Helper()
	if d.Admitted != w.admitted || d.Step != w.step || d.Reason != w.reason {
		t.Fatalf("got admitted=%v step=%q reason=%q, want admitted=%v step=%q reason=%q", d.Admitted, d.Step, d.Reason, w.admitted, w.step, w.reason)
	}
	if w.rule == "" {
		if d.Rule != nil {
			t.Fatalf("got rule %+v, want none", *d.Rule)
		}
		return
	}
	if d.Rule == nil {
		t.Fatalf("got no rule, want %q", w.rule)
	}
	if d.Rule.ID != w.rule || d.Rule.ArgPath != w.argPath || d.Rule.MatcherKind != w.kind || d.Rule.Conditional != w.cond || d.Rule.Profile != "ops" {
		t.Fatalf("got rule %+v, want id=%q path=%q kind=%q conditional=%v", *d.Rule, w.rule, w.argPath, w.kind, w.cond)
	}
	if d.Revision != 7 {
		t.Fatalf("revision %d, want 7", d.Revision)
	}
}

// TestDecideCall_Steps is T078: the steps of spec "How a call is decided".
func TestDecideCall_Steps(t *testing.T) {
	c := mustCompile(t, decideDoc)
	reason := map[string]any{"reason": "x"}
	with := func(kv ...any) map[string]any {
		m := map[string]any{"reason": "x"}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	cases := []struct {
		name string
		in   CallInput
		want wantDecision
	}{
		{"server not in the profile", call("slack", "post", profile.TierRead, nil),
			wantDecision{step: StepServer, reason: string(profile.ReasonServerNotInProfile)}},
		{"unconditional deny names its rule", call("github", "read_secret", profile.TierRead, reason),
			wantDecision{step: StepDeny, reason: ReasonDeniedByRule, rule: "no-secret-tools"}},
		{"conditional deny holds", call("github", "push", profile.TierWrite, with("force", true)),
			wantDecision{step: StepDeny, reason: ReasonDeniedByRule, rule: "no-force-push", argPath: "force", kind: "equals", cond: true}},
		{"conditional deny fails", call("github", "push", profile.TierWrite, with("force", false)),
			wantDecision{admitted: true, step: StepAdmission}},
		{"conditional deny, argument absent", call("github", "push", profile.TierWrite, reason),
			wantDecision{admitted: true, step: StepAdmission}},
		{"conditional deny unevaluable refuses", call("github", "push", profile.TierWrite, with("force", "yes")),
			wantDecision{step: StepDeny, reason: ReasonRuleUnevaluable, rule: "no-force-push", argPath: "force", kind: "equals", cond: true}},
		{"CEL deny holds", call("stripe", "refund", profile.TierWrite, with("amount", 600.0)),
			wantDecision{step: StepDeny, reason: ReasonDeniedByRule, rule: "big-refunds", kind: MatcherKindWhen, cond: true}},
		{"CEL deny unevaluable (missing field) refuses", call("stripe", "refund", profile.TierWrite, reason),
			wantDecision{step: StepDeny, reason: ReasonRuleUnevaluable, rule: "big-refunds", kind: MatcherKindWhen, cond: true}},
		{"deny beats an unconditional allow", call("stripe", "refund", profile.TierDestructive, with("amount", 900.0)),
			wantDecision{step: StepDeny, reason: ReasonDeniedByRule, rule: "big-refunds", kind: MatcherKindWhen, cond: true}},
		{"unconditional allow above the cap names its rule", call("stripe", "refund", profile.TierDestructive, with("amount", 5.0)),
			wantDecision{admitted: true, step: StepAdmission, rule: "refunds"}},
		{"require fails", call("fs", "write", profile.TierWrite, with("path", "/etc/passwd")),
			wantDecision{step: StepRequire, reason: ReasonRequirementFailed, rule: "fs-stays-in-workspace", argPath: "path", kind: "path_prefix", cond: true}},
		{"require fails when the argument is absent", call("fs", "write", profile.TierWrite, reason),
			wantDecision{step: StepRequire, reason: ReasonRequirementFailed, rule: "fs-stays-in-workspace", argPath: "path", kind: "path_prefix", cond: true}},
		{"require unevaluable refuses", call("fs", "write", profile.TierWrite, with("path", "~/x")),
			wantDecision{step: StepRequire, reason: ReasonRuleUnevaluable, rule: "fs-stays-in-workspace", argPath: "path", kind: "path_prefix", cond: true}},
		{"require holds", call("fs", "write", profile.TierWrite, with("path", "/work/a")),
			wantDecision{admitted: true, step: StepAdmission}},
		{"tier-selected require on a write tool", call("github", "push", profile.TierWrite, map[string]any{}),
			wantDecision{step: StepRequire, reason: ReasonRequirementFailed, rule: "writes-need-a-reason", argPath: "reason", kind: "present", cond: true}},
		{"tier-selected require covers higher tiers", call("github", "delete_repo", profile.TierDestructive, map[string]any{"repo": "acme/sandbox"}),
			wantDecision{step: StepRequire, reason: ReasonRequirementFailed, rule: "writes-need-a-reason", argPath: "reason", kind: "present", cond: true}},
		{"tier-selected require skips lower tiers", call("github", "list", profile.TierRead, nil),
			wantDecision{admitted: true, step: StepAdmission}},
		{"conditional allow holds above the cap", call("github", "delete_repo", profile.TierDestructive, with("repo", "acme/sandbox")),
			wantDecision{admitted: true, step: StepAdmission, rule: "issues-in-one-repo", argPath: "repo", kind: "equals", cond: true}},
		{"allow_conditions_failed", call("github", "delete_repo", profile.TierDestructive, with("repo", "acme/web")),
			wantDecision{step: StepAdmission, reason: ReasonAllowConditionsFailed, rule: "issues-in-one-repo", argPath: "repo", kind: "equals", cond: true}},
		{"allow unevaluable does not admit", call("github", "delete_repo", profile.TierDestructive, with("repo", 5)),
			wantDecision{step: StepAdmission, reason: ReasonRuleUnevaluable, rule: "issues-in-one-repo", argPath: "repo", kind: "equals", cond: true}},
		{"above the cap, no allow rule", call("github", "drop_org", profile.TierDestructive, reason),
			wantDecision{step: StepAdmission, reason: string(profile.ReasonAboveTierCap)}},
		{"unannotated hidden", call("github", "mystery", profile.TierUnannotated, reason),
			wantDecision{step: StepAdmission, reason: string(profile.ReasonUnannotatedHidden)}},
		{"missing profile is deny-all", CallInput{Profile: "nope", Server: "github", Tool: "push", Tier: profile.TierRead},
			wantDecision{step: StepServer, reason: string(profile.ReasonServerNotInProfile)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			checkDecision(t, DecideCall(c, tc.in), tc.want)
		})
	}
	if d := DecideCall(nil, call("github", "push", profile.TierRead, nil)); d.Admitted {
		t.Fatal("nil compiled policy admitted a call")
	}
}

// TestDecideCall_ReportedRuleFirstByID: across unconditional and conditional
// deny rules the reported rule is the first by id (FR-012), and an
// unconditional deny always carries its id.
func TestDecideCall_ReportedRuleFirstByID(t *testing.T) {
	src := func(uncond, cond string) string {
		return fmt.Sprintf(`version: mcpproxy.policy/v1
requires: [args]
profiles:
  ops:
    servers: [github]
    rules:
      - {id: %s, effect: deny, tools: ["github:push"]}
      - id: %s
        effect: deny
        tools: ["github:push"]
        args: {force: {equals: true}}
`, uncond, cond)
	}
	in := call("github", "push", profile.TierWrite, map[string]any{"force": true})
	d := DecideCall(mustCompile(t, src("z", "a")), in)
	checkDecision(t, d, wantDecision{step: StepDeny, reason: ReasonDeniedByRule, rule: "a", argPath: "force", kind: "equals", cond: true})
	d = DecideCall(mustCompile(t, src("a", "z")), in)
	checkDecision(t, d, wantDecision{step: StepDeny, reason: ReasonDeniedByRule, rule: "a"})
	// An unevaluable rule that sorts first is the reported one.
	in.Args = map[string]any{"force": "yes"}
	d = DecideCall(mustCompile(t, src("z", "a")), in)
	checkDecision(t, d, wantDecision{step: StepDeny, reason: ReasonRuleUnevaluable, rule: "a", argPath: "force", kind: "equals", cond: true})
}

// TestDecideCall_ConditionsAreAllOrNothing: one unevaluable part makes the
// whole condition unevaluable, even when another part fails.
func TestDecideCall_ConditionsAreAllOrNothing(t *testing.T) {
	c := mustCompile(t, `version: mcpproxy.policy/v1
requires: [args, cel]
profiles:
  ops:
    servers: [github]
    rules:
      - id: d
        effect: deny
        tools: ["github:push"]
        args: {a: {equals: "x"}, b: {equals: "y"}}
        when: 'args.c == 1'
`)
	cases := []struct {
		args map[string]any
		want wantDecision
	}{
		{map[string]any{"a": "x", "b": "y", "c": 1.0}, wantDecision{step: StepDeny, reason: ReasonDeniedByRule, rule: "d", argPath: "a", kind: "equals", cond: true}},
		{map[string]any{"a": "no", "b": 5, "c": 1.0}, wantDecision{step: StepDeny, reason: ReasonRuleUnevaluable, rule: "d", argPath: "b", kind: "equals", cond: true}},
		{map[string]any{"a": "no", "b": "y"}, wantDecision{step: StepDeny, reason: ReasonRuleUnevaluable, rule: "d", kind: MatcherKindWhen, cond: true}},
		{map[string]any{"a": "no", "b": "y", "c": 1.0}, wantDecision{admitted: true, step: StepAdmission}},
	}
	for i, tc := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			checkDecision(t, DecideCall(c, call("github", "push", profile.TierRead, tc.args)), tc.want)
		})
	}
}

// shuffledDoc writes a document with the same rules in another order.
func shuffledDoc(r *rand.Rand, rules []string) string {
	order := append([]string(nil), rules...)
	r.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
	return `version: mcpproxy.policy/v1
requires: [args, cel, limit]
profiles:
  ops:
    servers: [github, fs]
    max_tier: write
    rules:
` + strings.Join(order, "")
}

// TestDecideCall_OrderIndependent: the decision and the reported rule do not
// depend on rule order (FR-012), over 100 shuffles.
func TestDecideCall_OrderIndependent(t *testing.T) {
	rules := []string{
		"      - {id: d1, effect: deny, tools: [\"github:push\"], args: {force: {equals: true}}}\n",
		"      - {id: d0, effect: deny, tools: [\"github:*\"], when: 'has(args.danger)'}\n",
		"      - {id: d2, effect: deny, tools: [\"github:nuke\"]}\n",
		"      - {id: r1, effect: require, tools: [\"fs:*\"], args: {path: {path_prefix: [\"/work\"]}}}\n",
		"      - {id: r0, effect: require, match: {tier: write}, args: {reason: {present: true}}}\n",
		"      - {id: a1, effect: allow, tools: [\"github:delete_*\"], args: {repo: {prefix: \"acme/\"}}}\n",
		"      - {id: a0, effect: allow, tools: [\"github:delete_repo\"], args: {repo: {equals: \"acme/x\"}}}\n",
		"      - {id: a2, effect: allow, tools: [\"github:admin\"]}\n",
		"      - {id: l1, effect: limit, tools: [\"github:delete_*\"], args: {repo: {prefix: \"acme/\"}}, limit: {per_minute: 2}}\n",
		"      - {id: l0, effect: limit, match: {tier: destructive}, limit: {per_minute: 3}}\n",
		"      - {id: l2, effect: limit, tools: [\"github:admin\"], when: 'args.reason == \"r\"', limit: {per_hour: 1}}\n",
	}
	calls := []CallInput{
		call("github", "push", profile.TierWrite, map[string]any{"force": true, "danger": 1, "reason": "x"}),
		call("github", "push", profile.TierWrite, map[string]any{"force": "x"}),
		call("github", "nuke", profile.TierRead, nil),
		call("fs", "write", profile.TierWrite, map[string]any{"path": "/etc"}),
		call("fs", "write", profile.TierWrite, map[string]any{"path": "/work/a", "reason": 1}),
		call("github", "delete_repo", profile.TierDestructive, map[string]any{"repo": "acme/x", "reason": "r"}),
		call("github", "delete_repo", profile.TierDestructive, map[string]any{"repo": "other/x", "reason": "r"}),
		call("github", "delete_repo", profile.TierDestructive, map[string]any{"repo": 4, "reason": "r"}),
		call("github", "admin", profile.TierDestructive, map[string]any{"reason": "r"}),
		call("github", "list", profile.TierRead, nil),
	}
	// Each call is made three times against one budget per shuffle (the
	// limit rules spend and report in id order), and once more after the
	// window moved.
	run := func(c *Compiled) []Decision {
		b := NewBudgets()
		var out []Decision
		for _, now := range []time.Time{at(0), at(1), at(2), at(70)} {
			for _, in := range calls {
				out = append(out, DecideCall(c, in, WithBudget(b, now)))
			}
		}
		for _, in := range calls {
			out = append(out, DecideCall(c, in)) // no budget: fail closed, by id
		}
		return out
	}
	base := mustCompile(t, shuffledDoc(rand.New(rand.NewSource(0)), rules))
	want := run(base)
	sawLimit := false
	for _, d := range want {
		if d.Reason == ReasonRateLimited {
			sawLimit = true
		}
	}
	if !sawLimit {
		t.Fatal("setup: no call reached a spent limit")
	}
	r := rand.New(rand.NewSource(149))
	for n := 0; n < 100; n++ {
		c := mustCompile(t, shuffledDoc(r, rules))
		got := run(c)
		for i := range got {
			if !sameDecision(got[i], want[i]) {
				t.Fatalf("shuffle %d, decision %d: got %s, want %s", n, i, describe(got[i]), describe(want[i]))
			}
		}
	}
}

func sameDecision(a, b Decision) bool {
	if a.Admitted != b.Admitted || a.Step != b.Step || a.Reason != b.Reason || a.RetryAfterSeconds != b.RetryAfterSeconds || (a.Rule == nil) != (b.Rule == nil) {
		return false
	}
	return a.Rule == nil || *a.Rule == *b.Rule
}

func describe(d Decision) string {
	s := fmt.Sprintf("{admitted=%v step=%s reason=%s retry=%d", d.Admitted, d.Step, d.Reason, d.RetryAfterSeconds)
	if d.Rule != nil {
		s += fmt.Sprintf(" rule=%+v", *d.Rule)
	}
	return s + "}"
}

// TestListingProjection: steps 2 to 5 without arguments. Conditional deny
// and require are ignored; a conditional allow admits; an unconditional
// deny still hides.
func TestListingProjection(t *testing.T) {
	c := mustCompile(t, decideDoc)
	cp := c.Profiles["ops"]
	cases := []struct {
		server, tool string
		tier         profile.Tier
		want         bool
	}{
		{"github", "push", profile.TierWrite, true},              // conditional deny ignored
		{"fs", "write", profile.TierWrite, true},                 // require ignored
		{"github", "delete_repo", profile.TierDestructive, true}, // conditional allow admits
		{"github", "read_secret", profile.TierRead, false},       // unconditional deny hides
		{"github", "drop_org", profile.TierDestructive, false},   // above the cap
		{"slack", "post", profile.TierRead, false},               // server not in profile
	}
	for _, tc := range cases {
		got, _, _ := cp.Listing.Decide(tc.server, tc.tool, tc.tier)
		if got != tc.want {
			t.Errorf("listing %s:%s = %v, want %v", tc.server, tc.tool, got, tc.want)
		}
		if gotL := DecideListing(c, "ops", tc.server, tc.tool, tc.tier); gotL.Admitted != tc.want {
			t.Errorf("DecideListing %s:%s = %v, want %v", tc.server, tc.tool, gotL.Admitted, tc.want)
		}
	}
	// The call projection does not count the conditional allow.
	if ok, _, _ := cp.Call.Decide("github", "delete_repo", profile.TierDestructive); ok {
		t.Error("call projection admitted a tool only a conditional allow admits")
	}
	// Every rule is kept with its id, per effect, sorted by id.
	ids := func(rs []CompiledRule) []string {
		out := make([]string, len(rs))
		for i := range rs {
			out[i] = rs[i].ID
		}
		return out
	}
	if got := ids(cp.Deny); !sort.StringsAreSorted(got) || strings.Join(got, ",") != "big-refunds,no-force-push,no-secret-tools" {
		t.Errorf("deny rules %v", got)
	}
	if got := ids(cp.Allow); strings.Join(got, ",") != "issues-in-one-repo,refunds" {
		t.Errorf("allow rules %v", got)
	}
	if got := ids(cp.Require); strings.Join(got, ",") != "fs-stays-in-workspace,writes-need-a-reason" {
		t.Errorf("require rules %v", got)
	}
}

// TestDecideCall_EquivalentToSpec108 extends FR-061 to DecideCall: for every
// migrated (unconditional) fixture the call decision equals the Spec 108
// decision of the original profile.
func TestDecideCall_EquivalentToSpec108(t *testing.T) {
	for _, fx := range loadEquivalenceFixtures(t) {
		doc, _ := fixtureDocument(t, fx)
		compiled, err := Compile(doc, 1, "")
		if err != nil {
			t.Fatalf("%s: %v", fx.File, err)
		}
		tools := make([]string, 0, len(fx.Tools)+1)
		for id := range fx.Tools {
			tools = append(tools, id)
		}
		tools = append(tools, "nowhere:tool")
		sort.Strings(tools)
		for i := range fx.Profiles {
			orig := fx.Profiles[i]
			want := profile.Compile(&orig)
			for _, id := range tools {
				server, tool := splitTool(id)
				for _, intrinsic := range []profile.Tier{profile.TierUnannotated, profile.TierRead, profile.TierWrite, profile.TierDestructive} {
					wa, wr, _ := want.Decide(server, tool, intrinsic)
					d := DecideCall(compiled, CallInput{Profile: orig.Name, Server: server, Tool: tool, Tier: intrinsic, Args: map[string]any{"x": 1.0}})
					if d.Admitted != wa {
						t.Errorf("%s/%s %s tier %v: admitted %v, want %v (%s)", fx.File, orig.Name, id, intrinsic, d.Admitted, wa, describe(d))
					}
					if !wa && d.Reason != string(wr) {
						t.Errorf("%s/%s %s tier %v: reason %q, want %q", fx.File, orig.Name, id, intrinsic, d.Reason, wr)
					}
					if wr == profile.ReasonDeniedByRule && (d.Rule == nil || d.Rule.Conditional) {
						t.Errorf("%s/%s %s: unconditional deny without its rule id", fx.File, orig.Name, id)
					}
				}
			}
		}
	}
}

// TestDecideCall_BudgetIsChargedOnce: the call's budget is charged up front
// for every selected rule's paths (or the whole tree with CEL), once; the
// result does not depend on which rule is evaluated first, and a matcher and
// a CEL condition reading the same array do not pay for it twice.
func TestDecideCall_BudgetIsChargedOnce(t *testing.T) {
	big := strings.Repeat("a", maxBudgetBytes)
	t.Run("over-budget paths refuse whatever the rule order", func(t *testing.T) {
		c := mustCompile(t, `version: mcpproxy.policy/v1
requires: [args]
profiles:
  ops:
    servers: [github]
    rules:
      - {id: a, effect: deny, tools: ["github:push"], args: {blob: {equals: "x"}}}
      - {id: b, effect: deny, tools: ["github:push"], args: {tag: {equals: "y"}}}
`)
		// Each path alone fits; together they are one byte over.
		d := DecideCall(c, call("github", "push", profile.TierWrite, map[string]any{"blob": big, "tag": "x"}))
		if d.Admitted || d.Reason != ReasonRuleUnevaluable {
			t.Fatalf("got %s, want refused rule_unevaluable", describe(d))
		}
	})
	t.Run("matcher and CEL share one charge", func(t *testing.T) {
		items := make([]any, 6000)
		for i := range items {
			items[i] = "x"
		}
		c := mustCompile(t, `version: mcpproxy.policy/v1
requires: [args, cel]
profiles:
  ops:
    servers: [github]
    rules:
      - {id: r, effect: require, tools: ["github:push"], args: {items: {max_length: 6000}}, when: 'size(args.items) == 6000'}
`)
		d := DecideCall(c, call("github", "push", profile.TierWrite, map[string]any{"items": items}))
		if !d.Admitted {
			t.Fatalf("got %s, want admitted", describe(d))
		}
	})
}

// TestCompile_OperandsAsWritten: rules are compiled from the document as
// written, never from its canonical round trip.
func TestCompile_OperandsAsWritten(t *testing.T) {
	doc, issues := Parse([]byte("version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  ops:\n    servers: [github]\n    rules:\n      - {id: d, effect: deny, tools: [\"github:push\"], args: {tag: {equals: \"A\\u0085B\"}}}\n"))
	if len(issues) > 0 {
		t.Fatal(issues)
	}
	c, err := Compile(doc, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	d := DecideCall(c, call("github", "push", profile.TierWrite, map[string]any{"tag": "A\u0085B"}))
	if d.Admitted || d.Reason != ReasonDeniedByRule {
		t.Fatalf("got %s, want denied_by_rule", describe(d))
	}
}

// TestCompile_NoAliasAndFaithfulHash: the compiled form owns its operands,
// and the canonical copy (and hash) keep a U+0085 operand.
func TestCompile_NoAliasAndFaithfulHash(t *testing.T) {
	src := "version: mcpproxy.policy/v1\nrequires: [args]\nprofiles:\n  ops:\n    servers: [github]\n    rules:\n      - {id: d, effect: deny, tools: [\"github:push\"], args: {tag: {prefix: \"prod/\"}}}\n"
	doc, _ := Parse([]byte(src))
	c, err := Compile(doc, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	*(*doc.Profiles["ops"].Rules)[0].Args["tag"].Prefix = "sandbox/"
	if d := DecideCall(c, call("github", "push", profile.TierWrite, map[string]any{"tag": "prod/x"})); d.Admitted {
		t.Fatal("editing the source document changed the compiled revision")
	}
	hashOf := func(v string) string {
		d, issues := Parse([]byte(strings.Replace(src, `prefix: "prod/"`, `equals: "`+v+`"`, 1)))
		if len(issues) > 0 {
			t.Fatal(issues)
		}
		h, err := Hash(d)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	if hashOf(`A B`) == hashOf(`A\u0085B`) {
		t.Fatal("U+0085 folded into a space by the canonical form")
	}
}

// TestDecideCall_AllowNeverSpendsRequireBudget: allows are charged after
// deny and require are decided, so removing an allow never widens.
func TestDecideCall_AllowNeverSpendsRequireBudget(t *testing.T) {
	c := mustCompile(t, `version: mcpproxy.policy/v1
requires: [args]
profiles:
  ops:
    servers: [github]
    max_tier: write
    rules:
      - {id: known-repo, effect: require, tools: ["github:push"], args: {repo: {equals: "acme/web"}}}
      - {id: blob-ok, effect: allow, tools: ["github:push"], args: {blob: {max_length: 5}}}
`)
	in := call("github", "push", profile.TierWrite, map[string]any{"repo": "acme/web", "blob": strings.Repeat("a", maxBudgetBytes)})
	if d := DecideCall(c, in); !d.Admitted {
		t.Fatalf("got %s, want admitted by the cap (the allow's budget does not touch the require)", describe(d))
	}
}

// TestDecideCall_AllowsShareOnePerCallBudget: the allow rules' paths are
// charged together (one per-call budget, Spec 127 FR-014); over it every
// allow is unevaluable and the cap decides. An argument named like an
// internal marker changes nothing.
func TestDecideCall_AllowsShareOnePerCallBudget(t *testing.T) {
	c := mustCompile(t, `version: mcpproxy.policy/v1
requires: [args]
profiles:
  ops:
    servers: [github]
    max_tier: write
    rules:
      - {id: a-blob, effect: allow, tools: ["github:delete_repo"], args: {blob: {max_length: 5}}}
      - {id: b-sandbox, effect: allow, tools: ["github:delete_repo"], args: {repo: {equals: "acme/sandbox"}, note: {prefix: ""}}}
`)
	half := strings.Repeat("n", maxBudgetBytes/2+1)
	in := call("github", "delete_repo", profile.TierDestructive, map[string]any{"repo": "acme/sandbox", "note": half, "blob": half})
	if d := DecideCall(c, in); d.Admitted || d.Reason != ReasonRuleUnevaluable {
		t.Fatalf("got %s, want refused rule_unevaluable (1 MiB per call across all allows)", describe(d))
	}
	t.Run("marker-like argument names", func(t *testing.T) {
		items := make([]any, maxBudgetNodes+1)
		e := newArgEval(map[string]any{"=items": true, "items": items})
		e.prepare([]string{"=items", "items"}, false)
		if !e.spent {
			t.Fatal("an argument named =items let the items array skip the budget")
		}
	})
}
