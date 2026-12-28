package runtime

import (
	"testing"
	"time"

	"go.uber.org/zap"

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

// A call the limiter shed was never sent, so its row says nothing about what
// admitted it.
func TestPolicyAdmission_ShedCallHasNone(t *testing.T) {
	store, cleanup := setupTestStorage(t)
	defer cleanup()
	svc := NewActivityService(store, zap.NewNop())
	payload := map[string]any{"server_name": "github", "tool_name": "push", "reason": "queue_full", "scope": "server"}
	ActivityAttribution{PolicyAdmission: &storage.PolicyAdmissionRef{Profile: "work", RuleID: "push-main", Revision: 4}}.putPolicyAdmission(payload)
	svc.RecordToolCallRejected(Event{Type: EventTypeActivityToolCallRejected, Timestamp: time.Now(), Payload: payload})
	rows, _, err := store.ListActivities(storage.DefaultActivityFilter())
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %d, err = %v", len(rows), err)
	}
	if rows[0].PolicyAdmission != nil {
		t.Fatalf("shed row carries %+v", rows[0].PolicyAdmission)
	}
}
