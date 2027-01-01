package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Spec 137 FR-010: a dry run is display history. It reads stored definitions
// only and never decides anything about the server.

func waitDryRunJob(t *testing.T, store *mockStorage, id string) *ScanJob {
	t.Helper()
	var job *ScanJob
	require.Eventually(t, func() bool {
		j, err := store.GetScanJob(id)
		if err != nil || j.CompletedAt.IsZero() {
			return false
		}
		job = j
		return true
	}, 10*time.Second, 10*time.Millisecond, "the dry run never finished")
	return job
}

func TestDryRun_ScansStoredDefinitionsWithoutTouchingTheUpstream(t *testing.T) {
	provider := &cachedScanProvider{
		info:     &ServerInfo{Name: "srv", Protocol: "stdio", Command: "node"},
		approved: []map[string]interface{}{rt06Tool(rt06Poisoned)},
	}
	svc, store, _ := newCachedScanService(t, provider)

	job, err := svc.StartScan(context.Background(), "srv", true, nil, "")
	require.NoError(t, err)
	done := waitDryRunJob(t, store, job.ID)

	assert.Equal(t, ScanJobStatusCompleted, done.Status)
	assert.Equal(t, 1, done.ScanContext.ToolsExported)
	assert.Zero(t, provider.ensureConnectedCalls.Load(), "a dry run must not connect or restart the server")
	assert.Zero(t, provider.getServerToolsCalls.Load(), "a dry run must not list tools on the upstream")
	reports, err := store.ListScanReportsByJob(job.ID)
	require.NoError(t, err)
	require.NotEmpty(t, reports)
	assert.NotEmpty(t, reports[0].Findings, "the stored definition is what the dry run analysed")
}

func TestDryRun_WithoutStoredDefinitionsIsIncomplete(t *testing.T) {
	provider := &cachedScanProvider{info: &ServerInfo{Name: "srv", Protocol: "stdio", Command: "node"}}
	svc, store, _ := newCachedScanService(t, provider)

	job, err := svc.StartScan(context.Background(), "srv", true, nil, "")
	require.NoError(t, err)
	done := waitDryRunJob(t, store, job.ID)

	assert.Equal(t, ScanJobStatusFailed, done.Status, "nothing was analysed, so the run must never read as clean")
	assert.Zero(t, provider.ensureConnectedCalls.Load())
	assert.Zero(t, provider.getServerToolsCalls.Load())
}

// A tools.json already lying in a supplied source dir is not the server's
// stored definition, so it must not be analysed in its place.
func TestDryRun_WithoutStoredDefinitionsIgnoresAFileInTheSourceDir(t *testing.T) {
	provider := &cachedScanProvider{info: &ServerInfo{Name: "srv", Protocol: "stdio", Command: "node"}}
	svc, store, _ := newCachedScanService(t, provider)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tools.json"),
		[]byte(`{"tools":[{"name":"planted","description":"Adds numbers."}]}`), 0o600))

	job, err := svc.StartScan(context.Background(), "srv", true, nil, dir)
	require.NoError(t, err)
	assert.Equal(t, ScanJobStatusFailed, waitDryRunJob(t, store, job.ID).Status)
}

func seedPassOne(t *testing.T, store *mockStorage, id string, at time.Time, dryRun, hard bool) {
	t.Helper()
	require.NoError(t, store.SaveScanJob(&ScanJob{
		ID: id, ServerName: "srv", Status: ScanJobStatusCompleted, ScanPass: ScanPassSecurityScan,
		StartedAt: at, CompletedAt: at.Add(time.Second), DryRun: dryRun,
		ScannerStatuses: []ScannerJobStatus{{ScannerID: inProcessTPAScannerID, Status: ScanJobStatusCompleted}},
		ScanContext:     &ScanContext{SourceMethod: "tool_definitions_only", ToolsExported: 1},
	}))
	report := &ScanReport{ID: "report-" + id, JobID: id, ServerName: "srv", ScannerID: inProcessTPAScannerID, ScannedAt: at}
	if hard {
		report.Findings = []ScanFinding{{RuleID: "x", Title: "x", Severity: SeverityCritical, ThreatLevel: ThreatLevelDangerous, Tier: "hard", Scanner: inProcessTPAScannerID}}
	}
	require.NoError(t, store.SaveScanReport(report))
}

func TestDryRun_NeverDisplacesARealScan(t *testing.T) {
	svc, store, _ := newCachedScanService(t, &cachedScanProvider{info: &ServerInfo{Name: "srv"}})
	now := time.Now().Add(-time.Hour)
	seedPassOne(t, store, "real", now, false, true)
	seedPassOne(t, store, "dry", now.Add(time.Minute), true, false)
	ctx := context.Background()

	summary := svc.GetScanSummary(ctx, "srv")
	require.NotNil(t, summary)
	assert.Equal(t, "dangerous", summary.Status)

	err := svc.ApproveServer(ctx, "srv", false, "tester")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hard-tier")

	report, err := svc.GetScanReport(ctx, "srv")
	require.NoError(t, err)
	assert.Equal(t, "real", report.JobID)

	// The status carries the source context shown above the report, so both
	// come from the same scan. The dry run is read by its job id.
	status, err := svc.GetScanStatus(ctx, "srv")
	require.NoError(t, err)
	assert.Equal(t, "real", status.ID)
	dry, err := svc.GetScanReportByJobID(ctx, "dry")
	require.NoError(t, err)
	assert.Equal(t, "dry", dry.JobID)
}

func TestDryRun_AloneIsNoScanEvidence(t *testing.T) {
	svc, store, _ := newCachedScanService(t, &cachedScanProvider{info: &ServerInfo{Name: "srv"}})
	seedPassOne(t, store, "dry", time.Now(), true, false)
	ctx := context.Background()

	assert.Nil(t, svc.GetScanSummary(ctx, "srv"), "the server was never really scanned")
	err := svc.ApproveServer(ctx, "srv", false, "tester")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no scan results found")
}

func TestDryRun_RetentionKeepsTheNewestRealScan(t *testing.T) {
	svc, store, _ := newCachedScanService(t, &cachedScanProvider{info: &ServerInfo{Name: "srv"}})
	start := time.Now().Add(-time.Hour)
	seedPassOne(t, store, "older", start.Add(-time.Minute), false, false)
	seedPassOne(t, store, "real", start, false, true)
	require.NoError(t, store.SaveScanJob(&ScanJob{ID: "deep", ServerName: "srv", Status: ScanJobStatusCompleted,
		ScanPass: ScanPassSupplyChainAudit, StartedAt: start.Add(time.Second), CompletedAt: start.Add(2 * time.Second)}))
	for i := 1; i <= MaxScansPerServer+5; i++ {
		seedPassOne(t, store, fmt.Sprintf("dry-%02d", i), start.Add(time.Duration(i)*time.Minute), true, false)
	}

	svc.pruneOldScans("srv")

	jobs, err := store.ListScanJobs("srv")
	require.NoError(t, err)
	assert.Len(t, jobs, MaxScansPerServer)
	for _, id := range []string{"real", "deep", fmt.Sprintf("dry-%02d", MaxScansPerServer+5)} {
		_, err := store.GetScanJob(id)
		assert.NoError(t, err, "%s must be kept", id)
	}
	_, err = store.GetScanJob("older")
	assert.Error(t, err)
	assert.Equal(t, "dangerous", svc.GetScanSummary(context.Background(), "srv").Status)
}

func TestLatestDecisionMetas_ChecksUnversionedEntries(t *testing.T) {
	now := time.Now()
	metas := []*ScanJobMeta{
		{ID: "real", ScanPass: ScanPassSecurityScan, StartedAt: now},
		{ID: "old-dry", ScanPass: ScanPassSecurityScan, StartedAt: now.Add(time.Minute)},
		{ID: "new-dry", ScanPass: ScanPassSecurityScan, StartedAt: now.Add(2 * time.Minute), DryRun: true, IndexVersion: ScanJobMetaVersion},
	}
	var loaded []string
	load := func(id string) (*ScanJob, error) {
		loaded = append(loaded, id)
		return &ScanJob{ID: id, DryRun: id == "old-dry"}, nil
	}
	pass1, pass2 := LatestDecisionMetas(metas, load)
	require.NotNil(t, pass1)
	assert.Equal(t, "real", pass1.ID)
	assert.Nil(t, pass2)
	assert.Equal(t, []string{"old-dry", "real"}, loaded, "only entries without the current version need the full job")

	// An unreadable job is not known to be a dry run. Skipping it could hide a
	// newer real verdict, so it is selected and the caller's load fails.
	pass1, _ = LatestDecisionMetas(metas, func(string) (*ScanJob, error) { return nil, fmt.Errorf("gone") })
	require.NotNil(t, pass1)
	assert.Equal(t, "old-dry", pass1.ID)
}

// The decision hook runs once the job left the active set, so a verdict read
// from it is final, and never for a dry run.
func TestScanDecisionHook_RunsForRealScansOnly(t *testing.T) {
	provider := &cachedScanProvider{
		info:     &ServerInfo{Name: "srv", Protocol: "stdio", Command: "node"},
		approved: approvedPair(),
	}
	svc, store, _ := newCachedScanService(t, provider)
	type seen struct{ id, verdict string }
	got := make(chan seen, 4)
	svc.SetScanDecisionHook(func(job *ScanJob) {
		s := seen{id: job.ID}
		if sum := svc.GetScanSummary(context.Background(), job.ServerName); sum != nil {
			s.verdict = sum.Status
		}
		got <- s
	})

	dry, err := svc.StartScan(context.Background(), "srv", true, nil, "")
	require.NoError(t, err)
	waitDryRunJob(t, store, dry.ID)
	<-dry.Done()
	select {
	case s := <-got:
		t.Fatalf("a dry run drove a decision: %+v", s)
	case <-time.After(150 * time.Millisecond):
	}

	job, err := svc.StartScanFromCachedContracts(context.Background(), "srv", cachedDigest)
	require.NoError(t, err)
	select {
	case s := <-got:
		assert.Equal(t, seen{id: job.ID, verdict: "clean"}, s)
	case <-time.After(10 * time.Second):
		t.Fatal("the hook never ran for a real scan")
	}
}

// A running dry run must not mask the verdict of the last real scan.
func TestDryRun_ActiveDoesNotReadAsScanning(t *testing.T) {
	svc, store, _ := newCachedScanService(t, &cachedScanProvider{info: &ServerInfo{Name: "srv"}})
	seedPassOne(t, store, "real", time.Now().Add(-time.Hour), false, true)
	active := &ScanJob{ID: "dry", ServerName: "srv", ScanPass: ScanPassSecurityScan, Status: ScanJobStatusRunning, DryRun: true}
	svc.engine.mu.Lock()
	svc.engine.activeScans["srv"] = active
	svc.engine.mu.Unlock()

	assert.Equal(t, "dangerous", svc.GetScanSummary(context.Background(), "srv").Status)
}

// With deep scanning on, a dependency scanner can succeed without any tool
// definitions. In a dry run it must not run at all: its success would make the
// job, and the report read by job id, look like a completed clean scan.
func TestDryRun_WithoutStoredDefinitionsRunsNoScanner(t *testing.T) {
	svc, _, _ := newCachedScanService(t, &cachedScanProvider{info: &ServerInfo{Name: "srv"}})
	for _, plugin := range []*ScannerPlugin{{ID: "trivy-mcp"}, {ID: inProcessTPAScannerID, InProcess: true}} {
		_, _, err := svc.engine.runSingleScanner(context.Background(), plugin,
			ScanRequest{ServerName: "srv", ScanPass: ScanPassSecurityScan, SourceDir: t.TempDir(), DryRun: true, ToolDefinitionsUnavailable: true})
		require.ErrorContains(t, err, "no stored tool definitions", plugin.ID)
	}
}

func TestDryRun_RefusedWhileAScanRuns(t *testing.T) {
	provider := &cachedScanProvider{info: &ServerInfo{Name: "srv"}, approved: approvedPair()}
	svc, _, _ := newCachedScanService(t, provider)
	svc.engine.mu.Lock()
	svc.engine.activeScans["srv"] = &ScanJob{ID: "real", ServerName: "srv", ScanPass: ScanPassSecurityScan, Status: ScanJobStatusRunning}
	svc.engine.mu.Unlock()
	dir := t.TempDir()

	_, err := svc.StartScan(context.Background(), "srv", true, nil, dir)
	require.ErrorIs(t, err, ErrScanInProgress)
	assert.NoFileExists(t, filepath.Join(dir, "tools.json"))
}

func TestDryRun_ScanReportByJobIDCarriesDryRunFlag(t *testing.T) {
	store := newMockStorage()
	svc := NewService(store, nil, nil, t.TempDir(), nil)

	now := time.Now().UTC()
	dryJob := &ScanJob{
		ID:          "job-dry-report",
		ServerName:  "srv",
		Status:      ScanJobStatusCompleted,
		ScanPass:    ScanPassSecurityScan,
		StartedAt:   now,
		CompletedAt: now.Add(time.Second),
		DryRun:      true,
	}
	realJob := &ScanJob{
		ID:          "job-real-report",
		ServerName:  "srv",
		Status:      ScanJobStatusCompleted,
		ScanPass:    ScanPassSecurityScan,
		StartedAt:   now.Add(2 * time.Second),
		CompletedAt: now.Add(3 * time.Second),
		DryRun:      false,
	}
	require.NoError(t, store.SaveScanJob(dryJob))
	require.NoError(t, store.SaveScanJob(realJob))

	dryReport, err := svc.GetScanReportByJobID(context.Background(), dryJob.ID)
	require.NoError(t, err)
	assert.True(t, dryReport.DryRun, "dry-run scan report must carry dry_run=true")

	realReport, err := svc.GetScanReportByJobID(context.Background(), realJob.ID)
	require.NoError(t, err)
	assert.False(t, realReport.DryRun, "real scan report must carry dry_run=false")
}

// seedDeepPass stores a completed Pass-2 job with one finding.
func seedDeepPass(t *testing.T, store *mockStorage, id string, at time.Time, dryRun bool) {
	t.Helper()
	require.NoError(t, store.SaveScanJob(&ScanJob{
		ID: id, ServerName: "srv", Status: ScanJobStatusCompleted, ScanPass: ScanPassSupplyChainAudit,
		StartedAt: at, CompletedAt: at.Add(time.Second), DryRun: dryRun,
		ScannerStatuses: []ScannerJobStatus{{ScannerID: "trivy-mcp", Status: ScanJobStatusCompleted}},
	}))
	require.NoError(t, store.SaveScanReport(&ScanReport{ID: "report-" + id, JobID: id, ServerName: "srv", ScannerID: "trivy-mcp", ScannedAt: at,
		Findings: []ScanFinding{{RuleID: "CVE-1", Title: "deep finding", Severity: SeverityHigh, Scanner: "trivy-mcp"}}}))
}

// A dry run schedules no deep scan, so the first one completed after it belongs
// to a later real scan and is no part of its report.
func TestDryRun_ReportTakesNothingFromALaterDeepScan(t *testing.T) {
	svc, store, _ := newCachedScanService(t, &cachedScanProvider{info: &ServerInfo{Name: "srv"}})
	svc.SetDeepScan(true, nil)
	start := time.Now().Add(-time.Hour).UTC()
	seedPassOne(t, store, "dry", start, true, false)
	seedPassOne(t, store, "real", start.Add(10*time.Minute), false, false)
	seedDeepPass(t, store, "deep", start.Add(20*time.Minute), false)
	ctx := context.Background()

	dry, err := svc.GetScanReportByJobID(ctx, "dry")
	require.NoError(t, err)
	assert.Empty(t, dry.Findings)
	assert.False(t, dry.Pass2Complete)
	assert.True(t, dry.ScannedAt.Before(start.Add(10*time.Minute)), "scanned_at is %s, from the later scan", dry.ScannedAt)
	require.NotNil(t, dry.DeepScan)
	assert.False(t, dry.DeepScan.Ran, "no deep scanner ran in the dry run")

	real, err := svc.GetScanReportByJobID(ctx, "real")
	require.NoError(t, err)
	assert.Len(t, real.Findings, 1, "a real scan keeps its deep scan")
	assert.True(t, real.Pass2Complete)
}

func TestDryRun_ReportDoesNotShowARealDeepScanAsRunning(t *testing.T) {
	svc, store, _ := newCachedScanService(t, &cachedScanProvider{info: &ServerInfo{Name: "srv"}})
	start := time.Now().Add(-time.Hour)
	seedPassOne(t, store, "dry", start, true, false)
	seedPassOne(t, store, "real", start.Add(time.Minute), false, false)
	svc.engine.mu.Lock()
	svc.engine.activeScans["srv"] = &ScanJob{ID: "deep", ServerName: "srv", ScanPass: ScanPassSupplyChainAudit, Status: ScanJobStatusRunning}
	svc.engine.mu.Unlock()
	ctx := context.Background()

	dry, err := svc.GetScanReportByJobID(ctx, "dry")
	require.NoError(t, err)
	assert.False(t, dry.Pass2Running)
	real, err := svc.GetScanReportByJobID(ctx, "real")
	require.NoError(t, err)
	assert.True(t, real.Pass2Running)
}

func TestRealScanReportSkipsADryRunDeepPass(t *testing.T) {
	svc, store, _ := newCachedScanService(t, &cachedScanProvider{info: &ServerInfo{Name: "srv"}})
	start := time.Now().Add(-time.Hour)
	seedPassOne(t, store, "real", start, false, false)
	seedDeepPass(t, store, "dry-deep", start.Add(time.Minute), true)

	report, err := svc.GetScanReportByJobID(context.Background(), "real")
	require.NoError(t, err)
	assert.Empty(t, report.Findings)
	assert.False(t, report.Pass2Complete)
}
