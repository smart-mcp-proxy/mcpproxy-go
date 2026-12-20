package server

import (
	"encoding/json"
	"strings"
	"testing"

	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// Spec 149 T082 (FR-020, contracts/rest-api.md "Refusal shape"): the
// machine-readable body and the text of a refusal by a rule. Pinned exactly;
// neither names the profile or carries an argument value.
func TestPolicyRefusalShape(t *testing.T) {
	rule := func(id, effect, arg, kind string) *policydoc.RuleRef {
		return &policydoc.RuleRef{Profile: "secret-profile", ID: id, Effect: effect, ArgPath: arg, MatcherKind: kind, Conditional: true}
	}
	cases := []struct {
		name        string
		d           policydoc.Decision
		body        string
		text        string
		blockReason profile.BlockReason
	}{
		{
			name:        "requirement failed on an argument",
			d:           policydoc.Decision{Step: policydoc.StepRequire, Reason: policydoc.ReasonRequirementFailed, Rule: rule("fs-stays-in-workspace", "require", "path", "path_prefix"), Revision: 42},
			body:        `{"decision_id":"act_1","error":"blocked_by_policy","policy_revision":42,"reason":"requirement_failed","rule":{"argument":"path","effect":"require","id":"fs-stays-in-workspace","matcher":"path_prefix"}}`,
			text:        `blocked by policy: fs:write_file: the call does not meet rule "fs-stays-in-workspace" (argument "path", path_prefix) [policy revision 42, decision act_1]`,
			blockReason: profile.BlockReasonPolicyRequire,
		},
		{
			name:        "conditional deny by CEL",
			d:           policydoc.Decision{Step: policydoc.StepDeny, Reason: policydoc.ReasonDeniedByRule, Rule: rule("no-force-push", "deny", "", "when"), Revision: 3},
			body:        `{"decision_id":"act_1","error":"blocked_by_policy","policy_revision":3,"reason":"denied_by_rule","rule":{"effect":"deny","id":"no-force-push","matcher":"when"}}`,
			text:        `blocked by policy: fs:write_file: the call is denied by rule "no-force-push" (when) [policy revision 3, decision act_1]`,
			blockReason: profile.BlockReasonPolicyDeny,
		},
		{
			name:        "allow conditions failed",
			d:           policydoc.Decision{Step: policydoc.StepAdmission, Reason: policydoc.ReasonAllowConditionsFailed, Rule: rule("issues-on-web", "allow", "repo", "equals"), Revision: 9},
			body:        `{"decision_id":"act_1","error":"blocked_by_policy","policy_revision":9,"reason":"allow_conditions_failed","rule":{"argument":"repo","effect":"allow","id":"issues-on-web","matcher":"equals"}}`,
			text:        `blocked by policy: fs:write_file: the tool is allowed only when the conditions of rule "issues-on-web" hold, and they do not hold for this call (argument "repo", equals) [policy revision 9, decision act_1]`,
			blockReason: profile.BlockReasonPolicyAllowConditions,
		},
		{
			name:        "unevaluable",
			d:           policydoc.Decision{Step: policydoc.StepRequire, Reason: policydoc.ReasonRuleUnevaluable, Rule: rule("max-amount", "require", "amount", "max"), Revision: 5},
			body:        `{"decision_id":"act_1","error":"blocked_by_policy","policy_revision":5,"reason":"rule_unevaluable","rule":{"argument":"amount","effect":"require","id":"max-amount","matcher":"max"}}`,
			text:        `blocked by policy: fs:write_file: the conditions of rule "max-amount" could not be evaluated for this call (argument "amount", max) [policy revision 5, decision act_1]`,
			blockReason: profile.BlockReasonPolicyUnevaluable,
		},
		{
			name:        "rate limited carries retry_after_seconds",
			d:           policydoc.Decision{Step: policydoc.StepLimit, Reason: policydoc.ReasonRateLimited, Rule: &policydoc.RuleRef{Profile: "secret-profile", ID: "search-budget", Effect: "limit"}, Revision: 8, RetryAfterSeconds: 12},
			body:        `{"decision_id":"act_1","error":"blocked_by_policy","policy_revision":8,"reason":"rate_limited","retry_after_seconds":12,"rule":{"effect":"limit","id":"search-budget"}}`,
			text:        `blocked by policy: fs:write_file: rule "search-budget" allows no more calls now; retry in 12 s [policy revision 8, decision act_1]`,
			blockReason: profile.BlockReasonPolicyRateLimit,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := json.Marshal(newPolicyRefusalBody(c.d, "act_1").asMap())
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != c.body {
				t.Fatalf("body\n got %s\nwant %s", got, c.body)
			}
			// The struct form (REST) encodes the same object.
			viaStruct, _ := json.Marshal(newPolicyRefusalBody(c.d, "act_1"))
			var a, b any
			_ = json.Unmarshal(got, &a)
			_ = json.Unmarshal(viaStruct, &b)
			if ja, _ := json.Marshal(a); string(ja) != func() string { jb, _ := json.Marshal(b); return string(jb) }() {
				t.Fatalf("struct and map bodies differ: %s vs %s", got, viaStruct)
			}
			text := policyRuleRefusalText("fs", "write_file", c.d, "act_1")
			if text != c.text {
				t.Fatalf("text\n got %s\nwant %s", text, c.text)
			}
			for _, s := range []string{string(got), text} {
				if strings.Contains(s, "secret-profile") {
					t.Fatalf("refusal names the profile: %s", s)
				}
			}
			if br := policyBlockReason(c.d); br != c.blockReason {
				t.Fatalf("block reason %s, want %s", br, c.blockReason)
			}
		})
	}
	// An unconditional deny keeps the Spec 108 block reason.
	d := policydoc.Decision{Reason: policydoc.ReasonDeniedByRule, Rule: &policydoc.RuleRef{ID: "deny-1", Effect: "deny"}}
	if br := policyBlockReason(d); br != profile.BlockReasonRule {
		t.Fatalf("unconditional deny block reason %s", br)
	}
}
