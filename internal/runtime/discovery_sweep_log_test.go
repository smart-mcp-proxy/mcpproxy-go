package runtime

import (
	"context"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/server"
	servertest "github.com/mark3labs/mcp-go/server/servertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

func TestPeriodicDiscoveryEmptyInventoryWarnsThenNoDueDebug(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")

	upstream := server.NewMCPServer("empty", "0.0.1", server.WithToolCapabilities(true))
	httpSrv := servertest.NewTestStreamableHTTPServer(upstream)
	t.Cleanup(func() { closeHTTPFixture(httpSrv) })

	core, logs := observer.New(zapcore.DebugLevel)
	serverCfg := &config.ServerConfig{Name: "a", URL: httpSrv.URL, Protocol: "streamable-http", Enabled: true}
	rt, err := New(&config.Config{
		DataDir: t.TempDir(), Listen: "127.0.0.1:0",
		Servers: []*config.ServerConfig{serverCfg},
	}, "", zap.New(core))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	require.NoError(t, rt.UpstreamManager().AddServerConfig("a", serverCfg))
	require.NoError(t, rt.UpstreamManager().ConnectAll(context.Background()))
	require.Eventually(t, func() bool {
		client, ok := rt.UpstreamManager().GetClient("a")
		return ok && client.IsConnected()
	}, 10*time.Second, 50*time.Millisecond)

	ctx := context.Background()

	require.NoError(t, rt.discoverAndIndexTools(ctx, true))
	start := logs.FilterMessage("Discovering and indexing tools...").All()
	require.Len(t, start, 1)
	assert.Equal(t, zapcore.InfoLevel, start[0].Level)

	first := logs.FilterMessage("No tools discovered from upstream servers").All()
	require.Len(t, first, 1)
	assert.Equal(t, zapcore.WarnLevel, first[0].Level)
	assert.Equal(t, "empty_inventory", first[0].ContextMap()["outcome"])
	assert.Empty(t, logs.FilterLevelExact(zapcore.DebugLevel).FilterMessage("No tools discovered from upstream servers").All())

	logs.TakeAll()

	require.NoError(t, rt.discoverAndIndexTools(ctx, true))
	secondStart := logs.FilterMessage("Discovering and indexing tools...").All()
	require.Len(t, secondStart, 1)
	assert.Equal(t, zapcore.InfoLevel, secondStart[0].Level)

	second := logs.FilterMessage("No tools discovered from upstream servers").All()
	require.Len(t, second, 1)
	assert.Equal(t, zapcore.DebugLevel, second[0].Level)
	fields := second[0].ContextMap()
	assert.Equal(t, "discovery_sweep", fields["event"])
	assert.Equal(t, "discovery", fields["category"])
	assert.Equal(t, "healthy_no_due", fields["outcome"])
	assert.EqualValues(t, 1, fields["skipped_not_due"])
	assert.Empty(t, logs.FilterLevelExact(zapcore.WarnLevel).FilterMessage("No tools discovered from upstream servers").All())
}

func TestPeriodicDiscoveryNoEligibleServerWarns(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	rt, err := New(&config.Config{
		DataDir: t.TempDir(), Listen: "127.0.0.1:0",
	}, "", zap.New(core))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	require.NoError(t, rt.UpstreamManager().AddServerConfig("disabled", &config.ServerConfig{
		Name: "disabled", Protocol: "stdio", Enabled: false,
	}))

	require.NoError(t, rt.discoverAndIndexTools(context.Background(), true))
	entries := logs.FilterMessage("No tools discovered from upstream servers").All()
	require.Len(t, entries, 1)
	assert.Equal(t, zapcore.WarnLevel, entries[0].Level)
	fields := entries[0].ContextMap()
	assert.Equal(t, "discovery_sweep", fields["event"])
	assert.Equal(t, "no_eligible_servers", fields["outcome"])
	assert.Equal(t, "skipped_other", fields["reason"])
	assert.EqualValues(t, 0, fields["eligible_servers"])
	assert.EqualValues(t, 1, fields["skipped_other"])
}
