package runtime

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Review round 30: an admitted capture that aborts before its title step
// still ends the suppression of every tool its inventory omits (a really
// unlisted tool keeps none, FR-010b) and keeps it for a tool still listed.
func TestTitleReview_EarlyAbortClearsUnlistedSuppressions(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tools []*config.ToolMetadata
		keep  bool
	}{
		{name: "unlisted", tools: nil, keep: false},
		{name: "still listed", tools: []*config.ToolMetadata{titleTool("", "")}, keep: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := titleRuntime(t, nil, config.TrustModeManual, storage.ToolApprovalStatusApproved)
			g := rt.titleGate.gate(titleTestServer)
			g.mu.Lock()
			rt.titleGate.setSuppressedLocked(titleTestServer, titleTestTool, true)
			g.mu.Unlock()

			unlock := rt.lockToolApprovals(titleTestServer)
			rt.toolApprovalServerState(titleTestServer).titleStepRan = false
			rt.dropTitleObservationsIfSkippedHeld(titleTestServer, tc.tools)
			unlock()

			g.mu.RLock()
			got := rt.titleGate.suppressedLocked(titleTestServer, titleTestTool)
			g.mu.RUnlock()
			assert.Equal(t, tc.keep, got)
		})
	}
}

// Codex review (Sol 6.2): incomplete scan coverage is recorded whenever the
// scan was incomplete, also when it reported findings, so a move from a
// complete to a degraded scan with the same findings changes the evidence.
func TestTitleReview_IncompleteCoverageIsRecordedWithFindings(t *testing.T) {
	findings := []scanner.ScanFinding{{Signals: []string{"phrase.injection"}}}
	full := titleEvidenceFrom("warning", findings, true)
	degraded := titleEvidenceFrom("warning", findings, false)
	assert.Equal(t, storage.TitleHeldReasonScanFindings, full.Reason)
	assert.Equal(t, "warning", full.Verdict)
	assert.Equal(t, "incomplete", degraded.Verdict, "an incomplete scan is marked incomplete")
	assert.Equal(t, []string{"phrase.injection"}, degraded.Signals, "finding signals are kept")
	assert.NotEqual(t, full, degraded)

	none := titleEvidenceFrom("clean", nil, false)
	assert.Equal(t, storage.TitleHeldReasonScanCoverage, none.Reason)
	assert.Equal(t, "incomplete", none.Verdict)
}
