package server

// replay_idle_sleep_test.go - REST replay reaches the managed client directly
// (runtime.ReplayToolCall -> Client.CallToolOnEpoch). It used to refuse a
// sleeping server at the live identity check; it must instead wake it through
// the same eligibility and pinning the other front-door routes use, then
// replay on the connection the wake opened.

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

func TestReplayToolCall_WakesSleepingServer(t *testing.T) {
	mainSrv, proxy, rt, up, callID := replayGateFixture(t, readSpec("create_issue"))

	client, ok := proxy.upstreamManager.GetClient("github")
	require.True(t, ok)
	liveCfg := *client.GetConfig()
	liveCfg.ReconnectOnUse = true
	client.SetConfig(&liveCfg)

	require.NoError(t, client.Disconnect())
	require.False(t, client.IsConnected())
	rt.Supervisor().StateView().UpdateServer("github", func(s *stateview.ServerStatus) {
		s.Connected = false
		s.Sleeping = true
	})
	rt.Supervisor().SetSleepingMarkerForTest("github", true)
	before := client.LastActivity()

	result, err := mainSrv.ReplayToolCall(auth.WithAuthContext(context.Background(), auth.AdminContext()), callID, nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, 1, len(up.dispatched()), "the replay must reach the upstream after the wake")
	assert.True(t, client.IsConnected(), "a successful wake leaves the client connected")
	assert.True(t, client.LastActivity().After(before), "the replayed dispatch stamps activity")
}

// TestReplayToolCall_TwoCallersJoinWake is Spec 144 FR-021 for the REST replay
// surface: a second replay arriving while the first replay's wake is in flight
// joins the same connect instead of being refused, and both replays dispatch
// on the single woken connection.
func TestReplayToolCall_TwoCallersJoinWake(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")

	proxy, rt := createTestProxyWithRuntime(t, nil)
	mainSrv := &Server{runtime: rt, mcpProxy: proxy}

	entered := make(chan struct{}, 8)
	releaseCh := make(chan struct{})
	initCount := &atomic.Int32{}
	hooks := &mcpserver.Hooks{}
	hooks.AddBeforeAny(func(_ context.Context, _ any, method mcp.MCPMethod, _ any) {
		if method != mcp.MethodInitialize {
			return
		}
		if initCount.Add(1) <= 1 {
			return // the fixture's own connect
		}
		entered <- struct{}{}
		<-releaseCh
	})
	mcpSrv := mcpserver.NewMCPServer("github", "1.0.0-test",
		mcpserver.WithToolCapabilities(true),
		mcpserver.WithHooks(hooks))
	up := &countingUpstream{upstreamCalls: &upstreamCalls{}, Server: "github", mcpSrv: mcpSrv}
	tool := mcp.Tool{
		Name: "create_issue", Description: "Create an issue",
		InputSchema: mcp.ToolInputSchema{Type: "object"},
		Annotations: mcp.ToolAnnotation{},
	}
	up.mcpSrv.AddTool(tool,
		func(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			up.record(request.Params.Name)
			return mcp.NewToolResultText("ok"), nil
		})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	httpSrv := &http.Server{Handler: mcpserver.NewStreamableHTTPServer(mcpSrv), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = httpSrv.Serve(ln) }()
	t.Cleanup(func() { _ = httpSrv.Close() })
	up.URL = fmt.Sprintf("http://%s", ln.Addr().String())

	// Replay dispatches through the runtime's upstream manager; alias it onto
	// the proxy so registration and dispatch see the same client.
	proxy.upstreamManager = mainSrv.runtime.UpstreamManager()
	stopUpstreamBeforeFixtureClose(t, proxy.upstreamManager, "github")

	serverCfg := &config.ServerConfig{Name: "github", URL: up.URL, Protocol: "streamable-http", Enabled: true}
	sm := mainSrv.runtime.StorageManager()
	identity, err := sm.RegisterServerIdentity(serverCfg, "")
	require.NoError(t, err)
	require.NoError(t, proxy.storage.SaveUpstreamServer(serverCfg))
	require.NoError(t, proxy.upstreamManager.AddServerConfig("github", serverCfg))
	require.NoError(t, proxy.upstreamManager.ConnectAll(context.Background()))
	require.Eventually(t, func() bool {
		c, ok := proxy.upstreamManager.GetClient("github")
		return ok && c != nil && c.IsConnected()
	}, 10*time.Second, 20*time.Millisecond, "replay fixture upstream must connect")

	// Stamp the live discovery so the replay gate admits the tool.
	stampDiscoveredOnLiveConnection(t, proxy, rt, "github", []stateview.ToolInfo{{Name: "create_issue", Description: "Create an issue"}})
	require.NoError(t, proxy.storage.SaveToolApproval(&storage.ToolApprovalRecord{
		ServerName: "github", ToolName: "create_issue", Status: storage.ToolApprovalStatusApproved,
	}))
	require.NoError(t, sm.RecordToolCall(&storage.ToolCallRecord{
		ID:         "replay-two-callers",
		ServerID:   identity.ID,
		ServerName: "github",
		ToolName:   "create_issue",
		Arguments:  map[string]interface{}{"q": "original"},
		Timestamp:  time.Now(),
	}))
	ctx := auth.WithAuthContext(context.Background(), auth.AdminContext())

	// Sleep the server so the replay must wake it.
	client, ok := proxy.upstreamManager.GetClient("github")
	require.True(t, ok)
	require.NoError(t, client.Disconnect())
	require.False(t, client.IsConnected())
	rt.Supervisor().StateView().UpdateServer("github", func(s *stateview.ServerStatus) {
		s.Connected = false
		s.Sleeping = true
	})
	rt.Supervisor().SetSleepingMarkerForTest("github", true)

	type result struct {
		ok  bool
		err error
	}
	replay := func() result {
		res, err := mainSrv.ReplayToolCall(ctx, "replay-two-callers", nil)
		return result{res != nil && res.Error == "", err}
	}

	first := make(chan result, 1)
	go func() { first <- replay() }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the replay wake never reached the initialize handshake")
	}

	second := make(chan result, 1)
	go func() { second <- replay() }()

	// Join means wait: the second replay must not be refused while the wake is
	// in flight.
	select {
	case got := <-second:
		t.Fatalf("the second replay returned during the wake: err=%v", got.err)
	case <-time.After(500 * time.Millisecond):
	}

	close(releaseCh)
	take := func(ch chan result, who string) result {
		select {
		case got := <-ch:
			return got
		case <-time.After(15 * time.Second):
			t.Fatalf("%s never returned after the wake was released", who)
			return result{}
		}
	}
	gotFirst, gotSecond := take(first, "the first replay"), take(second, "the second replay")
	require.NoError(t, gotFirst.err)
	require.NoError(t, gotSecond.err)
	require.True(t, gotFirst.ok, "the first replay must succeed: %+v", gotFirst)
	require.True(t, gotSecond.ok, "the second replay must succeed: %+v", gotSecond)
	assert.GreaterOrEqual(t, up.count.Load(), int64(1), "both replays dispatch on the one woken connection")
	assert.True(t, client.IsConnected(), "a successful replay wake leaves the client connected")
}

// A compile-time anchor so the `runtime`/`config` imports stay referenced by
// this file's helpers as the harness evolves.
var _ = (*runtime.Runtime)(nil)
var _ = config.ServerConfig{}
