package runtime

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 137 FR-010: a newer dry run changes neither the per-tool verdict and
// preselection of the review screen nor whether definitions are captured.
func TestReview_IgnoresDryRuns(t *testing.T) {
	rt := setupQuarantineRuntime(t, nil, []*config.ServerConfig{{Name: "srv", Enabled: true, Quarantined: true}})
	covered := &scanner.ScanContext{SourceMethod: "tool_definitions_only", ToolsExported: 1, ToolNames: []string{"a"}}
	seedReviewScanJob(t, rt, "srv", "real", scanner.ScanJobStatusCompleted, covered, []scanner.ScanFinding{{
		RuleID: "x", Title: "x", Severity: scanner.SeverityCritical, ThreatLevel: scanner.ThreatLevelDangerous,
		Tier: "hard", Scanner: "tpa", Location: "tool:a",
	}})
	require.NoError(t, rt.storageManager.SaveScanJob(&scanner.ScanJob{
		ID: "dry", ServerName: "srv", Status: scanner.ScanJobStatusCompleted, ScanPass: scanner.ScanPassSecurityScan,
		StartedAt: time.Now(), CompletedAt: time.Now(), DryRun: true, ScanContext: covered,
		ScannerStatuses: []scanner.ScannerJobStatus{{ScannerID: "tpa", Status: scanner.ScanJobStatusCompleted}},
	}))
	saveReviewRecord(t, rt, "srv", "a", storage.ToolApprovalStatusPending, "does a")

	review := reviewOf(t, rt, "srv")
	require.Equal(t, "real", review.Server.Scan.ReportID)
	require.Equal(t, "dangerous", review.Server.Scan.Verdict)
}

func TestShouldCapture_IgnoresDryRuns(t *testing.T) {
	exported := &scanner.ScanContext{SourceMethod: "tool_definitions_only", ToolsExported: 3}
	dry := &scanner.ScanJob{ID: "dry", ServerName: "srv", Status: scanner.ScanJobStatusCompleted,
		ScanPass: scanner.ScanPassSecurityScan, StartedAt: time.Now(), ScanContext: exported, DryRun: true}
	rt := setupQuarantineRuntime(t, nil, []*config.ServerConfig{{Name: "srv", Enabled: true, Quarantined: true}})
	require.NoError(t, rt.storageManager.SaveScanJob(dry))
	require.False(t, rt.ShouldCaptureReviewDefinitionsAfterScan("srv", 0), "a dry run alone starts nothing")

	dry.Status = scanner.ScanJobStatusFailed
	require.NoError(t, rt.storageManager.SaveScanJob(dry))
	seedReviewScanJob(t, rt, "srv", "real", scanner.ScanJobStatusCompleted, exported, nil)
	require.True(t, rt.ShouldCaptureReviewDefinitionsAfterScan("srv", 0), "a failed dry run does not hide the real scan")
}
