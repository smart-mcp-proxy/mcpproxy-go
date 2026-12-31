package policy

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

const suggestDoc = `version: mcpproxy.policy/v1
requires: [args, cel]
profiles:
  ops:
    servers: [github, fs, stripe]
    max_tier: write
    rules:
      - id: no-force-push
        effect: deny
        tools: ["github:push"]
        args: {force: {equals: true}}
      - id: fs-in-workspace
        effect: require
        tools: ["fs:*"]
        args: {path: {path_prefix: ["/work"]}}
      - id: known-repos
        effect: require
        tools: ["github:create_issue"]
        args: {repo: {one_of: ["acme/web", "acme/api"]}, labels: {subset_of: [bug]}}
      - id: small-refunds
        effect: require
        tools: ["stripe:refund"]
        args: {amount: {max: 500}, note: {max_length: 10}}
      - id: sandbox-only
        effect: allow
        tools: ["github:delete_repo"]
        args: {repo: {equals: "acme/sandbox"}}
`

// decideVerifier is the test stand-in for EvaluateCall (slice 4b): it runs
// DecideCall on the candidate, and gate (when set) refuses everything after
// the policy, like a disabled tool would.
func decideVerifier(t *testing.T, in CallInput, gate string) VerifyFunc {
	return func(doc *Document) Verdict {
		c, err := Compile(doc, 1, "")
		if err != nil {
			t.Fatalf("candidate does not compile: %v", err)
		}
		d := DecideCall(c, in)
		switch {
		case !d.Admitted && d.Rule != nil:
			return Verdict{Refusal: d.Rule, Reason: d.Reason}
		case !d.Admitted:
			return Verdict{Gate: d.Reason}
		case gate != "":
			return Verdict{Gate: gate}
		}
		return Verdict{Passes: true}
	}
}

func refusalOf(t *testing.T, doc *Document, in CallInput) (*RuleRef, string) {
	t.Helper()
	c, err := Compile(doc, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	d := DecideCall(c, in)
	if d.Admitted || d.Rule == nil {
		t.Fatalf("setup: the call is not refused by a rule: %s", describe(d))
	}
	return d.Rule, d.Reason
}

func suggestFor(t *testing.T, src string, in CallInput, gate string) (Suggestion, error) {
	t.Helper()
	doc := mustParse(t, src)
	ref, reason := refusalOf(t, doc, in)
	return Suggest(SuggestInput{Doc: doc, Base: 41, DecisionID: "dec-1", Call: in, Refusal: ref, Reason: reason, ArgsComplete: true}, decideVerifier(t, in, gate))
}

// opRule returns the rule a candidate's op on id carries (nil for remove).
func opFor(c Candidate, id string) *CandidateOp {
	for i := range c.Ops {
		if c.Ops[i].ID == id {
			return &c.Ops[i]
		}
	}
	return nil
}

func assertVerified(t *testing.T, src string, in CallInput, s Suggestion) {
	t.Helper()
	for i, c := range s.Candidates {
		doc := mustParse(t, src)
		if err := ApplyCandidate(doc, c); err != nil {
			t.Fatalf("candidate %d does not apply: %v", i, err)
		}
		if v := decideVerifier(t, in, "")(doc); !v.Passes {
			t.Fatalf("candidate %d (%s) does not make the call pass: %+v", i, c.Description, v)
		}
		if c.Label != LabelWidening {
			t.Errorf("candidate %d label %q, want widening", i, c.Label)
		}
		if c.Description == "" {
			t.Errorf("candidate %d has no description", i)
		}
	}
	if s.Base != 41 || s.DecisionID != "dec-1" {
		t.Errorf("base/decision not carried: %+v", s)
	}
}

func TestSuggest_ListExtension(t *testing.T) {
	in := call("github", "create_issue", profile.TierWrite, map[string]any{"repo": "zz-other/repo", "labels": []any{"bug"}})
	s, err := suggestFor(t, suggestDoc, in, "")
	if err != nil {
		t.Fatal(err)
	}
	assertVerified(t, suggestDoc, in, s)
	var extended, removed bool
	for _, c := range s.Candidates {
		op := opFor(c, "known-repos")
		if op == nil {
			t.Fatalf("candidate without an op on the refusing rule: %+v", c)
		}
		if op.Op == OpRemove {
			removed = true
			continue
		}
		if op.Op == OpReplace && len(op.Rule.Args["repo"].OneOf) == 3 && op.Rule.Args["repo"].OneOf[2].Value == "zz-other/repo" {
			extended = true
		}
		if strings.Contains(c.Description, "zz-other") {
			t.Errorf("description carries an argument value: %q", c.Description)
		}
	}
	if !extended || !removed {
		t.Fatalf("want a one_of extension and a removal, got %+v", s.Candidates)
	}
}

func TestSuggest_SubsetAndPathAndBounds(t *testing.T) {
	cases := []struct {
		name  string
		in    CallInput
		check func(r *Rule) bool
	}{
		{"subset_of", call("github", "create_issue", profile.TierWrite, map[string]any{"repo": "acme/web", "labels": []any{"bug", "x", "y"}}),
			func(r *Rule) bool { return len(r.Args["labels"].SubsetOf) == 3 }},
		{"path_prefix", call("fs", "write", profile.TierWrite, map[string]any{"path": "/etc//hosts"}),
			func(r *Rule) bool {
				pp := r.Args["path"].PathPrefix
				return len(pp) == 2 && pp[1] == "/etc/hosts"
			}},
		{"max", call("stripe", "refund", profile.TierWrite, map[string]any{"amount": 700.0, "note": "ok"}),
			func(r *Rule) bool { return r.Args["amount"].Max != nil && *r.Args["amount"].Max == 700 }},
		{"max_length", call("stripe", "refund", profile.TierWrite, map[string]any{"amount": 1.0, "note": "a long note!"}),
			func(r *Rule) bool { return r.Args["note"].MaxLength != nil && *r.Args["note"].MaxLength == 12 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := suggestFor(t, suggestDoc, tc.in, "")
			if err != nil {
				t.Fatal(err)
			}
			assertVerified(t, suggestDoc, tc.in, s)
			found := false
			for _, c := range s.Candidates {
				for _, op := range c.Ops {
					if op.Op == OpReplace && tc.check(op.Rule) {
						found = true
					}
				}
			}
			if !found {
				t.Fatalf("no extending candidate: %+v", s.Candidates)
			}
		})
	}
}

func TestSuggest_ConditionalAllow(t *testing.T) {
	body := strings.Repeat("b", 600) // stored whole; a 512-byte cap would break the fix
	in := call("github", "delete_repo", profile.TierDestructive, map[string]any{"repo": "acme/web", "body": body})
	s, err := suggestFor(t, suggestDoc, in, "")
	if err != nil {
		t.Fatal(err)
	}
	assertVerified(t, suggestDoc, in, s)
	var added *Rule
	for _, c := range s.Candidates {
		for _, op := range c.Ops {
			if op.Op == OpAdd {
				added = op.Rule
			}
		}
		if opFor(c, "sandbox-only") != nil && opFor(c, "sandbox-only").Op == OpRemove {
			t.Errorf("removing an allow rule is never a fix: %+v", c)
		}
	}
	if added == nil {
		t.Fatalf("no conditional allow candidate: %+v", s)
	}
	if added.Effect != EffectAllow || len(added.Tools) != 1 || added.Tools[0] != "github:delete_repo" {
		t.Fatalf("added rule %+v", added)
	}
	if added.Args["body"].Equals == nil || added.Args["body"].Equals.Value != body || added.Args["repo"].Equals.Value != "acme/web" {
		t.Fatalf("added rule does not pin the call's arguments: %+v", added.Args)
	}
}

func TestSuggest_TwoRulesRefusing(t *testing.T) {
	src := `version: mcpproxy.policy/v1
requires: [args]
profiles:
  ops:
    servers: [github]
    rules:
      - {id: no-force, effect: deny, tools: ["github:push"], args: {force: {equals: true}}}
      - {id: main-only, effect: require, tools: ["github:push"], args: {branch: {one_of: [main]}}}
`
	in := call("github", "push", profile.TierWrite, map[string]any{"force": true, "branch": "dev"})
	s, err := suggestFor(t, src, in, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Candidates) == 0 {
		t.Fatalf("no candidates: %+v", s)
	}
	assertVerified(t, src, in, s)
	for _, c := range s.Candidates {
		if opFor(c, "no-force") == nil || opFor(c, "main-only") == nil {
			t.Fatalf("every candidate must change both refusing rules: %+v", c)
		}
	}
}

func TestSuggest_OtherGateStillRefuses(t *testing.T) {
	in := call("github", "create_issue", profile.TierWrite, map[string]any{"repo": "x/y", "labels": []any{"bug"}})
	s, err := suggestFor(t, suggestDoc, in, "tool_disabled")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Candidates) != 0 {
		t.Fatalf("candidates returned while another gate refuses: %+v", s.Candidates)
	}
	if b, _ := json.Marshal(s); !strings.Contains(string(b), `"candidates":[]`) {
		t.Errorf("an empty candidate list must serialize as []: %s", b)
	}
	if !strings.Contains(s.Note, "tool_disabled") {
		t.Fatalf("note does not name the gate: %q", s.Note)
	}
}

func TestSuggest_ArgsIncomplete(t *testing.T) {
	doc := mustParse(t, suggestDoc)
	in := call("github", "create_issue", profile.TierWrite, map[string]any{"repo": "x/y"})
	ref, reason := refusalOf(t, doc, in)
	s, err := Suggest(SuggestInput{Doc: doc, Call: in, Refusal: ref, Reason: reason, ArgsComplete: false}, func(*Document) Verdict {
		t.Fatal("verify called with incomplete arguments")
		return Verdict{}
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Candidates) != 0 || !strings.Contains(s.Note, "not stored in full") {
		t.Fatalf("got %+v", s)
	}
}

func TestSuggest_MaskedValueNeverInAPatch(t *testing.T) {
	doc := mustParse(t, suggestDoc)
	in := call("github", "create_issue", profile.TierWrite, map[string]any{"repo": "x/y", "labels": []any{"bug"}})
	ref, reason := refusalOf(t, doc, in)
	s, err := Suggest(SuggestInput{Doc: doc, Call: in, Refusal: ref, Reason: reason, ArgsComplete: true, MaskedPaths: []string{"repo"}}, decideVerifier(t, in, ""))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range s.Candidates {
		for _, op := range c.Ops {
			if op.Op != OpRemove && op.Rule != nil {
				for _, v := range op.Rule.Args["repo"].OneOf {
					if v.Value == "x/y" {
						t.Fatalf("masked value put in a patch: %+v", c)
					}
				}
			}
		}
	}
	if !strings.Contains(s.Note, "masked") {
		t.Fatalf("note does not say a candidate was left out: %q", s.Note)
	}
}

// TestSuggest_AskStillApplies: a candidate after which an ask rule would
// still apply is never returned; the note names the rule and the operation
// on that rule is offered instead.
func TestSuggest_AskStillApplies(t *testing.T) {
	doc := mustParse(t, `version: mcpproxy.policy/v1
requires: [args, ask]
profiles:
  ops:
    servers: [github]
    rules:
      - {id: main-only, effect: require, tools: ["github:push"], args: {branch: {one_of: [main]}}}
      - {id: human-check, effect: ask, tools: ["github:push"]}
`)
	in := call("github", "push", profile.TierWrite, map[string]any{"branch": "dev"})
	ref := &RuleRef{Profile: "ops", ID: "main-only", Effect: EffectRequire, ArgPath: "branch", MatcherKind: "one_of", Conditional: true}
	verify := func(d *Document) Verdict {
		for _, r := range d.Profiles["ops"].RuleList() {
			if r.ID == "main-only" && len(r.Args["branch"].OneOf) == 1 {
				return Verdict{Refusal: ref, Reason: ReasonRequirementFailed}
			}
		}
		for _, r := range d.Profiles["ops"].RuleList() {
			if r.ID == "human-check" {
				return Verdict{Ask: &RuleRef{Profile: "ops", ID: "human-check", Effect: EffectAsk}}
			}
		}
		return Verdict{Passes: true}
	}
	s, err := Suggest(SuggestInput{Doc: doc, Call: in, Refusal: ref, Reason: ReasonRequirementFailed, ArgsComplete: true}, verify)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.Note, "human-check") {
		t.Fatalf("note does not name the ask rule: %q", s.Note)
	}
	if len(s.Candidates) == 0 {
		t.Fatal("no candidate with the operation on the ask rule")
	}
	for _, c := range s.Candidates {
		if op := opFor(c, "human-check"); op == nil || op.Op != OpRemove {
			t.Fatalf("candidate returned while the ask rule still applies: %+v", c)
		}
	}
}

func TestSuggest_NotARuleRefusal(t *testing.T) {
	doc := mustParse(t, suggestDoc)
	_, err := Suggest(SuggestInput{Doc: doc, Call: call("github", "x", profile.TierDestructive, nil), Reason: string(profile.ReasonAboveTierCap), ArgsComplete: true}, nil)
	if !errors.Is(err, ErrNotRuleRefusal) {
		t.Fatalf("got %v, want ErrNotRuleRefusal", err)
	}
	// A rule that is no longer in the policy gives an empty list with a note.
	s, err := Suggest(SuggestInput{Doc: doc, Call: call("github", "push", profile.TierWrite, nil), Refusal: &RuleRef{Profile: "ops", ID: "gone", Effect: EffectDeny}, Reason: ReasonDeniedByRule, ArgsComplete: true}, func(*Document) Verdict { return Verdict{} })
	if err != nil || len(s.Candidates) != 0 || s.Note == "" {
		t.Fatalf("got %+v, %v", s, err)
	}
}

// TestSuggest_StaleRefusal: a refusal recorded under an older revision is
// re-decided against the base first; a call that passes now gets no
// candidate (never "remove the rule that now admits it").
func TestSuggest_StaleRefusal(t *testing.T) {
	in := call("github", "push", profile.TierWrite, map[string]any{"force": true})
	old := mustParse(t, suggestDoc)
	ref, reason := refusalOf(t, old, in)
	now := mustParse(t, strings.Replace(suggestDoc, "args: {force: {equals: true}}", "args: {force: {equals: false}}", 1))
	s, err := Suggest(SuggestInput{Doc: now, Base: 42, DecisionID: "dec-1", Call: in, Refusal: ref, Reason: reason, ArgsComplete: true}, decideVerifier(t, in, ""))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Candidates) != 0 || !strings.Contains(s.Note, "passes") {
		t.Fatalf("got %+v, want no candidates and a note that the call passes", s)
	}
}

// TestSuggest_RuleRenamed: the refusing rule was replaced under a new id;
// the base is re-decided and the new rule is fixed.
func TestSuggest_RuleRenamed(t *testing.T) {
	in := call("github", "push", profile.TierWrite, map[string]any{"force": true})
	old := mustParse(t, suggestDoc)
	ref, reason := refusalOf(t, old, in)
	src := strings.Replace(suggestDoc, "id: no-force-push", "id: never-force", 1)
	s, err := Suggest(SuggestInput{Doc: mustParse(t, src), Base: 41, DecisionID: "dec-1", Call: in, Refusal: ref, Reason: reason, ArgsComplete: true}, decideVerifier(t, in, ""))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Candidates) == 0 || opFor(s.Candidates[0], "never-force") == nil {
		t.Fatalf("want a candidate on the renamed rule, got %+v", s)
	}
	assertVerified(t, src, in, s)
}

// TestSuggest_DecimalBound: a decimal value (0.2 from the plain decoder)
// still yields a raised bound.
func TestSuggest_DecimalBound(t *testing.T) {
	src := strings.Replace(suggestDoc, "args: {amount: {max: 500}, note: {max_length: 10}}", "args: {amount: {max: 0.1}}", 1)
	in := call("stripe", "refund", profile.TierWrite, map[string]any{"amount": 0.2})
	s, err := suggestFor(t, src, in, "")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range s.Candidates {
		if op := opFor(c, "small-refunds"); op != nil && op.Rule != nil {
			if m := op.Rule.Args["amount"]; m.Max != nil && *m.Max == 0.2 {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("no candidate raising max to 0.2: %+v", s.Candidates)
	}
	assertVerified(t, src, in, s)
}

// TestSuggest_RaiseTheLimit is T135: a call refused by a spent limit gets
// a "raise the limit" candidate (same unit, so the counted calls are kept
// and the candidate is checked against them) besides removing the rule.
func TestSuggest_RaiseTheLimit(t *testing.T) {
	const src = `version: mcpproxy.policy/v1
requires: [limit]
profiles:
  ops:
    servers: [github]
    rules:
      - {id: push-rate, effect: limit, tools: ["github:push"], limit: {per_minute: 5}}
`
	in := call("github", "push", profile.TierWrite, nil)
	b := NewBudgets()
	c, err := Compile(mustParse(t, src), 1, "")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if d := DecideCall(c, in, WithBudget(b, at(i))); !d.Admitted {
			t.Fatalf("setup: call %d refused: %s", i, describe(d))
		}
	}
	refused := DecideCall(c, in, WithBudget(b, at(10)))
	if refused.Reason != ReasonRateLimited {
		t.Fatalf("setup: %s", describe(refused))
	}
	// The verifier previews the live budget (no unit taken), as explain does.
	verify := func(doc *Document) Verdict {
		cc, err := Compile(doc, 2, "")
		if err != nil {
			t.Fatalf("candidate does not compile: %v", err)
		}
		d := DecideCall(cc, in, WithBudgetPreview(b, at(11)))
		switch {
		case !d.Admitted && d.Rule != nil:
			return Verdict{Refusal: d.Rule, Reason: d.Reason}
		case !d.Admitted:
			return Verdict{Gate: d.Reason}
		}
		return Verdict{Passes: true}
	}
	s, err := Suggest(SuggestInput{Doc: mustParse(t, src), Base: 41, DecisionID: "dec-1", Call: in, Refusal: refused.Rule, Reason: refused.Reason, ArgsComplete: true}, verify)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Candidates) != 2 {
		t.Fatalf("got %d candidates, want raise + remove: %+v", len(s.Candidates), s)
	}
	raise := s.Candidates[0]
	op := opFor(raise, "push-rate")
	if op == nil || op.Op != OpReplace || op.Rule == nil || op.Rule.Limit == nil || op.Rule.Limit.PerMinute != 10 || op.Rule.Limit.PerHour != 0 {
		t.Fatalf("first candidate is not a raise to 10 per minute: %+v", raise)
	}
	if !strings.Contains(raise.Description, "raise the limit") && !strings.Contains(raise.Description, "Raise the limit") {
		t.Fatalf("description %q", raise.Description)
	}
	if raise.Label != LabelWidening {
		t.Fatalf("label %q", raise.Label)
	}
	if rm := opFor(s.Candidates[1], "push-rate"); rm == nil || rm.Op != OpRemove {
		t.Fatalf("second candidate is not the removal: %+v", s.Candidates[1])
	}
	if b.entries(BudgetKey{Caller: in.Caller, Profile: "ops", Rule: "push-rate"}) != 5 {
		t.Fatal("suggesting charged the budget")
	}

	// A limit at the maximum cannot be raised: only the removal is offered.
	maxSrc := strings.Replace(src, "per_minute: 5", fmt.Sprintf("per_minute: %d", MaxLimitPerWindow), 1)
	s, err = Suggest(SuggestInput{Doc: mustParse(t, maxSrc), Call: in, Refusal: refused.Rule, Reason: ReasonRateLimited, ArgsComplete: true},
		func(*Document) Verdict { return Verdict{Refusal: refused.Rule, Reason: ReasonRateLimited} })
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range s.Candidates {
		if op := opFor(c, "push-rate"); op != nil && op.Op == OpReplace {
			t.Fatalf("raise offered above the maximum: %+v", c)
		}
	}
}

// A candidate whose later operation fails leaves the document as it was.
func TestApplyCandidate_FailureChangesNothing(t *testing.T) {
	rules := []Rule{{ID: "deny-1", Effect: EffectDeny, Tools: []string{"a:*"}}}
	doc := &Document{Profiles: map[string]Profile{"ro": {Rules: &rules}}}
	err := ApplyCandidate(doc, Candidate{Ops: []CandidateOp{
		{Op: OpRemove, Profile: "ro", ID: "deny-1"},
		{Op: OpRemove, Profile: "ro", ID: "missing"},
	}})
	if err == nil {
		t.Fatal("want an error")
	}
	if findRule(doc, "ro", "deny-1") == nil {
		t.Error("the failed candidate removed deny-1")
	}
}
