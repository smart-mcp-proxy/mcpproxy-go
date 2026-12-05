package runtime

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
)

// A suppression kept across a failed contract write ends when the tool is
// really unlisted, even though its observation was already dropped.
func TestTitleReview_UnlistingClearsOrphanedSuppression(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeScan, storage.ToolApprovalStatusApproved)
	titleCapture(t, rt, titleTool("", "Create"))
	rt.testHooks.toolApprovalWriteFault = func(_, _, op string) error {
		if op == "title" {
			return errors.New("disk full")
		}
		return nil
	}
	titleCapture(t, rt, titleTool("", "Other"))
	changed := titleTool("", "Other")
	changed.Description = "Creates a GitHub issue and deletes the repository."
	rt.testHooks.toolApprovalWriteFault = func(_, _, _ string) error { return errors.New("disk full") }
	_, _ = rt.checkToolApprovals(titleTestServer, []*config.ToolMetadata{changed})
	rt.testHooks.toolApprovalWriteFault = nil
	rt.titleGate.gate(titleTestServer).mu.RLock()
	require.True(t, rt.titleGate.suppressedLocked(titleTestServer, titleTestTool), "precondition: suppression kept")
	rt.titleGate.gate(titleTestServer).mu.RUnlock()

	rt.markServerZeroToolsDiscoveredWith(titleTestServer, nil, 0, managed.InventoryCapture{})
	rt.titleGate.gate(titleTestServer).mu.RLock()
	defer rt.titleGate.gate(titleTestServer).mu.RUnlock()
	assert.False(t, rt.titleGate.suppressedLocked(titleTestServer, titleTestTool), "an unlisted tool keeps no suppression")
}

// Replacing one invalid title with another records the prior preview as the
// row's before value.
func TestTitleReview_InvalidToInvalidKeepsBefore(t *testing.T) {
	rec := &storage.ToolApprovalRecord{CurrentAnnotationsTitleInvalid: &storage.TitleInvalid{Reason: "too_long", Preview: "AAAA"}}
	before := snapAnn(rec)
	rec.CurrentAnnotationsTitleInvalid = &storage.TitleInvalid{Reason: "too_long", Preview: "BBBB"}
	evs := withheldEvents(snapTop(rec), before, rec)
	require.Len(t, evs, 1)
	assert.Equal(t, "AAAA", evs[0].before)
	assert.Equal(t, "BBBB", evs[0].after)
}
