package httpapi

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 149 T057: policy_change rows never reach a scoped caller on any read
// door — list and total, type filter, detail, JSON and CSV export, SSE.

func policyChangeRow() *storage.ActivityRecord {
	return &storage.ActivityRecord{
		ID: "activity-policy", Type: storage.ActivityTypePolicyChange, Source: storage.ActivitySourceAPI,
		Status: "success", Timestamp: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC),
		PolicyChange: &storage.PolicyChangeRef{
			Door: "rest", Outcome: storage.PolicyChangeApplied, Base: 4, Revision: 5, Label: "narrowing",
		},
	}
}

func TestActivity_PolicyChangeRowsAreAdminOnlyOnEveryDoor(t *testing.T) {
	ctrl := &mockActivityController{apiKey: "test-key", activities: []*storage.ActivityRecord{policyChangeRow(), agentActivityRecord()}}

	// An administrator sees the row with its policy part.
	admin := NewServer(ctrl, zap.NewNop().Sugar(), nil)
	data := getJSON(t, admin, "/api/v1/activity")
	require.Len(t, data["activities"].([]interface{}), 2)
	detail := getJSON(t, admin, "/api/v1/activity/activity-policy")
	act, _ := detail["activity"].(map[string]interface{})
	pc, _ := act["policy_change"].(map[string]interface{})
	require.NotNil(t, pc, detail)
	assert.EqualValues(t, 5, pc["revision"])

	srv, token := scopedAgentServer(t, ctrl, []string{"everything"})
	data = scopeDecodeData(t, scopeGet(t, srv, "/api/v1/activity", token))
	rows := data["activities"].([]interface{})
	require.Len(t, rows, 1)
	assert.Equal(t, "activity-agent", rows[0].(map[string]interface{})["id"])
	assert.EqualValues(t, 1, data["total"])

	data = scopeDecodeData(t, scopeGet(t, srv, "/api/v1/activity?type=policy_change", token))
	assert.Empty(t, data["activities"])
	assert.EqualValues(t, 0, data["total"])

	hidden := scopeGet(t, srv, "/api/v1/activity/activity-policy", token)
	absent := scopeGet(t, srv, "/api/v1/activity/activity-nope", token)
	assert.Equal(t, http.StatusNotFound, hidden.Code)
	assert.Equal(t, absent.Code, hidden.Code)

	for _, format := range []string{"json", "csv"} {
		rec := scopeGet(t, srv, "/api/v1/activity/export?format="+format, token)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "activity-policy", format)
		assert.NotContains(t, rec.Body.String(), "policy_change\"", format)
	}
}

func TestActivity_CSVExportCarriesPolicyColumns(t *testing.T) {
	assert.True(t, strings.HasSuffix(strings.TrimSpace(activityExportCSVHeader), ",policy_revision,policy_change_outcome,rule_id,rule_effect,decision_step,decision_reason,tool_tier,max_tier"))
	row := activityToCSVRow(policyChangeRow(), false)
	assert.True(t, strings.HasSuffix(strings.TrimSpace(row), ",5,applied,,,,,,"), row)
	assert.Equal(t, strings.Count(activityExportCSVHeader, ","), strings.Count(activityToCSVRow(agentActivityRecord(), false), ","))
}

func TestSSE_PolicyEventsAreAdminOnly(t *testing.T) {
	scoped := auth.WithAuthContext(context.Background(), &auth.AuthContext{
		Type: auth.AuthTypeAgent, AgentName: "bot", AllowedServers: []string{"alpha"}, Permissions: []string{auth.PermRead},
	})
	admin := auth.WithAuthContext(context.Background(), &auth.AuthContext{Type: auth.AuthTypeAdmin})
	for _, typ := range []internalRuntime.EventType{
		internalRuntime.EventTypePolicyChanged, internalRuntime.EventTypePolicyProposal, internalRuntime.EventTypeActivityPolicyChange,
	} {
		evt := internalRuntime.Event{Type: typ, Payload: map[string]any{"revision": 5}}
		assert.False(t, eventVisibleToCaller(scoped, evt), typ)
		assert.True(t, eventVisibleToCaller(admin, evt), typ)
	}
}
