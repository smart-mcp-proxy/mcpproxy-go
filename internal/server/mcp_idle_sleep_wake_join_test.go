package server

// mcp_idle_sleep_wake_join_test.go - a second call during a wake joins the one
// wake attempt and gets its result, instead of being refused with "currently
// connecting" while the first caller is inside the handshake (Spec 144
// A4/FR-021).

import (
	"context"
	"encoding/json"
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

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// startJoinableUpstream is startCountingUpstream with a handshake gate: the
// fixture's own first connect passes, every later initialize (the wake) is held
// until release is closed, and handshakeEntered fires when one arrives.
// initializes counts every initialize handshake the upstream served, so a test
// can prove how many process starts (connects) happened.
func startJoinableUpstream(t *testing.T, proxy *MCPProxyServer, rt *runtime.Runtime, server string, tools ...toolSpec) (up *countingUpstream, handshakeEntered <-chan struct{}, release chan<- struct{}, initializes *atomic.Int32) {
	t.Helper()
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")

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

	mcpSrv := mcpserver.NewMCPServer(server, "1.0.0-test",
		mcpserver.WithToolCapabilities(true),
		mcpserver.WithInstructions("upstream instructions of "+server),
		mcpserver.WithHooks(hooks))
	up = &countingUpstream{upstreamCalls: &upstreamCalls{}, Server: server, mcpSrv: mcpSrv}
	for _, tool := range tools {
		up.serve(tool)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	httpSrv := &http.Server{Handler: mcpserver.NewStreamableHTTPServer(mcpSrv), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = httpSrv.Serve(ln) }()
	t.Cleanup(func() { _ = httpSrv.Close() })
	stopUpstreamBeforeFixtureClose(t, proxy.upstreamManager, server)
	up.URL = fmt.Sprintf("http://%s", ln.Addr().String())

	serverCfg := &config.ServerConfig{Name: server, URL: up.URL, Protocol: "streamable-http", Enabled: true}
	require.NoError(t, proxy.storage.SaveUpstreamServer(serverCfg))
	rt.Supervisor().StateView().UpdateServer(server, func(s *stateview.ServerStatus) {
		s.Name = server
		s.Enabled = true
		s.Connected = true
		s.ToolsDiscovered = true
		s.Tools = up.Tools
	})
	for _, tool := range tools {
		require.NoError(t, proxy.storage.SaveToolApproval(&storage.ToolApprovalRecord{
			ServerName: server, ToolName: tool.Name, Status: storage.ToolApprovalStatusApproved,
		}))
	}
	require.NoError(t, proxy.upstreamManager.AddServerConfig(server, serverCfg))
	require.NoError(t, proxy.upstreamManager.ConnectAll(context.Background()))
	require.Eventually(t, func() bool {
		client, ok := proxy.upstreamManager.GetClient(server)
		return ok && client.IsConnected()
	}, 10*time.Second, 50*time.Millisecond, "stub upstream %q must connect", server)
	stampDiscoveredOnLiveConnection(t, proxy, rt, server, up.Tools)
	return up, entered, releaseCh, initCount
}

// TestIdleSleep_SecondCallerJoinsWake holds the wake inside its initialize
// handshake and proves a second call does not take the "currently connecting"
// refusal: it waits for the one wake and dispatches on the connection it opens.
func TestIdleSleep_SecondCallerJoinsWake(t *testing.T) {
	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{
		{Name: "sleepy", Enabled: true},
	})
	proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
	up, handshakeEntered, release, _ := startJoinableUpstream(t, proxy, rt, "sleepy", readSpec("echo"))
	seedWakeContract(t, proxy, "sleepy", "echo", nil)
	sleepTestServer(t, proxy, rt, "sleepy")

	type answer struct {
		text string
		err  error
	}
	first := make(chan answer, 1)
	go func() { text, err := callToolRead(proxy, adminCtx(), "sleepy:echo"); first <- answer{text, err} }()
	select {
	case <-handshakeEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("the wake never reached the initialize handshake")
	}
	require.Eventually(t, func() bool {
		c, ok := proxy.upstreamManager.GetClient("sleepy")
		return ok && c.IsConnecting()
	}, 5*time.Second, 10*time.Millisecond, "fixture: the wake is inside the handshake")

	second := make(chan answer, 1)
	go func() { text, err := callToolRead(proxy, adminCtx(), "sleepy:echo"); second <- answer{text, err} }()

	// Join means wait: no immediate "currently connecting" answer.
	select {
	case got := <-second:
		t.Fatalf("the second caller returned during the wake: text=%q err=%v", got.text, got.err)
	case <-time.After(500 * time.Millisecond):
	}

	close(release)
	take := func(ch chan answer, who string) answer {
		select {
		case got := <-ch:
			return got
		case <-time.After(15 * time.Second):
			t.Fatalf("%s did not return after the wake was released", who)
			return answer{}
		}
	}
	gotFirst, gotSecond := take(first, "the first caller"), take(second, "the second caller")
	require.NoError(t, gotFirst.err)
	require.NoError(t, gotSecond.err)
	assert.NotContains(t, gotSecond.text, "currently connecting")
	assert.NotContains(t, gotSecond.text, "is not connected")
	assert.Equal(t, int64(2), up.count.Load(), "both callers dispatch on the one woken connection")
}

// sandboxCallTool runs one call_tool from inside a script through the real
// code_execution handler and returns the inner envelope. Unlike
// runSandboxCallTool it uses no testing.T helpers, so it is safe in the
// worker goroutines of a concurrency test.
func sandboxCallTool(proxy *MCPProxyServer, ctx context.Context, server, tool string) (sandboxCall, error) {
	request := mcp.CallToolRequest{Params: mcp.CallToolParams{
		Name: "code_execution",
		Arguments: map[string]interface{}{
			"code": fmt.Sprintf(
				`var r = call_tool(%q, %q, {}); ({ ok: r.ok, code: r.error ? r.error.code : null, message: r.error ? r.error.message : null })`,
				server, tool),
			"input":   map[string]interface{}{},
			"options": map[string]interface{}{"timeout_ms": 10000, "max_tool_calls": 0},
		},
	}}
	result, err := proxy.handleCodeExecution(ctx, request)
	if err != nil {
		return sandboxCall{}, err
	}
	if result == nil || len(result.Content) == 0 {
		return sandboxCall{}, fmt.Errorf("empty code_execution result")
	}
	text, _ := result.Content[0].(mcp.TextContent)
	var outer map[string]interface{}
	if err := json.Unmarshal([]byte(text.Text), &outer); err != nil {
		return sandboxCall{}, fmt.Errorf("code_execution body is not JSON: %w", err)
	}
	inner, _ := outer["value"].(map[string]interface{})
	call := sandboxCall{}
	call.OK, _ = inner["ok"].(bool)
	call.Code, _ = inner["code"].(string)
	call.Message, _ = inner["message"].(string)
	return call, nil
}

// TestIdleSleep_SecondCodeExecutionCallerJoinsWake is the same join on the
// code_execution bridge, which holds the managed client directly: a second
// script call during a wake must wait for the wake, not fall through to a
// not-connected error.
func TestIdleSleep_SecondCodeExecutionCallerJoinsWake(t *testing.T) {
	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{
		{Name: "sleepy", Enabled: true},
	})
	proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
	up, handshakeEntered, release, _ := startJoinableUpstream(t, proxy, rt, "sleepy", readSpec("echo"))
	seedWakeContract(t, proxy, "sleepy", "echo", nil)
	sleepTestServer(t, proxy, rt, "sleepy")

	type answer struct {
		call sandboxCall
		err  error
	}
	run := func() answer {
		call, err := sandboxCallTool(proxy, adminCtx(), "sleepy", "echo")
		return answer{call, err}
	}
	first := make(chan answer, 1)
	go func() { first <- run() }()
	select {
	case <-handshakeEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("the wake never reached the initialize handshake")
	}
	require.Eventually(t, func() bool {
		c, ok := proxy.upstreamManager.GetClient("sleepy")
		return ok && c.IsConnecting()
	}, 5*time.Second, 10*time.Millisecond, "fixture: the wake is inside the handshake")

	second := make(chan answer, 1)
	go func() { second <- run() }()

	// Join means wait: no not-connected fall-through during the wake.
	select {
	case got := <-second:
		t.Fatalf("the second caller returned during the wake: %+v err=%v", got.call, got.err)
	case <-time.After(500 * time.Millisecond):
	}

	close(release)
	take := func(ch chan answer, who string) answer {
		select {
		case got := <-ch:
			return got
		case <-time.After(15 * time.Second):
			t.Fatalf("%s did not return after the wake was released", who)
			return answer{}
		}
	}
	gotFirst, gotSecond := take(first, "the first caller"), take(second, "the second caller")
	require.NoError(t, gotFirst.err)
	require.NoError(t, gotSecond.err)
	require.True(t, gotFirst.call.OK, "the first script call must succeed: %+v", gotFirst.call)
	require.True(t, gotSecond.call.OK, "the second script call must succeed: %+v", gotSecond.call)
	assert.Equal(t, int64(2), up.count.Load(), "both callers dispatch on the one woken connection")
}

// callToolRead runs one call_tool_read through the variant handler without
// testing.T helpers, so concurrency tests can call it from worker goroutines.
func callToolRead(proxy *MCPProxyServer, ctx context.Context, name string) (string, error) {
	req := mcp.CallToolRequest{}
	req.Params.Name = contracts.ToolVariantRead
	req.Params.Arguments = map[string]interface{}{"name": name}
	result, err := proxy.handleCallToolVariant(ctx, req, contracts.ToolVariantRead)
	if err != nil {
		return "", err
	}
	if result == nil || len(result.Content) == 0 {
		return "", fmt.Errorf("empty call result")
	}
	text, _ := result.Content[0].(mcp.TextContent)
	return text.Text, nil
}

// TestIdleSleep_JoinRechecksApproval pins the security rule of the join branch:
// when the retained sleep marker is no longer set, a caller that joins an
// in-flight wake must still re-list the tool and compare it with the approval
// captured before the wake -- a tool changed while the server slept must not be
// dispatched by a joiner under its old approval.
func TestIdleSleep_JoinRechecksApproval(t *testing.T) {
	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{
		{Name: "sleepy", Enabled: true},
	})
	proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
	up, handshakeEntered, release, _ := startJoinableUpstream(t, proxy, rt, "sleepy", readSpec("echo"))
	seedWakeContract(t, proxy, "sleepy", "echo", changedSchema)
	sleepTestServer(t, proxy, rt, "sleepy")

	type answer struct {
		text string
		err  error
	}
	// The first caller starts a real wake flight (the sleeper path, so the
	// flight stays set through its post-wake check).
	first := make(chan answer, 1)
	go func() {
		text, err := callToolRead(proxy, adminCtx(), "sleepy:echo")
		first <- answer{text, err}
	}()
	select {
	case <-handshakeEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("the wake never reached the initialize handshake")
	}
	require.Eventually(t, func() bool {
		c, ok := proxy.upstreamManager.GetClient("sleepy")
		return ok && c.IsConnecting() && c.IsWakeInFlight()
	}, 5*time.Second, 10*time.Millisecond, "fixture: the wake flight is inside the handshake")
	// The marker is gone while the connect is still winding down (the connect
	// edge clears it), so only the wake flight admits the second caller.
	rt.Supervisor().SetSleepingMarkerForTest("sleepy", false)

	callDone := make(chan answer, 1)
	go func() {
		text, err := callToolRead(proxy, adminCtx(), "sleepy:echo")
		callDone <- answer{text, err}
	}()
	// Join means wait: it must not return before the shared wake settles.
	select {
	case got := <-callDone:
		t.Fatalf("the caller returned before the joined wake settled: text=%q err=%v", got.text, got.err)
	case <-time.After(300 * time.Millisecond):
	}

	close(release)
	got := <-callDone
	assert.Contains(t, got.text, "changed while the server was sleeping")
	gotFirst := <-first
	assert.Contains(t, gotFirst.text, "changed while the server was sleeping")
	assert.Equal(t, int64(0), up.count.Load(), "the changed tool must never be dispatched by the wake or a joiner")
}
