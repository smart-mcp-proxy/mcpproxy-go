package runtime

import (
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 FR-021b: what admitted a call travels at the top level of the
// event, beside policy_rule, never inside the nested attribution.
func TestPolicyAdmission_PayloadIsTopLevel(t *testing.T) {
	ref := &storage.PolicyAdmissionRef{Profile: "work", RuleID: "push-main", Revision: 4}
	attr := ActivityAttribution{Profile: "work", PolicyAdmission: ref}
	payload := map[string]any{}
	attr.putPolicyAdmission(payload)
	if got := policyAdmissionFromPayload(payload); got != ref {
		t.Fatalf("round trip = %v", got)
	}
	if _, ok := attr.payload()[payloadKeyPolicyAdmission]; ok {
		t.Fatal("admission leaked into the attribution payload")
	}
	empty := map[string]any{}
	ActivityAttribution{Profile: "work"}.putPolicyAdmission(empty)
	if len(empty) != 0 || policyAdmissionFromPayload(empty) != nil {
		t.Fatalf("a call no policy decided adds a key: %v", empty)
	}
}
