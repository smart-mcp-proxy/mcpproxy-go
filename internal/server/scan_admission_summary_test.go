package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// lateScanAdapter runs beforeCommit one time, when every check ahead of the release has
// passed and right before the release is committed.
type lateScanAdapter struct {
	*serverUnquarantinerAdapter
	beforeCommit func()
}

func (a *lateScanAdapter) CommitScanAdmissionAt(name string, inc int64, hold func() (func(), error), save func() error) error {
	if f := a.beforeCommit; f != nil {
		a.beforeCommit = nil
		f()
	}
	return a.serverUnquarantinerAdapter.CommitScanAdmissionAt(name, inc, hold, save)
}

// TestAdmission_LaterScanVetoesTheRelease (issue #2604): a second scan that
// finishes after the clean one passed its checks still keeps the server
// quarantined when it is not clean.
func TestAdmission_LaterScanVetoesTheRelease(t *testing.T) {
	for name, tc := range map[string]struct {
		tool    *config.ToolMetadata
		verdict string
		admits  bool
	}{
		"dangerous": {tool: poisonedTool(), verdict: "dangerous"},
		"clean":     {tool: benignTool(), verdict: "clean", admits: true},
	} {
		t.Run(name, func(t *testing.T) {
			lister := &fakeLiveToolLister{connected: true, tools: []*config.ToolMetadata{benignTool()}}
			s, svc := newScanIntegrationServer(t, lister, scanModeServer("srv", true))
			jobs := decisionJobs(svc)
			_, err := svc.StartScan(context.Background(), "srv", false, nil, "")
			require.NoError(t, err)
			job := nextDecisionJob(t, jobs)
			svc.SetServerUnquarantiner(&lateScanAdapter{
				serverUnquarantinerAdapter: &serverUnquarantinerAdapter{server: s},
				beforeCommit: func() {
					lister.mu.Lock()
					lister.tools = []*config.ToolMetadata{tc.tool}
					lister.mu.Unlock()
					_, err := svc.StartScan(context.Background(), "srv", false, nil, "")
					require.NoError(t, err)
					nextDecisionJob(t, jobs)
					require.Equal(t, tc.verdict, waitForVerdict(t, svc, "srv"))
				},
			})

			err = svc.AdmitScannedServer(context.Background(), job)
			stored, gerr := s.runtime.StorageManager().GetUpstreamServer("srv")
			require.NoError(t, gerr)
			assert.Equal(t, tc.admits, !stored.Quarantined)
			assert.Equal(t, tc.admits, svc.HasApprovalBaseline("srv"))
			if tc.admits {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.verdict)
			}
		})
	}
}
