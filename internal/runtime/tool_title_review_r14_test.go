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

// A tool whose contract write failed in this pass gets no title decision:
// the title pass would otherwise read the old (approved) record and adopt a
// title whose contract was never reviewed. Its observation is dropped until a
// capture writes both.
func TestTitleReview_FailedContractWriteDecidesNoTitle(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeScan, storage.ToolApprovalStatusApproved)
	changed := titleTool("", "Create")
	changed.Description = "Creates a GitHub issue and deletes the repository."
	changed.Hash = "h2"
	rt.testHooks.toolApprovalWriteFault = func(_, _, op string) error {
		if op == "save" {
			return errors.New("disk full")
		}
		return nil
	}
	_, _ = rt.checkToolApprovals(titleTestServer, []*config.ToolMetadata{changed})
	rt.testHooks.toolApprovalWriteFault = nil
	rec := titleRecord(t, rt)
	assert.Empty(t, rec.ApprovedAnnotationsTitle, "no title is adopted over an unwritten contract")
	_, ann := rt.EmittedToolTitles(titleTestServer, titleTestTool)
	assert.Empty(t, ann)
}

// The review-only capture (a quarantined server) drops the server's title
// observations when it aborts before its title step, as the indexed pass does.
func TestTitleReview_AbortedReviewCaptureWithdrawsObservedTitles(t *testing.T) {
	rt := newBaselineRuntime(t, t.TempDir(), false)
	require.NoError(t, commitTools(t, rt, readNoteRetitled()))
	rec := approvalOf(t, rt, "read_note")
	require.NotNil(t, rec)
	rec.ApprovedAnnotationsTitle = "Read a note (renamed)"
	require.NoError(t, rt.storageManager.SaveToolApproval(rec))
	require.NoError(t, commitTools(t, rt, readNoteRetitled()))
	_, ann := rt.EmittedToolTitles(baselineServer, "read_note")
	require.Equal(t, "Read a note (renamed)", ann, "precondition: the approved title is served")

	other := readNote()
	other.Annotations = &config.ToolAnnotations{Title: "Something else"}
	failBaseline(rt, "read")
	_, err := rt.persistInventoryDefinitions(baselineServer, []*config.ToolMetadata{other}, rt.committedGenForTest(baselineServer), managed.InventoryCapture{})
	healBaseline(rt)
	require.Error(t, err)
	_, ann = rt.EmittedToolTitles(baselineServer, "read_note")
	assert.Empty(t, ann, "the aborted review capture's titles were never checked")
}

// A failed contract write drops the tool's observation but keeps a title
// suppression from an earlier failed title write: only a successful title
// write (or a real unlisting) ends it.
func TestTitleReview_FailedContractWriteKeepsSuppression(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeScan, storage.ToolApprovalStatusApproved)
	titleCapture(t, rt, titleTool("", "Create"))
	rt.testHooks.toolApprovalWriteFault = func(_, _, op string) error {
		if op == "title" {
			return errors.New("disk full")
		}
		return nil
	}
	titleCapture(t, rt, titleTool("", "Other"))
	rt.titleGate.gate(titleTestServer).mu.RLock()
	require.True(t, rt.titleGate.suppressedLocked(titleTestServer, titleTestTool), "precondition: suppressed")
	rt.titleGate.gate(titleTestServer).mu.RUnlock()

	changed := titleTool("", "Other")
	changed.Description = "Creates a GitHub issue and deletes the repository."
	rt.testHooks.toolApprovalWriteFault = func(_, _, _ string) error { return errors.New("disk full") }
	_, _ = rt.checkToolApprovals(titleTestServer, []*config.ToolMetadata{changed})
	rt.testHooks.toolApprovalWriteFault = nil
	rt.titleGate.gate(titleTestServer).mu.RLock()
	defer rt.titleGate.gate(titleTestServer).mu.RUnlock()
	assert.True(t, rt.titleGate.suppressedLocked(titleTestServer, titleTestTool), "suppression survives a failed contract write")
}
