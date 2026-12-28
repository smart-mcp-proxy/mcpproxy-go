package httpapi

import (
	"context"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 FR-021 / T103: a policy refusal row names the rule that decided
// it. A scoped caller sees the rule (id, step, effect, revision) only on a
// row it made under its own effective profile; on every other row the rule
// reference is dropped and block_reason, the reason metadata and the error
// text read `blocked_by_policy`. One predicate, policyRuleVisible, decides
// for the list filter and counts (storage filter stage), detail, export
// (JSON Lines and CSV), the work-session timeline and the SSE projection.
//
// FR-021b: the row of an admitted call names what let it through
// (PolicyAdmission). The same predicate decides who sees it; for everyone
// else only that field is dropped. Such a row is not a refusal, so its
// status, error and reasons are the upstream's and stay as they are.

// policyRuleRow reports whether a row carries a policy rule decision: a rule
// reference, or a policy_* block reason (a nested code_execution refusal's
// tool_call row carries the reason and the refusal text, not the reference).
func policyRuleRow(a *storage.ActivityRecord) bool {
	return a != nil && (a.PolicyRule != nil || isPolicyBlockReason(a.EffectiveBlockReason()))
}

func isPolicyBlockReason(reason string) bool {
	switch profile.BlockReason(reason) {
	case profile.BlockReasonPolicyDeny, profile.BlockReasonPolicyRequire, profile.BlockReasonPolicyAllowConditions,
		profile.BlockReasonPolicyRateLimit, profile.BlockReasonPolicyApprovalDenied, profile.BlockReasonPolicyApprovalUnavailable,
		profile.BlockReasonPolicyUnevaluable:
		return true
	}
	return false
}

// ownProfileSources are the profile sources under which the profile in
// effect was the caller's own (Spec 108 D39): it may learn its rules.
func ownProfileSource(source string) bool {
	switch source {
	case "pin", "binding", "url", "session":
		return true
	}
	return false
}

// policyRuleVisibleTo is the visibility rule on its inputs: an administrator
// sees every rule; a scoped caller sees one only on a row it made (owned)
// whose rule profile was its own effective profile then, and still is when
// the caller is pinned.
func policyRuleVisibleTo(ac *auth.AuthContext, scoped, owned bool, ruleProfile, rowProfile, rowSource string) bool {
	if !scoped {
		return true
	}
	if !owned || ac == nil {
		return false
	}
	if ruleProfile == "" {
		ruleProfile = rowProfile
	}
	if ruleProfile == "" || ruleProfile != rowProfile || !ownProfileSource(rowSource) {
		return false
	}
	if ac.ProfilePin != "" && ac.ProfilePin != ruleProfile {
		return false
	}
	return true
}

// policyRuleVisible reports whether the caller in ctx may see the rule of a.
func policyRuleVisible(ctx context.Context, a *storage.ActivityRecord) bool {
	if !policyRuleRow(a) && (a == nil || a.PolicyAdmission == nil) {
		return true
	}
	scoped := auth.IsScopedCaller(ctx)
	if !scoped {
		return true
	}
	ruleProfile := ""
	switch {
	case a.PolicyRule != nil:
		ruleProfile = a.PolicyRule.Profile
	case a.PolicyAdmission != nil:
		ruleProfile = a.PolicyAdmission.Profile
	}
	owned := activityIdentityOwner(ctx).OwnsTransportRequestID(a)
	return policyRuleVisibleTo(auth.AuthContextFromContext(ctx), scoped, owned, ruleProfile, a.EffectiveProfile(), a.ProfileSource)
}

// policyRuleViewer is the storage filter predicate for a scoped caller: the
// rule_id / policy_revision filters never match a row whose rule it may not
// see, so counts and pages reveal nothing (nil for an administrator).
func policyRuleViewer(ctx context.Context) func(*storage.ActivityRecord) bool {
	if !auth.IsScopedCaller(ctx) {
		return nil
	}
	return func(a *storage.ActivityRecord) bool { return policyRuleVisible(ctx, a) }
}

// withPolicyRuleView returns a as the caller in ctx may see it: unchanged
// when the rule is visible, else a copy without the rule reference and with
// every reason rewritten to blocked_by_policy.
func withPolicyRuleView(ctx context.Context, a *storage.ActivityRecord) *storage.ActivityRecord {
	if policyRuleVisible(ctx, a) {
		return a
	}
	return withPolicyRuleHidden(a)
}

// withPolicyRuleHidden is a copy of a policy rule row without the rule
// reference and with every reason rewritten to blocked_by_policy, or of an
// admitted call's row without its admission; other rows are returned
// unchanged.
func withPolicyRuleHidden(a *storage.ActivityRecord) *storage.ActivityRecord {
	if a != nil && a.PolicyAdmission != nil {
		c := *a
		c.PolicyAdmission = nil
		a = &c
	}
	if !policyRuleRow(a) {
		return a
	}
	c := *a
	c.PolicyRule = nil
	hidden := string(profile.BlockReasonBlockedByPolicy)
	c.BlockReason = hidden
	if c.ErrorMessage != "" {
		c.ErrorMessage = hidden
	}
	if len(a.Metadata) > 0 {
		md := make(map[string]interface{}, len(a.Metadata))
		for k, v := range a.Metadata {
			md[k] = v
		}
		for _, k := range []string{"reason", storage.MetadataKeyBlockReason, "error", "error_message"} {
			if _, ok := md[k]; ok {
				md[k] = hidden
			}
		}
		c.Metadata = md
	}
	if c.Response != "" && strings.Contains(c.Response, "blocked by policy") {
		c.Response = hidden
	}
	return &c
}

// renderPolicyRuleForCaller is withPolicyRuleView for an SSE activity
// payload. It runs on the raw payload (the attribution still carries the
// ownership proof) and always drops the internal _persisted mark.
func renderPolicyRuleForCaller(ctx context.Context, eventType internalRuntime.EventType, payload map[string]interface{}) map[string]interface{} {
	if payload == nil || !strings.HasPrefix(string(eventType), "activity.") {
		return payload
	}
	_, hasRule := payload["policy_rule"]
	blockReason, _ := payload["block_reason"].(string)
	_, hasPersisted := payload["_persisted"]
	admission, hasAdmission := payload["policy_admission"].(*storage.PolicyAdmissionRef)
	refusal := hasRule || isPolicyBlockReason(blockReason)
	if !refusal && !hasAdmission && !hasPersisted {
		return payload
	}
	out := make(map[string]interface{}, len(payload))
	for k, v := range payload {
		if k != "_persisted" {
			out[k] = v
		}
	}
	if !refusal && !hasAdmission {
		return out
	}
	scoped := auth.IsScopedCaller(ctx)
	ac := auth.AuthContextFromContext(ctx)
	attr, _ := payload["attribution"].(map[string]any)
	owned := false
	rowProfile, rowSource := "", ""
	if attr != nil {
		prefix, _ := attr["_token_prefix"].(string)
		name, _ := attr["token_name"].(string)
		owned = ac != nil && ac.Type == auth.AuthTypeAgent && ac.TokenPrefix != "" && prefix == ac.TokenPrefix && name == ac.AgentName
		rowProfile, _ = attr["profile"].(string)
		rowSource, _ = attr["profile_source"].(string)
	}
	ruleProfile := ""
	if rule, ok := payload["policy_rule"].(map[string]any); ok {
		ruleProfile, _ = rule["profile"].(string)
	} else if admission != nil {
		ruleProfile = admission.Profile
	}
	if policyRuleVisibleTo(ac, scoped, owned, ruleProfile, rowProfile, rowSource) {
		return out
	}
	hidden := string(profile.BlockReasonBlockedByPolicy)
	delete(out, "policy_admission")
	if !refusal {
		return out
	}
	delete(out, "policy_rule")
	for _, k := range []string{"reason", "block_reason", "error", "error_message"} {
		if _, ok := out[k]; ok {
			out[k] = hidden
		}
	}
	return out
}

// withToolCallPolicyView hides a policy rule refusal's text from a scoped
// reader of the tool-call history (Spec 149 FR-019): the history has no
// owner or profile to check the rule against, so every scoped reader reads
// blocked_by_policy in place of each proxy refusal text, in the error and
// anywhere in the response (a code_execution script may return a nested
// refusal). Upstream text that only resembles it is kept: the match needs
// the proxy's own "[policy revision N…]" suffix.
func withToolCallPolicyView(ctx context.Context, record *contracts.ToolCallRecord) {
	if record == nil || !auth.IsScopedCaller(ctx) {
		return
	}
	hidden := string(profile.BlockReasonBlockedByPolicy)
	record.Error = policyRefusalTextRE.ReplaceAllString(record.Error, hidden)
	record.Response = hidePolicyRefusalText(record.Response, hidden)
}

// policyRefusalTextRE matches the text of a policy rule refusal
// (internal/server/policy_refusals.go policyRuleRefusalText).
var policyRefusalTextRE = regexp.MustCompile(`blocked by policy: [^\n]*?\[policy revision \d+(?:, decision [0-9A-Za-z_-]+)?\]`)

func hidePolicyRefusalText(v interface{}, hidden string) interface{} {
	switch t := v.(type) {
	case string:
		return policyRefusalTextRE.ReplaceAllString(t, hidden)
	case map[string]interface{}:
		// Keys too: a script may group results by refusal text. Keys are
		// taken in order and a redacted key that meets one already used
		// gets a counter, so no entry is dropped.
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]interface{}, len(t))
		for _, k := range keys {
			nk := policyRefusalTextRE.ReplaceAllString(k, hidden)
			if nk != k {
				base := nk
				for n := 2; ; n++ {
					if _, taken := out[nk]; !taken {
						if _, orig := t[nk]; !orig {
							break
						}
					}
					nk = base + " (" + strconv.Itoa(n) + ")"
				}
			}
			out[nk] = hidePolicyRefusalText(t[k], hidden)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(t))
		for i, x := range t {
			out[i] = hidePolicyRefusalText(x, hidden)
		}
		return out
	}
	return v
}
