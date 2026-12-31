package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 137 FR-020a on every REST scan door, over the real scanner service and
// store: output of a scanner that may have read a tool title is counts and
// severities for an agent token, and unchanged for an administrator.
func TestScanDoors_ScopedCallerGetsNoUnmarkedText(t *testing.T) {
	const marker = "UNREVIEWED"
	store, err := storage.NewManager(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	defer store.Close()
	dir := t.TempDir()
	svc := scanner.NewService(store, scanner.NewRegistry(dir, zap.NewNop()), scanner.NewDockerRunner(zap.NewNop()), dir, zap.NewNop())
	svc.SetDeepScan(true, nil)
	start := time.Now().Add(-time.Hour)
	require.NoError(t, store.SaveScanJob(&scanner.ScanJob{
		ID: "j1", ServerName: "alpha", Status: scanner.ScanJobStatusCompleted, ScanPass: scanner.ScanPassSecurityScan, StartedAt: start, CompletedAt: start.Add(time.Minute),
		ScanContext: &scanner.ScanContext{SourceMethod: "working_dir", SourcePath: "/x/" + marker, ScannedFiles: []string{marker + ".py", "b.py"}, TotalFiles: 2},
		ScannerStatuses: []scanner.ScannerJobStatus{
			{ScannerID: "tpa-descriptions", Status: scanner.ScanJobStatusCompleted, Stdout: "baseline log", InputTitleFree: true},
			{ScannerID: "nova", Status: scanner.ScanJobStatusFailed, Error: marker, Stdout: marker, Stderr: marker},
		},
	}))
	require.NoError(t, store.SaveScanReport(&scanner.ScanReport{ID: "r1", JobID: "j1", ServerName: "alpha", ScannerID: "tpa-descriptions", InputTitleFree: true,
		Findings: []scanner.ScanFinding{{RuleID: "phrase.injection", Location: "tool:x", Severity: "high", ThreatLevel: "warning", Tier: "soft", Title: "baseline finding", Scanner: "tpa-descriptions"}}}))
	require.NoError(t, store.SaveScanReport(&scanner.ScanReport{ID: "r2", JobID: "j1", ServerName: "alpha", ScannerID: "nova", SarifRaw: json.RawMessage(`{"x":"` + marker + `"}`),
		Findings: []scanner.ScanFinding{{RuleID: marker, Location: marker + ".py:1", Severity: "high", Title: marker, Scanner: "nova"}}}))

	ctrl := &scopeController{cfg: scopeFixtureConfig(false), servers: scopeFixtureServers(), withManagement: true}
	srv, token := scopedAgentServer(t, ctrl, []string{"alpha"})
	srv.SetSecurityController(svc)

	for path, keeps := range map[string]string{
		"/api/v1/servers/alpha/scan/status":                    "baseline log",
		"/api/v1/servers/alpha/scan/report":                    "baseline finding",
		"/api/v1/servers/alpha/scan/report?include_sarif=true": "baseline finding",
		"/api/v1/security/scans/j1/report?include_sarif=true":  "baseline finding",
		"/api/v1/servers/alpha/scan/files":                     `"total_files":2`,
	} {
		t.Run(path, func(t *testing.T) {
			admin := scopeGet(t, srv, path, scopeAdminAPIKey)
			require.Equal(t, http.StatusOK, admin.Code)
			assert.Contains(t, admin.Body.String(), marker, "an administrator reads it as written")

			agent := scopeGet(t, srv, path, token)
			require.Equal(t, http.StatusOK, agent.Code)
			assert.NotContains(t, agent.Body.String(), marker)
			assert.Contains(t, agent.Body.String(), keeps)
		})
	}
}

func TestScanOutcome_ScopedCaller(t *testing.T) {
	const marker = "UNREVIEWED"
	srv := &Server{}
	scoped := agentCtxFor("scoped-ci", "p")
	for name, tc := range map[string]struct {
		marked  interface{}
		visible bool
	}{"legacy": {nil, false}, "unmarked": {false, false}, "marked": {true, true}} {
		t.Run(name, func(t *testing.T) {
			payload := map[string]interface{}{"server_name": "alpha", "status": "completed", "error": "stderr " + marker,
				"findings_summary": map[string]int{"high": 1, "sev-key": 2}}
			meta := map[string]interface{}{"findings_summary": map[string]interface{}{"high": float64(1), "sev-key": float64(2)}}
			if tc.marked != nil {
				payload["input_title_free"], meta["input_title_free"] = tc.marked, tc.marked
			}
			evt := internalRuntime.Event{Type: internalRuntime.EventTypeSecurityScanSettled, Payload: payload}
			row := &storage.ActivityRecord{Type: storage.ActivityTypeSecurityScan, ServerName: "alpha", ErrorMessage: "stderr " + marker, Metadata: meta}
			render := func(ctx context.Context) []string {
				event, err := json.Marshal(srv.renderEventPayloadForCaller(ctx, evt))
				require.NoError(t, err)
				record := storageToContractActivity(row)
				redactForeignIdentity(ctx, row, &record)
				read, err := json.Marshal(record)
				require.NoError(t, err)
				export := storageToContractActivityForExport(row, true)
				redactForeignIdentity(ctx, row, &export)
				exported, err := json.Marshal(export)
				require.NoError(t, err)
				return []string{string(event), string(read), string(exported)}
			}
			for _, got := range render(scoped) {
				assert.NotContains(t, got, "sev-key")
				if tc.visible {
					assert.Contains(t, got, marker)
				} else {
					assert.NotContains(t, got, marker)
					assert.Contains(t, got, scanner.WithheldScannerError)
				}
			}
			for _, got := range render(context.Background())[:2] {
				assert.Contains(t, got, marker)
				assert.Contains(t, got, "sev-key")
			}
			projected, err := json.Marshal(srv.ActivityProjector()(row))
			require.NoError(t, err)
			assert.Equal(t, tc.visible, strings.Contains(string(projected), marker), "the server edition's user door")
		})
	}
}

func TestServerRows_ScopedCallerGetsNoScannerErrorText(t *testing.T) {
	const marker = "UNREVIEWED"
	row := contracts.Server{Name: "alpha", SecurityScan: &contracts.SecurityScanSummary{Status: "clean",
		DeepScan: &contracts.DeepScanDescriptor{Enabled: true, ScannersFailed: []contracts.DeepScanScannerFailure{{ID: "nova", Reason: marker}}}}}
	srv := &Server{controller: &scopeController{cfg: scopeFixtureConfig(false), servers: scopeFixtureServers()}}
	evt := internalRuntime.Event{Type: internalRuntime.EventTypeServersChanged, Payload: map[string]interface{}{"servers": []contracts.Server{row}}}
	for name, got := range map[string]interface{}{
		"list":  visibleServers(agentCtxFor("a", "p"), []contracts.Server{row}),
		"event": srv.renderEventPayloadForCaller(agentCtxFor("a", "p"), evt),
	} {
		raw, err := json.Marshal(got)
		require.NoError(t, err)
		assert.NotContains(t, string(raw), marker, name)
		assert.Contains(t, string(raw), scanner.WithheldScannerError, name)
	}
	assert.Equal(t, marker, row.SecurityScan.DeepScan.ScannersFailed[0].Reason, "the shared summary is not modified")
}
