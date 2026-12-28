package server

import (
	"context"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/telemetry"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
)

// Spec 149 research R2: the two hooks of every dispatching door.
//
// decideCallPolicy replaces the bare CompiledPolicy.Decide a door ran before
// slice 4b. It decides the call with policydoc.DecideCall (steps 2 to 6) on the
// caller's arguments, writes the activity row of a refusal and builds the
// refusal. askBeforeDispatch (step 7, slice 7) runs after every other gate,
// right before the upstream call. The door-inventory test
// (policy_door_inventory_test.go) pins both on every door.

// callPolicyRequest is one call to decide.
type callPolicyRequest struct {
	// Door is one of storage.PolicyDoor*.
	Door       string
	Resolution ProfileResolution
	Index      *profileIndex
	Server     string
	Tool       string
	// Annotations and AnnotationsFound are the tool's reviewed identity.
	Annotations      *config.ToolAnnotations
	AnnotationsFound bool
	// Args are the arguments the upstream will receive, exactly (FR-014).
	Args      map[string]any
	SessionID string
	RequestID string
	// Companion marks a door whose refusal also writes a tool_call row for
	// the attempt (nested code_execution calls, Spec 124 D2).
	Companion bool
	// RoundTrip is the request's multi round-trip answer (2026-07-28:
	// inputResponses and requestState), read only by step 7 (policy_ask.go).
	RoundTrip mcp.MultiRoundTripParams

	// omitArgs and askWhy are set on the refusals of step 7: the row stores
	// no arguments and the text says why the call was not approved.
	omitArgs bool
	askWhy   string
}

// callPolicyResult is the outcome of decideCallPolicy.
type callPolicyResult struct {
	// Refused is true when the call must not be dispatched.
	Refused bool
	// Message is the human-readable refusal.
	Message string
	// BlockReason is the typed cause of a refusal.
	BlockReason profile.BlockReason
	// Body is the machine-readable refusal of a rule decision; nil for a
	// refusal no rule decided (tier cap, unannotated handling).
	Body *policyRefusalBody
	// DecisionID is the id of the refusal's activity row ("" when none).
	DecisionID string
	// Decision is the policy decision; zero when no policy document is in
	// force (the Spec 108 configuration decides alone).
	Decision policydoc.Decision
	// Recorded is true when decideCallPolicy wrote the refusal's activity
	// row and audit line: the door must not write another.
	Recorded bool

	// req is the request decided (step 7 asks about it and runs it again).
	req callPolicyRequest
	// inputRequired is the 2026-07-28 prompt of step 7 (askModern).
	inputRequired *mcp.CallToolResult

	dispatched bool
	// unsent is true once the dispatch is known to have handed nothing to
	// the transport (settleDispatch).
	unsent bool
	// now is the budget clock (policy_limit.go); nil = no limit unit taken.
	now func() time.Time
}

// MarkDispatched records that the door sends the call upstream. Its limit
// units stay pending (counted, and never leaving a window) until the
// transport hand-off charges them (withDispatchHook): a call that waits in
// an admission queue keeps holding them, and a call never handed over gives
// them back at Release.
func (r *callPolicyResult) MarkDispatched() {
	if r == nil {
		return
	}
	r.dispatched = true
}

// admission is what let a dispatched call through, for its tool_call row
// (Spec 149 FR-021b); nil when the policy document decided nothing or the
// call was not sent. MarkDispatched runs after askBeforeDispatch, so an ask
// rule on a dispatched call was approved by a person.
func (r *callPolicyResult) admission() *storage.PolicyAdmissionRef {
	if r == nil || r.Refused || !r.dispatched || r.unsent || !r.Decision.Admitted {
		return nil
	}
	d := r.Decision
	out := &storage.PolicyAdmissionRef{
		Profile:  r.req.Resolution.Name,
		Step:     policydoc.StepAdmission,
		Reason:   storage.PolicyAdmittedByTier,
		Revision: d.Revision,
		Tier:     d.ProfileTier.String(),
		Door:     r.req.Door,
	}
	if pol := r.req.Resolution.Policy; pol != nil && pol.Cap != profile.TierUnannotated {
		out.MaxTier = pol.Cap.String()
	}
	rule := d.Rule
	if rule != nil {
		out.Reason = storage.PolicyAdmittedByRule
	}
	if d.Ask != nil {
		rule, out.Step, out.Reason = d.Ask, policydoc.StepAsk, storage.PolicyAdmittedByApproval
	}
	if rule != nil {
		out.RuleID, out.Effect, out.ArgPath, out.MatcherKind = rule.ID, rule.Effect, rule.ArgPath, rule.MatcherKind
	}
	return out
}

// withDispatchHook returns ctx with a transport dispatch hook that counts
// the call's limit units from each hand-off to the upstream connection,
// after any admission queue the call waits in (Spec 149 FR-055): a unit is
// only ever moved later, so it covers every window the hand-off falls in.
func (r *callPolicyResult) withDispatchHook(ctx context.Context) context.Context {
	if r == nil || r.now == nil || !r.Decision.HoldsUnits() {
		return ctx
	}
	return transport.WithDispatchHook(ctx, func() { r.Decision.Restamp(r.now()) })
}

// releaseUnsent gives the limit units back for a call the door knows never
// reached the upstream after MarkDispatched (a placeholder the runtime
// refuses, a shed, a connection generation that moved): FR-055 charges only
// dispatched calls.
func (r *callPolicyResult) releaseUnsent() {
	if r != nil {
		r.Decision.Release()
	}
}

// settleDispatch gives the units back when the dispatch handed nothing to
// the transport (the call recorder of dispatchCtx counted no hand-off: not
// connected, shed, generation moved). Without a recorder it keeps them.
func (r *callPolicyResult) settleDispatch(dispatchCtx context.Context) {
	if r == nil {
		return
	}
	if rec := transport.CallRecorderFrom(dispatchCtx); rec != nil && rec.Snapshot().Dispatches == 0 {
		r.unsent = true
		r.releaseUnsent()
	}
}

// Release gives back the limit units of an admitted call that was not
// dispatched after all: another gate refused it, or it was never handed to
// the transport (its units are still pending). Doors defer it right after
// decideCallPolicy; units charged at a hand-off are kept.
func (r *callPolicyResult) Release() {
	if r == nil || (r.dispatched && !r.Decision.UnitsPending()) {
		return
	}
	r.Decision.Release()
}

// toolResult renders a refusal as an MCP tool result: the text, and the
// machine-readable body as structuredContent when a rule decided.
func (r *callPolicyResult) toolResult() *mcp.CallToolResult {
	if r.inputRequired != nil {
		return r.inputRequired
	}
	res := mcp.NewToolResultError(r.Message)
	if r.Body != nil {
		res.StructuredContent = r.Body.asMap()
	}
	return res
}

// blockedError renders a refusal as the error REST doors map to 403.
func (r *callPolicyResult) blockedError() *profile.ToolBlockedError {
	e := &profile.ToolBlockedError{Reason: r.BlockReason, Message: r.Message}
	if r.Body != nil {
		e.Policy = r.Body.asMap()
	}
	return e
}

// policyIdentityOf is the caller identity of spec Definitions: CEL's
// `subject` and the budget key. A server-edition user is kind "user" (the
// `users` feature is not implemented, so no rule can name one; it is never
// read as an administrator).
func policyIdentityOf(ac *auth.AuthContext) policydoc.Identity {
	switch {
	case ac == nil || ac.Anonymous:
		return policydoc.Identity{Kind: "anonymous"}
	case ac.Type == auth.AuthTypeAgent && ac.ClientID != "":
		return policydoc.Identity{Kind: "client", Name: ac.ClientID}
	case ac.Type == auth.AuthTypeAgent:
		return policydoc.Identity{Kind: "token", Name: ac.AgentName}
	case ac.IsAdmin():
		return policydoc.Identity{Kind: "admin"}
	default:
		return policydoc.Identity{Kind: "user", Name: ac.UserID}
	}
}

// toolHintsOf copies the reviewed annotation hints for CEL.
func toolHintsOf(a *config.ToolAnnotations) policydoc.ToolHints {
	if a == nil {
		return policydoc.ToolHints{}
	}
	return policydoc.ToolHints{ReadOnlyHint: a.ReadOnlyHint, DestructiveHint: a.DestructiveHint, IdempotentHint: a.IdempotentHint, OpenWorldHint: a.OpenWorldHint}
}

// compiledPolicyFor is the compiled document the request decides under:
// the revision its credential was resolved against when that revision is
// still kept, else the one in force. nil when no policy document is in
// force.
func (p *MCPProxyServer) compiledPolicyFor(ctx context.Context) *policydoc.Compiled {
	if p.mainServer == nil || p.mainServer.runtime == nil {
		return nil
	}
	rt := p.mainServer.runtime
	if rev := policyRevisionOf(ctx); rev != 0 {
		if snap := rt.PolicySnapshotAt(rev); snap != nil && snap.Active && snap.Compiled != nil {
			return snap.Compiled
		}
	}
	snap := rt.PolicySnapshot()
	if snap == nil || !snap.Active {
		return nil
	}
	return snap.Compiled
}

// policyDecideOptions are the DecideCall options of a call that may be
// dispatched: the core's budget store (slice 6b, policy_limit.go).
func (p *MCPProxyServer) policyDecideOptions(_ context.Context, now time.Time) []policydoc.DecideOption {
	return p.policyBudgetOptions(now)
}

// decideCallPolicy decides one call at a dispatching door (FR-010, FR-011).
// With no policy document in force the Spec 108 compiled policy decides
// alone, unchanged. Otherwise policydoc.DecideCall decides on the call's
// arguments; the Spec 108 projection of the same revision is the floor: a
// call it refuses is admitted only by a conditional allow rule whose
// conditions hold (which lifts the tier cap, as Spec 108 allows do).
//
// A refusal decided by a rule writes its policy_decision row synchronously
// (the decision id it returns resolves) and its audit line; every other
// refusal is emitted as before. The caller returns the refusal without
// writing another row (Recorded).
func (p *MCPProxyServer) decideCallPolicy(ctx context.Context, req callPolicyRequest) *callPolicyResult {
	res := &callPolicyResult{now: p.policyLimits.clock, req: req}
	legacy := req.Resolution.Policy
	if legacy == nil {
		return res
	}
	intrinsic := profile.IntrinsicTier(req.Annotations, req.AnnotationsFound)
	admitted108, reason108, tier108 := legacy.Decide(req.Server, req.Tool, intrinsic)
	subj := profileRefusalSubject(req.Resolution, req.Index)

	compiled := p.compiledPolicyFor(ctx)
	if compiled == nil || req.Resolution.Name == "" {
		if !admitted108 && reason108 != profile.ReasonServerNotInProfile {
			p.refuseLegacy(ctx, req, res, reason108, tier108, legacy.Cap, subj, nil)
		}
		return res
	}

	in := policydoc.CallInput{
		Profile:     req.Resolution.Name,
		Server:      req.Server,
		Tool:        req.Tool,
		Tier:        intrinsic,
		Annotations: toolHintsOf(req.Annotations),
		Args:        req.Args,
		Caller:      policyIdentityOf(auth.AuthContextFromContext(ctx)),
	}
	d := policydoc.DecideCall(compiled, in, p.policyDecideOptions(ctx, p.policyLimits.clock())...)
	res.Decision = d

	switch {
	case !admitted108 && reason108 == profile.ReasonServerNotInProfile && !d.Admitted && d.Step == policydoc.StepServer:
		// The server-scope gate above the hook owns this answer (unchanged).
		return res
	case d.Admitted && !admitted108 && (d.Rule == nil || !d.Rule.Conditional || d.Rule.Effect != policydoc.EffectAllow):
		// The projection refuses and no conditional allow lifted it: the two
		// views disagree (a revision published in between). Fail closed.
		d.Release()
		res.Decision = policydoc.Decision{Revision: d.Revision}
		reason := reason108
		if reason == profile.ReasonServerNotInProfile {
			reason = profile.ReasonDeniedByRule
		}
		p.refuseLegacy(ctx, req, res, reason, tier108, legacy.Cap, subj, nil)
		return res
	case d.Admitted:
		return res
	}

	// Refused by the policy.
	switch {
	case d.Step == policydoc.StepServer:
		// The projection admits the server but the compiled document of this
		// revision has no such profile or server: a revision published in
		// between. Fail closed with the non-disclosing rule text.
		p.refuseLegacy(ctx, req, res, profile.ReasonDeniedByRule, tier108, legacy.Cap, refusalSubject{}, nil)
	case isSpec108Reason(d.Reason) && (d.Rule == nil || !d.Rule.Conditional):
		// An unconditional rule, the tier cap or the unannotated handling:
		// the Spec 108 refusal text, unchanged, with the rule id when a rule
		// decided (FR-020).
		p.refuseLegacy(ctx, req, res, profile.Reason(d.Reason), d.ProfileTier, legacy.Cap, subj, &d)
	default:
		p.refuseByRule(ctx, req, res, d)
	}
	return res
}

// isSpec108Reason reports whether reason is a Spec 108 refusal reason.
func isSpec108Reason(reason string) bool {
	switch profile.Reason(reason) {
	case profile.ReasonDeniedByRule, profile.ReasonAboveTierCap, profile.ReasonUnannotatedHidden, profile.ReasonServerNotInProfile:
		return true
	}
	return false
}

// refuseLegacy refuses with the Spec 108 text. When d names an
// unconditional rule the row is written synchronously with the rule
// reference and the result carries the refusal body.
func (p *MCPProxyServer) refuseLegacy(ctx context.Context, req callPolicyRequest, res *callPolicyResult, reason profile.Reason, tier, capTier profile.Tier, subj refusalSubject, d *policydoc.Decision) {
	msg, blockReason := profileToolPolicyRefusal(reason, tier, capTier, req.Server, req.Tool, subj)
	res.Refused, res.Message, res.BlockReason = true, msg, blockReason
	if d != nil && d.Rule != nil {
		p.recordRuleRefusal(ctx, req, res, *d)
		return
	}
	res.Recorded = true
	if req.Companion {
		// The door writes the attempt's tool_call row and audit line, as it
		// always did for a refusal no rule decided (Spec 108 nested gate).
		return
	}
	recordProfileToolRefusal(ctx, &profile.ToolBlockedError{Reason: blockReason, Message: msg})
	p.emitActivityPolicyDecisionWithBlockReason(ctx, req.Server, req.Tool, req.SessionID, req.RequestID,
		"blocked", msg, telemetry.BlockReasonOther, string(blockReason))
}

// refuseByRule refuses a call a conditional rule (or an unevaluable
// condition) decided: the policy refusal text and body.
func (p *MCPProxyServer) refuseByRule(ctx context.Context, req callPolicyRequest, res *callPolicyResult, d policydoc.Decision) {
	res.Refused, res.BlockReason = true, policyBlockReason(d)
	p.recordRuleRefusal(ctx, req, res, d)
}

// recordRuleRefusal writes the refusal's row synchronously, then its audit
// line, and fills the decision id into the refusal.
func (p *MCPProxyServer) recordRuleRefusal(ctx context.Context, req callPolicyRequest, res *callPolicyResult, d policydoc.Decision) {
	res.Recorded = true
	ruleText := res.Message == ""
	render := func(id string) string { return policyRuleRefusalText(req.Server, req.Tool, d, id) }
	if req.askWhy != "" {
		render = func(id string) string { return policyAskRefusalText(req.Server, req.Tool, d, req.askWhy, id) }
	}
	if ruleText {
		// Text first without the id (for the row), then with it.
		res.Message = render("")
	}
	ref := storage.PolicyRuleRef{
		Profile:  d.Rule.Profile,
		RuleID:   d.Rule.ID,
		Effect:   d.Rule.Effect,
		Step:     d.Step,
		Reason:   d.Reason,
		Revision: d.Revision,
		Door:     req.Door,
	}
	ref.ArgPath, ref.MatcherKind = d.Rule.ArgPath, d.Rule.MatcherKind
	ref.CallerKind = policyIdentityOf(auth.AuthContextFromContext(ctx)).Kind
	if p.mainServer != nil && p.mainServer.runtime != nil {
		attr := p.activityAttribution(ctx, req.SessionID)
		id, err := p.mainServer.runtime.RecordPolicyRuleRefusal(runtime.PolicyRuleRefusal{
			ServerName:  req.Server,
			ToolName:    req.Tool,
			SessionID:   req.SessionID,
			RequestID:   req.RequestID,
			Message:     res.Message,
			BlockReason: string(res.BlockReason),
			Args:        req.Args,
			Rule:        ref,
			Companion:   req.Companion,
			OmitArgs:    req.omitArgs || d.Step == policydoc.StepAsk,
		}, attr)
		if err != nil {
			p.logger.Warn("policy: refusal row not written", zap.Error(err), zap.String("rule_id", ref.RuleID))
		} else {
			res.DecisionID = id
		}
	}
	if ruleText && res.DecisionID != "" {
		res.Message = render(res.DecisionID)
	}
	res.Body = newPolicyRefusalBody(d, res.DecisionID)
	if req.Companion {
		// The door writes the attempt's tool_call row and audit line.
		return
	}
	recordProfileToolRefusal(ctx, res.blockedError())
	// The audit line keeps its closed reason set: a policy_* reason is a
	// profile_rule denial there (auditReasonFromBlockKeyAndProfileReason).
	p.auditAuthzWithProfileReason(ctx, "deny", telemetry.BlockReasonOther, string(res.BlockReason))
	p.recordAvailabilityBlock(telemetry.BlockReasonOther)
}

type callPolicyResultKey struct{}

// withCallPolicyResult carries an admitted decision from a door's gate to its
// dispatch (the nested code_execution bridge decides and dispatches in two
// places) and to the emitters of the call's activity row (activityAttribution
// reads what admitted it).
func withCallPolicyResult(ctx context.Context, r *callPolicyResult) context.Context {
	return context.WithValue(ctx, callPolicyResultKey{}, r)
}

// callPolicyResultFrom is the decision withCallPolicyResult carried, or nil.
func callPolicyResultFrom(ctx context.Context) *callPolicyResult {
	r, _ := ctx.Value(callPolicyResultKey{}).(*callPolicyResult)
	return r
}
