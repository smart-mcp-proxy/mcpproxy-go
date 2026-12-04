package httpapi

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Review round 26: a negative expected_incarnation is malformed. It must not
// fall back to the unbound (current server) path, which would let a title
// approval land on a same-name replacement.
func TestApproveTools_NegativeIncarnationIs400(t *testing.T) {
	for _, body := range []string{
		`{"tools":["t1"],"expected_hashes":{"t1":"rv3-a"},"approve_titles":["t1"],"expected_incarnation":-1}`,
		`{"approve_all":true,"expected_hashes":{"t1":"rv3-a"},"expected_incarnation":-1}`,
		`{"tools":["t1"],"expected_incarnation":-5}`,
	} {
		ctrl := &mockToolQuarantineController{approvals: []*storage.ToolApprovalRecord{{ServerName: "github", ToolName: "t1", Status: storage.ToolApprovalStatusPending}}}
		w := postJSON(t, toolApproveServer(t, ctrl), "/api/v1/servers/github/tools/approve", body)
		require.Equal(t, http.StatusBadRequest, w.Code, "%s: %s", body, w.Body.String())
		assert.Contains(t, w.Body.String(), "expected_incarnation must not be negative", body)
		assert.Nil(t, ctrl.reviewedTools, body)
		assert.Nil(t, ctrl.approvedTools, body)
	}
}
