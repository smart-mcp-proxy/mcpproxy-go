package main

import (
	"strings"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
)

// Spec 149 FR-021b: the CLI says what let a call through.
func TestPolicyAdmissionText(t *testing.T) {
	for want, got := range map[string]string{
		"rule push-main (allow), revision 4":                          policyAdmissionText("push-main", "allow", "write", "read", 4),
		"a person's approval, rule confirm (ask), revision 4":         policyAdmissionText("confirm", "ask", "write", "", 4),
		"read tool within max tier write (no allow rule), revision 4": policyAdmissionText("", "", "read", "write", 4),
		"write tool, profile has no max tier (no allow rule)":         policyAdmissionText("", "", "write", "", 0),
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestTimelineRowNamesThePolicyRule(t *testing.T) {
	detail := func(act *contracts.ActivityRecord) string {
		act.ServerName, act.ToolName = "github", "push"
		row := timelineTableRow(&contracts.WorkSessionTimelineRow{Kind: contracts.TimelineKindCall, Activity: act})
		return row[len(row)-1]
	}
	if got := detail(&contracts.ActivityRecord{PolicyAdmission: &contracts.ActivityPolicyAdmission{RuleID: "push-main", Effect: "allow"}}); !strings.Contains(got, "allowed by rule push-main (allow)") {
		t.Errorf("admitted by a rule: %q", got)
	}
	// The detail cell is cut at the end: a long upstream error must not push the rule out.
	if got := detail(&contracts.ActivityRecord{ErrorMessage: strings.Repeat("x", 200), PolicyAdmission: &contracts.ActivityPolicyAdmission{RuleID: "push-main", Effect: "allow"}}); !strings.Contains(got, "allowed by rule push-main (allow)") {
		t.Errorf("a long error hides the rule: %q", got)
	}
	if got := detail(&contracts.ActivityRecord{PolicyRule: &contracts.ActivityPolicyRule{RuleID: "no-force", Effect: "deny"}}); !strings.Contains(got, "rule no-force (deny)") {
		t.Errorf("refused by a rule: %q", got)
	}
	if got := detail(&contracts.ActivityRecord{PolicyAdmission: &contracts.ActivityPolicyAdmission{Tier: "read"}}); got != "-" {
		t.Errorf("the tier cap is no news in a table: %q", got)
	}
}
