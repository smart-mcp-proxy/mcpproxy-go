package httpapi

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// A dry run's page lists the files of that dry run. By server name alone the
// door answers for the latest real scan.
func TestScanFiles_ByJobID(t *testing.T) {
	store, err := storage.NewManager(t.TempDir(), zap.NewNop().Sugar())
	require.NoError(t, err)
	defer store.Close()
	dir := t.TempDir()
	svc := scanner.NewService(store, scanner.NewRegistry(dir, zap.NewNop()), scanner.NewDockerRunner(zap.NewNop()), dir, zap.NewNop())
	start := time.Now().Add(-time.Hour)
	seed := func(id, server, file string, at time.Time, dryRun bool) {
		require.NoError(t, store.SaveScanJob(&scanner.ScanJob{
			ID: id, ServerName: server, Status: scanner.ScanJobStatusCompleted, ScanPass: scanner.ScanPassSecurityScan,
			StartedAt: at, CompletedAt: at.Add(time.Second), DryRun: dryRun,
			ScanContext: &scanner.ScanContext{SourceMethod: "working_dir", ScannedFiles: []string{file}, TotalFiles: 1},
		}))
		require.NoError(t, store.SaveScanReport(&scanner.ScanReport{ID: "r-" + id, JobID: id, ServerName: server, ScannerID: "nova",
			Findings: []scanner.ScanFinding{{RuleID: "x", Location: file + ":1", Severity: "high", Title: "in " + file, Scanner: "nova"}}}))
	}
	seed("dry/1", "alpha", "dry.py", start, true)
	seed("real", "alpha", "real.py", start.Add(time.Minute), false)
	seed("other", "beta", "beta.py", start, false)

	ctrl := &scopeController{cfg: scopeFixtureConfig(false), servers: scopeFixtureServers(), withManagement: true}
	srv, token := scopedAgentServer(t, ctrl, []string{"alpha"})
	srv.SetSecurityController(svc)

	byName := scopeGet(t, srv, "/api/v1/servers/alpha/scan/files", scopeAdminAPIKey)
	require.Equal(t, http.StatusOK, byName.Code)
	assert.Contains(t, byName.Body.String(), "real.py")
	assert.NotContains(t, byName.Body.String(), "dry.py")

	byJob := scopeGet(t, srv, "/api/v1/servers/alpha/scan/files?job_id=dry%2F1", scopeAdminAPIKey)
	require.Equal(t, http.StatusOK, byJob.Code)
	assert.Contains(t, byJob.Body.String(), `"path":"dry.py","suspicious":true,"findings":["in dry.py"]`)
	assert.NotContains(t, byJob.Body.String(), "real.py")

	agent := scopeGet(t, srv, "/api/v1/servers/alpha/scan/files?job_id=dry%2F1", token)
	require.Equal(t, http.StatusOK, agent.Code)
	assert.Contains(t, agent.Body.String(), `"files_withheld":true`)
	assert.Contains(t, agent.Body.String(), `"total_files":1`)
	assert.NotContains(t, agent.Body.String(), "dry.py")

	// Another server's scan and an unknown one answer alike.
	for _, id := range []string{"other", "missing"} {
		for _, key := range []string{scopeAdminAPIKey, token} {
			got := scopeGet(t, srv, "/api/v1/servers/alpha/scan/files?job_id="+id, key)
			assert.Equal(t, http.StatusNotFound, got.Code, id)
			assert.Contains(t, got.Body.String(), "scan not found: "+id)
			assert.NotContains(t, got.Body.String(), "beta")
		}
	}
}
