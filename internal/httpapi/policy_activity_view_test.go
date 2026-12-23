package httpapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/qapilot"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 T083: a scoped caller sees a refusal's rule only on its own rows
// under its own profile, on every activity read door.

func policyViewAgent(name, prefix, pin string) context.Context {
	return auth.WithAuthContext(context.Background(), &auth.AuthContext{
		Type: auth.AuthTypeAgent, AgentName: name, TokenPrefix: prefix, ProfilePin: pin,
		AllowedServers: []string{"*"}, Permissions: []string{auth.PermRead},
	})
}

func policyRuleRecord(token, prefix, profileName string) *storage.ActivityRecord {
	return &storage.ActivityRecord{
		ID: "act-1", Type: storage.ActivityTypePolicyDecision, ServerName: "github", ToolName: "push",
		Status: "blocked", TokenName: token, TokenPrefix: prefix, Profile: profileName, ProfileSource: "pin",
		BlockReason:  string(profile.BlockReasonPolicyRequire),
		ErrorMessage: `blocked by policy: github:push: the call does not meet rule "main-only"`,
		Metadata: map[string]interface{}{
			"decision": "blocked", "reason": `the call does not meet rule "main-only"`,
			storage.MetadataKeyBlockReason: string(profile.BlockReasonPolicyRequire),
		},
		PolicyRule: &storage.PolicyRuleRef{Profile: profileName, RuleID: "main-only", Effect: "require", Step: "require", Reason: "requirement_failed", Revision: 7},
	}
}

func TestPolicyRuleVisible(t *testing.T) {
	rec := policyRuleRecord("ci", "mcp_agt_ci01", "work")
	admin := auth.WithAuthContext(context.Background(), auth.AdminContext())
	cases := []struct {
		name string
		ctx  context.Context
		rec  *storage.ActivityRecord
		want bool
	}{
		{"administrator", admin, rec, true},
		{"owner under its own pinned profile", policyViewAgent("ci", "mcp_agt_ci01", "work"), rec, true},
		{"owner pinned to another profile now", policyViewAgent("ci", "mcp_agt_ci01", "other"), rec, false},
		{"another token", policyViewAgent("dev", "mcp_agt_dev1", "work"), rec, false},
		{"same name, other prefix", policyViewAgent("ci", "mcp_agt_zzzz", "work"), rec, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := policyRuleVisible(c.ctx, c.rec); got != c.want {
				t.Fatalf("visible = %v, want %v", got, c.want)
			}
		})
	}
	// An anonymous profile row is nobody's own.
	anon := policyRuleRecord("", "", "work")
	anon.ProfileSource = "anonymous"
	if policyRuleVisible(policyViewAgent("ci", "mcp_agt_ci01", ""), anon) {
		t.Fatal("an anonymous row's rule is visible to a scoped caller")
	}
}

// Named TestQAPilot_ so the quarantine pilot workflow selects it (QP-28).
func TestQAPilot_PolicyScopedReader_HidesEverything(t *testing.T) {
	qapilot.Track(t, "policy/scoped-reader", "QP-28")
	rec := policyRuleRecord("ci", "mcp_agt_ci01", "work")
	view := withPolicyRuleView(policyViewAgent("dev", "mcp_agt_dev1", "work"), rec)
	if view == rec {
		t.Fatal("hidden view must be a copy")
	}
	if view.PolicyRule != nil {
		t.Fatal("rule reference kept")
	}
	hidden := string(profile.BlockReasonBlockedByPolicy)
	if view.BlockReason != hidden || view.EffectiveBlockReason() != hidden || view.ErrorMessage != hidden ||
		view.Metadata["reason"] != hidden || view.Metadata[storage.MetadataKeyBlockReason] != hidden {
		t.Fatalf("reasons not rewritten: %+v", view)
	}
	// The stored record is untouched.
	if rec.PolicyRule == nil || rec.Metadata["reason"] == hidden {
		t.Fatal("stored record changed")
	}
	// CSV: no rule id, effect or step in the row.
	row := activityToCSVRow(view, true)
	for _, leak := range []string{"main-only", "require", "requirement_failed"} {
		if strings.Contains(row, leak) {
			t.Fatalf("CSV row leaks %q: %s", leak, row)
		}
	}
	// The owner's CSV row names the rule.
	own := activityToCSVRow(withPolicyRuleView(policyViewAgent("ci", "mcp_agt_ci01", "work"), rec), false)
	if !strings.Contains(own, "main-only") || !strings.HasSuffix(strings.TrimSpace(own), "main-only,require,require,requirement_failed,,") {
		t.Fatalf("owner CSV row: %s", own)
	}
	if got, want := strings.Count(activityExportCSVHeader, ","), strings.Count(own, ","); got != want {
		t.Fatalf("CSV header has %d commas, row %d", got, want)
	}
}

// A nested code_execution refusal's tool_call row carries the policy reason
// and the refusal text without a rule reference: hidden the same way.
func TestWithPolicyRuleView_NestedToolCallRow(t *testing.T) {
	rec := &storage.ActivityRecord{
		Type: storage.ActivityTypeToolCall, Status: "blocked", TokenName: "ci", TokenPrefix: "mcp_agt_ci01",
		Profile: "work", ProfileSource: "pin", BlockReason: string(profile.BlockReasonPolicyDeny),
		ErrorMessage: `blocked by policy: github:push: denied by rule "no-force"`,
	}
	view := withPolicyRuleView(policyViewAgent("dev", "mcp_agt_dev1", "work"), rec)
	if strings.Contains(view.ErrorMessage, "no-force") || view.BlockReason != string(profile.BlockReasonBlockedByPolicy) {
		t.Fatalf("nested row leaks the rule: %+v", view)
	}
}

func TestPolicyRuleViewer_FilterNeverMatchesHiddenRows(t *testing.T) {
	rec := policyRuleRecord("ci", "mcp_agt_ci01", "work")
	for name, tc := range map[string]struct {
		ctx  context.Context
		want bool
	}{
		"other token": {policyViewAgent("dev", "mcp_agt_dev1", "work"), false},
		"owner":       {policyViewAgent("ci", "mcp_agt_ci01", "work"), true},
		"admin":       {auth.WithAuthContext(context.Background(), auth.AdminContext()), true},
	} {
		t.Run(name, func(t *testing.T) {
			for _, f := range []storage.ActivityFilter{{RuleID: "main-only"}, {PolicyRevision: 7}} {
				f.PolicyRuleViewer = policyRuleViewer(tc.ctx)
				f.Validate()
				if got := f.Matches(rec); got != tc.want {
					t.Fatalf("filter %+v matches = %v, want %v", f, got, tc.want)
				}
			}
		})
	}
}

func TestRenderPolicyRuleForCaller(t *testing.T) {
	payload := map[string]interface{}{
		"id": "act-1", "server_name": "github", "reason": `rule "main-only"`, "block_reason": "policy_require",
		"_persisted":  true,
		"policy_rule": map[string]any{"profile": "work", "rule_id": "main-only"},
		"attribution": map[string]any{"profile": "work", "profile_source": "pin", "token_name": "ci", "_token_prefix": "mcp_agt_ci01"},
	}
	evt := internalRuntime.EventTypeActivityPolicyDecision
	other := renderPolicyRuleForCaller(policyViewAgent("dev", "mcp_agt_dev1", "work"), evt, payload)
	if _, ok := other["policy_rule"]; ok {
		t.Fatal("SSE: rule kept for another token")
	}
	if other["reason"] != "blocked_by_policy" || other["block_reason"] != "blocked_by_policy" {
		t.Fatalf("SSE: reasons not rewritten: %v", other)
	}
	if _, ok := other["_persisted"]; ok {
		t.Fatal("SSE: internal mark leaked")
	}
	own := renderPolicyRuleForCaller(policyViewAgent("ci", "mcp_agt_ci01", "work"), evt, payload)
	if _, ok := own["policy_rule"]; !ok || own["block_reason"] != "policy_require" {
		t.Fatalf("SSE: owner loses its rule: %v", own)
	}
	admin := renderPolicyRuleForCaller(auth.WithAuthContext(context.Background(), auth.AdminContext()), evt, payload)
	if _, ok := admin["policy_rule"]; !ok {
		t.Fatal("SSE: admin loses the rule")
	}
	if _, ok := admin["_persisted"]; ok {
		t.Fatal("SSE: internal mark leaked to admin")
	}
}

// The server-edition user/activity projector has no request context: it
// never shows a policy rule.
func TestActivityProjector_HidesPolicyRule(t *testing.T) {
	s := &Server{}
	got := s.ActivityProjector()(policyRuleRecord("ci", "mcp_agt_ci01", "work"))
	if got.PolicyRule != nil || got.BlockReason != string(profile.BlockReasonBlockedByPolicy) {
		t.Fatalf("projector leaked the rule: %+v / %s", got.PolicyRule, got.BlockReason)
	}
}

func TestToolCallPolicyView_ScopedReaderSeesNoRule(t *testing.T) {
	rec := &contracts.ToolCallRecord{Error: `blocked by policy: github:push: the call is denied by rule "no-force-push" (argument "force", equals) [policy revision 4, decision 01ABC]`}
	withToolCallPolicyView(context.Background(), rec)
	if !strings.Contains(rec.Error, "no-force-push") {
		t.Fatal("an administrator reads the refusal in full")
	}
	rec.Response = map[string]interface{}{"content": []interface{}{map[string]interface{}{"type": "text", "text": "script said: " + rec.Error}}, rec.Error: 1}
	scoped := policyViewAgent("dev", "mcp_agt_dev1", "work")
	withToolCallPolicyView(scoped, rec)
	if rec.Error != string(profile.BlockReasonBlockedByPolicy) {
		t.Fatalf("scoped reader got %q", rec.Error)
	}
	if got := mustJSONString(t, rec.Response); strings.Contains(got, "no-force-push") || strings.Contains(got, "01ABC") {
		t.Fatalf("a nested refusal in the response leaks: %s", got)
	}
	two := &contracts.ToolCallRecord{Response: map[string]interface{}{
		`blocked by policy: a:b: the call is denied by rule "r1" [policy revision 4, decision D1]`: 1,
		`blocked by policy: a:b: the call is denied by rule "r2" [policy revision 4, decision D2]`: 2,
	}}
	withToolCallPolicyView(scoped, two)
	if got := two.Response.(map[string]interface{}); len(got) != 2 {
		t.Fatalf("redacted keys collide and drop an entry: %v", got)
	}
	upstream := &contracts.ToolCallRecord{Error: "upload blocked by policy: unsupported file type"}
	withToolCallPolicyView(scoped, upstream)
	if upstream.Error != "upload blocked by policy: unsupported file type" {
		t.Fatalf("an upstream error is kept: %q", upstream.Error)
	}
}

func mustJSONString(t *testing.T, v interface{}) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func policyAdmissionRecord() *storage.ActivityRecord {
	return &storage.ActivityRecord{
		ID: "act-2", Type: storage.ActivityTypeToolCall, ServerName: "github", ToolName: "push",
		Status: "error", ErrorMessage: "remote rejected", TokenName: "ci", TokenPrefix: "mcp_agt_ci01",
		Profile: "work", ProfileSource: "pin",
		PolicyAdmission: &storage.PolicyAdmissionRef{Profile: "work", RuleID: "push-main", Effect: "allow",
			Step: "admission", Reason: storage.PolicyAdmittedByRule, Revision: 7, Tier: "write", MaxTier: "read"},
	}
}

// FR-021b: what admitted a call is visible to the callers a refusal's rule is
// visible to. For everyone else only that field goes: the row's own error is
// the upstream's, not a refusal.
func TestPolicyAdmission_ScopedHidingOnEveryDoor(t *testing.T) {
	admin := auth.WithAuthContext(context.Background(), auth.AdminContext())
	for name, tc := range map[string]struct {
		ctx  context.Context
		want bool
	}{
		"administrator":       {admin, true},
		"owner":               {policyViewAgent("ci", "mcp_agt_ci01", "work"), true},
		"owner pinned away":   {policyViewAgent("ci", "mcp_agt_ci01", "other"), false},
		"another token":       {policyViewAgent("dev", "mcp_agt_dev1", "work"), false},
		"same name, new cred": {policyViewAgent("ci", "mcp_agt_zzzz", "work"), false},
	} {
		t.Run(name, func(t *testing.T) {
			rec := policyAdmissionRecord()
			view := withPolicyRuleView(tc.ctx, rec)
			if view.ErrorMessage != "remote rejected" || view.Status != "error" || view.BlockReason != "" {
				t.Fatalf("an admitted call was rewritten as a refusal: %+v", view)
			}
			docs := map[string]string{
				"list, detail, timeline": mustJSONString(t, storageToContractActivity(view)),
				"json export":            mustJSONString(t, storageToContractActivityForExport(view, false)),
				"csv export":             activityToCSVRow(view, false),
				"sse": mustJSONString(t, renderPolicyRuleForCaller(tc.ctx, internalRuntime.EventTypeActivityToolCallCompleted, map[string]interface{}{
					"status": "error", "error_message": "remote rejected", "policy_admission": rec.PolicyAdmission,
					"attribution": map[string]any{"_token_prefix": rec.TokenPrefix, "token_name": rec.TokenName, "profile": "work", "profile_source": "pin"},
				})),
			}
			for door, doc := range docs {
				if got := strings.Contains(doc, "push-main"); got != tc.want {
					t.Errorf("%s names the rule = %v, want %v: %s", door, got, tc.want, doc)
				}
				if !strings.Contains(doc, "remote rejected") {
					t.Errorf("%s lost the upstream error: %s", door, doc)
				}
				if !tc.want && strings.Contains(doc, "policy_admission") {
					t.Errorf("%s keeps an empty admission: %s", door, doc)
				}
			}
			for _, f := range []storage.ActivityFilter{{RuleID: "push-main"}, {PolicyRevision: 7}} {
				f.PolicyRuleViewer = policyRuleViewer(tc.ctx)
				f.Validate()
				if got := f.Matches(rec); got != tc.want {
					t.Errorf("filter rule=%q revision=%d matches = %v, want %v", f.RuleID, f.PolicyRevision, got, tc.want)
				}
			}
			if rec.PolicyAdmission == nil {
				t.Fatal("stored record changed")
			}
		})
	}
	// The server-edition projector has no caller to check: fail closed.
	if withPolicyRuleHidden(policyAdmissionRecord()).PolicyAdmission != nil {
		t.Fatal("the projector serves the admission")
	}
}

// CSV: an admitted call fills the decision columns; the tier cap has a
// revision, a step, a reason and the tiers, but no rule.
func TestPolicyAdmission_CSVColumns(t *testing.T) {
	rec := policyAdmissionRecord()
	if row := strings.TrimSpace(activityToCSVRow(rec, false)); !strings.HasSuffix(row, ",7,,push-main,allow,admission,allowed_by_rule,write,read") {
		t.Fatalf("rule row: %s", row)
	}
	rec.PolicyAdmission = &storage.PolicyAdmissionRef{Profile: "work", Step: "admission", Reason: storage.PolicyAdmittedByTier, Revision: 7, Tier: "read"}
	if row := strings.TrimSpace(activityToCSVRow(rec, false)); !strings.HasSuffix(row, ",7,,,,admission,within_max_tier,read,") {
		t.Fatalf("tier row: %s", row)
	}
}
