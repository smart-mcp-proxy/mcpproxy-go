package server

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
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
	marked, err := s.runtime.StorageManager().ToolBaselineDecided("srv")
	require.NoError(t, err)
	assert.False(t, marked, "rejected evidence must leave no durable tool marker")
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

func TestAdmissionOperatorRequarantineWins(t *testing.T) {
	lister := &fakeLiveToolLister{connected: true, tools: []*config.ToolMetadata{benignTool()}}
	s, svc := newScanIntegrationServer(t, lister, scanModeServer("srv", true))
	sm := s.runtime.StorageManager()
	jobs := decisionJobs(svc)
	_, err := svc.StartScan(context.Background(), "srv", false, nil, "")
	require.NoError(t, err)
	job := <-jobs
	// Model the durable state left by an approval followed by re-quarantine
	// after the outer gate read "no baseline".
	svc.SetServerUnquarantiner(&racingAdapter{
		serverUnquarantinerAdapter: &serverUnquarantinerAdapter{server: s},
		afterCheck: func() {
			require.NoError(t, sm.SaveIntegrityBaseline(&scanner.IntegrityBaseline{
				ServerName: "srv", ApprovedBy: "operator", ApprovedAt: time.Now(),
			}))
		},
	})
	err = svc.AdmitScannedServer(context.Background(), job)
	require.ErrorContains(t, err, "first admission")
	baseline, err := sm.GetIntegrityBaseline("srv")
	require.NoError(t, err)
	require.Equal(t, "operator", baseline.ApprovedBy)
	sc, err := sm.GetUpstreamServer("srv")
	require.NoError(t, err)
	require.True(t, sc.Quarantined)
	marked, err := sm.ToolBaselineDecided("srv")
	require.NoError(t, err)
	require.False(t, marked)
}

func TestAdmissionLiveThenReprotect(t *testing.T) {
	for _, verdict := range []string{"clean", "warnings", "dangerous", "failed", "scanning"} {
		t.Run(verdict, func(t *testing.T) {
			fake := newFakeSecurityScanner()
			s := newAdmissionTestServer(t, fake, scanModeServer("srv", true))
			live, cached := completedScan("srv"), completedScan("srv")
			cached.ScanContext = &scanner.ScanContext{BundleDigest: "cached"}
			fake.setScanResult("srv", cached, &scanner.ScanSummary{Status: verdict})
			s.maybeAutoApproveScanSettled(context.Background(), cached)
			require.Empty(t, fake.approvedServers())
			s.maybeAutoApproveScanSettled(context.Background(), live)
			if verdict == "clean" {
				require.Equal(t, []string{"srv"}, fake.approvedServers())
			} else {
				require.Empty(t, fake.approvedServers())
			}
		})
	}
}

func TestAdmissionBaselineUsesLiveReportIDs(t *testing.T) {
	lister := &fakeLiveToolLister{connected: true, tools: []*config.ToolMetadata{benignTool()}}
	s, svc := newScanIntegrationServer(t, lister, scanModeServer("srv", true))
	sm := s.runtime.StorageManager()
	jobs := decisionJobs(svc)
	_, err := svc.StartScan(context.Background(), "srv", false, nil, "")
	require.NoError(t, err)
	live := <-jobs
	require.NotNil(t, live.Admission)
	reports, err := sm.ListScanReportsByJob(live.ID)
	require.NoError(t, err)
	require.NotEmpty(t, reports)
	var want []string
	for _, report := range reports {
		want = append(want, report.ID)
	}

	// Seed a later informational job without starting another upstream.
	cached := *live
	cached.ID = "later"
	cached.StartedAt = live.StartedAt.Add(time.Second)
	cached.CompletedAt = cached.StartedAt.Add(time.Second)
	cached.ScanContext = &scanner.ScanContext{SourceMethod: "tool_definitions_only", ToolsExported: 1, BundleDigest: live.Admission.BundleDigest}
	require.NoError(t, sm.SaveScanJob(&cached))
	report := *reports[0]
	report.ID, report.JobID = "later-report", cached.ID
	require.NoError(t, sm.SaveScanReport(&report))
	require.ErrorContains(t, svc.AdmitScannedServer(context.Background(), &cached), "signature re-check")
	s.maybeAutoApproveScanSettled(context.Background(), live)
	baseline, err := sm.GetIntegrityBaseline("srv")
	require.NoError(t, err)
	require.ElementsMatch(t, want, baseline.ScanReportIDs)
}

func TestAdmissionRetryBusyOrReplaced(t *testing.T) {
	fake := newFakeSecurityScanner()
	fake.startScanErr = scanner.ErrScanInProgress
	s := newAdmissionTestServer(t, fake, scanModeServer("srv", true))
	job := completedScan("srv")
	inc, ok := s.ServerIncarnation("srv")
	require.True(t, ok)
	job.Incarnation = inc + 1
	s.rescanForAdmission(fake, job, scanner.ErrAdmissionOutdated)
	require.Empty(t, fake.startScanTries)
	job.Incarnation = inc
	s.rescanForAdmission(fake, job, scanner.ErrAdmissionOutdated)
	require.Equal(t, []string{"srv"}, fake.startScanTries)
	require.Empty(t, fake.startedScans())
	require.True(t, s.findServerConfig("srv").Quarantined)
}

func TestAdmissionExportPreservesLargeBounds(t *testing.T) {
	tool := &config.ToolMetadata{
		Name:             "a",
		ParamsJSON:       `{"maximum":9007199254740993}`,
		OutputSchemaJSON: `{"minimum":9007199254740993}`,
	}
	m := toolMetadataToScanMap("srv", tool)
	require.Equal(t, "map[maximum:9007199254740993]", fmt.Sprint(m["inputSchema"]))
	require.Equal(t, "map[minimum:9007199254740993]", fmt.Sprint(m["outputSchema"]))
}

func TestAdmissionRejectsMissingLiveReport(t *testing.T) {
	lister := &fakeLiveToolLister{connected: true, tools: []*config.ToolMetadata{benignTool()}}
	s, svc := newScanIntegrationServer(t, lister, scanModeServer("srv", true))
	sm := s.runtime.StorageManager()
	jobs := decisionJobs(svc)
	_, err := svc.StartScan(context.Background(), "srv", false, nil, "")
	require.NoError(t, err)
	job := <-jobs
	reports, err := sm.ListScanReportsByJob(job.ID)
	require.NoError(t, err)
	require.NotEmpty(t, reports)
	for _, report := range reports {
		require.NoError(t, sm.DeleteScanReport(report.ID))
	}
	require.Error(t, svc.AdmitScannedServer(context.Background(), job))
	require.False(t, svc.HasApprovalBaseline("srv"))
	require.True(t, s.findServerConfig("srv").Quarantined)
}

func TestAdmissionReviewCaptureRejectsReplacement(t *testing.T) {
	sc := scanModeServer("srv", true)
	sc.Enabled = true
	s := newAdmissionTestServer(t, newFakeSecurityScanner(), sc)
	inc, ok := s.ServerIncarnation("srv")
	require.True(t, ok)
	job := completedScan("srv")
	job.ID, job.Incarnation = "live", inc
	job.ScanContext = &scanner.ScanContext{ToolsExported: 1}
	require.NoError(t, s.runtime.StorageManager().SaveScanJob(job))
	require.True(t, s.runtime.ShouldCaptureReviewDefinitionsAfterScan("srv"))
	done := make(chan struct{}, 1)
	s.reviewCaptureFn = func(context.Context, string) error {
		done <- struct{}{}
		return nil
	}
	stale := *job
	stale.Incarnation++
	s.maybeCaptureReviewDefinitions(&stale)
	_, running := s.reviewCaptureInFlight.Load("srv")
	require.False(t, running)
	require.Empty(t, done)
	s.maybeCaptureReviewDefinitions(job)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the current scan did not start a capture")
	}
}
