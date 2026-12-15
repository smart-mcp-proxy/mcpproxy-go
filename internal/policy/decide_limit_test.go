package policy

import (
	"sync"
	"testing"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// T132 (library half): step 6 of DecideCall, the limit step (FR-055).

const limitDoc = `version: mcpproxy.policy/v1
requires: [args, cel, limit]
profiles:
  ops:
    servers: [github, stripe]
    max_tier: destructive
    rules:
      - {id: no-nuke, effect: deny, tools: ["github:nuke"]}
      - id: destructive-rate
        effect: limit
        match: {tier: destructive}
        limit: {per_minute: 5}
      - id: big-refund-rate
        effect: limit
        tools: ["stripe:refund"]
        args: {amount: {min: 100}}
        limit: {per_hour: 2}
      - id: push-rate
        effect: limit
        tools: ["github:push"]
        limit: {per_minute: 1}
      - id: push-rate-b
        effect: limit
        tools: ["github:push"]
        limit: {per_minute: 3}
`

func destructiveCall(caller string) CallInput {
	in := call("github", "delete_repo", profile.TierDestructive, map[string]any{"repo": "x"})
	in.Caller = Identity{Kind: "token", Name: caller}
	return in
}

// TestDecideCall_LimitSixthCallRefused: US8 scenario 1. The sixth
// destructive call inside a minute is refused with rate_limited, the rule
// id and the seconds to wait; another caller has its own budget.
func TestDecideCall_LimitSixthCallRefused(t *testing.T) {
	c := mustCompile(t, limitDoc)
	b := NewBudgets()
	for i := 0; i < 5; i++ {
		d := DecideCall(c, destructiveCall("t"), WithBudget(b, at(i)))
		checkDecision(t, d, wantDecision{admitted: true, step: StepAdmission})
		if d.RetryAfterSeconds != 0 {
			t.Fatalf("admitted call has retry %d", d.RetryAfterSeconds)
		}
	}
	d := DecideCall(c, destructiveCall("t"), WithBudget(b, at(12).Add(300*time.Millisecond)))
	checkDecision(t, d, wantDecision{step: StepLimit, reason: ReasonRateLimited, rule: "destructive-rate"})
	if d.Rule.Effect != EffectLimit {
		t.Fatalf("effect %q, want limit", d.Rule.Effect)
	}
	// 47.7 s until the first call leaves the window, rounded up.
	if d.RetryAfterSeconds != 48 {
		t.Fatalf("retry after %d s, want 48", d.RetryAfterSeconds)
	}
	checkDecision(t, DecideCall(c, destructiveCall("u"), WithBudget(b, at(13))), wantDecision{admitted: true, step: StepAdmission})
	checkDecision(t, DecideCall(c, destructiveCall("t"), WithBudget(b, at(60))), wantDecision{admitted: true, step: StepAdmission})
}

// TestDecideCall_LimitConditions: a limit rule whose conditions fail does
// not apply (no unit taken); one whose conditions cannot be evaluated
// refuses (FR-013) and takes nothing.
func TestDecideCall_LimitConditions(t *testing.T) {
	c := mustCompile(t, limitDoc)
	b := NewBudgets()
	small := call("stripe", "refund", profile.TierWrite, map[string]any{"amount": 5.0})
	for i := 0; i < 5; i++ {
		checkDecision(t, DecideCall(c, small, WithBudget(b, at(0))), wantDecision{admitted: true, step: StepAdmission})
	}
	bad := call("stripe", "refund", profile.TierWrite, map[string]any{"amount": "lots"})
	checkDecision(t, DecideCall(c, bad, WithBudget(b, at(0))),
		wantDecision{step: StepLimit, reason: ReasonRuleUnevaluable, rule: "big-refund-rate", argPath: "amount", kind: "min", cond: true})
	big := call("stripe", "refund", profile.TierWrite, map[string]any{"amount": 500.0})
	checkDecision(t, DecideCall(c, big, WithBudget(b, at(0))), wantDecision{admitted: true, step: StepAdmission})
	checkDecision(t, DecideCall(c, big, WithBudget(b, at(1))), wantDecision{admitted: true, step: StepAdmission})
	checkDecision(t, DecideCall(c, big, WithBudget(b, at(2))),
		wantDecision{step: StepLimit, reason: ReasonRateLimited, rule: "big-refund-rate", cond: true})
}

// TestDecideCall_LimitEarlierStepChargesNothing: a call refused before
// step 6 takes no unit.
func TestDecideCall_LimitEarlierStepChargesNothing(t *testing.T) {
	c := mustCompile(t, limitDoc)
	b := NewBudgets()
	nuke := call("github", "nuke", profile.TierDestructive, nil)
	for i := 0; i < 10; i++ {
		checkDecision(t, DecideCall(c, nuke, WithBudget(b, at(0))), wantDecision{step: StepDeny, reason: ReasonDeniedByRule, rule: "no-nuke"})
	}
	if n := b.callers(); n != 0 {
		t.Fatalf("%d budgets charged by refused calls", n)
	}
}

// TestDecideCall_LimitSeveralRules: every matching limit rule takes a unit
// in one step; the first spent rule by id is reported and nothing is
// charged; the retry time is the longest wait among the spent rules.
func TestDecideCall_LimitSeveralRules(t *testing.T) {
	c := mustCompile(t, limitDoc)
	b := NewBudgets()
	push := call("github", "push", profile.TierWrite, nil)
	checkDecision(t, DecideCall(c, push, WithBudget(b, at(0))), wantDecision{admitted: true, step: StepAdmission})
	d := DecideCall(c, push, WithBudget(b, at(10)))
	checkDecision(t, d, wantDecision{step: StepLimit, reason: ReasonRateLimited, rule: "push-rate"})
	if d.RetryAfterSeconds != 50 {
		t.Fatalf("retry %d, want 50", d.RetryAfterSeconds)
	}
	// push-rate-b was not charged by the refusal: after push-rate frees at
	// t=60 two more calls fit before push-rate-b (3 per minute) is spent.
	checkDecision(t, DecideCall(c, push, WithBudget(b, at(60))), wantDecision{admitted: true, step: StepAdmission})
	if n := b.entries(BudgetKey{Caller: push.Caller, Profile: "ops", Rule: "push-rate-b"}); n != 1 {
		t.Fatalf("push-rate-b holds %d units, want 1 (t=60; t=0 left the window)", n)
	}
}

// TestDecideCall_LimitRelease: the decision's release handle gives the
// units back (a call not dispatched); release on a refusal is a no-op.
func TestDecideCall_LimitRelease(t *testing.T) {
	c := mustCompile(t, limitDoc)
	b := NewBudgets()
	push := call("github", "push", profile.TierWrite, nil)
	d := DecideCall(c, push, WithBudget(b, at(0)))
	refused := DecideCall(c, push, WithBudget(b, at(1)))
	refused.Release()
	if refused.Admitted {
		t.Fatal("setup: second call admitted")
	}
	checkDecision(t, DecideCall(c, push, WithBudget(b, at(2))), wantDecision{step: StepLimit, reason: ReasonRateLimited, rule: "push-rate"})
	d.Release()
	d.Release()
	checkDecision(t, DecideCall(c, push, WithBudget(b, at(3))), wantDecision{admitted: true, step: StepAdmission})
	if n := b.entries(BudgetKey{Caller: push.Caller, Profile: "ops", Rule: "push-rate-b"}); n != 1 {
		t.Fatalf("push-rate-b holds %d units after a release, want 1", n)
	}
	// A decision without limit rules has nothing to release.
	(Decision{}).Release()
}

// TestDecideCall_LimitWithoutBudget: with no budget a matching limit rule
// cannot be decided and refuses (fail closed); a call no limit rule matches
// is decided as before.
func TestDecideCall_LimitWithoutBudget(t *testing.T) {
	c := mustCompile(t, limitDoc)
	checkDecision(t, DecideCall(c, destructiveCall("t")),
		wantDecision{step: StepLimit, reason: ReasonRuleUnevaluable, rule: "destructive-rate"})
	checkDecision(t, DecideCall(c, call("github", "list", profile.TierRead, nil)), wantDecision{admitted: true, step: StepAdmission})
	small := call("stripe", "refund", profile.TierWrite, map[string]any{"amount": 5.0})
	checkDecision(t, DecideCall(c, small), wantDecision{admitted: true, step: StepAdmission})
}

// TestDecideCall_LimitPreview: a preview answers like a charge and takes
// nothing (explain, FR-023).
func TestDecideCall_LimitPreview(t *testing.T) {
	c := mustCompile(t, limitDoc)
	b := NewBudgets()
	push := call("github", "push", profile.TierWrite, nil)
	for i := 0; i < 3; i++ {
		checkDecision(t, DecideCall(c, push, WithBudgetPreview(b, at(0))), wantDecision{admitted: true, step: StepAdmission})
	}
	checkDecision(t, DecideCall(c, push, WithBudget(b, at(0))), wantDecision{admitted: true, step: StepAdmission})
	d := DecideCall(c, push, WithBudgetPreview(b, at(30)))
	checkDecision(t, d, wantDecision{step: StepLimit, reason: ReasonRateLimited, rule: "push-rate"})
	if d.RetryAfterSeconds != 30 {
		t.Fatalf("retry %d, want 30", d.RetryAfterSeconds)
	}
	if n := b.entries(BudgetKey{Caller: push.Caller, Profile: "ops", Rule: "push-rate"}); n != 1 {
		t.Fatalf("preview charged: %d units", n)
	}
}

// TestDecideCall_LimitConcurrentLastUnit: with one unit left, concurrent
// decisions admit exactly one call.
func TestDecideCall_LimitConcurrentLastUnit(t *testing.T) {
	c := mustCompile(t, limitDoc)
	for round := 0; round < 20; round++ {
		b := NewBudgets()
		for i := 0; i < 4; i++ {
			DecideCall(c, destructiveCall("t"), WithBudget(b, at(0)))
		}
		var wg sync.WaitGroup
		var mu sync.Mutex
		admitted := 0
		start := make(chan struct{})
		for i := 0; i < 32; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if d := DecideCall(c, destructiveCall("t"), WithBudget(b, at(1))); d.Admitted {
					mu.Lock()
					admitted++
					mu.Unlock()
				}
			}()
		}
		close(start)
		wg.Wait()
		if admitted != 1 {
			t.Fatalf("round %d: %d calls admitted with one unit left, want 1", round, admitted)
		}
	}
}

// TestDecideCall_LimitUnresolvedTier: a tool the profile cannot place is
// selected by a tier limit rule (fail closed), like the other narrowing
// rules.
func TestDecideCall_LimitUnresolvedTier(t *testing.T) {
	c := mustCompile(t, `version: mcpproxy.policy/v1
requires: [limit]
profiles:
  ops:
    servers: [github]
    unannotated: deny
    rules:
      - {id: hot, effect: limit, match: {tier: destructive}, limit: {per_minute: 1}}
      - {id: mystery-ok, effect: allow, tools: ["github:mystery"]}
`)
	b := NewBudgets()
	in := call("github", "mystery", profile.TierUnannotated, nil)
	first := DecideCall(c, in, WithBudget(b, at(0)))
	if !first.Admitted {
		t.Fatalf("first call refused: %s", describe(first))
	}
	checkDecision(t, DecideCall(c, in, WithBudget(b, at(1))), wantDecision{step: StepLimit, reason: ReasonRateLimited, rule: "hot"})
}

// TestDecideCall_LimitFirstRefusingByID: within step 6 the reported rule
// is the first refusing one by id, whether it refuses because its budget
// is spent or because its conditions cannot be evaluated (FR-012); no unit
// is taken either way.
func TestDecideCall_LimitFirstRefusingByID(t *testing.T) {
	c := mustCompile(t, `version: mcpproxy.policy/v1
requires: [cel, limit]
profiles:
  ops:
    servers: [stripe]
    rules:
      - {id: a-refund, effect: limit, tools: ["stripe:refund"], limit: {per_minute: 1}}
      - {id: z-region, effect: limit, tools: ["stripe:refund"], when: 'args.region == "us"', limit: {per_minute: 9}}
      - {id: m-region, effect: limit, tools: ["stripe:other"], when: 'args.region == "us"', limit: {per_minute: 9}}
      - {id: b-other, effect: limit, tools: ["stripe:other"], limit: {per_minute: 1}}
      - {id: zz-hourly, effect: limit, tools: ["stripe:refund"], limit: {per_hour: 1}}
`)
	b := NewBudgets()
	refund := call("stripe", "refund", profile.TierWrite, map[string]any{"region": "us"})
	checkDecision(t, DecideCall(c, refund, WithBudget(b, at(0))), wantDecision{admitted: true, step: StepAdmission})
	noRegion := call("stripe", "refund", profile.TierWrite, map[string]any{})
	d := DecideCall(c, noRegion, WithBudget(b, at(1)))
	checkDecision(t, d, wantDecision{step: StepLimit, reason: ReasonRateLimited, rule: "a-refund"})
	// The wait covers every spent rule, also those after the unevaluable
	// one by id: zz-hourly frees at t=3600.
	if d.RetryAfterSeconds != 3599 {
		t.Fatalf("retry %d, want 3599", d.RetryAfterSeconds)
	}
	// Unevaluable first by id: refused as unevaluable, nothing charged.
	other := call("stripe", "other", profile.TierWrite, map[string]any{})
	checkDecision(t, DecideCall(c, other, WithBudget(b, at(2))), wantDecision{step: StepLimit, reason: ReasonRuleUnevaluable, rule: "m-region", kind: MatcherKindWhen, cond: true})
	if n := b.entries(BudgetKey{Caller: other.Caller, Profile: "ops", Rule: "b-other"}); n != 0 {
		t.Fatalf("an unevaluable refusal charged b-other: %d", n)
	}
}
