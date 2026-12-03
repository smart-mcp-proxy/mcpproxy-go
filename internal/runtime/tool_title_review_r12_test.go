package runtime

import (
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toolreview"
)

func countTitlesChanged(t *testing.T, rt *Runtime) func() int {
	t.Helper()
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
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return changed
	}
}

// A contract-only approval in manual mode moves the titles' evidence from
// "awaiting the contract" to "manual" but leaves them withheld: the text
// agents see does not change, so no listing-change event is published.
func TestTitleReview_ReevaluateWithheldTitleIsSilent(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeManual, storage.ToolApprovalStatusPending)
	titleCapture(t, rt, titleTool("Create issue", "Create"))
	changed := countTitlesChanged(t, rt)
	require.NoError(t, rt.ApproveToolsAt(titleTestServer, []string{titleTestTool}, "api", 0))
	rec := titleRecord(t, rt)
	require.Equal(t, storage.ToolApprovalStatusApproved, rec.Status)
	require.Empty(t, rec.ApprovedAnnotationsTitle)
	assert.Zero(t, changed(), "a title that stays withheld changes no listing")
}

// When the post-approval title write fails, the tool is suppressed; a title
// agents could see is withdrawn, which is a listing change.
func TestTitleReview_ReevaluateFailedWriteAnnouncesLostTitle(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeScan, storage.ToolApprovalStatusPending)
	rec := titleRecord(t, rt)
	rec.ApprovedAnnotationsTitle = "Create"
	require.NoError(t, rt.storageManager.SaveToolApproval(rec))
	titleCapture(t, rt, titleTool("Create issue", "Create"))
	_, ann := rt.EmittedToolTitles(titleTestServer, titleTestTool)
	require.Equal(t, "Create", ann)

	changed := countTitlesChanged(t, rt)
	rt.testHooks.toolApprovalWriteFault = func(_, _, op string) error {
		if op == "title" {
			return errors.New("disk full")
		}
		return nil
	}
	require.NoError(t, rt.ApproveToolsAt(titleTestServer, []string{titleTestTool}, "api", 0))
	rt.testHooks.toolApprovalWriteFault = nil
	_, ann = rt.EmittedToolTitles(titleTestServer, titleTestTool)
	assert.Empty(t, ann, "the suppressed tool serves no title")
	assert.Equal(t, 1, changed())
}

// The title intent is refused under the approval lock once the server is
// quarantined, whatever the client saw when it built the request.
func TestTitleReview_TitleIntentRefusedOnQuarantinedServer(t *testing.T) {
	rt := titleRuntime(t, nil, config.TrustModeManual, storage.ToolApprovalStatusApproved)
	titleCapture(t, rt, titleTool("Create issue", "Create"))
	fp := reviewFingerprint(titleRecord(t, rt))
	sc, err := rt.storageManager.GetUpstreamServer(titleTestServer)
	if err != nil || sc == nil {
		sc = &config.ServerConfig{Name: titleTestServer, Enabled: true}
	}
	sc.Quarantined = true
	require.NoError(t, rt.storageManager.SaveUpstreamServer(sc))

	_, err = rt.ApproveToolsReviewedWithTitlesOutcomeAt(titleTestServer, []string{titleTestTool}, false, map[string]string{titleTestTool: fp}, []string{titleTestTool}, "api", 0)
	var stale *toolreview.StaleToolReviewError
	require.ErrorAs(t, err, &stale)
	rec := titleRecord(t, rt)
	assert.Empty(t, rec.ApprovedTitle)
	assert.Empty(t, rec.ApprovedAnnotationsTitle)
}
