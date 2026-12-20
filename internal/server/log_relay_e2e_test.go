package server

// GH #1968: an upstream's notifications/message reach the MCP client sessions
// calling that upstream, through a real proxy, on the call_tool_*, direct and
// /mcp/s/<server> surfaces, and never a session that is not calling it.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logrelay"
)

// newLogUpstream is a streamable-HTTP upstream named name. Its "work" tool
// logs "<name> <who> <i>" at info every 100 ms for the given ms (default 300),
// then "<name> <who> done" at error. Its "flood" tool logs 5*Burst messages at
// once, then waits.
func newLogUpstream(t *testing.T, name string) string {
	t.Helper()
	url, _ := newLogUpstreamWithStats(t, name)
	return url
}

// logUpstreamStats is what a log upstream saw of its "work" calls: the order
// they entered in (by "who") and the most that ran at once.
type logUpstreamStats struct {
	mu      sync.Mutex
	entered []string
	peak    int32
}

func (s *logUpstreamStats) snapshot() ([]string, int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.entered...), s.peak
}

// newLogUpstreamWithStats is newLogUpstream that also reports what its "work"
// tool saw, so a test can assert ordering from the upstream itself rather
// than from wall-clock durations.
func newLogUpstreamWithStats(t *testing.T, name string) (string, *logUpstreamStats) {
	t.Helper()
	stats := &logUpstreamStats{}
	hooks := &mcpserver.Hooks{}
	hooks.AddBeforeSetLevel(func(context.Context, any, *mcp.SetLevelRequest) {
		t.Errorf("%s: a client's logging/setLevel reached the upstream", name)
	})
	srv := mcpserver.NewMCPServer(name, "1.0.0", mcpserver.WithToolCapabilities(true), mcpserver.WithLogging(), mcpserver.WithHooks(hooks))
	schema := mcp.ToolInputSchema{Type: "object", Properties: map[string]interface{}{
		"who": map[string]any{"type": "string"}, "ms": map[string]any{"type": "number"},
	}}
	send := func(ctx context.Context, level, data string) {
		_ = srv.SendNotificationToClient(ctx, string(mcp.MethodNotificationMessage), map[string]any{
			"level": level, "logger": "inner", "data": data,
		})
	}
	var working atomic.Int32 // "work" calls in the upstream
	srv.AddTool(mcp.Tool{Name: "work", Description: "Does slow work and logs", InputSchema: schema},
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			n := working.Add(1)
			defer working.Add(-1)
			who, _ := req.GetArguments()["who"].(string)
			stats.mu.Lock()
			stats.entered = append(stats.entered, who)
			stats.peak = max(stats.peak, n)
			stats.mu.Unlock()
			ms, _ := req.GetArguments()["ms"].(float64)
			if ms == 0 {
				ms = 300
			}
			deadline := time.Now().Add(time.Duration(ms) * time.Millisecond)
			for i := 0; time.Now().Before(deadline); i++ {
				send(ctx, "info", fmt.Sprintf("%s %s %d", name, who, i))
				time.Sleep(100 * time.Millisecond) // well inside the rate budget
			}
			send(ctx, "error", fmt.Sprintf("%s %s done", name, who))
			time.Sleep(50 * time.Millisecond)
			return mcp.NewToolResultText("done"), nil
		})
	srv.AddTool(mcp.Tool{Name: "flood", Description: "Logs a lot", InputSchema: schema},
		func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			for i := 0; i < 5*logrelay.Burst; i++ {
				send(ctx, "error", fmt.Sprintf("flood %d", i))
			}
			time.Sleep(300 * time.Millisecond)
			return mcp.NewToolResultText("done"), nil
		})
	// "shout": the first call waits for a second; the second, with both in
	// flight, logs one "<name> shout" at error, then both return. Each pair
	// of calls does so once.
	var shoutMu sync.Mutex
	shoutN := 0
	both := make(chan struct{})
	srv.AddTool(mcp.Tool{Name: "shout", Description: "Logs once with two calls in flight", InputSchema: schema},
		func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			shoutMu.Lock()
			shoutN++
			second := shoutN == 2
			pair := both
			if second { // the next pair starts afresh
				shoutN = 0
				both = make(chan struct{})
			}
			shoutMu.Unlock()
			if second {
				send(ctx, "error", name+" shout")
				close(pair)
			} else {
				select {
				case <-pair:
				case <-time.After(10 * time.Second):
					return mcp.NewToolResultError("no second call"), nil
				}
			}
			time.Sleep(200 * time.Millisecond)
			return mcp.NewToolResultText("done"), nil
		})
	// "later": returns at once; once a "work" call is in the upstream, the
	// upstream logs "<name> later" at error to every session, outside any
	// request.
	srv.AddTool(mcp.Tool{Name: "later", Description: "Logs after it returns", InputSchema: schema},
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			go func() {
				for deadline := time.Now().Add(10 * time.Second); working.Load() == 0 && time.Now().Before(deadline); {
					time.Sleep(5 * time.Millisecond)
				}
				srv.SendNotificationToAllClients(string(mcp.MethodNotificationMessage), map[string]any{
					"level": "error", "logger": "inner", "data": name + " later",
				})
			}()
			return mcp.NewToolResultText("done"), nil
		})
	hs := httptest.NewServer(mcpserver.NewStreamableHTTPServer(srv))
	t.Cleanup(func() { closeHTTPFixture(hs) })
	return hs.URL, stats
}

// logNotes collects the log messages one client receives.
type logNotes struct {
	mu    sync.Mutex
	notes []map[string]any
}

func (ln *logNotes) take() []map[string]any {
	ln.mu.Lock()
	defer ln.mu.Unlock()
	out := ln.notes
	ln.notes = nil
	return out
}

// logClient connects to path with hdr on every request and returns the
// client, the capabilities the proxy advertised and the messages it receives.
func (env *TestEnvironment) logClient(path string, hdr map[string]string) (*client.Client, mcp.ServerCapabilities, *logNotes) {
	t := env.t
	t.Helper()
	opts := []transport.StreamableHTTPCOption{transport.WithContinuousListening()} //nolint:staticcheck // SA1019: notifications may arrive on the GET stream.
	if hdr != nil {
		opts = append(opts, transport.WithHTTPHeaders(hdr))
	}
	tr, err := transport.NewStreamableHTTP(env.baseURL()+path, opts...)
	require.NoError(t, err)
	c := client.NewClient(tr)
	ln := &logNotes{}
	c.OnNotification(func(n mcp.JSONRPCNotification) {
		if n.Method != string(mcp.MethodNotificationMessage) {
			return
		}
		ln.mu.Lock()
		ln.notes = append(ln.notes, n.Params.AdditionalFields)
		ln.mu.Unlock()
	})
	require.NoError(t, c.Start(context.Background()))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req := mcp.InitializeRequest{}
	req.Params.ProtocolVersion = mcp.LATEST_LEGACY_PROTOCOL_VERSION
	req.Params.ClientInfo = mcp.Implementation{Name: "log-test", Version: "1"}
	res, err := c.Initialize(ctx, req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c, res.Capabilities, ln
}

func setLogLevel(t *testing.T, c *client.Client, level mcp.LoggingLevel) {
	t.Helper()
	req := mcp.SetLevelRequest{}
	req.Params.Level = level
	require.NoError(t, c.SetLevel(context.Background(), req)) //nolint:staticcheck // SA1019: the legacy logging feature is the behavior under test.
}

// waitToolListed waits until the endpoint c talks to lists tool name. A
// single-server endpoint serves the published tool catalog, which is rebuilt
// after the index: a client that connects right behind the first discovery
// can still see the catalog from before the tools were approved (#2258).
func waitToolListed(t *testing.T, c *client.Client, name string) {
	t.Helper()
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		res, err := c.ListTools(ctx, mcp.ListToolsRequest{})
		if err != nil {
			return false
		}
		for _, tool := range res.Tools {
			if tool.Name == name {
				return true
			}
		}
		return false
	}, 20*time.Second, 25*time.Millisecond, "the endpoint never listed %q", name)
}

func logCall(t *testing.T, c *client.Client, name string, args map[string]any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	req := mcp.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	res, err := c.CallTool(ctx, req)
	require.NoError(t, err)
	require.False(t, res.IsError, "%s -> %s", name, fwdText(res))
}

func logWrapperArgs(server, tool, who string) map[string]any {
	return logWrapperArgsOp(server, tool, who, "read")
}

func logWrapperArgsOp(server, tool, who, op string) map[string]any {
	return map[string]any{
		"name": server + ":" + tool, "args": map[string]any{"who": who},
		"intent": map[string]any{"operation_type": op},
	}
}

// waitDone waits until ln has the "done" message of who on server, and
// returns everything received.
func waitDone(t *testing.T, ln *logNotes, server, who string) []map[string]any {
	t.Helper()
	var got []map[string]any
	want := fmt.Sprintf("%s %s done", server, who)
	require.Eventually(t, func() bool {
		got = append(got, ln.take()...)
		for _, f := range got {
			if f["data"] == want {
				return true
			}
		}
		return false
	}, 5*time.Second, 20*time.Millisecond, "got %v", got)
	return got
}

func TestLogRelay_ReachesTheCallingClient(t *testing.T) {
	env := startFwdEnv(t, []*config.ServerConfig{fwdServerCfg("slow", newLogUpstream(t, "slow"))}, func(cfg *config.Config, _ string) {
		cfg.Profiles = []config.ProfileConfig{{Name: "logs", Servers: []string{"slow"}}}
	})

	surfaces := []struct {
		name, path, tool string
		args             func(who string) map[string]any
	}{
		{"call_tool_read", "/mcp", "call_tool_read", func(who string) map[string]any { return logWrapperArgs("slow", "work", who) }},
		{"call_tool_write", "/mcp", "call_tool_write", func(who string) map[string]any { return logWrapperArgsOp("slow", "work", who, "write") }},
		{"call_tool_destructive", "/mcp", "call_tool_destructive", func(who string) map[string]any {
			return logWrapperArgsOp("slow", "work", who, "destructive")
		}},
		{"direct", "/mcp/all", "slow__work", func(who string) map[string]any { return map[string]any{"who": who} }},
		{"single_server", "/mcp/s/slow", "work", func(who string) map[string]any { return map[string]any{"who": who} }},
	}
	for _, s := range surfaces {
		t.Run(s.name, func(t *testing.T) {
			c, caps, ln := env.logClient(s.path, nil)
			require.NotNil(t, caps.Logging, "logging is advertised")
			setLogLevel(t, c, mcp.LoggingLevelDebug)
			logCall(t, c, s.tool, s.args("a"))
			got := waitDone(t, ln, "slow", "a")
			require.GreaterOrEqual(t, len(got), 2, "info messages too at level debug")
			for _, f := range got {
				assert.Equal(t, "slow", f["logger"], "the logger is the upstream server's name")
				assert.Contains(t, f["data"], "slow a ")
			}

			// Between calls nothing is forwarded.
			time.Sleep(100 * time.Millisecond)
			assert.Empty(t, ln.take())
		})
	}

	t.Run("a session that set no level gets error and above", func(t *testing.T) {
		c, _, ln := env.logClient("/mcp", nil)
		logCall(t, c, "call_tool_read", logWrapperArgs("slow", "work", "b"))
		got := waitDone(t, ln, "slow", "b")
		require.Len(t, got, 1)
		assert.Equal(t, "error", got[0]["level"])
	})

	t.Run("a session not calling the server gets nothing", func(t *testing.T) {
		caller, _, _ := env.logClient("/mcp", nil)
		idle, _, idleNotes := env.logClient("/mcp", nil)
		setLogLevel(t, idle, mcp.LoggingLevelDebug)
		setLogLevel(t, caller, mcp.LoggingLevelDebug)
		logCall(t, caller, "call_tool_read", logWrapperArgs("slow", "work", "c"))
		time.Sleep(150 * time.Millisecond)
		assert.Empty(t, idleNotes.take())
	})

	t.Run("code_execution sub-calls forward nothing", func(t *testing.T) {
		c, _, ln := env.logClient("/mcp/code", nil)
		setLogLevel(t, c, mcp.LoggingLevelDebug)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		req := mcp.CallToolRequest{}
		req.Params.Name = "code_execution"
		req.Params.Arguments = map[string]any{
			"code":  `var r = call_tool("slow", "work", {who: "x"}); ({ upstream_ok: r.ok })`,
			"input": map[string]any{},
		}
		res, err := c.CallTool(ctx, req)
		require.NoError(t, err)
		require.False(t, res.IsError, fwdText(res))
		assert.Regexp(t, `"upstream_ok":\s*true`, fwdText(res), "the sub-call reached the upstream")
		time.Sleep(150 * time.Millisecond)
		assert.Empty(t, ln.take())
	})

	t.Run("each session keeps its own level", func(t *testing.T) {
		ca, _, la := env.logClient("/mcp", nil)
		cb, _, lb := env.logClient("/mcp", nil)
		cc, _, lc := env.logClient("/mcp", nil)
		setLogLevel(t, ca, mcp.LoggingLevelDebug)   // b keeps the default, error
		setLogLevel(t, cc, mcp.LoggingLevelWarning) // set last: a keeps debug
		var wg sync.WaitGroup
		for who, c := range map[string]*client.Client{"la": ca, "lb": cb, "lc": cc} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				logCall(t, c, "call_tool_read", logWrapperArgs("slow", "work", who))
			}()
		}
		wg.Wait()
		gotA := waitDone(t, la, "slow", "la")
		gotB := waitDone(t, lb, "slow", "lb")
		levelsOf := func(got []map[string]any) map[any]bool {
			m := map[any]bool{}
			for _, f := range got {
				m[f["level"]] = true
			}
			return m
		}
		assert.True(t, levelsOf(gotA)["info"], "a, at debug, gets info: %v", gotA)
		assert.Equal(t, map[any]bool{"error": true}, levelsOf(gotB), "b, at the default, gets error only: %v", gotB)
		gotC := waitDone(t, lc, "slow", "lc")
		assert.Equal(t, map[any]bool{"error": true}, levelsOf(gotC), "c, at warning, gets no info: %v", gotC)
	})

	t.Run("one session with two calls in flight gets one copy", func(t *testing.T) {
		c, _, ln := env.logClient("/mcp", nil)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); logCall(t, c, "call_tool_read", logWrapperArgs("slow", "shout", "")) }()
		go func() { defer wg.Done(); logCall(t, c, "call_tool_read", logWrapperArgs("slow", "shout", "")) }()
		wg.Wait()
		time.Sleep(100 * time.Millisecond)
		assert.Equal(t, []map[string]any{{"level": "error", "logger": "slow", "data": "slow shout"}}, ln.take())
	})

	t.Run("one message reaches every session calling the server, once each", func(t *testing.T) {
		ca, _, la := env.logClient("/mcp", nil)
		cb, _, lb := env.logClient("/mcp/s/slow", nil)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); logCall(t, ca, "call_tool_read", logWrapperArgs("slow", "shout", "")) }()
		go func() { defer wg.Done(); logCall(t, cb, "shout", nil) }()
		wg.Wait()
		time.Sleep(100 * time.Millisecond)
		want := []map[string]any{{"level": "error", "logger": "slow", "data": "slow shout"}}
		assert.Equal(t, want, la.take(), "the session whose call did not log")
		assert.Equal(t, want, lb.take())
	})

	t.Run("a message after the call ends goes only to calls still in flight", func(t *testing.T) {
		ended, _, le := env.logClient("/mcp", nil)
		busy, _, lb := env.logClient("/mcp", nil)
		logCall(t, ended, "call_tool_read", logWrapperArgs("slow", "later", ""))
		done := make(chan struct{})
		go func() {
			defer close(done)
			logCall(t, busy, "call_tool_read", map[string]any{
				"name": "slow:work", "args": map[string]any{"who": "busy", "ms": 600},
				"intent": map[string]any{"operation_type": "read"},
			})
		}()
		<-done
		got := waitDone(t, lb, "slow", "busy")
		var datas []any
		for _, f := range got {
			datas = append(datas, f["data"])
		}
		assert.Contains(t, datas, "slow later", "the message reached the proxy, to the call in flight")
		assert.Empty(t, le.take(), "the session whose call had ended")
	})

	t.Run("setLevel under a session id the proxy never issued is refused", func(t *testing.T) {
		// A real session on /mcp/s/slow makes the endpoint and tells its
		// generation, so the forged id there passes the endpoint's own check.
		_, _, _ = env.logClient("/mcp/s/slow", nil)
		p := env.proxyServer.mcpProxy
		p.singleServersMu.Lock()
		gen := p.singleServers["slow"].gen
		p.singleServersMu.Unlock()
		post := func(path, sid string) (int, string) {
			body := `{"jsonrpc":"2.0","id":3,"method":"logging/setLevel","params":{"level":"debug"}}`
			req, err := http.NewRequest(http.MethodPost, env.baseURL()+path, strings.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set(mcpserver.HeaderKeySessionID, sid)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			return resp.StatusCode, string(b)
		}
		forged := "mcp-session-00000000-0000-4000-8000-000000000000"
		for path, sid := range map[string]string{
			"/mcp": forged, "/mcp/all": forged, "/mcp/s%2Fslow": forged, "/mcp/p/logs": forged,
			"/mcp/s/slow": newSingleServerSessionIDs("slow", gen).Generate(),
		} {
			code, b := post(path, sid)
			assert.Equal(t, http.StatusOK, code, path)
			assert.Contains(t, b, `"code":-32600`, "%s: %s", path, b)
		}
		code, _ := post("/mcp/s/slow", forged)
		assert.Equal(t, http.StatusNotFound, code, "the endpoint's own check answers first")
		code, _ = post("/mcp/s/nope", forged)
		assert.Equal(t, http.StatusNotFound, code, "an unknown server is still a 404")
		code, _ = post("/mcp/p/nope", forged)
		assert.Equal(t, http.StatusNotFound, code, "the profile route's own admission answers first")
	})

	t.Run("a session the proxy has forgotten gets error and above", func(t *testing.T) {
		c, _, ln := env.logClient("/mcp", nil)
		setLogLevel(t, c, mcp.LoggingLevelDebug)
		// As the store's eviction of a session whose stream stayed closed.
		st := env.proxyServer.mcpProxy.sessionStore
		st.mu.Lock()
		delete(st.sessions, c.GetSessionId())
		st.mu.Unlock()
		logCall(t, c, "call_tool_read", logWrapperArgs("slow", "work", "f"))
		got := waitDone(t, ln, "slow", "f")
		require.Len(t, got, 1, "the level it set is not kept: %v", got)
		assert.Equal(t, "error", got[0]["level"])
	})

	// Last: it spends the connection's budget.
	t.Run("rate limited per upstream", func(t *testing.T) {
		c, _, ln := env.logClient("/mcp/s/slow", nil)
		start := time.Now()
		logCall(t, c, "flood", nil)
		time.Sleep(150 * time.Millisecond)
		got := ln.take()
		// At most the burst plus what the bucket refilled while it ran.
		limit := logrelay.Burst + int(time.Since(start).Seconds()*logrelay.RatePerSecond) + 1
		assert.NotEmpty(t, got)
		assert.LessOrEqual(t, len(got), limit, "of %d sent", 5*logrelay.Burst)
		assert.Less(t, len(got), 5*logrelay.Burst, "some were dropped")
	})
}

// mintScopedAgentToken creates an agent token that reaches only servers.
func mintScopedAgentToken(t *testing.T, srv *Server, name string, servers ...string) string {
	t.Helper()
	cfg := srv.runtime.Config()
	hmacKey, err := auth.GetOrCreateHMACKey(cfg.DataDir)
	require.NoError(t, err)
	raw, err := auth.GenerateToken()
	require.NoError(t, err)
	require.NoError(t, srv.runtime.StorageManager().CreateAgentToken(auth.AgentToken{
		Name:           name,
		AllowedServers: servers,
		Permissions:    []string{"read"},
		ExpiresAt:      time.Now().Add(time.Hour),
	}, raw, hmacKey))
	return raw
}

// Two scoped tokens calling different servers at the same time each get only
// the logs of the server they call; a token that reaches the server but is
// not calling it gets none.
// A call waiting for its turn under the server's concurrency limit is not
// in flight upstream yet: the messages of the call ahead of it do not reach
// it.
func TestLogRelay_QueuedCallGetsNothingBeforeItsTurn(t *testing.T) {
	one := 1
	upstreamURL, stats := newLogUpstreamWithStats(t, "slow")
	env := startFwdEnv(t, []*config.ServerConfig{fwdServerCfg("slow", upstreamURL, func(sc *config.ServerConfig) {
		sc.MaxConcurrentRequests, sc.QueueSize = &one, &one
	})}, nil)
	ca, _, la := env.logClient("/mcp", nil)
	cb, _, lb := env.logClient("/mcp", nil)
	setLogLevel(t, ca, mcp.LoggingLevelDebug)
	setLogLevel(t, cb, mcp.LoggingLevelDebug)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		logCall(t, ca, "call_tool_read", map[string]any{
			"name": "slow:work", "args": map[string]any{"who": "qa", "ms": 800},
			"intent": map[string]any{"operation_type": "read"},
		})
	}()
	// a's first message means a is running in the upstream, so it holds the
	// server's only slot. A fixed sleep here let b win the slot on a slow
	// runner, which reversed the order the test is about.
	var gotA []map[string]any // one accumulator: a poll may drain "done" too
	waitA := func(data string) {
		t.Helper()
		require.Eventually(t, func() bool {
			gotA = append(gotA, la.take()...)
			for _, f := range gotA {
				if f["data"] == data {
					return true
				}
			}
			return false
		}, 10*time.Second, 5*time.Millisecond, "a sent %q: %v", data, gotA)
	}
	waitA("slow qa 0")
	go func() {
		defer wg.Done()
		logCall(t, cb, "call_tool_read", logWrapperArgs("slow", "work", "qb"))
	}()
	waitA("slow qa done")
	require.GreaterOrEqual(t, len(gotA), 3, "a got its own messages: %v", gotA)
	wg.Wait()
	entered, peak := stats.snapshot()
	assert.Equal(t, []string{"qa", "qb"}, entered, "b reached the upstream after a")
	assert.Equal(t, int32(1), peak, "b waited for a's turn to end")
	gotB := waitDone(t, lb, "slow", "qb")
	for _, f := range gotB {
		assert.Contains(t, f["data"], "slow qb ", "b, queued behind a, got only its own: %v", gotB)
	}
}

func TestLogRelay_ScopedTokensSeeOnlyTheirServer(t *testing.T) {
	env := startFwdEnv(t, []*config.ServerConfig{
		fwdServerCfg("slow", newLogUpstream(t, "slow")),
		fwdServerCfg("other", newLogUpstream(t, "other")),
	}, nil)
	tokSlow := mintScopedAgentToken(t, env.proxyServer, "log-slow", "slow")
	tokOther := mintScopedAgentToken(t, env.proxyServer, "log-other", "other")
	tokIdle := mintScopedAgentToken(t, env.proxyServer, "log-idle", "slow")

	for _, path := range []string{"/mcp", "/mcp/all"} {
		t.Run(path, func(t *testing.T) {
			ca, _, la := env.logClient(path, map[string]string{"X-API-Key": tokSlow})
			cb, _, lb := env.logClient(path, map[string]string{"X-API-Key": tokOther})
			ci, _, li := env.logClient(path, map[string]string{"X-API-Key": tokIdle})
			for _, c := range []*client.Client{ca, cb, ci} {
				setLogLevel(t, c, mcp.LoggingLevelDebug)
			}
			call := func(c *client.Client, server string) {
				if path == "/mcp" {
					logCall(t, c, "call_tool_read", map[string]any{
						"name": server + ":work", "args": map[string]any{"who": "t", "ms": 500},
						"intent": map[string]any{"operation_type": "read"},
					})
					return
				}
				logCall(t, c, server+"__work", map[string]any{"who": "t", "ms": 500})
			}
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); call(ca, "slow") }()
			go func() { defer wg.Done(); call(cb, "other") }()
			wg.Wait()
			for _, f := range waitDone(t, la, "slow", "t") {
				assert.Equal(t, "slow", f["logger"])
				assert.Contains(t, f["data"], "slow t ", "the data comes from slow too")
			}
			for _, f := range waitDone(t, lb, "other", "t") {
				assert.Equal(t, "other", f["logger"])
				assert.Contains(t, f["data"], "other t ", "the data comes from other too")
			}
			time.Sleep(100 * time.Millisecond)
			assert.Empty(t, la.take())
			assert.Empty(t, lb.take())
			assert.Empty(t, li.take(), "a session not calling the server gets nothing")
		})
	}
}

// A server that forwards client headers may see each caller as a different
// identity: it forwards no log messages.
func TestLogRelay_ForwardHeadersServerForwardsNone(t *testing.T) {
	env := startFwdEnv(t, []*config.ServerConfig{fwdServerCfg("tenant", newLogUpstream(t, "tenant"), withForward("X-Tenant"))}, nil)
	c, _, ln := env.logClient("/mcp/s/tenant", map[string]string{"X-Tenant": "alice"})
	setLogLevel(t, c, mcp.LoggingLevelDebug)
	waitToolListed(t, c, "work")
	logCall(t, c, "work", map[string]any{"who": "t"})
	time.Sleep(150 * time.Millisecond)
	assert.Empty(t, ln.take())
}
