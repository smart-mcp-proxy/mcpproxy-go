package upstream

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/server"
	servertest "github.com/mark3labs/mcp-go/server/servertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

func TestDiscoveryReportPeriodicNoDue(t *testing.T) {
	m, logs := newObservedManager(t)
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")

	upstream := server.NewMCPServer("empty", "0.0.1", server.WithToolCapabilities(true))
	httpSrv := servertest.NewTestStreamableHTTPServer(upstream)
	t.Cleanup(httpSrv.Close)

	require.NoError(t, m.AddServerConfig("srv", &config.ServerConfig{
		Name: "srv", Protocol: "streamable-http", URL: httpSrv.URL, Enabled: true,
	}))
	client, ok := m.GetClient("srv")
	require.True(t, ok)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, client.Connect(ctx))
	t.Cleanup(func() { _ = client.Disconnect() })

	_, _, _, report, err := m.DiscoverToolsDetailedCaptured(ctx, true)
	require.NoError(t, err)
	require.Equal(t, 1, report.EligibleServers)
	require.Equal(t, 1, report.DueServers)
	require.Equal(t, 1, report.ListedSuccess)
	require.Equal(t, 1, report.EmptySuccess)
	require.Equal(t, "empty_inventory", report.Outcome())

	logs.TakeAll()

	_, _, _, report, err = m.DiscoverToolsDetailedCaptured(ctx, true)
	require.NoError(t, err)
	require.Equal(t, 1, report.EligibleServers)
	require.Zero(t, report.DueServers)
	require.Equal(t, 1, report.SkippedNotDue)
	require.Equal(t, "healthy_no_due", report.Outcome())

	entries := logs.FilterMessage("Discovered tools from upstream servers").All()
	require.Len(t, entries, 1)
	assert.Equal(t, "debug", entries[0].Level.String())
	assert.Equal(t, "discovery_sweep", entries[0].ContextMap()["event"])
	assert.Equal(t, "discovery", entries[0].ContextMap()["category"])
	assert.Equal(t, "healthy_no_due", entries[0].ContextMap()["outcome"])
	assert.Equal(t, int64(0), entries[0].ContextMap()["connected_servers"])
}

func TestDiscoveryReportSkipsDisabledServer(t *testing.T) {
	m, _ := newObservedManager(t)
	require.NoError(t, m.AddServerConfig("disabled", &config.ServerConfig{
		Name: "disabled", Protocol: "stdio", Enabled: false,
	}))

	_, _, _, report, err := m.DiscoverToolsDetailedCaptured(context.Background(), true)
	require.NoError(t, err)
	assert.Zero(t, report.EligibleServers)
	assert.Equal(t, 1, report.SkippedOther)
	assert.Empty(t, report.Failures)
	assert.Equal(t, DiscoveryOutcomeNoEligibleServers, report.Outcome())
	assert.Equal(t, "skipped_other", report.Reason())
}

func TestDiscoveryReportClassifiesListFailure(t *testing.T) {
	m, logs := newObservedManager(t)
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")

	upstream := server.NewMCPServer("tools", "0.0.1", server.WithToolCapabilities(true))
	httpSrv := servertest.NewTestStreamableHTTPServer(upstream)
	require.NoError(t, m.AddServerConfig("srv", &config.ServerConfig{
		Name: "srv", Protocol: "streamable-http", URL: httpSrv.URL, Enabled: true,
	}))
	client, ok := m.GetClient("srv")
	require.True(t, ok)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, client.Connect(ctx))
	t.Cleanup(func() { _ = client.Disconnect() })
	httpSrv.Close()

	_, _, _, report, err := m.DiscoverToolsDetailedCaptured(ctx, false)
	require.NoError(t, err)
	require.Equal(t, 1, report.FailedList)
	require.Len(t, report.Failures, 1)
	assert.Contains(t, []string{
		"auth_rejected", "transport_unavailable", "timeout", "invalid_response", "unknown",
	}, report.Failures[0].ReasonClass)
	assert.Equal(t, "failed", report.Outcome())

	failureLogs := logs.FilterMessage("Failed to list tools from client").All()
	require.Len(t, failureLogs, 1)
	fields := failureLogs[0].ContextMap()
	assert.Equal(t, "discovery", fields["category"])
	assert.Equal(t, "list_failed", fields["outcome"])
	assert.NotEmpty(t, fields["reason_class"])
}

func TestClassifyDiscoveryListError(t *testing.T) {
	assert.Equal(t, "timeout", classifyDiscoveryListError(context.DeadlineExceeded))
	assert.Equal(t, "auth_rejected", classifyDiscoveryListError(errors.New("HTTP 401 unauthorized")))
	assert.Equal(t, "unknown", classifyDiscoveryListError(nil))
}

func TestDiscoveryReportOutcome(t *testing.T) {
	tests := []struct {
		name    string
		report  DiscoveryReport
		outcome string
		reason  string
	}{
		{
			name: "all eligible servers not due",
			report: DiscoveryReport{
				DueOnly: true, EligibleServers: 2, DueServers: 0, SkippedNotDue: 2,
			},
			outcome: DiscoveryOutcomeHealthyNoDue,
			reason:  "skipped_not_due",
		},
		{
			name: "no eligible servers",
			report: DiscoveryReport{
				DueOnly: true, SkippedOther: 1,
			},
			outcome: DiscoveryOutcomeNoEligibleServers,
			reason:  "skipped_other",
		},
		{
			name: "not due and unavailable servers mixed",
			report: DiscoveryReport{
				DueOnly: true, EligibleServers: 1, SkippedNotDue: 1, SkippedOther: 1,
			},
			outcome: DiscoveryOutcomeSkippedOther,
			reason:  "skipped_other",
		},
		{
			name: "empty inventory",
			report: DiscoveryReport{
				EligibleServers: 1, DueServers: 1, ListedSuccess: 1, EmptySuccess: 1,
			},
			outcome: DiscoveryOutcomeEmptyInventory,
			reason:  "empty_inventory",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.outcome, tt.report.Outcome())
			assert.Equal(t, tt.reason, tt.report.Reason())
		})
	}
}
