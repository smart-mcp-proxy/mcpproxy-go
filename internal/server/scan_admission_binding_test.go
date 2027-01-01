package server

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// decisionJobs delivers the jobs the scanner hands to its decision hook.
func decisionJobs(svc *scanner.Service) <-chan *scanner.ScanJob {
	jobs := make(chan *scanner.ScanJob, 8)
	svc.SetScanDecisionHook(func(job *scanner.ScanJob) { jobs <- job })
	return jobs
}

func pendingRecord(server string, tool *config.ToolMetadata) *storage.ToolApprovalRecord {
	return &storage.ToolApprovalRecord{
		ServerName: server, ToolName: tool.Name, Status: storage.ToolApprovalStatusPending, CurrentHash: "h-" + tool.Name,
		CurrentDescription: tool.Description, CurrentSchema: tool.ParamsJSON,
		CurrentOutputSchema: tool.OutputSchemaJSON, CurrentAnnotations: tool.Annotations,
	}
}

// Spec 137 FR-010: a clean scan admits a server only while every tool the
// admission would make callable is one that scan analysed.
func TestAdmission_OnlyForTheContractsTheScanAnalysed(t *testing.T) {
	yes := true
	cases := map[string]struct {
		late   func(*storage.ToolApprovalRecord) // applied after the scan; nil = nothing changed
		admits bool
	}{
		"unchanged":           {admits: true},
		"description changed": {late: func(r *storage.ToolApprovalRecord) { r.CurrentDescription += " And more." }},
		"schema changed":      {late: func(r *storage.ToolApprovalRecord) { r.CurrentSchema = `{"type":"object","required":["x"]}` }},
		"output schema added": {late: func(r *storage.ToolApprovalRecord) { r.CurrentOutputSchema = `{"type":"object"}` }},
		"safety hint changed": {late: func(r *storage.ToolApprovalRecord) {
			r.CurrentAnnotations = &config.ToolAnnotations{ReadOnlyHint: &yes}
		}},
		"new tool":   {late: func(r *storage.ToolApprovalRecord) { r.ToolName, r.CurrentHash = "later", "h-later" }},
		"title only": {admits: true, late: func(r *storage.ToolApprovalRecord) { r.CurrentTitle = "New title" }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tool := benignTool()
			lister := &fakeLiveToolLister{connected: true, tools: []*config.ToolMetadata{tool}}
			s, svc := newScanIntegrationServer(t, lister, scanModeServer("srv", true))
			sm := s.runtime.StorageManager()
			require.NoError(t, sm.SaveToolApproval(pendingRecord("srv", tool)))
			jobs := decisionJobs(svc)
			_, err := svc.StartScan(context.Background(), "srv", false, nil, "")
			require.NoError(t, err)
			job := <-jobs

			if tc.late != nil {
				rec := pendingRecord("srv", tool)
				tc.late(rec)
				require.NoError(t, sm.SaveToolApproval(rec))
			}
			s.maybeAutoApproveScanSettled(context.Background(), job)

			stored, err := sm.GetUpstreamServer("srv")
			require.NoError(t, err)
			assert.Equal(t, tc.admits, !stored.Quarantined)
			assert.Equal(t, tc.admits, svc.HasApprovalBaseline("srv"))
			if tc.admits {
				return
			}
			select {
			case again := <-jobs:
				assert.NotEqual(t, job.ID, again.ID, "a new scan follows")
				assert.Equal(t, 1, again.AdmissionRescans, "the new scan carries the count")
			case <-time.After(20 * time.Second):
				t.Fatal("the server was not scanned again")
			}
		})
	}
}

// The check repeats inside the approval commit: a tool filed between the
// decision and the commit is caught there.
func TestAdmission_RechecksUnderTheApprovalLock(t *testing.T) {
	tool := benignTool()
	lister := &fakeLiveToolLister{connected: true, tools: []*config.ToolMetadata{tool}}
	s, svc := newScanIntegrationServer(t, lister, scanModeServer("srv", true))
	svc.SetServerUnquarantiner(&racingAdapter{serverUnquarantinerAdapter: &serverUnquarantinerAdapter{server: s}, afterCheck: func() {
		require.NoError(t, s.runtime.StorageManager().SaveToolApproval(pendingRecord("srv", &config.ToolMetadata{Name: "later", Description: "Late."})))
	}})
	jobs := decisionJobs(svc)
	_, err := svc.StartScan(context.Background(), "srv", false, nil, "")
	require.NoError(t, err)

	err = svc.AdmitScannedServer(context.Background(), <-jobs)
	require.ErrorIs(t, err, scanner.ErrAdmissionOutdated)
	stored, err := s.runtime.StorageManager().GetUpstreamServer("srv")
	require.NoError(t, err)
	assert.True(t, stored.Quarantined)
	assert.False(t, svc.HasApprovalBaseline("srv"))
}

// racingAdapter runs afterCheck once, right after the first contract check.
type racingAdapter struct {
	*serverUnquarantinerAdapter
	afterCheck func()
}

func (a *racingAdapter) CheckAdmissionContracts(name string, scanned map[string][]string) error {
	err := a.serverUnquarantinerAdapter.CheckAdmissionContracts(name, scanned)
	if f := a.afterCheck; f != nil {
		a.afterCheck = nil
		f()
	}
	return err
}

// A server that changes under every scan is scanned a bounded number of times.
// The count travels with the scans, so nothing outlives them.
func TestAdmission_RescansAreBounded(t *testing.T) {
	fake := newFakeSecurityScanner()
	fake.approveErr = fmt.Errorf("%w: test", scanner.ErrAdmissionOutdated)
	fake.scanResult = map[string]*scanner.ScanSummary{"srv": {Status: "clean"}}
	fake.summaries["srv"] = &scanner.ScanSummary{Status: "clean"}
	s := newAdmissionTestServer(t, fake, scanModeServer("srv", true))

	job := completedScan("srv")
	for i := 0; i <= maxAdmissionRescans; i++ {
		job.AdmissionRescans = i
		s.maybeAutoApproveScanSettled(context.Background(), job)
	}
	assert.Len(t, fake.startedScans(), maxAdmissionRescans)

	// Any other outcome is not a reason to scan again.
	fake.mu.Lock()
	fake.approveErr = errors.New("blocked")
	fake.mu.Unlock()
	s.maybeAutoApproveScanSettled(context.Background(), completedScan("srv"))
	assert.Len(t, fake.startedScans(), maxAdmissionRescans)
}

// Spec 137 FR-010: the scan must have run under the policy and signatures that
// are active, committed and applied when the server is released.
func TestAdmission_BoundToTheScannerPolicy(t *testing.T) {
	reset := func() {
		scanner.SetBundleRuntime(nil, "")
		scanner.ConfigureBundleFromConfig(nil, zap.NewNop())
	}
	signed := &config.SecurityConfig{RequireSignedBundle: true}
	cases := map[string]struct {
		change func()
		admits bool
	}{
		"unchanged":                {change: func() {}, admits: true},
		"another policy applied":   {change: func() { scanner.ConfigureBundleFromConfig(signed, zap.NewNop()) }},
		"another policy committed": {change: func() { scanner.BeginPolicyCommit(signed)(true) }},
		"committed and put in force": {change: func() {
			scanner.BeginPolicyCommit(signed)(true)
			scanner.ConfigureBundleFromConfig(signed, zap.NewNop())
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			reset()
			t.Cleanup(reset)
			lister := &fakeLiveToolLister{connected: true, tools: []*config.ToolMetadata{benignTool()}}
			s, svc := newScanIntegrationServer(t, lister, scanModeServer("srv", true))
			holder := &holdingAdapter{serverUnquarantinerAdapter: &serverUnquarantinerAdapter{server: s}}
			svc.SetServerUnquarantiner(holder)
			jobs := decisionJobs(svc)
			_, err := svc.StartScan(context.Background(), "srv", false, nil, "")
			require.NoError(t, err)
			job := <-jobs

			tc.change()
			err = svc.AdmitScannedServer(context.Background(), job)
			stored, gerr := s.runtime.StorageManager().GetUpstreamServer("srv")
			require.NoError(t, gerr)
			assert.Equal(t, tc.admits, !stored.Quarantined)
			if !tc.admits {
				require.ErrorIs(t, err, scanner.ErrAdmissionOutdated)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, []bool{true}, holder.held, "the publication is held for the whole commit")
			// Released: a new policy can be applied.
			scanner.ConfigureBundleFromConfig(signed, zap.NewNop())
		})
	}
}

type holdingAdapter struct {
	*serverUnquarantinerAdapter
	held []bool
}

func (a *holdingAdapter) HoldUntilApprovalCommitted(release func()) bool {
	ok := a.serverUnquarantinerAdapter.HoldUntilApprovalCommitted(release)
	a.held = append(a.held, ok)
	return ok
}

// While the committed signature settings are not in force, the next scan waits;
// a server that no longer awaits admission afterwards is not scanned.
func TestAdmission_RescanWaitsForTheScannerPolicy(t *testing.T) {
	reset := func() {
		scanner.SetBundleRuntime(nil, "")
		scanner.ConfigureBundleFromConfig(nil, zap.NewNop())
	}
	signed := &config.SecurityConfig{RequireSignedBundle: true}
	for name, tc := range map[string]struct {
		meanwhile func(*config.ServerConfig)
		scans     int
	}{
		"still waiting": {meanwhile: func(*config.ServerConfig) {}, scans: 1},
		"disabled":      {meanwhile: func(sc *config.ServerConfig) { sc.Enabled = false }},
		"manual":        {meanwhile: func(sc *config.ServerConfig) { sc.TrustMode = string(config.TrustModeManual) }},
	} {
		t.Run(name, func(t *testing.T) {
			reset()
			t.Cleanup(reset)
			fake := newFakeSecurityScanner()
			fake.approveErr = fmt.Errorf("%w: test", scanner.ErrAdmissionOutdated)
			fake.scanResult = map[string]*scanner.ScanSummary{"srv": {Status: "clean"}}
			fake.summaries["srv"] = &scanner.ScanSummary{Status: "clean"}
			sc := scanModeServer("srv", true)
			sc.Enabled = true
			s := newAdmissionTestServer(t, fake, sc)

			scanner.BeginPolicyCommit(signed)(true)
			s.maybeAutoApproveScanSettled(context.Background(), completedScan("srv"))
			time.Sleep(150 * time.Millisecond)
			assert.Empty(t, fake.startedScans())

			_, err := s.runtime.Commit("test", func(tx *runtime.CommitTx) error {
				return tx.UpdateServer("srv", func(sc *config.ServerConfig) error { tc.meanwhile(sc); return nil })
			})
			require.NoError(t, err)
			scanner.ConfigureBundleFromConfig(signed, zap.NewNop())
			if tc.scans > 0 {
				require.Eventually(t, func() bool { return len(fake.startedScans()) > 0 }, 10*time.Second, 10*time.Millisecond)
			} else {
				time.Sleep(300 * time.Millisecond)
			}
			assert.Len(t, fake.startedScans(), tc.scans)
		})
	}
}
