package server

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
)

// Issue #2604: a scan reads a server, so it never switches a disabled one on.

func newDisabledScanServer(t *testing.T, enabled bool) (*Server, *scanner.Service) {
	t.Helper()
	sc := scanModeServer("srv", true)
	sc.Enabled = enabled
	s, svc := newScanIntegrationServer(t, &fakeLiveToolLister{}, sc)
	require.NoError(t, s.runtime.CommitConfig(s.runtime.Config()))
	// The real provider: the fixture's answers "connected" to every question.
	svc.SetServerInfoProvider(&configServerInfoProvider{cfg: s.runtime.Config(), liveConfig: s.runtime.Config, server: s})
	return s, svc
}

func TestManualScanLeavesADisabledServerOff(t *testing.T) {
	s, svc := newDisabledScanServer(t, false)
	_, err := svc.StartScan(context.Background(), "srv", false, nil, "")
	require.ErrorIs(t, err, scanner.ErrServerDisabled)
	require.ErrorContains(t, err, "enable it first")
	assert.False(t, s.findServerConfig("srv").Enabled)
	assert.Nil(t, svc.GetScanSummary(context.Background(), "srv"), "a refused scan leaves no job")
	if sup := s.runtime.Supervisor(); sup != nil {
		assert.False(t, sup.IsInspectionExempted("srv"), "nothing to connect, so no exemption")
	}
}

// The operator disables the server after the scan decided to connect it.
func TestReconnectLeavesAServerDisabledMeanwhileOff(t *testing.T) {
	s, _ := newDisabledScanServer(t, true)
	_, err := s.runtime.Commit("test", func(tx *runtime.CommitTx) error { return tx.SetEnabled("srv", false) })
	require.NoError(t, err)
	require.ErrorIs(t, s.runtime.ReconnectServerCtx(context.Background(), "srv"), runtime.ErrServerDisabled)
	assert.False(t, s.findServerConfig("srv").Enabled)

	// An explicit restart still enables it.
	require.NoError(t, s.runtime.RestartServer("srv"))
	assert.True(t, s.findServerConfig("srv").Enabled)
}

func TestAdmissionScanWaitsUntilTheServerIsEnabled(t *testing.T) {
	sc := scanModeServer("srv", true)
	sc.Enabled = false
	fake := newFakeSecurityScanner()
	s := newAdmissionTestServer(t, fake, sc)
	s.maybeStartAdmissionScans(context.Background())
	time.Sleep(50 * time.Millisecond)
	require.Empty(t, fake.startScanAttempts(), "nobody asked for this scan, and it would switch the server on")

	_, err := s.runtime.Commit("test", func(tx *runtime.CommitTx) error { return tx.SetEnabled("srv", true) })
	require.NoError(t, err)
	s.maybeStartAdmissionScans(context.Background())
	require.Eventually(t, func() bool { return len(fake.startedScans()) == 1 }, 5*time.Second, 5*time.Millisecond)
}
