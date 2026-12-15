package policy

import (
	"sort"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// Steps of spec "How a call is decided" a decision can stop at.
const (
	StepServer    = "server"
	StepDeny      = "deny"
	StepRequire   = "require"
	StepAdmission = "admission"
	StepLimit     = "limit"
	StepAsk       = "ask"
)

// Reasons a rule refuses a call (FR-020). Unconditional rules and the tier
// cap keep the Spec 108 reasons (profile.Reason*); an unconditional deny
// reports profile.ReasonDeniedByRule, the same string as ReasonDeniedByRule,
// and RuleRef.Conditional tells the two apart (block reason profile_rule vs
// policy_deny).
const (
	ReasonDeniedByRule          = string(profile.ReasonDeniedByRule) // "denied_by_rule"
	ReasonRequirementFailed     = "requirement_failed"
	ReasonAllowConditionsFailed = "allow_conditions_failed"
	ReasonRuleUnevaluable       = "rule_unevaluable"
)

// MatcherKindWhen is RuleRef.MatcherKind when the reported part of a rule's
// conditions is its CEL `when` (ArgPath is then empty).
const MatcherKindWhen = "when"

// ToolHints are the tool's reviewed annotation hints, for CEL's
// tool.annotations. A nil hint is unset and absent from the CEL map (read it
// with has()).
type ToolHints struct {
	ReadOnlyHint    *bool
	DestructiveHint *bool
	IdempotentHint  *bool
	OpenWorldHint   *bool
}

// Identity is the caller identity (spec Definitions): Kind is token,
// client, anonymous or admin; Name the token name or client id ("" for
// anonymous).
type Identity struct {
	Kind, Name string
}

// CallInput is one tool call to decide.
type CallInput struct {
	// Profile is the effective profile's slug (step 1 is the caller's).
	Profile      string
	Server, Tool string
	// Tier is the tool's intrinsic tier (profile.IntrinsicTier).
	Tier        profile.Tier
	Annotations ToolHints
	// Args are the call's arguments as the caller sent them (FR-014),
	// decoded from JSON (numbers as float64 or json.Number).
	Args   map[string]any
	Caller Identity
}

// RuleRef names the rule that decided (data-model §3). ArgPath and
// MatcherKind name the reported part of its conditions: an argument
// matcher, or MatcherKind "when" for the CEL condition. Never a value.
type RuleRef struct {
	Profile, ID, Effect  string
	ArgPath, MatcherKind string
	Conditional          bool
}

// Decision is the result of DecideCall.
type Decision struct {
	Admitted bool
	// Step is where the decision stopped; StepAdmission when admitted.
	Step string
	// Reason is "" when admitted; else a Reason* of this package or a Spec
	// 108 profile.Reason.
	Reason string
	// Rule is set whenever a rule decided: every refusal by a rule
	// (conditional or not) and an admission by an allow rule. nil for the
	// server scope, the tier cap and the unannotated handling.
	Rule     *RuleRef
	Revision uint64
	// ProfileTier is the tool's tier under the profile (Spec 108).
	ProfileTier profile.Tier
}

// callEval holds one call's evaluation state: the argument evaluator with
// its shared budget, and the CEL variables built on first use.
type callEval struct {
	in      CallInput
	tier    profile.Tier
	args    *argEval
	vars    map[string]any
	varsErr bool
	built   bool
}

func newCallEval(in CallInput, profileTier profile.Tier) *callEval {
	return &callEval{in: in, tier: profileTier, args: newArgEval(in.Args)}
}

// celVars builds the four CEL variables once per call; false when the
// arguments cannot be given to CEL (over the budget, a number that cannot
// be read).
func (ce *callEval) celVars() (map[string]any, bool) {
	if ce.built {
		return ce.vars, !ce.varsErr
	}
	ce.built = true
	var args any = map[string]any{}
	// The whole tree is charged to the call's one budget (DecideCall has
	// already done so when a selected rule has `when`).
	if !ce.args.chargeWhole() {
		ce.varsErr = true
		return nil, false
	}
	if ce.in.Args != nil {
		a, err := celArgs(ce.in.Args)
		if err != nil {
			ce.varsErr = true
			return nil, false
		}
		args = a
	}
	hints := map[string]any{}
	for k, v := range map[string]*bool{
		"read_only_hint":   ce.in.Annotations.ReadOnlyHint,
		"destructive_hint": ce.in.Annotations.DestructiveHint,
		"idempotent_hint":  ce.in.Annotations.IdempotentHint,
		"open_world_hint":  ce.in.Annotations.OpenWorldHint,
	} {
		if v != nil {
			hints[k] = *v
		}
	}
	ce.vars = map[string]any{
		celVarArgs: args,
		celVarTool: map[string]any{
			"server":      ce.in.Server,
			"name":        ce.in.Tool,
			"tier":        ce.tier.String(),
			"annotations": hints,
		},
		celVarSubject: map[string]string{"kind": ce.in.Caller.Kind, "name": ce.in.Caller.Name},
		celVarProfile: ce.in.Profile,
	}
	return ce.vars, true
}

// Rule groups charged together (see DecideCall).
const (
	narrowingRules = iota // deny, require, ask, limit
	allowRules            // allow
	allRules              // both (the cumulative charge after phase 2)
)

// argPaths lists the rule's argument paths (sorted, as compiled).
func (r *CompiledRule) argPaths() []string {
	out := make([]string, 0, len(r.matchers))
	for _, m := range r.matchers {
		out = append(out, m.path)
	}
	return out
}

func ruleGroups(cp *CompiledProfile, which int) [][]CompiledRule {
	switch which {
	case narrowingRules:
		return [][]CompiledRule{cp.Deny, cp.Require, cp.Ask, cp.Limit}
	case allowRules:
		return [][]CompiledRule{cp.Allow}
	}
	return [][]CompiledRule{cp.Deny, cp.Require, cp.Ask, cp.Limit, cp.Allow}
}

// prepare charges the call's budget for one group of the profile's rules
// that select the tool, before any of them is evaluated (see argEval).
func (ce *callEval) prepare(cp *CompiledProfile, identity string, which int) {
	paths, whole := selectedArgUse(cp, identity, ce.tier, which)
	ce.args.prepare(paths, whole)
}

// selectedArgUse lists the distinct argument paths read by the profile's
// conditional rules of the group that select the tool, sorted, and whether
// any of them has a CEL condition (which reads the whole argument tree).
func selectedArgUse(cp *CompiledProfile, identity string, tier profile.Tier, which int) ([]string, bool) {
	seen := map[string]bool{}
	whole := false
	for _, rules := range ruleGroups(cp, which) {
		for i := range rules {
			r := &rules[i]
			if !r.Conditional || !r.selects(identity, tier) {
				continue
			}
			for _, m := range r.matchers {
				seen[m.path] = true
			}
			if r.program != nil {
				whole = true
			}
		}
	}
	paths := make([]string, 0, len(seen))
	for p := range seen {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	return paths, whole
}

func ref(profileName string, r *CompiledRule, argPath, kind string) *RuleRef {
	return &RuleRef{Profile: profileName, ID: r.ID, Effect: r.Effect, ArgPath: argPath, MatcherKind: kind, Conditional: r.Conditional}
}

// DecideCall decides one tool call under the compiled policy: steps 2 to 5
// of spec "How a call is decided" (FR-010). Step 1 (resolving the effective
// profile) is the caller's; steps 6 (limit) and 7 (ask) belong to slices 6
// and 7. This build accepts no limit or ask rule (they are unsupported
// features, so Compile refuses such a document); should one ever reach
// here it refuses the call (fail closed) instead of being skipped.
//
// The result does not depend on rule order: inside each step rules are
// tried in rule-id order and the first refusing one is reported (FR-012).
// A condition that cannot be evaluated refuses for deny and require and
// never admits for allow (FR-013). It has no side effects.
func DecideCall(c *Compiled, in CallInput) Decision {
	if c == nil {
		return Decision{Step: StepServer, Reason: string(profile.ReasonServerNotInProfile)}
	}
	d := Decision{Revision: c.Revision}
	cp := c.Profiles[in.Profile]
	if cp == nil || cp.Call == nil {
		// A missing profile is deny-all (Spec 108).
		d.Step, d.Reason = StepServer, string(profile.ReasonServerNotInProfile)
		return d
	}
	admitted108, reason108, tier := cp.Call.Decide(in.Server, in.Tool, in.Tier)
	d.ProfileTier = tier

	// Step 2: server.
	if _, ok := cp.Call.Servers[in.Server]; !ok {
		d.Step, d.Reason = StepServer, string(profile.ReasonServerNotInProfile)
		return d
	}
	identity := in.Server + ":" + in.Tool
	ce := newCallEval(in, tier)
	// Budget phase 1: the narrowing rules' paths, before any is evaluated.
	// Allows are charged after deny and require are decided, so an allow
	// can never spend the budget a require needs (removing an allow never
	// widens).
	ce.prepare(cp, identity, narrowingRules)
	refuse := func(step, reason string, r *RuleRef) Decision {
		d.Step, d.Reason, d.Rule = step, reason, r
		return d
	}

	// Step 3: deny, unconditional and conditional together, by id.
	for i := range cp.Deny {
		r := &cp.Deny[i]
		if !r.selects(identity, tier) {
			continue
		}
		switch o, p, k := r.conditions(ce); o {
		case Holds:
			return refuse(StepDeny, ReasonDeniedByRule, ref(cp.Name, r, p, k))
		case Unevaluable:
			return refuse(StepDeny, ReasonRuleUnevaluable, ref(cp.Name, r, p, k))
		}
	}

	// Step 4: require.
	for i := range cp.Require {
		r := &cp.Require[i]
		if !r.selects(identity, tier) {
			continue
		}
		switch o, p, k := r.conditions(ce); o {
		case Fails:
			return refuse(StepRequire, ReasonRequirementFailed, ref(cp.Name, r, p, k))
		case Unevaluable:
			return refuse(StepRequire, ReasonRuleUnevaluable, ref(cp.Name, r, p, k))
		}
	}

	// Step 5: admission. An allow rule whose conditions hold admits (it
	// lifts the tier cap and the unannotated handling, as in Spec 108);
	// otherwise the Spec 108 cap decides. Each allow is charged on its own
	// from the state after the narrowing phase (its paths, or the whole
	// tree with `when`), so no allow can spend the budget another needs:
	// removing an allow never widens.
	snap := ce.args.snapshot()
	var missed *RuleRef
	var missedReason string
	var admittedBy *RuleRef
	for i := range cp.Allow {
		r := &cp.Allow[i]
		if !r.selects(identity, tier) {
			continue
		}
		if r.Conditional {
			ce.args.restore(snap)
			ce.args.prepare(r.argPaths(), r.program != nil)
		}
		o, p, k := r.conditions(ce)
		if o == Holds {
			admittedBy = ref(cp.Name, r, p, k)
			break
		}
		if missed == nil {
			missed = ref(cp.Name, r, p, k)
			missedReason = ReasonAllowConditionsFailed
			if o == Unevaluable {
				missedReason = ReasonRuleUnevaluable
			}
		}
	}
	if admittedBy == nil && !admitted108 {
		if missed != nil {
			return refuse(StepAdmission, missedReason, missed)
		}
		return refuse(StepAdmission, string(reason108), nil)
	}

	// Steps 6 and 7 are not part of this build (see above): fail closed.
	for _, rules := range []struct {
		step  string
		rules []CompiledRule
	}{{StepLimit, cp.Limit}, {StepAsk, cp.Ask}} {
		for i := range rules.rules {
			if r := &rules.rules[i]; r.selects(identity, tier) {
				return refuse(rules.step, ReasonRuleUnevaluable, ref(cp.Name, r, "", ""))
			}
		}
	}

	d.Admitted, d.Step, d.Rule = true, StepAdmission, admittedBy
	return d
}

// DecideListing decides whether a tool is listed: steps 2 to 5 without
// arguments, through the Listing projection (conditional deny and require
// ignored, conditional allow admitting). A refusal names the unconditional
// deny rule that hides the tool.
func DecideListing(c *Compiled, profileName, server, tool string, intrinsic profile.Tier) Decision {
	if c == nil {
		return Decision{Step: StepServer, Reason: string(profile.ReasonServerNotInProfile)}
	}
	d := Decision{Revision: c.Revision}
	cp := c.Profiles[profileName]
	if cp == nil || cp.Listing == nil {
		d.Step, d.Reason = StepServer, string(profile.ReasonServerNotInProfile)
		return d
	}
	ok, reason, tier := cp.Listing.Decide(server, tool, intrinsic)
	d.ProfileTier = tier
	switch {
	case ok:
		d.Admitted, d.Step = true, StepAdmission
	case reason == profile.ReasonServerNotInProfile:
		d.Step, d.Reason = StepServer, string(reason)
	case reason == profile.ReasonDeniedByRule:
		d.Step, d.Reason = StepDeny, string(reason)
		identity := server + ":" + tool
		for i := range cp.Deny {
			if r := &cp.Deny[i]; !r.Conditional && r.selects(identity, tier) {
				d.Rule = ref(cp.Name, r, "", "")
				break
			}
		}
	default:
		d.Step, d.Reason = StepAdmission, string(reason)
	}
	return d
}
