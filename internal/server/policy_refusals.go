package server

import (
	"fmt"

	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// Spec 149 FR-020: the refusal of a call by a policy rule. It names the
// rule, its effect, the revision and the decision id (the activity row),
// and for an argument matcher the argument path and matcher kind. It never
// names the profile and never carries an argument value
// (contracts/rest-api.md "Refusal shape").

// policyRefusalError is the `error` value of a refusal body.
const policyRefusalError = "blocked_by_policy"

// policyRefusalRule is the `rule` object of a refusal.
type policyRefusalRule struct {
	ID       string `json:"id"`
	Effect   string `json:"effect"`
	Argument string `json:"argument,omitempty"`
	Matcher  string `json:"matcher,omitempty"`
}

// policyRefusalBody is the machine-readable refusal (MCP structuredContent,
// REST replay and /tools/call body).
type policyRefusalBody struct {
	Error             string             `json:"error"`
	Reason            string             `json:"reason"`
	Rule              *policyRefusalRule `json:"rule,omitempty"`
	PolicyRevision    uint64             `json:"policy_revision"`
	DecisionID        string             `json:"decision_id,omitempty"`
	RetryAfterSeconds int                `json:"retry_after_seconds,omitempty"`
	// ServerScope is "all_servers" when the server was in reach through the
	// profile's all-servers scope (#2315).
	ServerScope string `json:"server_scope,omitempty"`
}

// asMap renders the body as a JSON object value.
func (b *policyRefusalBody) asMap() map[string]any {
	if b == nil {
		return nil
	}
	out := map[string]any{
		"error":           b.Error,
		"reason":          b.Reason,
		"policy_revision": b.PolicyRevision,
	}
	if b.DecisionID != "" {
		out["decision_id"] = b.DecisionID
	}
	if b.RetryAfterSeconds > 0 {
		out["retry_after_seconds"] = b.RetryAfterSeconds
	}
	if b.ServerScope != "" {
		out["server_scope"] = b.ServerScope
	}
	if b.Rule != nil {
		r := map[string]any{"id": b.Rule.ID, "effect": b.Rule.Effect}
		if b.Rule.Argument != "" {
			r["argument"] = b.Rule.Argument
		}
		if b.Rule.Matcher != "" {
			r["matcher"] = b.Rule.Matcher
		}
		out["rule"] = r
	}
	return out
}

// policyBlockReason is the activity block reason of a decision refused by
// a conditional rule (data-model §3). Refusals with a Spec 108 reason keep
// their Spec 108 block reason (profileToolPolicyRefusal).
func policyBlockReason(d policydoc.Decision) profile.BlockReason {
	switch d.Reason {
	case policydoc.ReasonRequirementFailed:
		return profile.BlockReasonPolicyRequire
	case policydoc.ReasonAllowConditionsFailed:
		return profile.BlockReasonPolicyAllowConditions
	case policydoc.ReasonRateLimited:
		return profile.BlockReasonPolicyRateLimit
	case policydoc.ReasonRuleUnevaluable:
		return profile.BlockReasonPolicyUnevaluable
	case policydoc.ReasonApprovalDenied:
		return profile.BlockReasonPolicyApprovalDenied
	case policydoc.ReasonApprovalUnavailable:
		return profile.BlockReasonPolicyApprovalUnavailable
	case policydoc.ReasonDeniedByRule:
		if d.Rule != nil && !d.Rule.Conditional {
			return profile.BlockReasonRule
		}
		return profile.BlockReasonPolicyDeny
	}
	return profile.BlockReasonPolicyDeny
}

// newPolicyRefusalBody builds the body of a refusal by d.
func newPolicyRefusalBody(d policydoc.Decision, decisionID string) *policyRefusalBody {
	b := &policyRefusalBody{
		Error:          policyRefusalError,
		Reason:         d.Reason,
		PolicyRevision: d.Revision,
		DecisionID:     decisionID,
	}
	if d.Reason == policydoc.ReasonRateLimited {
		b.RetryAfterSeconds = d.RetryAfterSeconds
	}
	b.ServerScope = d.ServerScope
	if d.Rule != nil {
		b.Rule = &policyRefusalRule{ID: d.Rule.ID, Effect: d.Rule.Effect, Argument: d.Rule.ArgPath, Matcher: d.Rule.MatcherKind}
	}
	return b
}

// policyRuleRefusalText is the human-readable refusal of a call by a
// conditional rule (or an unevaluable condition). It names the rule id, the
// revision and the decision id; never the profile, never a value. The rule
// id goes through %q: it is operator text that lands in an agent's context.
func policyRuleRefusalText(server, tool string, d policydoc.Decision, decisionID string) string {
	ruleID := ""
	if d.Rule != nil {
		ruleID = d.Rule.ID
	}
	var what string
	switch d.Reason {
	case policydoc.ReasonRequirementFailed:
		what = fmt.Sprintf("the call does not meet rule %q", ruleID)
	case policydoc.ReasonAllowConditionsFailed:
		what = fmt.Sprintf("the tool is allowed only when the conditions of rule %q hold, and they do not hold for this call", ruleID)
	case policydoc.ReasonRuleUnevaluable:
		what = fmt.Sprintf("the conditions of rule %q could not be evaluated for this call", ruleID)
	case policydoc.ReasonRateLimited:
		what = fmt.Sprintf("rule %q allows no more calls now; retry in %d s", ruleID, d.RetryAfterSeconds)
	case policydoc.ReasonApprovalDenied:
		what = fmt.Sprintf("rule %q needs a person's approval and the call was not approved", ruleID)
	case policydoc.ReasonApprovalUnavailable:
		what = fmt.Sprintf("rule %q needs a person's approval and nobody can be asked on this session", ruleID)
	default:
		what = fmt.Sprintf("the call is denied by rule %q", ruleID)
	}
	detail := ""
	if d.Rule != nil && d.Rule.MatcherKind != "" {
		if d.Rule.ArgPath != "" {
			detail = fmt.Sprintf(" (argument %q, %s)", d.Rule.ArgPath, d.Rule.MatcherKind)
		} else {
			detail = fmt.Sprintf(" (%s)", d.Rule.MatcherKind)
		}
	}
	ids := fmt.Sprintf("policy revision %d", d.Revision)
	if decisionID != "" {
		ids += ", decision " + decisionID
	}
	return fmt.Sprintf("blocked by policy: %s:%s: %s%s [%s]", server, tool, what, detail, ids)
}

// policyAskRefusalText is the refusal of a call at step 7: the rule text and
// why the call was not approved (never an argument value).
func policyAskRefusalText(server, tool string, d policydoc.Decision, why, decisionID string) string {
	ruleID := ""
	if d.Rule != nil {
		ruleID = d.Rule.ID
	}
	var what string
	if d.Reason == policydoc.ReasonApprovalUnavailable {
		what = fmt.Sprintf("rule %q needs a person's approval and nobody can be asked on this session: %s", ruleID, why)
	} else {
		what = fmt.Sprintf("rule %q needs a person's approval and the call was not approved: %s", ruleID, why)
	}
	ids := fmt.Sprintf("policy revision %d", d.Revision)
	if decisionID != "" {
		ids += ", decision " + decisionID
	}
	return fmt.Sprintf("blocked by policy: %s:%s: %s [%s]", server, tool, what, ids)
}
