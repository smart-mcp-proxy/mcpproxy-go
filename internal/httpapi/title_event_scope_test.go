package httpapi

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 137 FR-010a: a tool title decision carries title text that may be
// unreviewed, so the event and the stored rows are administrator-only, even
// for a server the scoped caller may see.
func TestSSE_ToolTitleChangeIsAdminOnly(t *testing.T) {
	evt := internalRuntime.Event{
		Type:    internalRuntime.EventTypeActivityToolTitleChange,
		Payload: map[string]any{"server_name": "alpha", "tool_name": "create", "activity_type": "tool_title_withheld", "metadata": map[string]any{"after": "Withheld title"}},
	}
	scoped := auth.WithAuthContext(context.Background(), &auth.AuthContext{
		Type: auth.AuthTypeAgent, AgentName: "bot", AllowedServers: []string{"alpha"}, Permissions: []string{auth.PermRead},
	})
	require.False(t, eventVisibleToCaller(scoped, evt), "a scoped caller must not see title decisions")
	admin := auth.WithAuthContext(context.Background(), &auth.AuthContext{Type: auth.AuthTypeAdmin})
	require.True(t, eventVisibleToCaller(admin, evt))
}

func TestActivity_ToolTitleRowsAreAdminOnly(t *testing.T) {
	titleRow := &storage.ActivityRecord{
		ID: "activity-title", Type: storage.ActivityTypeToolTitleWithheld, ServerName: "everything", ToolName: "create",
		Status: "withheld", Timestamp: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
		Metadata: map[string]interface{}{"after": "Withheld title"},
	}
	toolRow := agentActivityRecord()
	ctrl := &mockActivityController{apiKey: "test-key", activities: []*storage.ActivityRecord{titleRow, toolRow}}

	admin := NewServer(ctrl, zap.NewNop().Sugar(), nil)
	data := getJSON(t, admin, "/api/v1/activity")
	require.Len(t, data["activities"].([]interface{}), 2)

	srv, token := scopedAgentServer(t, ctrl, []string{"everything"})
	data = scopeDecodeData(t, scopeGet(t, srv, "/api/v1/activity", token))
	rows := data["activities"].([]interface{})
	require.Len(t, rows, 1)
	assert.Equal(t, "activity-agent", rows[0].(map[string]interface{})["id"])
	data = scopeDecodeData(t, scopeGet(t, srv, "/api/v1/activity?type=tool_title_withheld", token))
	assert.Empty(t, data["activities"])
}
