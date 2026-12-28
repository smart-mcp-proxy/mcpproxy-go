package server

import (
	"bufio"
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

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Spec 104 "Per-session state": a live HTTP session ends 30 minutes after its
// last request completed, in every routing mode.

type idleFixture struct {
	t         *testing.T
	idle      *idleSessions
	url       string
	ended     atomic.Int32
	inCall    chan struct{}
	release   chan struct{}
	mu        sync.Mutex
	clock     time.Time
	transport *mcpserver.StreamableHTTPServer
}

func newIdleFixture(t *testing.T) *idleFixture {
	t.Helper()
	f := &idleFixture{t: t, inCall: make(chan struct{}, 1), release: make(chan struct{}), clock: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)}
	hooks := &mcpserver.Hooks{}
	hooks.AddOnUnregisterSession(func(context.Context, mcpserver.ClientSession) { f.ended.Add(1) })
	srv := mcpserver.NewMCPServer("idle", "1", mcpserver.WithToolCapabilities(true), mcpserver.WithHooks(hooks))
	srv.AddTool(mcp.NewTool("slow"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		f.inCall <- struct{}{}
		<-f.release
		return mcp.NewToolResultText("late result"), nil
	})
	f.transport = mcpserver.NewStreamableHTTPServer(srv, clientFacingStreamableOptions(nil)...)
	f.idle = newIdleSessions(f.now)
	hs := httptest.NewServer(f.idle.guard(f.transport, f.transport, nil))
	t.Cleanup(func() { closeHTTPFixture(hs) })
	f.url = hs.URL
	return f
}

func (f *idleFixture) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.clock
}

func (f *idleFixture) pass(d time.Duration) {
	f.mu.Lock()
	f.clock = f.clock.Add(d)
	f.mu.Unlock()
}

func (f *idleFixture) send(method, sid, body string) (int, string) {
	f.t.Helper()
	resp := f.open(method, sid, body)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(f.t, err)
	return resp.StatusCode, string(raw)
}

func (f *idleFixture) open(method, sid, body string) *http.Response {
	f.t.Helper()
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(f.request(method, sid, body))
	require.NoError(f.t, err)
	return resp
}

func (f *idleFixture) request(method, sid, body string) *http.Request {
	f.t.Helper()
	req, err := http.NewRequest(method, f.url, strings.NewReader(body))
	require.NoError(f.t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sid != "" {
		req.Header.Set(mcpserver.HeaderKeySessionID, sid)
	}
	return req
}

func (f *idleFixture) ping(sid string) int {
	status, _ := f.send(http.MethodPost, sid, `{"jsonrpc":"2.0","id":9,"method":"ping"}`)
	return status
}

func (f *idleFixture) initialize() string {
	resp := f.open(http.MethodPost, "", idleInitialize)
	defer resp.Body.Close()
	require.Equal(f.t, http.StatusOK, resp.StatusCode)
	_, _ = io.Copy(io.Discard, resp.Body)
	sid := resp.Header.Get(mcpserver.HeaderKeySessionID)
	require.NotEmpty(f.t, sid)
	return sid
}

func (f *idleFixture) live() int {
	f.idle.mu.Lock()
	defer f.idle.mu.Unlock()
	return len(f.idle.live)
}

const idleInitialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

func TestSessionIdle_EndsThirtyMinutesAfterTheLastRequest(t *testing.T) {
	f := newIdleFixture(t)
	sid := f.initialize()
	for range 3 {
		f.pass(liveSessionIdleTTL - time.Second)
		f.idle.sweep()
		require.Equal(t, http.StatusOK, f.ping(sid), "each request starts the window again")
	}
	f.pass(liveSessionIdleTTL)
	f.idle.sweep()
	assert.Zero(t, f.live())
	assert.EqualValues(t, 1, f.ended.Load(), "the server ends its session too")
	for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		status, _ := f.send(method, sid, `{"jsonrpc":"2.0","id":9,"method":"ping"}`)
		assert.Equalf(t, http.StatusNotFound, status, "%s on an expired id is an unknown session", method)
	}
	assert.Zero(t, f.live(), "a refused request brings nothing back")
	assert.Equal(t, http.StatusOK, f.ping(f.initialize()), "the client starts over")
}

func TestSessionIdle_CountsFromInitializeAndNeedsNoSweep(t *testing.T) {
	f := newIdleFixture(t)
	sid := f.initialize()
	f.pass(liveSessionIdleTTL)
	assert.Equal(t, http.StatusNotFound, f.ping(sid))
	assert.EqualValues(t, 1, f.ended.Load())
}

func TestSessionIdle_ARunningCallDefersExpiry(t *testing.T) {
	f := newIdleFixture(t)
	sid := f.initialize()
	result := make(chan string, 1)
	req := f.request(http.MethodPost, sid, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"slow"}}`)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			result <- err.Error()
			return
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		result <- string(raw)
	}()
	<-f.inCall
	f.pass(40 * time.Minute)
	f.idle.sweep()
	require.Equal(t, 1, f.live())
	close(f.release)
	assert.Contains(t, <-result, "late result")

	f.pass(liveSessionIdleTTL - time.Second)
	f.idle.sweep()
	require.Equal(t, http.StatusOK, f.ping(sid), "the window starts when the call completes")
	f.pass(liveSessionIdleTTL)
	assert.Equal(t, http.StatusNotFound, f.ping(sid))
}

func TestSessionIdle_AnOpenStreamIsNotActivity(t *testing.T) {
	f := newIdleFixture(t)
	sid := f.initialize()
	stream := f.open(http.MethodGet, sid, "")
	defer stream.Body.Close()
	require.Equal(t, http.StatusOK, stream.StatusCode)
	f.pass(liveSessionIdleTTL)
	f.idle.sweep()
	_, err := bufio.NewReader(stream.Body).ReadByte()
	assert.Error(t, err, "the stream is closed")
	assert.NotContains(t, err.Error(), "Timeout")
	status, _ := f.send(http.MethodGet, sid, "")
	assert.Equal(t, http.StatusNotFound, status)
}

func TestSessionIdle_ALateCompletionDoesNotResurrect(t *testing.T) {
	f := newIdleFixture(t)
	sid := f.initialize()
	done := make(chan struct{})
	req := f.request(http.MethodPost, sid, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"slow"}}`)
	go func() {
		defer close(done)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}()
	<-f.inCall
	status, _ := f.send(http.MethodDelete, sid, "")
	require.Equal(t, http.StatusOK, status)
	assert.Zero(t, f.live())
	close(f.release)
	<-done
	assert.Zero(t, f.live())
}

// An id this process did not issue (the client outlived a restart) is served
// as before, and then expires like any other.
func TestSessionIdle_AdoptsAnIdFromBeforeARestart(t *testing.T) {
	f := newIdleFixture(t)
	sid := "mcp-session-" + uuid.NewString()
	require.Equal(t, http.StatusOK, f.ping(sid))
	f.pass(liveSessionIdleTTL)
	assert.Equal(t, http.StatusNotFound, f.ping(sid))

	assert.GreaterOrEqual(t, f.ping("not-a-session"), 400)
	assert.Zero(t, f.live(), "an id the transport refuses is not kept")
}

// The transport takes any id on GET. Only one it could have issued, and only
// while its stream is open, is kept.
func TestSessionIdle_AStreamAloneKeepsNoId(t *testing.T) {
	f := newIdleFixture(t)
	for _, sid := range []string{"mcp-session-" + uuid.NewString(), strings.Repeat("x", 4096)} {
		ctx, cancel := context.WithCancel(context.Background())
		resp, err := http.DefaultClient.Do(f.request(http.MethodGet, sid, "").WithContext(ctx))
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		if len(sid) > maxTrackedSessionID {
			assert.Zero(t, f.live())
		}
		cancel()
		_ = resp.Body.Close()
		assert.Eventually(t, func() bool { return f.live() == 0 }, 5*time.Second, 5*time.Millisecond)
	}
}

func TestSessionIdle_InitializeWithAStrayIdIsTracked(t *testing.T) {
	f := newIdleFixture(t)
	status, _ := f.send(http.MethodPost, strings.Repeat("x", 4096), idleInitialize)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, 1, f.live())
}

func TestSessionIdle_DeleteClosesTheStream(t *testing.T) {
	f := newIdleFixture(t)
	sid := f.initialize()
	stream := f.open(http.MethodGet, sid, "")
	defer stream.Body.Close()
	other := mcpserver.NewStreamableHTTPServer(mcpserver.NewMCPServer("other", "1"))
	f.idle.use(sid, other, func() {}, func(*idleSession) {}) // the same id on another endpoint
	status, _ := f.send(http.MethodDelete, sid, "")
	require.Equal(t, http.StatusOK, status)
	_, err := bufio.NewReader(stream.Body).ReadByte()
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "Timeout")
}

// The stream handlers sit behind the MCP request logger, which must not hide
// the connection's deadlines: they are what frees a write to a client that
// stopped reading.
func TestSessionIdle_ExpiryFreesABlockedWrite(t *testing.T) {
	idle := newIdleSessions(time.Now)
	blocked, returned := make(chan struct{}), make(chan struct{})
	writer := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		defer close(returned)
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(blocked)
		chunk := make([]byte, 1<<20)
		for {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	})
	transport := mcpserver.NewStreamableHTTPServer(mcpserver.NewMCPServer("idle", "1"))
	s := &Server{logger: zap.NewNop()}
	hs := httptest.NewServer(s.mcpLoggingHandler(idle.guard(transport, writer, nil)))
	t.Cleanup(func() { closeHTTPFixture(hs) })
	req, err := http.NewRequest(http.MethodGet, hs.URL, http.NoBody)
	require.NoError(t, err)
	sid := "mcp-session-" + uuid.NewString()
	req.Header.Set(mcpserver.HeaderKeySessionID, sid)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	<-blocked
	idle.mu.Lock()
	idle.live[sid].lastDone = time.Now().Add(-liveSessionIdleTTL)
	idle.mu.Unlock()
	idle.sweep()
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("the blocked stream outlived its session")
	}
}

func TestSessionIdle_DeleteAfterTheWindowIsUnknown(t *testing.T) {
	f := newIdleFixture(t)
	sid := f.initialize()
	f.pass(liveSessionIdleTTL)
	status, _ := f.send(http.MethodDelete, sid, "")
	assert.Equal(t, http.StatusNotFound, status)
	assert.EqualValues(t, 1, f.ended.Load())
}

func TestSessionIdle_RetentionIsBounded(t *testing.T) {
	f := newIdleFixture(t)
	for range 20 {
		f.initialize()
	}
	require.Equal(t, 20, f.live())
	f.pass(liveSessionIdleTTL)
	f.idle.sweep()
	assert.Zero(t, f.live())

	f.idle.mu.Lock()
	for i := range maxExpiredSessionIDs + 5 {
		f.idle.rememberExpiredLocked(fmt.Sprint(i))
	}
	assert.Len(t, f.idle.expired, maxExpiredSessionIDs)
	f.idle.mu.Unlock()
}

// Every local mount's sessions are tracked; TestAllStreamableMounts… counts
// the remote one.
func TestSessionIdle_CoversEveryMount(t *testing.T) {
	gw := newFwdUpstream(t)
	env := startFwdEnv(t, []*config.ServerConfig{fwdServerCfg("gw", gw.URL)}, func(cfg *config.Config, _ string) {
		cfg.Profiles = []config.ProfileConfig{{Name: "fwd", Servers: []string{"gw"}, Unannotated: "as_read"}}
	})
	idle := env.proxyServer.idleSessions
	for _, path := range []string{"/mcp", "/mcp/all", "/mcp/code", "/mcp/call", "/mcp/p/fwd", "/mcp/s/gw", "/v1/tool_code"} {
		sid := newRawEraClient(t, env.baseURL()+path, legacyEra()).sessionID
		idle.mu.Lock()
		s := idle.live[sid]
		if s != nil {
			s.lastDone = s.lastDone.Add(-liveSessionIdleTTL)
		}
		idle.mu.Unlock()
		require.NotNilf(t, s, "%s does not track its sessions", path)
		req, err := http.NewRequest(http.MethodPost, env.baseURL()+path, strings.NewReader(`{"jsonrpc":"2.0","id":9,"method":"ping"}`))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(mcpserver.HeaderKeySessionID, sid)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equalf(t, http.StatusNotFound, resp.StatusCode, "%s", path)
	}
}
