package scanner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
)

// Spec 137 FR-020a: scanner input holds no tool title, and output that may
// quote one is read as counts and severities by a caller that is not an
// administrator.

const scopedMarker = "UNREVIEWED"

func scopedReader() context.Context {
	return auth.WithAuthContext(context.Background(), &auth.AuthContext{Type: auth.AuthTypeAgent, AllowedServers: []string{"srv"}})
}

func titledTool(name string) map[string]interface{} {
	return map[string]interface{}{
		"name": name, "title": scopedMarker, "description": "Reads notes.",
		"inputSchema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{
			"title": map[string]interface{}{"type": "string", "title": "Note title"}}},
		"annotations": map[string]interface{}{"title": scopedMarker, "readOnlyHint": true},
	}
}

type titledProvider struct {
	cachedScanProvider
	live []map[string]interface{}
}

func (p *titledProvider) GetServerTools(string) ([]map[string]interface{}, error) { return p.live, nil }
func (p *titledProvider) IsConnected(string) bool                                 { return true }

func TestScannerInput_CarriesNoTitles(t *testing.T) {
	newProvider := func() *titledProvider {
		return &titledProvider{
			cachedScanProvider: cachedScanProvider{
				approved: []map[string]interface{}{titledTool("x")},
				peers:    map[string][]map[string]interface{}{"peer": {titledTool("y")}, "srv": {titledTool("x")}},
				info:     &ServerInfo{Name: "srv", Protocol: "stdio", Command: "x"},
			},
			live: []map[string]interface{}{titledTool("x")},
		}
	}
	t.Run("tools.json", func(t *testing.T) {
		p := newProvider()
		svc, _, _ := newCachedScanService(t, p)
		dir := t.TempDir()
		e := svc.exportToolDefinitionsFull("srv", dir)
		require.NoError(t, e.Err)
		onDisk, err := os.ReadFile(filepath.Join(dir, "tools.json"))
		require.NoError(t, err)
		for _, data := range [][]byte{onDisk, e.Data} {
			assert.NotContains(t, string(data), scopedMarker)
			assert.Contains(t, string(data), "readOnlyHint")
			assert.Contains(t, string(data), "Note title", "a schema keeps its own titles")
		}
		assert.Equal(t, scopedMarker, p.live[0]["title"], "the provider's map is not modified")
	})
	for name, start := range map[string]func(*Service) (*ScanJob, error){
		"cached contracts": func(s *Service) (*ScanJob, error) {
			return s.StartScanFromCachedContracts(context.Background(), "srv", cachedDigest)
		},
		"live scan": func(s *Service) (*ScanJob, error) {
			return s.StartScan(context.Background(), "srv", false, nil, "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			svc, store, _ := newCachedScanService(t, newProvider())
			job, err := start(svc)
			require.NoError(t, err)
			waitCachedScan(t, store, job.ID)
			// The run is marked only when neither the definitions nor the peer
			// definitions it was given hold a title.
			saved, err := store.GetScanJob(job.ID)
			require.NoError(t, err)
			require.Len(t, saved.ScannerStatuses, 1)
			assert.True(t, saved.ScannerStatuses[0].InputTitleFree)
			reports, err := store.ListScanReportsByJob(job.ID)
			require.NoError(t, err)
			require.Len(t, reports, 1)
			assert.True(t, reports[0].InputTitleFree)
		})
	}
}

func TestInProcessScanner_MarksOnlyVerifiedInput(t *testing.T) {
	clean := []byte(`{"tools":[{"name":"x","description":"d","inputSchema":{"properties":{"title":{"title":"T"}}},"annotations":{"readOnlyHint":true}}]}`)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tools.json"), clean, 0o600))
	peers := func(tool map[string]interface{}) map[string][]map[string]interface{} {
		return map[string][]map[string]interface{}{"peer": {tool}}
	}
	for name, tc := range map[string]struct {
		req  ScanRequest
		want bool
	}{
		"verified":                 {ScanRequest{ToolDefinitions: clean}, true},
		"verified with peers":      {ScanRequest{ToolDefinitions: clean, PeerTools: peers(map[string]interface{}{"name": "y"})}, true},
		"disk fallback":            {ScanRequest{SourceDir: dir}, false},
		"title":                    {ScanRequest{ToolDefinitions: []byte(`{"tools":[{"name":"x","title":"T"}]}`)}, false},
		"differently cased title":  {ScanRequest{ToolDefinitions: []byte(`{"tools":[{"name":"x","Title":"T"}]}`)}, false},
		"annotations title":        {ScanRequest{ToolDefinitions: []byte(`{"tools":[{"name":"x","annotations":{"title":"T"}}]}`)}, false},
		"peer title":               {ScanRequest{ToolDefinitions: clean, PeerTools: peers(titledTool("y"))}, false},
		"undecodable definitions":  {ScanRequest{ToolDefinitions: []byte(`{"tools":`)}, false},
		"supply chain pass (skip)": {ScanRequest{ToolDefinitions: clean, ScanPass: ScanPassSupplyChainAudit}, false},
	} {
		t.Run(name, func(t *testing.T) {
			tc.req.ServerName = "srv"
			report, _, err := (&Engine{logger: zap.NewNop()}).runInProcessScanner(&ScannerPlugin{ID: inProcessTPAScannerID, InProcess: true}, tc.req)
			require.NoError(t, err)
			assert.Equal(t, tc.want, report.InputTitleFree)
		})
	}
}

// mixedScan stores one job holding the marked in-process output beside an
// unmarked source-tree scanner and an unmarked failed one, plus a completed
// supply-chain pass. Every text of the unmarked ones carries the marker.
func mixedScan(t *testing.T) *Service {
	t.Helper()
	svc, store, _ := newCachedScanService(t, &cachedScanProvider{info: &ServerInfo{Name: "srv"}})
	svc.SetDeepScan(true, nil)
	start := time.Now().Add(-time.Hour)
	require.NoError(t, store.SaveScanJob(&ScanJob{
		ID: "j1", ServerName: "srv", Status: ScanJobStatusCompleted, ScanPass: ScanPassSecurityScan, StartedAt: start, CompletedAt: start.Add(time.Minute),
		Error:       "boom " + scopedMarker,
		ScanContext: &ScanContext{SourceMethod: "working_dir", SourcePath: "/src/" + scopedMarker, ScannedFiles: []string{scopedMarker + ".py"}, ToolNames: []string{scopedMarker}, TotalFiles: 3, TotalSizeBytes: 9},
		ScannerStatuses: []ScannerJobStatus{
			{ScannerID: inProcessTPAScannerID, Status: ScanJobStatusCompleted, Stdout: "baseline log", FindingsCount: 1, InputTitleFree: true},
			{ScannerID: "nova", Status: ScanJobStatusCompleted, Stdout: scopedMarker, Stderr: scopedMarker, FindingsCount: 2},
			{ScannerID: "trivy", Status: ScanJobStatusFailed, Error: "exit 1: " + scopedMarker, Stderr: scopedMarker},
		},
	}))
	require.NoError(t, store.SaveScanReport(&ScanReport{ID: "r1", JobID: "j1", ServerName: "srv", ScannerID: inProcessTPAScannerID, InputTitleFree: true,
		Findings: []ScanFinding{{RuleID: "phrase.injection", Location: "tool:x", Severity: SeverityHigh, ThreatLevel: ThreatLevelDangerous, ThreatType: ThreatPromptInjection, Tier: TierHard, Title: "baseline finding", Scanner: inProcessTPAScannerID}}}))
	require.NoError(t, store.SaveScanReport(&ScanReport{ID: "r2", JobID: "j1", ServerName: "srv", ScannerID: "nova", SarifRaw: json.RawMessage(`{"x":"` + scopedMarker + `"}`),
		Findings: []ScanFinding{
			// Would merge into the baseline finding and fill its empty fields.
			{RuleID: "phrase.injection", Location: "tool:x", Severity: SeverityHigh, ThreatLevel: ThreatLevelDangerous, Description: scopedMarker, Evidence: scopedMarker, HelpURI: "https://" + scopedMarker, Scanner: "nova"},
			{RuleID: scopedMarker, Severity: scopedMarker, ThreatLevel: scopedMarker, ThreatType: scopedMarker, Category: scopedMarker, PackageName: scopedMarker, Signals: []string{scopedMarker}, Sources: []string{scopedMarker}, SARIFKind: scopedMarker, Scanner: scopedMarker, Title: "malware"},
		}}))
	require.NoError(t, store.SaveScanJob(&ScanJob{
		ID: "j2", ServerName: "srv", Status: ScanJobStatusCompleted, ScanPass: ScanPassSupplyChainAudit, StartedAt: start.Add(2 * time.Minute), CompletedAt: start.Add(3 * time.Minute),
		ScannerStatuses: []ScannerJobStatus{{ScannerID: "grype", Status: ScanJobStatusFailed, Error: scopedMarker}},
	}))
	require.NoError(t, store.SaveScanReport(&ScanReport{ID: "r3", JobID: "j2", ServerName: "srv", ScannerID: "nova",
		Findings: []ScanFinding{{RuleID: "CVE-1", Severity: "CRITICAL", Title: scopedMarker, PackageName: scopedMarker, Scanner: "nova"}}}))
	return svc
}

func TestScopedRead_Reports(t *testing.T) {
	svc := mixedScan(t)
	for name, read := range map[string]func(context.Context) (*AggregatedReport, error){
		"by server": func(ctx context.Context) (*AggregatedReport, error) { return svc.GetScanReport(ctx, "srv") },
		"by job":    func(ctx context.Context) (*AggregatedReport, error) { return svc.GetScanReportByJobID(ctx, "j1") },
	} {
		t.Run(name, func(t *testing.T) {
			got, err := read(scopedReader())
			require.NoError(t, err)
			raw, err := json.Marshal(got)
			require.NoError(t, err)
			assert.NotContains(t, string(raw), scopedMarker)
			assert.Contains(t, string(raw), "baseline finding", "marked output keeps its text")
			assert.Contains(t, string(raw), "baseline log")

			admin, err := read(context.Background())
			require.NoError(t, err)
			adminRaw, err := json.Marshal(admin)
			require.NoError(t, err)
			assert.Contains(t, string(adminRaw), scopedMarker, "an administrator reads the report as written")

			assert.Equal(t, admin.Verdict, got.Verdict)
			assert.Equal(t, 1, got.FindingCounts.Dangerous)
			assert.Len(t, got.Findings, 4, "every withheld finding is counted, none merges into another")
			assert.Equal(t, 2, got.Summary.Dangerous, "threat levels are decided before the text is withheld")
			assert.Equal(t, admin.ScannersFailed, got.ScannersFailed)
			require.NotNil(t, got.ScanContext)
			assert.Equal(t, "working_dir", got.ScanContext.SourceMethod)
			assert.Equal(t, 3, got.ScanContext.TotalFiles)
			for _, f := range got.Findings {
				assert.Contains(t, []string{SeverityCritical, SeverityHigh, SeverityMedium, SeverityLow, SeverityInfo}, f.Severity)
			}
			for _, st := range got.ScannerStatuses {
				if st.ScannerID == "trivy" {
					assert.Equal(t, WithheldScannerError, st.Error)
				}
			}
		})
	}
}

func TestScopedRead_SummaryAndJob(t *testing.T) {
	svc := mixedScan(t)
	admin := svc.GetScanSummary(context.Background(), "srv")
	raw, err := json.Marshal(admin)
	require.NoError(t, err)
	require.Contains(t, string(raw), scopedMarker)

	got := svc.GetScanSummary(scopedReader(), "srv")
	raw, err = json.Marshal(got)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), scopedMarker)
	require.Len(t, got.DeepScan.ScannersFailed, 2)
	assert.Equal(t, WithheldScannerError, got.DeepScan.ScannersFailed[0].Reason)
	assert.Equal(t, admin.Status, got.Status)

	raw, err = json.Marshal(svc.GetScanSummary(context.Background(), "srv"))
	require.NoError(t, err)
	assert.Contains(t, string(raw), scopedMarker, "the cached summary is not modified")

	job, err := svc.GetScanStatus(context.Background(), "srv")
	require.NoError(t, err)
	raw, err = json.Marshal(job.ForScopedReader())
	require.NoError(t, err)
	assert.NotContains(t, string(raw), scopedMarker)
	assert.Contains(t, string(raw), "baseline log")
	raw, err = json.Marshal(job)
	require.NoError(t, err)
	assert.Contains(t, string(raw), scopedMarker, "the job itself is not modified")
}

func TestScanCallbacks_SeverityKeysAndErrorProvenance(t *testing.T) {
	svc, _, emitter := newCachedScanService(t, &cachedScanProvider{})
	a := &scanCallbackAdapter{service: svc, scanPass: ScanPassSecurityScan}
	a.OnScanCompleted(&ScanJob{ID: "j", ServerName: "srv"}, []*ScanReport{{Findings: []ScanFinding{
		{Severity: "HIGH"}, {Severity: SeverityHigh}, {Severity: scopedMarker}}}})
	a.OnScannerFailed(&ScanJob{ID: "j", ServerName: "srv", ScannerStatuses: []ScannerJobStatus{
		{ScannerID: "a", InputTitleFree: true}, {ScannerID: "b"}}}, "a", errors.New("x"))
	a.OnScannerFailed(&ScanJob{ID: "j", ServerName: "srv", ScannerStatuses: []ScannerJobStatus{
		{ScannerID: "a", InputTitleFree: true}, {ScannerID: "b"}}}, "b", errors.New("x"))

	var free []interface{}
	for _, e := range emitter.events {
		switch e.eventType {
		case "scan_completed":
			assert.Equal(t, map[string]int{SeverityHigh: 2, SeverityInfo: 1}, e.data["findings_summary"])
		case "scan_failed":
			assert.Equal(t, "j", e.data["job_id"])
			free = append(free, e.data["input_title_free"])
		}
	}
	assert.Equal(t, []interface{}{true, false}, free)
}

func TestScanOutcomeForScopedReader(t *testing.T) {
	meta := map[string]interface{}{"findings_summary": map[string]interface{}{"HIGH": 1, "high": float64(2), scopedMarker: 3}}
	got, msg := ScanOutcomeForScopedReader(meta, "stderr "+scopedMarker)
	assert.Equal(t, map[string]interface{}{"findings_summary": map[string]interface{}{"high": 3, "info": 3}}, got)
	assert.Equal(t, WithheldScannerError, msg)
	assert.Contains(t, meta["findings_summary"], scopedMarker, "the stored row is not modified")

	_, msg = ScanOutcomeForScopedReader(map[string]interface{}{"input_title_free": true}, "kept")
	assert.Equal(t, "kept", msg)
	got, _ = ScanOutcomeForScopedReader(map[string]interface{}{"findings_summary": map[string]int(nil)}, "x")
	assert.Nil(t, got["findings_summary"], "a missing rollup is not turned into an empty one")
	_, msg = ScanOutcomeForScopedReader(nil, "")
	assert.Empty(t, msg, "no error is not turned into one")
}
