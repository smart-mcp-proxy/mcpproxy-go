package core

import (
	"context"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/headerfwd"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logrelay"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
)

// logUpstream is an MCP server whose "work" tool sends two log messages while
// it runs, and that records every logging/setLevel it receives.
func logUpstream(setLevels *[]mcp.LoggingLevel, mu *sync.Mutex) *mcpserver.MCPServer {
	hooks := &mcpserver.Hooks{}
	hooks.AddBeforeSetLevel(func(_ context.Context, _ any, req *mcp.SetLevelRequest) {
		mu.Lock()
		*setLevels = append(*setLevels, req.Params.Level)
		mu.Unlock()
	})
	srv := mcpserver.NewMCPServer("log-up", "1", mcpserver.WithLogging(), mcpserver.WithHooks(hooks))
	srv.AddTool(mcp.NewTool("work"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		_ = srv.SendNotificationToClient(ctx, string(mcp.MethodNotificationMessage), map[string]any{
			"level": "info", "logger": "upstream-own-name", "data": "starting",
		})
		_ = srv.SendNotificationToClient(ctx, string(mcp.MethodNotificationMessage), map[string]any{
			"level": "error", "data": map[string]any{"code": 7},
		})
		time.Sleep(200 * time.Millisecond)
		return mcp.NewToolResultText("done"), nil
	})
	return srv
}

// GH #1968: an upstream's notifications/message during a call reach the
// session that has the call in flight; core never sends logging/setLevel
// upstream; nothing is registered once the call ends.
func TestLogRelay_StreamableHTTPUpstream(t *testing.T) {
	disableOAuthForTest(t)
	var (
		mu     sync.Mutex
		levels []mcp.LoggingLevel
	)
	srv := httptest.NewServer(mcpserver.NewStreamableHTTPServer(logUpstream(&levels, &mu)))
	t.Cleanup(srv.Close)
	cfg := &config.ServerConfig{Name: "log-http", Protocol: "streamable-http", URL: srv.URL, Enabled: true}
	c, err := NewClient("log-http", cfg, zap.NewNop(), nil, nil, nil, secret.NewResolver())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, c.Connect(ctx))
	t.Cleanup(func() { _ = c.Disconnect() })

	type msg struct {
		level mcp.LoggingLevel
		data  string
	}
	got := make(chan msg, 8)
	sink := &logrelay.Sink{Key: "s", Send: func(l mcp.LoggingLevel, d string, _ func() bool) bool { got <- msg{l, d}; return true }}

	// No sink: nothing forwarded (the call still works).
	assert.Equal(t, "done", callText(t, c, context.Background(), "work"))
	assert.Empty(t, got)

	assert.Equal(t, "done", callText(t, c, logrelay.WithSink(context.Background(), sink), "work"))
	assert.Equal(t, 0, c.logs.Len(), "the call is forgotten when it ends")
	var all []msg
	for len(all) < 2 {
		select {
		case m := <-got:
			all = append(all, m)
		case <-time.After(5 * time.Second):
			t.Fatalf("got %d log messages, want 2", len(all))
		}
	}
	assert.ElementsMatch(t, []msg{{mcp.LoggingLevelInfo, "starting"}, {mcp.LoggingLevelError, `{"code":7}`}}, all)

	mu.Lock()
	assert.Empty(t, levels, "a client's level is never pushed to the shared upstream")
	mu.Unlock()

	// A server that forwards client headers may see each caller as a
	// different identity: its log messages are forwarded to nobody.
	c.SetForwardPolicyProvider(func() headerfwd.Policy {
		return headerfwd.Policy{Enabled: true, Allow: []string{"X-Tenant"}}
	})
	assert.Equal(t, "done", callText(t, c, logrelay.WithSink(context.Background(), sink), "work"))
	time.Sleep(100 * time.Millisecond)
	assert.Empty(t, got)
	// A call that really carries a forwarded header stops forwarding on this
	// connection even after the policy is removed again. The policy names the
	// header only for the call's own lookup, so the call alone sets the stop.
	c.SetForwardPolicyProvider(nil)
	c.headersForwarded.Store(false) // the dispatch-time check above set it
	var lookups atomic.Int32
	c.SetForwardPolicyProvider(func() headerfwd.Policy {
		if lookups.Add(1) == 1 {
			return headerfwd.Policy{Enabled: true, Allow: []string{"X-Tenant"}}
		}
		return headerfwd.Policy{Enabled: true}
	})
	assert.Equal(t, "done", callText(t, c, logrelay.WithSink(edgeCtx(t, map[string]string{"X-Tenant": "alice"}, "X-Tenant"), sink), "work"))
	assert.True(t, c.headersForwarded.Load(), "the call carried a forwarded header")
	time.Sleep(100 * time.Millisecond)
	assert.Empty(t, got)
	c.SetForwardPolicyProvider(nil)
	assert.Equal(t, "done", callText(t, c, logrelay.WithSink(context.Background(), sink), "work"))
	time.Sleep(100 * time.Millisecond)
	assert.Empty(t, got)

	// Disconnect forgets the calls in flight.
	end := c.logs.Begin(logrelay.WithSink(context.Background(), sink))
	defer end()
	require.Equal(t, 1, c.logs.Len())
	require.NoError(t, c.Disconnect())
	assert.Equal(t, 0, c.logs.Len())
	assert.True(t, c.headersForwarded.Load(), "kept until the next connection")

	// The next connection forwards again.
	require.NoError(t, c.Connect(ctx))
	assert.False(t, c.headersForwarded.Load())
	assert.Equal(t, "done", callText(t, c, logrelay.WithSink(context.Background(), sink), "work"))
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("no log forwarded after reconnect")
	}
}

// A disconnect forgets every call in flight.
func TestLogRelay_DisconnectClears(t *testing.T) {
	var c Client
	end := c.logs.Begin(logrelay.WithSink(context.Background(), &logrelay.Sink{Key: "s", Send: func(mcp.LoggingLevel, string, func() bool) bool {
		t.Error("forwarded after disconnect")
		return true
	}}))
	defer end()
	require.Equal(t, 1, c.logs.Len())
	c.clearCallRelays()
	assert.Equal(t, 0, c.logs.Len())
	assert.Equal(t, 0, c.logs.Dispatch(mcp.JSONRPCNotification{Notification: mcp.Notification{
		Method: string(mcp.MethodNotificationMessage),
		Params: mcp.NotificationParams{AdditionalFields: map[string]any{"level": "error", "data": "x"}},
	}}))
}

func logMessage(data string) mcp.JSONRPCNotification {
	return mcp.JSONRPCNotification{Notification: mcp.Notification{
		Method: string(mcp.MethodNotificationMessage),
		Params: mcp.NotificationParams{AdditionalFields: map[string]any{"level": "error", "data": data}},
	}}
}

// A log message on the standalone GET stream reaches the calling session (the
// coalescing queue would drop it).
func TestLogRelay_GETStreamPath(t *testing.T) {
	var c Client
	cl := new(client.Client) // the current connection
	c.logConn.Store(cl)
	got := make(chan string, 4)
	end := c.logs.Begin(logrelay.WithSink(context.Background(), &logrelay.Sink{Key: "s", Send: func(_ mcp.LoggingLevel, d string, _ func() bool) bool {
		got <- d
		return true
	}}))
	defer end()
	q := newNotificationQueue()
	c.onStreamNotification(cl, q, logMessage("on GET"))
	select {
	case d := <-got:
		assert.Equal(t, "on GET", d)
	case <-time.After(time.Second):
		t.Fatal("a log message on the GET stream was not forwarded")
	}
}

// Forwarding stops at once when the header policy starts naming headers
// while a call is in flight, and stays off for the rest of the connection.
func TestLogRelay_HeaderForwardingStopsForwarding(t *testing.T) {
	var c Client
	cl := new(client.Client) // the current connection
	c.logConn.Store(cl)
	got := make(chan string, 4)
	end := c.logs.Begin(logrelay.WithSink(context.Background(), &logrelay.Sink{Key: "s", Send: func(_ mcp.LoggingLevel, d string, _ func() bool) bool {
		got <- d
		return true
	}}))
	defer end()

	c.SetForwardPolicyProvider(func() headerfwd.Policy { return headerfwd.Policy{Enabled: true, Allow: []string{"X-Tenant"}} })
	c.dispatchLog(cl, logMessage("policy on"))
	c.onStreamNotification(cl, newNotificationQueue(), logMessage("policy on, GET"))
	c.SetForwardPolicyProvider(nil)

	c.dispatchLog(cl, logMessage("policy off again, same connection"))
	assert.Empty(t, got, "a message queued for a header-forwarding call may still arrive late")

	// A disconnect does not reset it: until the old transport is closed a
	// late message may still arrive. Only the next connection does (Connect).
	c.clearCallRelays()
	end2 := c.logs.Begin(logrelay.WithSink(context.Background(), &logrelay.Sink{Key: "s", Send: func(_ mcp.LoggingLevel, d string, _ func() bool) bool {
		got <- d
		return true
	}}))
	defer end2()
	c.dispatchLog(cl, logMessage("still the old connection"))
	assert.Empty(t, got)
}

// A message from a connection that is not the current one (an old
// connection's callback that resumes after a reconnect) is dropped, and a
// teardown stops forwarding before anything else.
func TestLogRelay_OnlyTheCurrentConnection(t *testing.T) {
	var c Client
	old, cur := new(client.Client), new(client.Client)
	c.logConn.Store(cur)
	got := make(chan string, 4)
	end := c.logs.Begin(logrelay.WithSink(context.Background(), &logrelay.Sink{Key: "s", Send: func(_ mcp.LoggingLevel, d string, _ func() bool) bool {
		got <- d
		return true
	}}))
	defer end()
	c.dispatchLog(old, logMessage("from the old connection"))
	c.onStreamNotification(old, newNotificationQueue(), logMessage("old GET"))
	c.dispatchLog(nil, logMessage("no connection"))
	assert.Empty(t, got)
	c.dispatchLog(cur, logMessage("current"))
	assert.Equal(t, "current", <-got)

	c.clearCallRelays() // teardown starts
	assert.Nil(t, c.logConn.Load())
	c.dispatchLog(cur, logMessage("during teardown"))
	assert.Empty(t, got)
}
