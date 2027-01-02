package scanner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/hash"
)

type admitAll struct{ mockUnquarantinerForAdmission }

type mockUnquarantinerForAdmission struct{ approved []string }

func (m *mockUnquarantinerForAdmission) UnquarantineServer(name string) error {
	m.approved = append(m.approved, name)
	return nil
}

func (m *mockUnquarantinerForAdmission) CheckAdmissionContracts(string, map[string][]string) error {
	return nil
}

// Spec 137 FR-010: only a completed, clean and complete in-process baseline of
// the job itself is admission evidence.
func TestAdmitScannedServer_Evidence(t *testing.T) {
	good := func() *ScanJob {
		return &ScanJob{ID: "j1", ServerName: "srv", Status: ScanJobStatusCompleted, ScanPass: ScanPassSecurityScan,
			Admission: &AdmissionEvidence{Verdict: "clean", Complete: true, BundleDigest: CurrentBundleDigest(), Generation: ServingGeneration()}}
	}
	cases := map[string]struct {
		change func(*ScanJob)
		want   string
	}{
		"signature re-check":     {func(j *ScanJob) { j.ScanContext = &ScanContext{BundleDigest: CurrentBundleDigest()} }, "signature re-check"},
		"external scanners only": {func(j *ScanJob) { j.Admission = nil }, "no result of the built-in tool scanner"},
		"dry run":                {func(j *ScanJob) { j.DryRun = true }, "only a completed security scan"},
		"failed":                 {func(j *ScanJob) { j.Status = ScanJobStatusFailed }, "only a completed security scan"},
		"supply chain pass":      {func(j *ScanJob) { j.ScanPass = ScanPassSupplyChainAudit }, "only a completed security scan"},
		"warnings":               {func(j *ScanJob) { j.Admission.Verdict = "warnings" }, "not clean and complete"},
		"incomplete":             {func(j *ScanJob) { j.Admission.Complete = false }, "not clean and complete"},
		"another bundle":         {func(j *ScanJob) { j.Admission.BundleDigest = "other" }, "another signature bundle"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			svc, _, _ := newCachedScanService(t, &cachedScanProvider{info: &ServerInfo{Name: "srv"}})
			un := &admitAll{}
			svc.SetServerUnquarantiner(un)
			job := good()
			tc.change(job)
			require.ErrorContains(t, svc.AdmitScannedServer(context.Background(), job), tc.want)
			assert.Empty(t, un.approved)
		})
	}
}

func TestAdmissionContracts_MatchTheStoredRecord(t *testing.T) {
	yes := true
	got, ok := admissionContracts([]byte(`{"tools":[
		{"name":"a","description":"A","inputSchema":{"type":"object","properties":{}},"annotations":{"readOnlyHint":true}},
		{"name":"a","description":"A2","inputSchema":null,"outputSchema":{"b":1,"a":2}}]}`))
	require.True(t, ok)
	assert.Equal(t, map[string][]string{"a": {
		hash.ToolAdmissionDigest("A", "", "", hash.SafetyHints(&yes, nil, nil, nil)),
		hash.ToolAdmissionDigest("A2", "null", `{"a":2,"b":1}`, ""),
	}}, got)

	for _, bad := range []string{`{`, `{"tools":[]}`, `{"tools":[{"description":"no name"}]}`} {
		_, ok := admissionContracts([]byte(bad))
		assert.False(t, ok, bad)
	}
}

type admissionBaselineStore struct {
	Storage
	err error
}

func (s admissionBaselineStore) GetIntegrityBaseline(string) (*IntegrityBaseline, error) {
	return nil, s.err
}

func TestAdmissionBaselineReadErrorFailsClosed(t *testing.T) {
	s := &Service{logger: zap.NewNop()}
	require.True(t, s.HasApprovalBaseline("srv"))
	for _, err := range []error{nil, context.Canceled, ErrIntegrityBaselineNotFound} {
		s.storage = admissionBaselineStore{err: err}
		require.Equal(t, err != ErrIntegrityBaselineNotFound, s.HasApprovalBaseline("srv"))
	}
}

// An unreadable baseline switches the automatic scan and release off, so the
// log must say so: once per server and cause, since every servers.changed asks.
func TestAdmissionBaselineReadErrorIsLoggedOnce(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	s, store, _ := newTestService(t)
	s.logger = zap.New(core)
	t.Cleanup(func() {
		loggedBaselineErrs.Delete("unreadable")
		loggedBaselineErrs.Delete("unreadable-2")
	})
	broken := admissionBaselineStore{err: errors.New("bad record")}

	s.storage = broken
	for range 3 {
		require.True(t, s.HasApprovalBaseline("unreadable"))
	}
	require.Equal(t, 1, logs.Len())
	require.Equal(t, "unreadable", logs.All()[0].ContextMap()["server"])
	require.Contains(t, logs.All()[0].ContextMap()["error"], "bad record")
	s.HasApprovalBaseline("unreadable-2")
	require.Equal(t, 2, logs.Len(), "each server is named")

	s.storage = store
	require.False(t, s.HasApprovalBaseline("unreadable"))
	require.NoError(t, store.SaveIntegrityBaseline(&IntegrityBaseline{ServerName: "unreadable"}))
	require.True(t, s.HasApprovalBaseline("unreadable"))
	require.Equal(t, 2, logs.Len(), "no baseline and a prior approval are both normal")

	s.storage = broken
	s.HasApprovalBaseline("unreadable")
	require.Equal(t, 3, logs.Len(), "a failure after a good read is logged again")
}

func TestAdmissionBundleAndPolicyHold(t *testing.T) {
	svc, store, _ := newTestService(t)
	check, info := activeBundleSnapshot()
	t.Cleanup(func() { storeBundle(check, info) })
	a := &admissionBinding{
		job:     &ScanJob{ServerName: "srv", Admission: &AdmissionEvidence{BundleDigest: info.FullDigest, Generation: ServingGeneration()}},
		checker: &admitAll{},
	}
	require.NoError(t, checkAdmissionBundle(info.FullDigest))

	other := info
	other.FullDigest = "rotated"
	storeBundle(check, other)
	_, err := svc.holdAdmission(a)
	require.ErrorIs(t, err, ErrAdmissionOutdated)

	other = info
	other.CoverageDegraded = true
	storeBundle(check, other)
	_, err = svc.holdAdmission(a)
	require.ErrorContains(t, err, "degraded")
	storeBundle(check, info)
	_, err = svc.holdAdmission(a)
	require.ErrorIs(t, err, ErrAdmissionOutdated, "the bundle came back, the generation did not")
	a.job.Admission.Generation = ServingGeneration()

	svc.admissionPolicyMu.Lock()
	_, err = svc.holdAdmission(a)
	svc.admissionPolicyMu.Unlock()
	require.ErrorIs(t, err, ErrAdmissionOutdated)

	// The latest scan is asked last, and a refusal leaves nothing held.
	refused := func(status string) {
		t.Helper()
		_, err := svc.holdAdmission(a)
		require.ErrorContains(t, err, status)
		require.NotErrorIs(t, err, ErrAdmissionOutdated)
		require.True(t, bundlePublicationMu.TryLock())
		bundlePublicationMu.Unlock()
		require.True(t, svc.admissionPolicyMu.TryLock())
		svc.admissionPolicyMu.Unlock()
	}
	refused("not_scanned")
	scan := &ScanJob{ID: "s1", ServerName: "srv", Status: ScanJobStatusCompleted, ScanPass: ScanPassSecurityScan, StartedAt: time.Now(), Scanners: []string{inProcessTPAScannerID}}
	require.NoError(t, store.SaveScanJob(scan))
	require.NoError(t, store.SaveScanReport(&ScanReport{ID: "r1", JobID: "s1", ServerName: "srv", ScannerID: inProcessTPAScannerID}))
	svc.invalidateScanSummaryCache("srv")
	setActive := func(job *ScanJob) {
		svc.engine.mu.Lock()
		defer svc.engine.mu.Unlock()
		if job == nil {
			delete(svc.engine.activeScans, "srv")
			return
		}
		svc.engine.activeScans["srv"] = job
	}
	setActive(&ScanJob{ID: "s2", ServerName: "srv", Status: ScanJobStatusRunning, ScanPass: ScanPassSecurityScan})
	refused("scanning")
	setActive(nil)

	release, err := svc.holdAdmission(a)
	require.NoError(t, err)
	bundleWritable := bundlePublicationMu.TryLock()
	if bundleWritable {
		bundlePublicationMu.Unlock()
	}
	policyWritable := svc.admissionPolicyMu.TryLock()
	if policyWritable {
		svc.admissionPolicyMu.Unlock()
	}
	release()
	assert.False(t, bundleWritable)
	assert.False(t, policyWritable)
	require.True(t, bundlePublicationMu.TryLock())
	bundlePublicationMu.Unlock()
	require.True(t, svc.admissionPolicyMu.TryLock())
	svc.admissionPolicyMu.Unlock()
}

func TestAdmissionRetryRefusesReplacementAndReconnect(t *testing.T) {
	provider := &cachedScanProvider{info: &ServerInfo{Name: "srv"}}
	svc, _, _ := newCachedScanService(t, provider)
	job := &ScanJob{ServerName: "srv", Incarnation: 42, AdmissionRescans: 1}
	ctx := WithAdmissionRetry(context.Background(), job)
	require.Equal(t, 2, AdmissionRescansFrom(ctx))
	_, err := svc.StartScan(ctx, "srv", false, nil, "")
	require.ErrorContains(t, err, "first admission")
	require.Zero(t, provider.upstreamTouches())
	job.Incarnation = 0
	_, err = svc.StartScan(WithAdmissionRetry(context.Background(), job), "srv", false, nil, "")
	require.ErrorContains(t, err, "inspection connection")
	require.Zero(t, provider.ensureConnectedCalls.Load())
	require.Zero(t, provider.getServerToolsCalls.Load())
}

func TestAdmissionRetryRefusesBusyScanner(t *testing.T) {
	provider := &cachedScanProvider{info: &ServerInfo{Name: "srv"}}
	svc, _, _ := newCachedScanService(t, provider)
	svc.engine.mu.Lock()
	svc.engine.activeScans["srv"] = &ScanJob{ID: "other", ServerName: "srv", Status: ScanJobStatusRunning}
	svc.engine.mu.Unlock()
	ctx := WithAdmissionRetry(context.Background(), &ScanJob{ServerName: "srv"})
	_, err := svc.StartScan(ctx, "srv", false, nil, "")
	require.ErrorIs(t, err, ErrScanInProgress)
	require.Zero(t, provider.upstreamTouches())
	require.Equal(t, "other", svc.engine.GetActiveJob("srv").ID)
}

// A newer clean job satisfies the normal approval gate. It cannot replace
// missing or mismatched evidence from the live job, even on an older core.
func TestAdmissionRejectsUnboundReportsAndLegacyApprovers(t *testing.T) {
	svc, store, _ := newTestService(t)
	legacy := &admitAll{}
	svc.SetServerUnquarantiner(legacy)
	job := &ScanJob{ID: "live", ServerName: "srv", Status: ScanJobStatusCompleted, ScanPass: ScanPassSecurityScan,
		Admission: &AdmissionEvidence{Generation: ServingGeneration(), Verdict: "clean", Complete: true, BundleDigest: CurrentBundleDigest()}}
	newer := *job
	newer.ID = "later"
	newer.StartedAt = time.Now()
	newer.Scanners = []string{inProcessTPAScannerID}
	require.NoError(t, store.SaveScanJob(&newer))
	report := &ScanReport{ID: "later-report", JobID: newer.ID, ServerName: "srv", ScannerID: inProcessTPAScannerID}
	require.NoError(t, store.SaveScanReport(report))
	admit := func() error { return svc.AdmitScannedServer(context.Background(), job) }
	require.ErrorContains(t, admit(), "missing built-in report")
	live := *report
	live.ID, live.JobID, live.Incarnation = "live-report", job.ID, 1
	require.NoError(t, store.SaveScanReport(&live))
	require.ErrorContains(t, admit(), "invalid report")
	live.Incarnation = 0
	require.NoError(t, store.SaveScanReport(&live))
	require.ErrorContains(t, admit(), "atomic scan admission unavailable")
	require.Empty(t, legacy.approved)
	require.False(t, svc.HasApprovalBaseline("srv"))
}
