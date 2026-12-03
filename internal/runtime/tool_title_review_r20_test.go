package runtime

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// FR-012: a validated target whose record cannot be read again at write
// time fails the combined approval; it is never skipped as a success.
func TestTitleReview_CombinedApprovalReadFailureIsReported(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeManual, storage.ToolApprovalStatusPending)
	titleCapture(t, rt, titleTool("Create issue", "Create"))
	fp := reviewFingerprint(titleRecord(t, rt))
	rt.testHooks.toolApprovalWriteFault = func(_, _, op string) error {
		if op == "approve-read" {
			return errors.New("read failed")
		}
		return nil
	}
	out, err := rt.ApproveToolsReviewedWithTitlesOutcomeAt(titleTestServer, []string{titleTestTool}, false, map[string]string{titleTestTool: fp}, []string{titleTestTool}, "api", 0)
	rt.testHooks.toolApprovalWriteFault = nil
	require.Error(t, err)
	assert.Zero(t, out.Approved)
	rec := titleRecord(t, rt)
	assert.Equal(t, storage.ToolApprovalStatusPending, rec.Status)
	assert.Empty(t, rec.ApprovedTitle)
}
