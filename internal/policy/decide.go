package policy

import (
	"math"
	"sort"
	"time"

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
	ReasonRateLimited           = "rate_limited"
	// ReasonApprovalDenied: an ask rule applied and the person did not
	// approve (declined, cancelled, accepted without approve: true, or did
	// not answer in time), or the answer could not be matched to the call.
	ReasonApprovalDenied = "approval_denied"
	// ReasonApprovalUnavailable: an ask rule applied and nobody can be asked
	// on this session (FR-052).
	ReasonApprovalUnavailable = "approval_unavailable"
)

// MatcherKindWhen is RuleRef.MatcherKind when the reported part of a rule's
// conditions is its CEL `when` (ArgPath is then empty).
const MatcherKindWhen = "when"

// ServerScopeAll is Decision.ServerScope (and a refusal body's
// server_scope) when the server is in reach through the all-servers scope.
const ServerScopeAll = "all_servers"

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
	// RetryAfterSeconds is set with ReasonRateLimited: whole seconds (at
	// least 1) until every spent limit rule of the call has a unit again.
	RetryAfterSeconds int
	// Ask is the ask rule a person must approve before the admitted call is
	// dispatched (step 7, FR-050): the first by id whose conditions hold.
	// nil when no ask rule applies. Step 7 itself (asking) is the door's.
	Ask *RuleRef

	// ServerScope is ServerScopeAll when the server passed step 2 through
	// the profile's all-servers scope (servers: ["*"], #2315); "" otherwise.
	ServerScope string

	// reservation holds the limit units an admitted call took (WithBudget).
	reservation *Reservation
}

// Release gives back the limit units the decision took: the caller calls
// it when the admitted call is not dispatched after all (another gate
// refused it, the upstream could not be reached before dispatch) or waits
// for approval (FR-055, FR-050). It is safe to call more than once, on a
// refusal and on a decision that took no unit.
func (d Decision) Release() { d.reservation.Release() }

// Restamp moves the limit units the decision took to now, the time the call
// is dispatched (Reservation.Restamp).
func (d Decision) Restamp(now time.Time) { d.reservation.Restamp(now) }

// HoldsUnits reports whether the decision took limit units.
func (d Decision) HoldsUnits() bool { return d.reservation != nil }

// UnitsPending reports whether the decision's units still wait for the
// dispatch (WithBudgetAtDispatch, no Restamp or Release yet).
func (d Decision) UnitsPending() bool { return d.reservation.Pending() }

// DecideOption configures the limit step of DecideCall.
type DecideOption func(*decideOptions)

type decideOptions struct {
	budgets *Budgets
	now     time.Time
	preview bool
	// pending: the units wait for the dispatch (Decision.Restamp).
	pending bool
	// revision is the compiled policy's revision (set by DecideCall).
	revision uint64
}

// WithBudget charges the call's limit rules against b at time now (step 6):
// an admitted decision holds the units until Release. The clock is the
// caller's; DecideCall never reads it.
func WithBudget(b *Budgets, now time.Time) DecideOption {
	return func(o *decideOptions) { o.budgets, o.now, o.preview, o.pending = b, now, false, false }
}

// WithBudgetAtDispatch is WithBudget for a caller that dispatches later
// and says so: an admitted decision's units count from the decision until
// Restamp charges them at the dispatch or Release gives them back
// (Budgets.ReservePending). Every such decision must end in one of the two.
func WithBudgetAtDispatch(b *Budgets, now time.Time) DecideOption {
	return func(o *decideOptions) { o.budgets, o.now, o.preview, o.pending = b, now, false, true }
}

// WithBudgetPreview checks the call's limit rules against b at time now
// without taking a unit (explain, FR-023: no side effects).
func WithBudgetPreview(b *Budgets, now time.Time) DecideOption {
	return func(o *decideOptions) { o.budgets, o.now, o.preview, o.pending = b, now, true, false }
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

// DecideCall decides one tool call under the compiled policy: steps 2 to 7
// of spec "How a call is decided" (FR-010). Step 1 (resolving the effective
// profile) is the caller's. For step 7 it only finds the ask rule: an
// admitted decision whose Ask is set must be approved by a person before
// the door dispatches it (the door asks, FR-050). An ask rule whose
// conditions cannot be evaluated refuses (FR-013).
//
// Step 6 (limit) takes one unit from the caller's budget of every matching
// limit rule in one atomic step (FR-055); it needs WithBudget, or
// WithBudgetPreview for a decision without side effects. Without either a
// matching limit rule cannot be decided and refuses (rule_unevaluable): a
// door that forgets the budget fails closed. A call refused before step 6
// takes no unit.
//
// The result does not depend on rule order: inside each step rules are
// tried in rule-id order and the first refusing one is reported (FR-012).
// A condition that cannot be evaluated refuses for deny, require and limit
// and never admits for allow (FR-013). Without WithBudget it has no side
// effects.
func DecideCall(c *Compiled, in CallInput, opts ...DecideOption) Decision {
	var o decideOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if c == nil {
		return Decision{Step: StepServer, Reason: string(profile.ReasonServerNotInProfile)}
	}
	o.revision = c.Revision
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
	if !cp.Call.HasServer(in.Server) {
		d.Step, d.Reason = StepServer, string(profile.ReasonServerNotInProfile)
		return d
	}
	if cp.Call.AllServers {
		d.ServerScope = ServerScopeAll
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
	// otherwise the Spec 108 cap decides. The allow rules' paths are charged
	// together, after deny and require are decided, so an allow never spends
	// the budget a narrowing rule needs while the call stays within one
	// per-call budget (Spec 127 FR-014). Allows can still share it: removing
	// one may let another be evaluated, so a change classifier (slice 3)
	// must not count removing a conditional allow as narrowing while other
	// conditional allows select the same tool.
	ce.prepare(cp, identity, allowRules)
	var missed *RuleRef
	var missedReason string
	var admittedBy *RuleRef
	for i := range cp.Allow {
		r := &cp.Allow[i]
		if !r.selects(identity, tier) {
			continue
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

	// Step 6: limit.
	res, refusal := decideLimit(cp, ce, identity, tier, o)
	if refusal != nil {
		d.RetryAfterSeconds = refusal.RetryAfterSeconds
		return refuse(StepLimit, refusal.Reason, refusal.Rule)
	}

	// Step 7: ask. The first ask rule by id whose conditions hold names the
	// approval. Any ask rule that cannot be evaluated refuses (FR-013), also
	// when an earlier one holds, and gives the limit units back: the call is
	// not dispatched.
	for i := range cp.Ask {
		r := &cp.Ask[i]
		if !r.selects(identity, tier) {
			continue
		}
		switch o, p, k := r.conditions(ce); o {
		case Holds:
			if d.Ask == nil {
				d.Ask = ref(cp.Name, r, p, k)
			}
		case Unevaluable:
			d.Ask = nil
			res.Release()
			return refuse(StepAsk, ReasonRuleUnevaluable, ref(cp.Name, r, p, k))
		}
	}

	d.Admitted, d.Step, d.Rule = true, StepAdmission, admittedBy
	d.reservation = res
	return d
}

// limitRefusal is a refusal by step 6.
type limitRefusal struct {
	Reason            string
	Rule              *RuleRef
	RetryAfterSeconds int
}

// decideLimit is step 6. The limit rules that select the tool are tried in
// id order. A rule refuses when its conditions cannot be evaluated or when
// its budget is spent; the first refusing rule by id is reported (FR-012)
// and nothing is charged. A rule whose conditions fail does not apply.
// When none refuses, every rule that applies is charged in one atomic step.
func decideLimit(cp *CompiledProfile, ce *callEval, identity string, tier profile.Tier, o decideOptions) (*Reservation, *limitRefusal) {
	var matching []*CompiledRule
	var unev *limitRefusal
	unevAt := -1 // matching rules before the first unevaluable one by id
	for i := range cp.Limit {
		r := &cp.Limit[i]
		if !r.selects(identity, tier) {
			continue
		}
		out, p, k := r.conditions(ce)
		if out == Unevaluable && unev == nil {
			// The rules before it by id may still refuse first (spent).
			unev = &limitRefusal{Reason: ReasonRuleUnevaluable, Rule: ref(cp.Name, r, p, k)}
			unevAt = len(matching)
		}
		if out == Holds {
			matching = append(matching, r)
		}
	}
	if len(matching) == 0 {
		return nil, unev
	}
	if o.budgets == nil {
		// Every matching rule refuses (it cannot be decided): the first
		// refusing rule by id.
		if unev != nil && unevAt == 0 {
			return nil, unev
		}
		return nil, &limitRefusal{Reason: ReasonRuleUnevaluable, Rule: ref(cp.Name, matching[0], "", "")}
	}
	reqs := make([]BudgetRequest, len(matching))
	for i, r := range matching {
		reqs[i] = BudgetRequest{Key: BudgetKey{Caller: ce.in.Caller, Profile: cp.Name, Rule: r.ID}, Limit: r.Limit, Revision: o.revision}
	}
	var res *Reservation
	var spent *BudgetRefusal
	switch {
	case o.preview || unev != nil:
		spent = o.budgets.Check(o.now, reqs...)
	case o.pending:
		res, spent = o.budgets.ReservePending(o.now, reqs...)
	default:
		res, spent = o.budgets.Reserve(o.now, reqs...)
	}
	// The retry time covers every spent rule; the reported rule is the
	// first refusing one by id, so an unevaluable rule before the first
	// spent one wins.
	if spent != nil && (unev == nil || spent.Index < unevAt) {
		idx := spent.Index
		if idx < 0 || idx >= len(matching) {
			idx = 0
		}
		return nil, &limitRefusal{Reason: ReasonRateLimited, Rule: ref(cp.Name, matching[idx], "", ""), RetryAfterSeconds: retrySeconds(spent.RetryAfter)}
	}
	if unev != nil {
		return nil, unev
	}
	return res, nil
}

// retrySeconds rounds a wait up to whole seconds, at least 1.
func retrySeconds(d time.Duration) int {
	s := int(math.Ceil(d.Seconds()))
	if s < 1 {
		return 1
	}
	return s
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
