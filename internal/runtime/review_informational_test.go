package runtime

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
)

// A Pass-1 SARIF pass result (#2217) must not hide a Pass-2 failure with the
// same scanner, rule and title from the review queue.
func TestReviewPass2DedupIgnoresInformationalPass1(t *testing.T) {
	reports := deduplicateReviewPass2Findings([]*scanner.ScanReport{
		{Findings: []scanner.ScanFinding{{Scanner: "s", RuleID: "R", Title: "T", ScanPass: scanner.ScanPassSecurityScan, Informational: true}}},
		{Findings: []scanner.ScanFinding{{Scanner: "s", RuleID: "R", Title: "T", ScanPass: scanner.ScanPassSupplyChainAudit, Severity: scanner.SeverityHigh}}},
	})
	require.Len(t, reports[1].Findings, 1)
}
