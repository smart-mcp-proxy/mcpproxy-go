package server

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

func seedWithheldTitle(t *testing.T, s *Server) func() *storage.ToolApprovalRecord {
	t.Helper()
	sm := s.runtime.StorageManager()
	require.NoError(t, sm.SaveToolApproval(&storage.ToolApprovalRecord{
		ServerName: "srv", ToolName: "t", Status: storage.ToolApprovalStatusApproved, ApprovedHash: "h", CurrentHash: "h",
		CurrentDescription: "Lists items.", CurrentTitle: "List items", IdentityKeyed: true,
		TitleHeldEvidence: &storage.TitleHoldEvidence{Reason: storage.TitleHeldReasonScanCoverage, Verdict: "incomplete"},
	}))
	return func() *storage.ToolApprovalRecord {
		rec, err := sm.GetToolApproval("srv", "t")
		require.NoError(t, err)
		return rec
	}
}

// Spec 137 FR-010: a finished scan of the server decides its withheld titles
// again; a scan of a server that was removed since does not.
func TestScanDecision_ReevaluatesWithheldTitles(t *testing.T) {
	sc := scanModeServer("srv", false)
	s, _ := newScanIntegrationServer(t, &fakeLiveToolLister{connected: true, tools: []*config.ToolMetadata{benignTool()}}, sc)
	record := seedWithheldTitle(t, s)

	s.handleScanDecision(&scanner.ScanJob{ID: "dry", ServerName: "srv", Status: scanner.ScanJobStatusCompleted, DryRun: true})
	assert.Empty(t, record().ApprovedTitle, "a dry run decides nothing")

	require.NoError(t, s.runtime.CommitConfig(s.runtime.Config())) // stamps the server row
	inc, ok := s.runtime.ServerIncarnation("srv")
	require.True(t, ok)
	require.NotZero(t, inc)
	s.handleScanDecision(&scanner.ScanJob{ID: "old", ServerName: "srv", Status: scanner.ScanJobStatusCompleted, Incarnation: inc + 1})
	assert.Empty(t, record().ApprovedTitle, "a scan of another incarnation decides nothing")

	s.handleScanDecision(&scanner.ScanJob{ID: "real", ServerName: "srv", Status: scanner.ScanJobStatusCompleted, Incarnation: inc})
	assert.Equal(t, "List items", record().ApprovedTitle)
	assert.Equal(t, storage.ToolApprovalStatusApproved, record().Status)
}

// The sweep after a signature change has a title pass of its own: also for a
// quarantined server, and without a scan job.
func TestReprotectSweep_ReevaluatesWithheldTitles(t *testing.T) {
	for name, quarantined := range map[string]bool{"live server": false, "quarantined server": true} {
		t.Run(name, func(t *testing.T) {
			s, _ := newScanIntegrationServer(t, &fakeLiveToolLister{}, scanModeServer("srv", quarantined))
			record := seedWithheldTitle(t, s)
			s.bundleReprotect.statusSink = func(scanner.BundleReprotectStatus) {}
			s.reprotectSweep(context.Background(), scanner.BundleActivation{Digest: "d1"}, func() bool { return false })
			assert.Equal(t, "List items", record().ApprovedTitle)
		})
	}
}

// A title that could not be decided keeps the sweep from being recorded as
// complete, so it is retried.
func TestReprotectSweep_TitleFailureIsRetried(t *testing.T) {
	for name, fail := range map[string]bool{"control": false, "failure": true} {
		t.Run(name, func(t *testing.T) {
			s, _ := newScanIntegrationServer(t, &fakeLiveToolLister{}, scanModeServer("srv", true))
			s.bundleReprotect.statusSink = func(scanner.BundleReprotectStatus) {}
			s.bundleReprotect.reevaluateTitles = func(string) error {
				if fail {
					return errors.New("disk full")
				}
				return nil
			}
			got := s.reprotectSweep(context.Background(), scanner.BundleActivation{Digest: "d1"}, func() bool { return false })
			want := reprotectSweepCompleted
			if fail {
				want = reprotectSweepIncomplete
			}
			assert.Equal(t, want, got)
		})
	}
}
