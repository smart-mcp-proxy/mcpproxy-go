package runtime

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toolreview"
)

// Spec 137 FR-013: a bulk enable that stops part way still publishes
// review.changed for the writes it committed (an enabled tool's pending title
// joins the review queue).
func TestTitleReview_PartialBulkEnablePublishesReviewChanged(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeManual, storage.ToolApprovalStatusApproved)
	titleCapture(t, rt, titleTool("Create issue", ""))
	rec := titleRecord(t, rt)
	require.True(t, recordTitlesPending(rec), "precondition: a pending title")
	rec.Disabled = true
	require.NoError(t, rt.storageManager.SaveToolApproval(rec))
	// other_tool is a copy of the disabled record, so whichever tool the
	// loop visits first, that iteration commits a write.
	other := *rec
	other.ToolName = "other_tool"
	other.CurrentTitle, other.ApprovedTitle = "", ""
	require.NoError(t, rt.storageManager.SaveToolApproval(&other))
	require.True(t, other.Disabled)

	var once sync.Once
	rt.testHooks.bulkToggleStep = func(server, _ string) {
		once.Do(func() {
			defer rt.lockToolApprovals(server)()
			rt.markReviewDirtyHeld(server, 1, errors.New("capture failed"))
		})
	}
	events, wait := r2RecordEvents(t, rt, titleTestServer, "none")
	changed, err := rt.SetAllToolsEnabledAt(titleTestServer, true, "api", 0)
	require.ErrorIs(t, err, toolreview.ErrReviewNotRecorded)
	require.Equal(t, 1, changed, "precondition: one write committed before the refusal")
	wait()
	events.mu.Lock()
	defer events.mu.Unlock()
	assert.GreaterOrEqual(t, events.reviews, 1, "the committed write invalidates the review queue")
}

// FR-008: each server has its own title lock; holding one server's gate
// never blocks another server's title projection.
func TestTitleReview_TitleGateIsPerServer(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeAuto, storage.ToolApprovalStatusApproved)
	titleCapture(t, rt, titleTool("Create issue", ""))
	g := rt.titleGate.gate("another-server")
	g.mu.Lock()
	defer g.mu.Unlock()
	done := make(chan string, 1)
	go func() {
		top, _ := rt.EmittedToolTitles(titleTestServer, titleTestTool)
		done <- top
	}()
	select {
	case top := <-done:
		assert.Equal(t, "Create issue", top)
	case <-time.After(5 * time.Second):
		t.Fatal("a projection on one server waited for another server's title lock")
	}
}
