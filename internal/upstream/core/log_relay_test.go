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
	first := c.logs.Load()
	require.NotNil(t, first)
	assert.Equal(t, 0, first.reg.Len(), "the call is forgotten when it ends")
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
	c.SetForwardPolicyProvider(nil)

	// A reconnect gives the connection a fresh state, so the stop the
	// dispatch-time check just set is gone.
	require.NoError(t, c.Disconnect())
	assert.Nil(t, c.logs.Load(), "teardown ends the connection's log state")
	require.NoError(t, c.Connect(ctx))
	second := c.logs.Load()
	require.NotNil(t, second)
	assert.NotSame(t, first, second)
	assert.False(t, second.headersForwarded.Load())
	assert.Equal(t, "done", callText(t, c, logrelay.WithSink(context.Background(), sink), "work"))
	for i := 0; i < 2; i++ {
		select {
		case <-got:
		case <-time.After(5 * time.Second):
			t.Fatal("no log forwarded after reconnect")
		}
	}

	// A call that really carries a forwarded header stops forwarding on its
	// connection even after the policy is removed again. The policy names the
	// header only for the call's own lookup, so the call alone sets the stop.
	var lookups atomic.Int32
	c.SetForwardPolicyProvider(func() headerfwd.Policy {
		if lookups.Add(1) == 1 {
			return headerfwd.Policy{Enabled: true, Allow: []string{"X-Tenant"}}
		}
		return headerfwd.Policy{Enabled: true}
	})
	assert.Equal(t, "done", callText(t, c, logrelay.WithSink(edgeCtx(t, map[string]string{"X-Tenant": "alice"}, "X-Tenant"), sink), "work"))
	assert.True(t, second.headersForwarded.Load(), "the call carried a forwarded header")
	c.SetForwardPolicyProvider(nil)
	assert.Equal(t, "done", callText(t, c, logrelay.WithSink(context.Background(), sink), "work"))
	time.Sleep(100 * time.Millisecond)
	assert.Empty(t, got)

	// Disconnect forgets the calls in flight.
	end := second.reg.Begin(logrelay.WithSink(context.Background(), sink))
	defer end()
	require.Equal(t, 1, second.reg.Len())
	require.NoError(t, c.Disconnect())
	assert.Equal(t, 0, second.reg.Len())
}

func logMessage(data string) mcp.JSONRPCNotification {
	return mcp.JSONRPCNotification{Notification: mcp.Notification{
		Method: string(mcp.MethodNotificationMessage),
		Params: mcp.NotificationParams{AdditionalFields: map[string]any{"level": "error", "data": data}},
	}}
}

// recordingSink sends each message's data to got.
func recordingSink(got chan string) *logrelay.Sink {
	return &logrelay.Sink{Key: "s", Send: func(_ mcp.LoggingLevel, d string, _ func() bool) bool {
		got <- d
		return true
	}}
}

// connected gives c a current connection and returns its mcp-go client.
func connected(c *Client) *client.Client {
	cl := new(client.Client)
	c.beginConnLogs(cl)
	return cl
}

// A disconnect forgets every call in flight.
func TestLogRelay_DisconnectClears(t *testing.T) {
	var c Client
	cl := connected(&c)
	st := c.logsOf(cl)
	end := st.reg.Begin(logrelay.WithSink(context.Background(), &logrelay.Sink{Key: "s", Send: func(mcp.LoggingLevel, string, func() bool) bool {
		t.Error("forwarded after disconnect")
		return true
	}}))
	defer end()
	require.Equal(t, 1, st.reg.Len())
	c.clearCallRelays()
	assert.Equal(t, 0, st.reg.Len())
	c.dispatchLog(cl, logMessage("x"))
	assert.Equal(t, 0, st.reg.Dispatch(logMessage("x")))
}

// A log message on the standalone GET stream reaches the calling session (the
// coalescing queue would drop it).
func TestLogRelay_GETStreamPath(t *testing.T) {
	var c Client
	cl := connected(&c)
	got := make(chan string, 4)
	end := c.logsOf(cl).reg.Begin(logrelay.WithSink(context.Background(), recordingSink(got)))
	defer end()
	c.onStreamNotification(cl, newNotificationQueue(), logMessage("on GET"))
	select {
	case d := <-got:
		assert.Equal(t, "on GET", d)
	case <-time.After(time.Second):
		t.Fatal("a log message on the GET stream was not forwarded")
	}
}

// A message on the GET stream and one on a call's response stream spend one
// budget: the connection's.
func TestLogRelay_GETAndPOSTShareOneBudget(t *testing.T) {
	var c Client
	cl := connected(&c)
	got := make(chan string, logrelay.Burst+4)
	end := c.logsOf(cl).reg.Begin(logrelay.WithSink(context.Background(), recordingSink(got)))
	defer end()
	for i := 0; i < logrelay.Burst; i++ {
		c.dispatchLog(cl, logMessage("post"))
	}
	require.Len(t, got, logrelay.Burst)
	c.onStreamNotification(cl, newNotificationQueue(), logMessage("on GET"))
	time.Sleep(50 * time.Millisecond)
	assert.Len(t, got, logrelay.Burst, "the GET message found the burst spent")
}

// Forwarding stops at once when the header policy starts naming headers
// while a call is in flight, and stays off for the rest of the connection,
// a disconnect included; only the next connection starts afresh.
func TestLogRelay_HeaderForwardingStopsForwarding(t *testing.T) {
	var c Client
	cl := connected(&c)
	got := make(chan string, 4)
	end := c.logsOf(cl).reg.Begin(logrelay.WithSink(context.Background(), recordingSink(got)))
	defer end()

	c.SetForwardPolicyProvider(func() headerfwd.Policy { return headerfwd.Policy{Enabled: true, Allow: []string{"X-Tenant"}} })
	c.dispatchLog(cl, logMessage("policy on"))
	c.onStreamNotification(cl, newNotificationQueue(), logMessage("policy on, GET"))
	c.SetForwardPolicyProvider(nil)
	c.dispatchLog(cl, logMessage("policy off again, same connection"))
	assert.Empty(t, got, "a message queued for a header-forwarding call may still arrive late")

	cl2 := connected(&c)
	end2 := c.logsOf(cl2).reg.Begin(logrelay.WithSink(context.Background(), recordingSink(got)))
	defer end2()
	c.dispatchLog(cl2, logMessage("next connection"))
	assert.Equal(t, "next connection", <-got)
}

// Each connection has its own state: a message from an old connection's
// callback that resumes after a reconnect, or an old call that registers
// late, only ever meets the old connection's cleared registry.
func TestLogRelay_NothingCrossesAReconnect(t *testing.T) {
	var c Client
	old := connected(&c)
	oldLogs := c.logsOf(old) // a callback or call of the old connection holds this
	cur := connected(&c)
	require.Nil(t, c.logsOf(old), "the old connection is no longer current")
	assert.Equal(t, 0, oldLogs.reg.Len())

	got := make(chan string, 4)
	end := c.logsOf(cur).reg.Begin(logrelay.WithSink(context.Background(), recordingSink(got)))
	defer end()
	// An old call that registers late, and an old callback that already
	// held the old state and dispatches late, both find a dead registry.
	lateEnd := oldLogs.reg.Begin(logrelay.WithSink(context.Background(), recordingSink(got)))
	defer lateEnd()
	assert.Equal(t, 0, oldLogs.reg.Len(), "nothing registers after the connection went away")
	assert.Equal(t, 0, oldLogs.reg.Dispatch(logMessage("held the old state")))

	c.dispatchLog(old, logMessage("from the old connection"))
	c.onStreamNotification(old, newNotificationQueue(), logMessage("old GET"))
	c.dispatchLog(nil, logMessage("no connection"))
	assert.Empty(t, got)
	c.dispatchLog(cur, logMessage("current"))
	assert.Equal(t, "current", <-got)
	assert.Empty(t, got, "the late registration on the old connection got nothing")

	c.clearCallRelays() // teardown starts
	assert.Nil(t, c.logs.Load())
	c.dispatchLog(cur, logMessage("during teardown"))
	assert.Empty(t, got)
}

// A new connection gets a full rate budget, however much the old one spent,
// and a policy that starts naming headers during a dispatch stops it.
func TestLogRelay_FreshBudgetAndGatePerConnection(t *testing.T) {
	var c Client
	old := connected(&c)
	got := make(chan string, 2*logrelay.Burst+4)
	end := c.logsOf(old).reg.Begin(logrelay.WithSink(context.Background(), recordingSink(got)))
	defer end()
	for i := 0; i < 3*logrelay.Burst; i++ {
		c.dispatchLog(old, logMessage("old"))
	}
	require.Len(t, got, logrelay.Burst, "the old connection spent its burst")
	for len(got) > 0 {
		<-got
	}

	cur := connected(&c)
	end2 := c.logsOf(cur).reg.Begin(logrelay.WithSink(context.Background(), recordingSink(got)))
	defer end2()
	for i := 0; i < logrelay.Burst; i++ {
		c.dispatchLog(cur, logMessage("new"))
	}
	assert.Len(t, got, logrelay.Burst, "a full burst on the new connection")
	for len(got) > 0 {
		<-got
	}

	// The gate: the first receiver's send turns the header policy on.
	third := connected(&c)
	st := c.logsOf(third)
	endA := st.reg.Begin(logrelay.WithSink(context.Background(), &logrelay.Sink{Key: "a", Send: func(_ mcp.LoggingLevel, _ string, live func() bool) bool {
		c.SetForwardPolicyProvider(func() headerfwd.Policy { return headerfwd.Policy{Enabled: true, Allow: []string{"X-Tenant"}} })
		return live()
	}}))
	defer endA()
	endB := st.reg.Begin(logrelay.WithSink(context.Background(), recordingSink(got)))
	defer endB()
	c.dispatchLog(third, logMessage("x"))
	assert.Empty(t, got, "the second session gets nothing once the policy names headers")
	assert.True(t, st.headersForwarded.Load())
}

// The callback a connection registered keeps that connection: one that runs
// late, after a reconnect, never reaches the calls on its replacement.
func TestLogRelay_CallbackKeepsItsConnection(t *testing.T) {
	var c Client
	old := connected(&c)
	oldHandler := c.notificationHandler(old)
	cur := connected(&c)
	got := make(chan string, 4)
	end := c.logsOf(cur).reg.Begin(logrelay.WithSink(context.Background(), recordingSink(got)))
	defer end()
	oldHandler(logMessage("late, from the old connection"))
	assert.Empty(t, got)
	c.notificationHandler(cur)(logMessage("current"))
	assert.Equal(t, "current", <-got)
}

// Malformed messages arriving from the upstream spend the connection's
// budget like any other.
func TestLogRelay_MalformedMessagesSpendTheBudget(t *testing.T) {
	var c Client
	cl := connected(&c)
	got := make(chan string, logrelay.Burst+4)
	end := c.logsOf(cl).reg.Begin(logrelay.WithSink(context.Background(), recordingSink(got)))
	defer end()
	bad := mcp.JSONRPCNotification{Notification: mcp.Notification{
		Method: string(mcp.MethodNotificationMessage),
		Params: mcp.NotificationParams{AdditionalFields: map[string]any{"level": "bogus", "data": "x"}},
	}}
	for i := 0; i < logrelay.Burst; i++ {
		c.notificationHandler(cl)(bad)
	}
	assert.Empty(t, got, "malformed: not forwarded")
	c.notificationHandler(cl)(logMessage("valid"))
	time.Sleep(20 * time.Millisecond)
	assert.Empty(t, got, "the malformed burst spent the budget")
}
