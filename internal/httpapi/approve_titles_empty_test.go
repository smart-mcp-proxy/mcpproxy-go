package httpapi

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 137 PR-2 review round 21: an empty or null approve_titles entry is a
// malformed request (400), never a stale review (409) that a refresh cannot
// fix; it reaches no controller.
func TestApproveTools_EmptyTitleIntentEntryIs400(t *testing.T) {
	for _, body := range []string{
		`{"approve_all":true,"expected_hashes":{},"approve_titles":[null]}`,
		`{"approve_all":true,"expected_hashes":{},"approve_titles":[""]}`,
		`{"tools":["t1"],"expected_hashes":{"t1":"rv1-a"},"approve_titles":["t1",""]}`,
	} {
		ctrl := &mockToolQuarantineController{approvals: []*storage.ToolApprovalRecord{{ServerName: "github", ToolName: "t1", Status: storage.ToolApprovalStatusPending}}}
		w := postJSON(t, toolApproveServer(t, ctrl), "/api/v1/servers/github/tools/approve", body)
		require.Equal(t, http.StatusBadRequest, w.Code, "%s: %s", body, w.Body.String())
		assert.Contains(t, w.Body.String(), "approve_titles entries must be tool names", "rejected before dispatch")
		assert.False(t, ctrl.reviewedAll, body)
		assert.Nil(t, ctrl.reviewedTools, body)
	}
	// An empty array stays a contract-only approval.
	ctrl := &mockToolQuarantineController{approvals: []*storage.ToolApprovalRecord{{ServerName: "github", ToolName: "t1", Status: storage.ToolApprovalStatusPending}}, approvedCount: 1}
	w := postJSON(t, toolApproveServer(t, ctrl), "/api/v1/servers/github/tools/approve", `{"approve_all":true,"expected_hashes":{},"approve_titles":[]}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}
