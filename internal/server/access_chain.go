package server

import (
	"context"
	"fmt"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/connect"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/preflight"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toolreview"
)

// The access chain (Spec 108 FR-032, FR-035): for one subject and one
// (server, tool), the ordered verdict of every gate a real call would meet.
// It is the ONE evaluator behind GET /tools?client= / ?profile= (this PR), the
// MCP effective_tools operation (108-h) and the access explainer (108-f).
//
// It lives in this package, not internal/runtime, because every predicate it
// consults (the profile resolver, the shared per-tool gate, the target-tier
// derivation) is unexported here. Each step calls the REAL predicate the
// dispatch path calls; none of the logic is copied (FR-035, R2), and
// TestEvaluateAccess_CallableEqualsDispatchOutcome runs the real dispatch for
// every row.

// AccessEvaluator evaluates the access chain for one subject. It resolves the
// subject once (its credential, binding and profile index snapshot) and then
// answers per (server, tool). It is not safe to keep across a config change.
type AccessEvaluator struct {
	p       *MCPProxyServer
	subject profile.AccessSubject

	// credentialFail is set when the subject's connection cannot authenticate
	// at all (revoked or expired credential, no credential under
	// require_mcp_auth, or no readable record); every step then reports the
	// credential reason and the rest are skipped.
	credentialFail   bool
	credentialDetail string
	skipCredential   bool

	res ProfileResolution
	idx *profileIndex
	// bind applies the policy binding to a credential record's identity:
	// the document in force, or a candidate's (Spec 149 T068).
	policyBinding func(*auth.AuthContext) *auth.AuthContext
	authCtx       *auth.AuthContext // the request identity after ScopedView; nil = administrator
	dangling      bool
	cfg           *config.Config
	// budgetCaller, when set, is the caller whose limit budgets EvaluateCall
	// previews instead of the subject's (a suggestion verifies against the
	// budget the refused call was charged to).
	budgetCaller *policydoc.Identity
}

// EvaluateAccess is the one-shot form of NewAccessEvaluator(...).Evaluate.
// A subject that cannot be resolved (unknown profile) yields a not-visible,
// not-callable verdict whose only failing step is profile.
func (p *MCPProxyServer) EvaluateAccess(subject profile.AccessSubject, server, tool string) profile.AccessVerdict {
	ev, err := p.NewAccessEvaluator(subject)
	if err != nil {
		return failedAccessVerdict(profile.StepProfile, err.Error())
	}
	return ev.Evaluate(server, tool)
}

func failedAccessVerdict(step profile.ExplainStep, detail string) profile.AccessVerdict {
	steps := make([]profile.AccessStep, 0, len(profile.StepOrder()))
	failed := false
	for _, s := range profile.StepOrder() {
		switch {
		case s == step:
			steps = append(steps, profile.AccessStep{Step: s, Status: profile.AccessStepFail, Detail: detail})
			failed = true
		case failed:
			steps = append(steps, profile.AccessStep{Step: s, Status: profile.AccessStepSkip})
		default:
			steps = append(steps, profile.AccessStep{Step: s, Status: profile.AccessStepPass})
		}
	}
	return profile.AccessVerdict{Reason: profile.AccessReasonFromStep(step), Steps: steps}
}

// NewAccessEvaluator resolves the subject.
//
//   - profile: the profile's own reach, as a /mcp/p/<slug> request resolves it.
//     The credential and token_permission steps are skipped.
//   - client, credential state client: the credential record's binding through
//     the real resolver (locked -> source pin, switchable -> source binding).
//   - client, admin_key: evaluated as administrator (the client holds the admin
//     key; no profile applies).
//   - client, none: evaluated as the anonymous caller its keyless connection
//     would be: refused outright under require_mcp_auth, otherwise resolved
//     through anonymous_profile and the FR-008a binding guard.
//   - client, revoked / expired (or an unreadable record): the credential
//     step fails for every row.
func (p *MCPProxyServer) NewAccessEvaluator(subject profile.AccessSubject) (*AccessEvaluator, error) {
	cfg := p.currentConfig()
	base := auth.WithAuthContext(context.Background(), auth.AdminContext())
	return p.newAccessEvaluatorIn(subject, cfg, p.profileIndexCurrent(base), p.policyBind)
}

// newAccessEvaluatorIn resolves the subject over an explicit config, index
// and binding: the live ones, or a candidate policy's (Spec 149 T068).
func (p *MCPProxyServer) newAccessEvaluatorIn(subject profile.AccessSubject, cfg *config.Config, idx *profileIndex, bind func(*auth.AuthContext) *auth.AuthContext) (*AccessEvaluator, error) {
	base := auth.WithAuthContext(context.Background(), auth.AdminContext())
	ev := &AccessEvaluator{p: p, subject: subject, idx: idx, cfg: cfg, policyBinding: bind}

	switch subject.Kind {
	case profile.AccessSubjectProfile:
		scope := profileScopeFromIndex(idx, subject.Profile)
		if scope == nil {
			return nil, profile.ErrUnknownProfile
		}
		ev.skipCredential = true
		ctx := profile.WithProfileScope(base, scope)
		ev.res = p.resolveProfileV3(ctx, idx)
		ev.authCtx = nil // profile reach is independent of any token
		ev.markDangling()
		return ev, nil

	case profile.AccessSubjectToken:
		return p.newTokenEvaluator(ev, subject)

	case profile.AccessSubjectAnonymous:
		ev.evaluateAnonymous()
		ev.markDangling()
		return ev, nil

	case profile.AccessSubjectClient:
		record, err := p.clientCredentialRecord(subject.ClientID)
		if err != nil {
			return nil, err
		}
		if record == nil && connect.FindClient(subject.ClientID) == nil {
			return nil, profile.ErrUnknownClient
		}
		state := subject.CredentialState
		if state == "" || state == profile.CredentialStateClient || state == profile.CredentialStateUnknown {
			state = credentialStateOf(record, time.Now())
		}
		switch state {
		case profile.CredentialStateClient:
			if record == nil {
				ev.failCredential("no active client credential")
				return ev, nil
			}
			ac := ev.policyBinding(record.AuthContext())
			ev.res = p.resolveProfileV3(auth.WithAuthContext(context.Background(), ac), idx)
			ev.authCtx = ac
		case profile.CredentialStateAdminKey:
			ev.res = p.resolveProfileV3(base, idx)
			ev.authCtx = nil
		case profile.CredentialStateNone:
			if cfg != nil && config.EffectiveRequireMCPAuth(cfg) {
				ev.failCredential("the client holds no credential and require_mcp_auth is on")
				return ev, nil
			}
			ev.evaluateAnonymous()
		default: // revoked, expired
			ev.failCredential(fmt.Sprintf("the client's credential is %s", state))
			return ev, nil
		}
		// "What would this client get on profile X": the client's credential
		// (its token servers and permissions) evaluated under another profile.
		// The profile reach comes from the profile itself, like a profile
		// subject; the client's pin or binding would otherwise win FR-020.
		if subject.Profile != "" && (state == profile.CredentialStateClient || state == profile.CredentialStateAdminKey) {
			scope := profileScopeFromIndex(idx, subject.Profile)
			if scope == nil {
				return nil, profile.ErrUnknownProfile
			}
			ev.res = p.resolveProfileV3(profile.WithProfileScope(base, scope), idx)
		}
		ev.markDangling()
		return ev, nil
	}
	return nil, fmt.Errorf("unknown access subject kind %q", subject.Kind)
}

// evaluateAnonymous resolves the subject as the anonymous caller a keyless
// connection would be: through anonymous_profile and the FR-008a binding guard.
func (ev *AccessEvaluator) evaluateAnonymous() {
	if ev.cfg != nil && config.EffectiveRequireMCPAuth(ev.cfg) {
		ev.failCredential("an anonymous caller is refused: require_mcp_auth is on")
		return
	}
	ac := auth.AnonymousContext()
	ctx := auth.WithAuthContext(context.Background(), ac)
	ev.res = ev.p.resolveProfileV3(ctx, ev.idx)
	ev.authCtx = auth.ScopedView(ac, ev.res.anonymousConfinementActive())
}

// newTokenEvaluator resolves a regular agent token: its pin is the base
// profile, its AllowedServers and Permissions apply, and a revoked or expired
// token fails the credential step. A client credential is not a token here.
func (p *MCPProxyServer) newTokenEvaluator(ev *AccessEvaluator, subject profile.AccessSubject) (*AccessEvaluator, error) {
	if p.storage == nil {
		return nil, profile.ErrUnknownToken
	}
	rec, err := p.storage.GetAgentTokenByName(subject.TokenName)
	if err != nil {
		return nil, fmt.Errorf("cannot read the token: %w", err)
	}
	if rec == nil {
		return nil, profile.ErrUnknownToken
	}
	if rec.Kind == auth.KindClient {
		return nil, profile.ErrClientCredentialToken
	}
	switch state := credentialStateOf(rec, time.Now()); state {
	case profile.CredentialStateRevoked, profile.CredentialStateExpired:
		ev.failCredential(fmt.Sprintf("the token is %s", state))
		return ev, nil
	}
	ac := ev.policyBinding(rec.AuthContext())
	ctx := auth.WithAuthContext(context.Background(), ac)
	if subject.Profile != "" {
		// The token's credential (its servers and permissions) under a
		// profile it selected by URL or session (Spec 149 suggest): the
		// selection goes through the resolver, which keeps the pin.
		scope := profileScopeFromIndex(ev.idx, subject.Profile)
		if scope == nil {
			return nil, profile.ErrUnknownProfile
		}
		ctx = profile.WithProfileScope(ctx, scope)
	}
	ev.res = p.resolveProfileV3(ctx, ev.idx)
	ev.authCtx = ac
	ev.markDangling()
	return ev, nil
}

func (ev *AccessEvaluator) failCredential(detail string) {
	ev.credentialFail = true
	ev.credentialDetail = detail
}

// markDangling records the FR-020 "profile" step failures: a base that no
// longer resolves, or the FR-008a anonymous binding guard.
func (ev *AccessEvaluator) markDangling() {
	ev.dangling = ev.res.BindingGuarded ||
		(ev.res.Base != "" && ev.idx != nil && ev.idx.position(ev.res.Base) < 0)
}

// clientCredentialRecord returns the kind=client credential record of a
// client, nil when it has none.
func (p *MCPProxyServer) clientCredentialRecord(clientID string) (*auth.AgentToken, error) {
	if p.storage == nil || clientID == "" {
		return nil, nil
	}
	all, err := p.storage.ListAgentTokens()
	if err != nil {
		return nil, fmt.Errorf("cannot read client credentials: %w", err)
	}
	name := auth.ClientTokenName(clientID)
	for i := range all {
		if all[i].Name == name && all[i].Kind == auth.KindClient && all[i].UserID == "" {
			rec := all[i]
			return &rec, nil
		}
	}
	return nil, nil
}

func credentialStateOf(t *auth.AgentToken, now time.Time) profile.CredentialState {
	switch {
	case t == nil:
		return profile.CredentialStateNone
	case t.Revoked:
		return profile.CredentialStateRevoked
	case (t.Kind == auth.KindClient || !t.ExpiresAt.IsZero()) && !t.ExpiresAt.After(now):
		// A zero ExpiresAt on a regular agent token means it never expires.
		return profile.CredentialStateExpired
	default:
		return profile.CredentialStateClient
	}
}

// globalGateBlocksUpstream is the FR-032 global_gate step for an upstream tool
// of the given tier. On main, read_only_mode and disable_management gate only
// the MANAGEMENT operations (upstream_servers mutations); they do not block an
// upstream tool call, so the step passes for every upstream row. If a future
// dispatch gate is added it must be added here and in the dispatch path
// together: callable has to equal the real outcome (SC-009).
func globalGateBlocksUpstream(_ *config.Config, _ profile.Tier) (blocked bool, detail string) {
	return false, ""
}

// Evaluate walks the chain for one (server, tool).
func (ev *AccessEvaluator) Evaluate(server, tool string) profile.AccessVerdict {
	p := ev.p
	annotations, found := p.EffectiveAnnotations(server, tool)
	intrinsic := profile.IntrinsicTier(annotations, found)
	verdict := profile.AccessVerdict{ProfileTier: intrinsic}
	steps := make([]profile.AccessStep, 0, len(profile.StepOrder()))
	firstFail := profile.AccessReasonNone

	record := func(step profile.ExplainStep, status profile.AccessStepStatus, reason profile.AccessReason, detail string) {
		steps = append(steps, profile.AccessStep{Step: step, Status: status, Detail: detail})
		if status == profile.AccessStepFail && firstFail == profile.AccessReasonNone {
			firstFail = reason
		}
	}
	finish := func() profile.AccessVerdict {
		verdict.Steps = steps
		verdict.Reason = firstFail
		verdict.Callable = firstFail == profile.AccessReasonNone
		visible := true
		for _, s := range steps {
			switch s.Step {
			case profile.StepCredential, profile.StepProfile, profile.StepServerInScope, profile.StepToolRule, profile.StepTierCap:
				if s.Status == profile.AccessStepFail {
					visible = false
				}
			}
		}
		verdict.Visible = visible
		return verdict
	}

	// 1. credential
	switch {
	case ev.skipCredential:
		record(profile.StepCredential, profile.AccessStepSkip, "", "a profile subject holds no credential")
	case ev.credentialFail:
		record(profile.StepCredential, profile.AccessStepFail, profile.AccessReasonCredential, ev.credentialDetail)
		for _, s := range profile.StepOrder()[1:] {
			record(s, profile.AccessStepSkip, "", "")
		}
		return finish()
	default:
		record(profile.StepCredential, profile.AccessStepPass, "", "")
	}

	// 2. profile: a base that no longer resolves (or the anonymous binding
	// guard) is authoritative deny-all, never a fall-through (FR-020).
	if ev.dangling {
		record(profile.StepProfile, profile.AccessStepFail, profile.AccessReasonProfile, "the profile binding does not resolve")
	} else {
		record(profile.StepProfile, profile.AccessStepPass, "", "")
	}

	// 3. server_in_scope: the profile's servers first (server_not_in_profile),
	// then the token's servers.
	switch {
	case ev.res.Scope != nil && !ev.res.Scope.Allows(server):
		record(profile.StepServerInScope, profile.AccessStepFail, profile.AccessReasonServerNotInProfile, "the server is not in the profile")
	case ev.authCtx != nil && !ev.authCtx.IsAdmin() && !ev.authCtx.CanAccessServer(server):
		record(profile.StepServerInScope, profile.AccessStepFail, profile.AccessReasonServerInScope, "the server is outside the credential's servers")
	case ev.res.Policy != nil && ev.res.Policy.AllServers:
		// Issue #2315: say why the server is in scope.
		record(profile.StepServerInScope, profile.AccessStepPass, "", profile.AllServersScopeDetail)
	default:
		record(profile.StepServerInScope, profile.AccessStepPass, "", "")
	}

	// 4. tool_rule and 5. tier_cap: the compiled policy's FR-010 decision.
	ruleStatus, ruleReason, ruleDetail := profile.AccessStepPass, profile.AccessReasonNone, ""
	tierStatus, tierReason, tierDetail := profile.AccessStepPass, profile.AccessReasonNone, ""
	if policy := ev.res.Policy; policy != nil {
		admitted, reason, tier := policy.Decide(server, tool, intrinsic)
		verdict.ProfileTier = tier
		if !admitted {
			switch reason {
			case profile.ReasonDeniedByRule:
				ruleStatus, ruleReason, ruleDetail = profile.AccessStepFail, profile.AccessReasonDeniedByRule, "a deny rule matches"
				tierStatus = profile.AccessStepSkip
			case profile.ReasonUnannotatedHidden, profile.ReasonAboveTierCap:
				tierStatus, tierReason = profile.AccessStepFail, profile.AccessReasonFromDecision(reason)
				tierDetail = string(reason)
			}
			// server_not_in_profile is reported by step 3 above.
		}
	}
	record(profile.StepToolRule, ruleStatus, ruleReason, ruleDetail)
	record(profile.StepTierCap, tierStatus, tierReason, tierDetail)

	// 6. token_permission: the target tool's tier against the credential's
	// permissions, exactly as dispatch authorizes a scoped caller
	// (handleCallToolVariant: tierForAnnotations + HasPermission).
	switch {
	case ev.skipCredential:
		record(profile.StepTokenPermission, profile.AccessStepSkip, "", "a profile subject holds no token")
	case ev.authCtx != nil && !ev.authCtx.IsAdmin():
		perm := tierForAnnotations(annotations, found)
		if perm != "" && !ev.authCtx.HasPermission(perm) {
			record(profile.StepTokenPermission, profile.AccessStepFail, profile.AccessReasonTokenPermission, "the credential lacks '"+perm+"' permission")
		} else {
			record(profile.StepTokenPermission, profile.AccessStepPass, "", "")
		}
	default:
		record(profile.StepTokenPermission, profile.AccessStepPass, "", "")
	}

	// 7. global_gate
	if blocked, detail := globalGateBlocksUpstream(ev.cfg, verdict.ProfileTier); blocked {
		record(profile.StepGlobalGate, profile.AccessStepFail, profile.AccessReasonGlobalGate, detail)
	} else {
		record(profile.StepGlobalGate, profile.AccessStepPass, "", "")
	}

	// 8. server_state and 9. tool_approval: the shared per-tool gate every
	// dispatch path consults.
	gate := p.evaluateExactToolGate(server, tool)
	stateStatus, stateDetail := profile.AccessStepPass, ""
	approvalStatus, approvalDetail := profile.AccessStepPass, ""
	switch gate.class {
	case preflight.ToolClassServerNotConfigured:
		stateStatus, stateDetail = profile.AccessStepFail, "the server is not configured"
	case preflight.ToolClassServerQuarantined:
		stateStatus, stateDetail = profile.AccessStepFail, "the server is quarantined"
	case preflight.ToolClassServerDisabled:
		stateStatus, stateDetail = profile.AccessStepFail, "the server is disabled"
	case preflight.ToolClassPendingApproval, preflight.ToolClassChanged:
		approvalStatus, approvalDetail = profile.AccessStepFail, "the tool is awaiting approval ("+string(gate.class)+")"
	case preflight.ToolClassBlockedByUser, preflight.ToolClassDeniedByConfig:
		approvalStatus, approvalDetail = profile.AccessStepFail, "the tool is disabled ("+string(gate.class)+")"
	}
	if gate.storageErr != nil && approvalStatus == profile.AccessStepPass && stateStatus == profile.AccessStepPass {
		approvalStatus, approvalDetail = profile.AccessStepFail, "the tool's approval state could not be read"
	}
	if gate.refusedForReviewDirty() && approvalStatus == profile.AccessStepPass && stateStatus == profile.AccessStepPass {
		// Spec 117 FR-018: dispatch is refused while the server's latest
		// capture is incomplete; visibility verdicts are unchanged.
		approvalStatus, approvalDetail = profile.AccessStepFail, toolreview.ErrReviewNotRecorded.Error()
	}
	if stateStatus == profile.AccessStepPass {
		if client, exists := p.upstreamManager.GetClient(server); !exists || !client.IsConnected() {
			stateStatus, stateDetail = profile.AccessStepFail, "the server is not connected"
		}
	}
	record(profile.StepServerState, stateStatus, profile.AccessReasonServerState, stateDetail)
	record(profile.StepToolApproval, approvalStatus, profile.AccessReasonToolApproval, approvalDetail)

	return finish()
}

// policyBind applies the Spec 149 policy binding to a credential's context
// (runtime.ApplyPolicyBinding); unchanged without a runtime.
func (p *MCPProxyServer) policyBind(ac *auth.AuthContext) *auth.AuthContext {
	if p == nil || p.mainServer == nil || p.mainServer.runtime == nil {
		return ac
	}
	return p.mainServer.runtime.ApplyPolicyBinding(ac)
}

// CallEvaluation is what a call with these arguments would get (Spec 149
// T106): the access chain, the Spec 085 argument-schema check and the
// policy decision, without side effects (no activity row, no budget unit, no
// upstream call).
type CallEvaluation struct {
	// Verdict is the access chain without arguments.
	Verdict profile.AccessVerdict
	// SchemaError is the Spec 085 refusal of the arguments ("" = valid or
	// no schema to check).
	SchemaError string
	// Decision is the policy decision on the arguments; nil without a
	// policy document or an effective profile.
	Decision *policydoc.Decision
	// Callable: every gate admits the call.
	Callable bool
	// Gate names the first refusing gate when not callable: an access
	// chain step, "argument_schema" or "policy".
	Gate string
}

// Gate names of CallEvaluation.Gate beyond the access chain steps.
const (
	CallGateArgumentSchema = "argument_schema"
	CallGatePolicy         = "policy"
)

// EvaluateCall evaluates a call by the evaluator's subject with args under
// compiled (the document in force, or a candidate; nil = no policy
// document): the chain's gates, argument-schema validation, then
// DecideCall, exactly as dispatch orders them. The policy decides the
// tool_rule and tier_cap steps, so a conditional allow whose conditions hold
// lifts the tier cap as at dispatch, and a decision the Spec 108 projection
// does not share fails closed.
func (ev *AccessEvaluator) EvaluateCall(compiled *policydoc.Compiled, server, tool string, args map[string]any) CallEvaluation {
	p := ev.p
	out := CallEvaluation{Verdict: ev.Evaluate(server, tool)}
	// Steps before tool_rule (credential, profile, server scope) refuse
	// before the policy is consulted; tool_rule and tier_cap are the
	// policy's; the steps after it refuse after the policy admits.
	policyRefused := false
	early, late := profile.ExplainStep(""), profile.ExplainStep("")
	reachedPolicy := false
	for _, s := range out.Verdict.Steps {
		if s.Step == profile.StepToolRule || s.Step == profile.StepTierCap {
			reachedPolicy = true
			if s.Status == profile.AccessStepFail {
				policyRefused = true
			}
			continue
		}
		if s.Status != profile.AccessStepFail {
			continue
		}
		switch {
		case !reachedPolicy && early == "":
			early = s.Step
		case reachedPolicy && late == "":
			late = s.Step
		}
	}
	if early != "" {
		out.Gate = string(early)
		return out
	}
	if _, catalogued := p.EffectiveAnnotations(server, tool); !catalogued {
		// A name the proxy has no tool for is refused by a real call
		// ("tool not found"); the explainer reports a later failing gate
		// (server quarantine, disabled server) first, else the approval step.
		out.Gate = string(profile.StepToolApproval)
		if late != "" {
			out.Gate = string(late)
		}
		return out
	}

	if compiled != nil && ev.res.Name != "" && !ev.dangling {
		annotations, found := p.EffectiveAnnotations(server, tool)
		in := policydoc.CallInput{
			Profile: ev.res.Name, Server: server, Tool: tool,
			Tier:        profile.IntrinsicTier(annotations, found),
			Annotations: toolHintsOf(annotations),
			Args:        args,
			Caller:      policyIdentityOf(ev.authCtx),
		}
		if ev.budgetCaller != nil {
			in.Caller = *ev.budgetCaller
		}
		// A preview of the live budgets: explain and suggestions charge
		// nothing (FR-023).
		d := policydoc.DecideCall(compiled, in, p.policyBudgetPreview())
		d.Release()
		out.Decision = &d
		lifted := d.Admitted && d.Rule != nil && d.Rule.Conditional && d.Rule.Effect == policydoc.EffectAllow
		if !d.Admitted || (policyRefused && !lifted) {
			out.Gate = CallGatePolicy
			return out
		}
	} else if policyRefused {
		out.Gate = CallGatePolicy
		return out
	}
	if late != "" {
		out.Gate = string(late)
		return out
	}

	// Spec 085: the schema check runs after the policy at dispatch, on a
	// callable target.
	if meta := p.lookupIndexedTool(server, tool); meta != nil {
		if ok, verr, _ := p.inputValidator.validateArgs(server+":"+tool, meta.Hash, meta.ParamsJSON, args); !ok {
			out.SchemaError = oneLineValidationDetail(verr)
			out.Gate = CallGateArgumentSchema
			return out
		}
	}
	out.Callable = true
	return out
}
