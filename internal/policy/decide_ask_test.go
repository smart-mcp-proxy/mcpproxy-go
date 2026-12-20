package policy

import (
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// T148 (library half): step 7 of DecideCall, the ask step (FR-050).

const askDoc = `version: mcpproxy.policy/v1
requires: [args, cel, ask, limit]
profiles:
  ops:
    servers: [stripe, github]
    max_tier: destructive
    rules:
      - {id: no-nuke, effect: deny, tools: ["github:nuke"]}
      - id: large-refunds-need-a-human
        effect: ask
        tools: ["stripe:refund"]
        args: {amount: {min: 500}}
      - id: a-second-ask
        effect: ask
        tools: ["stripe:refund"]
        when: 'args.amount > 100'
      - id: broken-ask
        effect: ask
        tools: ["github:push"]
        when: 'args.missing.x == 1'
      - id: refund-rate
        effect: limit
        tools: ["stripe:refund"]
        limit: {per_minute: 1}
`

func refund(amount float64) CallInput {
	in := call("stripe", "refund", profile.TierWrite, map[string]any{"amount": amount})
	in.Caller = Identity{Kind: "client", Name: "claude-code"}
	return in
}

// TestDecideCall_AskMatches: a matching ask rule admits steps 2-6 and names
// the rule to ask about, the first by id when several hold (FR-012).
func TestDecideCall_AskMatches(t *testing.T) {
	c := mustCompile(t, askDoc)
	d := DecideCall(c, refund(900), WithBudgetPreview(NewBudgets(), at(0)))
	checkDecision(t, d, wantDecision{admitted: true, step: StepAdmission})
	if d.Ask == nil || d.Ask.ID != "a-second-ask" || d.Ask.Effect != EffectAsk {
		t.Fatalf("ask rule = %+v, want a-second-ask (first by id)", d.Ask)
	}
	if !d.Ask.Conditional {
		t.Fatal("conditional ask rule reported unconditional")
	}
}

// TestDecideCall_AskConditionsFail: an ask rule whose conditions fail does
// not apply.
func TestDecideCall_AskConditionsFail(t *testing.T) {
	c := mustCompile(t, askDoc)
	d := DecideCall(c, refund(50), WithBudgetPreview(NewBudgets(), at(0)))
	checkDecision(t, d, wantDecision{admitted: true, step: StepAdmission})
	if d.Ask != nil {
		t.Fatalf("ask rule %q applied to a call its conditions do not match", d.Ask.ID)
	}
}

// TestDecideCall_AskUnevaluableRefuses: FR-013 for ask.
func TestDecideCall_AskUnevaluableRefuses(t *testing.T) {
	c := mustCompile(t, askDoc)
	d := DecideCall(c, call("github", "push", profile.TierWrite, map[string]any{}))
	if d.Admitted || d.Step != StepAsk || d.Reason != ReasonRuleUnevaluable || d.Rule == nil || d.Rule.ID != "broken-ask" || d.Ask != nil {
		t.Fatalf("decision %+v rule %+v", d, d.Rule)
	}
}

// TestDecideCall_AskIsLast: an earlier refusal wins over ask (spec "Ask is
// last"), and the limit unit of a call that goes on to ask is taken like any
// other admitted call's: the door gives it back while the person decides.
func TestDecideCall_AskIsLast(t *testing.T) {
	c := mustCompile(t, askDoc)
	b := NewBudgets()
	d := DecideCall(c, refund(900), WithBudget(b, at(0)))
	if !d.Admitted || d.Ask == nil || !d.HoldsUnits() {
		t.Fatalf("first call: %+v", d)
	}
	d.Release()
	d = DecideCall(c, refund(900), WithBudget(b, at(1)))
	if !d.Admitted {
		t.Fatalf("a released unit was not given back: %+v", d)
	}
	d2 := DecideCall(c, refund(900), WithBudget(b, at(2)))
	checkDecision(t, d2, wantDecision{step: StepLimit, reason: ReasonRateLimited, rule: "refund-rate"})
	if d2.Ask != nil {
		t.Fatal("a refused call names an ask rule")
	}
}

// TestValidate_AskOpened: slice 7b opens the ask feature.
func TestValidate_AskOpened(t *testing.T) {
	if _, errs, _ := Load([]byte(askDoc), nil); len(errs) != 0 {
		t.Fatalf("Validate rejected ask: %+v", errs)
	}
}
