package server

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

func serverQuarantined(t *testing.T, s *Server, name string) bool {
	t.Helper()
	stored, err := s.runtime.StorageManager().GetUpstreamServer(name)
	require.NoError(t, err)
	return stored.Quarantined
}

func storeCleanDefinition(t *testing.T, s *Server, name string) {
	t.Helper()
	tool := benignTool()
	require.NoError(t, s.runtime.StorageManager().SaveToolApproval(&storage.ToolApprovalRecord{
		ServerName: name, ToolName: tool.Name, Status: storage.ToolApprovalStatusPending,
		CurrentDescription: tool.Description, CurrentSchema: tool.ParamsJSON,
	}))
}

// Spec 137 FR-010 through the real scanner service and the real decision hook:
// a clean dry run admits nothing, the same clean definitions scanned for real
// do.
func TestDryRunScan_NeverAdmitsAServer(t *testing.T) {
	lister := &fakeLiveToolLister{connected: true, tools: []*config.ToolMetadata{benignTool()}}
	s, svc := newScanIntegrationServer(t, lister, scanModeServer("q-srv", true))
	storeCleanDefinition(t, s, "q-srv")
	svc.SetEmitter(s.runtime)
	svc.SetScanDecisionHook(s.handleScanDecision)
	events := s.runtime.SubscribeEvents()
	defer s.runtime.UnsubscribeEvents(events)
	go s.listenForRoutingModeRefresh(events)

	dry, err := svc.StartScan(context.Background(), "q-srv", true, nil, "")
	require.NoError(t, err)
	<-dry.Done()
	stored, err := s.runtime.StorageManager().GetScanJob(dry.ID)
	require.NoError(t, err)
	require.Equal(t, scanner.ScanJobStatusCompleted, stored.Status, "the dry run itself must be clean, or this proves nothing")
	require.Never(t, func() bool { return !serverQuarantined(t, s, "q-srv") }, 3*time.Second, 50*time.Millisecond,
		"a dry run must not unquarantine the server")
	assert.Zero(t, lister.callCount(), "a dry run must not list tools on the upstream")
	assert.False(t, svc.HasApprovalBaseline("q-srv"))

	_, err = svc.StartScan(context.Background(), "q-srv", false, nil, "")
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !serverQuarantined(t, s, "q-srv") }, 20*time.Second, 50*time.Millisecond,
		"a clean real scan still admits the server")
}

// The settle event is for display. A dry run settling after an older clean
// scan must not make that scan admit the server.
func TestScanSettledEvent_DrivesNoDecision(t *testing.T) {
	fake := newFakeSecurityScanner()
	s := newAdmissionTestServer(t, fake, scanModeServer("srv", true))
	fake.mu.Lock()
	fake.summaries["srv"] = &scanner.ScanSummary{Status: "clean"}
	fake.mu.Unlock()

	events := make(chan runtime.Event, 1)
	events <- runtime.Event{Type: runtime.EventTypeSecurityScanSettled, Payload: map[string]any{"server_name": "srv", "status": "completed"}}
	close(events)
	s.listenForRoutingModeRefresh(events)
	assert.Empty(t, fake.approvedServers())

	s.handleScanDecision(&scanner.ScanJob{ID: "dry", ServerName: "srv", Status: scanner.ScanJobStatusCompleted, DryRun: true})
	assert.Empty(t, fake.approvedServers())

	s.handleScanDecision(&scanner.ScanJob{ID: "real", ServerName: "srv", Status: scanner.ScanJobStatusCompleted})
	assert.Equal(t, []string{"srv"}, fake.approvedServers())
}

// A decision stuck on one server must not hold up another server's, and none
// starts once Shutdown began.
func TestScanDecision_IsolatedPerServerAndStopsAtShutdown(t *testing.T) {
	fake := newFakeSecurityScanner()
	s := newAdmissionTestServer(t, fake, scanModeServer("stuck", true), scanModeServer("srv", true))
	fake.mu.Lock()
	fake.summaries["srv"] = &scanner.ScanSummary{Status: "clean"}
	fake.summaries["stuck"] = &scanner.ScanSummary{Status: "clean"}
	fake.mu.Unlock()
	held := &sync.Mutex{}
	held.Lock()
	s.scanDecisionLocks.Store("stuck", held)
	stuckDone := make(chan struct{})
	go func() {
		defer close(stuckDone)
		s.handleScanDecision(&scanner.ScanJob{ServerName: "stuck", Status: scanner.ScanJobStatusCompleted})
	}()

	done := make(chan struct{})
	go func() {
		defer close(done)
		s.handleScanDecision(&scanner.ScanJob{ServerName: "srv", Status: scanner.ScanJobStatusCompleted})
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("another server's decision is blocked")
	}
	assert.Equal(t, []string{"srv"}, fake.approvedServers())
	held.Unlock()
	<-stuckDone

	s.mu.Lock()
	s.shutdown = true
	s.mu.Unlock()
	s.handleScanDecision(&scanner.ScanJob{ServerName: "srv", Status: scanner.ScanJobStatusCompleted})
	assert.Len(t, fake.approvedServers(), 2, "only the two decisions made before shutdown")
}
