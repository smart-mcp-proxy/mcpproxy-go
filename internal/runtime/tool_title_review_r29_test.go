package runtime

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Review round 29: blocking a held tool approves its contract (approve +
// disable), so its titles follow FR-010 like any other contract approval
// instead of staying "awaiting contract".
func TestTitleReview_BlockReevaluatesTitles(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeScan, storage.ToolApprovalStatusPending)
	titleCapture(t, rt, titleTool("Create issue", ""))
	rec := titleRecord(t, rt)
	require.NotNil(t, rec.TitleHeldEvidence)
	require.Equal(t, storage.TitleHeldReasonAwaitingContract, rec.TitleHeldEvidence.Reason)

	n, err := rt.BlockTools(titleTestServer, []string{titleTestTool}, "api")
	require.NoError(t, err)
	require.Equal(t, 1, n)

	rec = titleRecord(t, rt)
	assert.Equal(t, storage.ToolApprovalStatusApproved, rec.Status)
	assert.True(t, rec.Disabled, "the block keeps the tool disabled")
	assert.Nil(t, rec.TitleHeldEvidence, "a clean title on a scan server is decided after the block")
	assert.Equal(t, "Create issue", rec.ApprovedTitle)
}

// Review round 29: a title-only write persists a title-free annotation
// snapshot, like every contract write (FR-010b, FR-002), so a pre-upgrade
// record's legacy annotations.title is not written back by the title step.
func TestTitleReview_TitleOnlyWriteStripsLegacyAnnotationTitle(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeManual, storage.ToolApprovalStatusApproved)
	rec := titleRecord(t, rt)
	rec.CurrentAnnotations.Title = "Legacy raw title"
	require.NoError(t, rt.storageManager.SaveToolApproval(rec))

	titleCapture(t, rt, titleTool("", "New title"))

	rec = titleRecord(t, rt)
	assert.Equal(t, "New title", rec.CurrentAnnotationsTitle, "the title step wrote the record")
	require.NotNil(t, rec.CurrentAnnotations)
	assert.Empty(t, rec.CurrentAnnotations.Title, "legacy annotations.title must not survive a title-only write")
	require.NotNil(t, rec.CurrentAnnotations.ReadOnlyHint)
	assert.True(t, *rec.CurrentAnnotations.ReadOnlyHint)
}
