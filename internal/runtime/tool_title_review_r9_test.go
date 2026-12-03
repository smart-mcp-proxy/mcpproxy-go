package runtime

import (
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
)

// Spec 137 FR-008: an admitted empty listing is the latest observation, so no
// title of the server stays observed — neither served nor approvable — and a
// replay of the retained snapshot does not observe it again. A fresh listing
// that names the tool does.
func TestTitleReview_EmptyListingUnobservesTitles(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeAuto, storage.ToolApprovalStatusApproved)
	titleCapture(t, rt, titleTool("Create issue", ""))
	top, _ := rt.EmittedToolTitles(titleTestServer, titleTestTool)
	require.Equal(t, "Create issue", top)

	rt.markServerZeroToolsDiscoveredWith(titleTestServer, nil, 0, managed.InventoryCapture{Seq: 1})
	top, _ = rt.EmittedToolTitles(titleTestServer, titleTestTool)
	assert.Empty(t, top, "the empty listing leaves no title observed")

	// A replay of the retained snapshot (no admission advances definitions).
	titleCapture(t, rt, titleTool("Create issue", ""))
	top, _ = rt.EmittedToolTitles(titleTestServer, titleTestTool)
	assert.Empty(t, top, "a replay of the older snapshot does not observe the title")

	// A fresh definitions capture lists the tool again.
	func() {
		defer rt.lockToolApprovals(titleTestServer)()
		require.Equal(t, inventoryAdmitted, rt.admitInventoryHeld(titleTestServer, inventoryRef{capture: managed.InventoryCapture{Seq: 2}, mode: inventoryDefinitions}))
	}()
	titleCapture(t, rt, titleTool("Create issue", ""))
	top, _ = rt.EmittedToolTitles(titleTestServer, titleTestTool)
	assert.Equal(t, "Create issue", top)
}

// Spec 137 FR-013: a tool filter change moves a pending title in or out of
// the review queue, so the commit publishes review.changed.
func TestTitleReview_ToolFilterCommitPublishesReviewChanged(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	rt, _ := newSpec116Runtime(t, nil,
		explicitServer(&config.ServerConfig{Name: "omega", Command: "true", Protocol: "stdio", Enabled: true}),
	)
	rec, wait := r2RecordEvents(t, rt, "omega", "update_server")
	_, err := rt.Commit("update_server", func(tx *CommitTx) error {
		return tx.UpdateServer("omega", func(cur *config.ServerConfig) error {
			cur.DisabledTools = []string{"create"}
			return nil
		})
	})
	require.NoError(t, err)
	wait()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	assert.Equal(t, 1, rec.reviews, "a disabled_tools change invalidates the review queue")
}

// FR-012: the contract and its titles are approved in ONE write: when that
// write fails, the contract stays pending and no title is approved.
func TestTitleReview_CombinedApprovalFailureWritesNothing(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeManual, storage.ToolApprovalStatusPending)
	titleCapture(t, rt, titleTool("Create issue", "Create"))
	fp := reviewFingerprint(titleRecord(t, rt))
	rt.testHooks.toolApprovalWriteFault = func(_, _, op string) error {
		if op == "save" {
			return errors.New("disk full")
		}
		return nil
	}
	_, err := rt.ApproveToolsReviewedWithTitlesOutcomeAt(titleTestServer, []string{titleTestTool}, false, map[string]string{titleTestTool: fp}, []string{titleTestTool}, "api", 0)
	require.Error(t, err)
	rt.testHooks.toolApprovalWriteFault = nil
	rec := titleRecord(t, rt)
	assert.Equal(t, storage.ToolApprovalStatusPending, rec.Status)
	assert.Empty(t, rec.ApprovedTitle)
	assert.Empty(t, rec.ApprovedAnnotationsTitle)

	// The success path makes exactly one write carrying both: a second
	// write of any kind is refused, and the request still succeeds.
	writes := 0
	rt.testHooks.toolApprovalWriteFault = func(_, _, op string) error {
		if op != "save" && op != "title" {
			return nil // reads (approve-read) are not writes
		}
		writes++
		if writes > 1 {
			return errors.New("second write")
		}
		return nil
	}
	out, err := rt.ApproveToolsReviewedWithTitlesOutcomeAt(titleTestServer, []string{titleTestTool}, false, map[string]string{titleTestTool: fp}, []string{titleTestTool}, "api", 0)
	rt.testHooks.toolApprovalWriteFault = nil
	require.NoError(t, err)
	assert.Equal(t, 1, writes)
	assert.Equal(t, 1, out.TitlesApproved)
	rec = titleRecord(t, rt)
	assert.Equal(t, storage.ToolApprovalStatusApproved, rec.Status)
	assert.Equal(t, "Create issue", rec.ApprovedTitle)
	assert.Equal(t, "Create", rec.ApprovedAnnotationsTitle)
}

// An empty listing after a titleless inventory changes no emitted title and
// publishes no tool_titles_changed.
func TestTitleReview_EmptyListingWithoutTitlesIsSilent(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeAuto, storage.ToolApprovalStatusApproved)
	titleCapture(t, rt, titleTool("", ""))
	var mu sync.Mutex
	changed := 0
	fn := func(reason string, _ map[string]any) {
		if reason == "tool_titles_changed" {
			mu.Lock()
			changed++
			mu.Unlock()
		}
	}
	rt.serversChangedHook.Store(&fn)
	t.Cleanup(func() { rt.serversChangedHook.Store(nil) })
	rt.markServerZeroToolsDiscoveredWith(titleTestServer, nil, 0, managed.InventoryCapture{Seq: 1})
	mu.Lock()
	defer mu.Unlock()
	assert.Zero(t, changed)
}

// A failed title-only approval suppresses the tool; when that withdraws a
// title agents could see, the listing-change event is published.
func TestTitleReview_FailedTitleOnlyApprovalAnnouncesLostTitle(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeManual, storage.ToolApprovalStatusApproved)
	rec := titleRecord(t, rt)
	rec.ApprovedAnnotationsTitle = "Create"
	require.NoError(t, rt.storageManager.SaveToolApproval(rec))
	titleCapture(t, rt, titleTool("Create issue", "Create"))
	_, ann := rt.EmittedToolTitles(titleTestServer, titleTestTool)
	require.Equal(t, "Create", ann)

	var mu sync.Mutex
	changed := 0
	fn := func(reason string, _ map[string]any) {
		if reason == "tool_titles_changed" {
			mu.Lock()
			changed++
			mu.Unlock()
		}
	}
	rt.serversChangedHook.Store(&fn)
	t.Cleanup(func() { rt.serversChangedHook.Store(nil) })
	rt.testHooks.toolApprovalWriteFault = func(_, _, op string) error {
		if op == "title" {
			return errors.New("disk full")
		}
		return nil
	}
	_, err := rt.ApproveToolsReviewedWithTitlesOutcomeAt(titleTestServer, []string{titleTestTool}, false, map[string]string{titleTestTool: reviewFingerprint(titleRecord(t, rt))}, []string{titleTestTool}, "api", 0)
	require.Error(t, err)
	_, ann = rt.EmittedToolTitles(titleTestServer, titleTestTool)
	assert.Empty(t, ann, "the suppressed tool serves no title")
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 1, changed)
}
