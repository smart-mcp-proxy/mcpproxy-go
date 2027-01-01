package managed

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// sseUpstream is a real legacy SSE server whose event streams can be ended
// while the server itself stays up, as a proxy that recycles them does.
type sseUpstream struct {
	*httptest.Server
	called    chan struct{} // the tool "slow" was entered
	rateLimit atomic.Bool   // answer every POST with 429 and Retry-After

	mu      sync.Mutex
	streams []context.CancelFunc
	opened  int
	down    bool
}

func newSSEUpstream(t *testing.T) *sseUpstream {
	t.Helper()
	u := &sseUpstream{called: make(chan struct{}, 1)}
	srv := mcpserver.NewMCPServer("sse-up", "0", mcpserver.WithToolCapabilities(true))
	srv.AddTool(mcp.NewTool("slow"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		u.called <- struct{}{}
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
		return mcp.NewToolResultText("late"), nil
	})
	inner := mcpserver.NewSSEServer(srv)
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && u.rateLimit.Load() {
			w.Header().Set("Retry-After", "60")
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		if r.Method == http.MethodGet {
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			u.mu.Lock()
			u.opened++
			down := u.down
			u.streams = append(u.streams, cancel)
			u.mu.Unlock()
			if down {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
			r = r.WithContext(ctx)
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { closeHTTPFixture(u.Server) })
	return u
}

func (u *sseUpstream) endStreams() {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, end := range u.streams {
		end()
	}
	u.streams = nil
}

func (u *sseUpstream) goDown() {
	u.mu.Lock()
	u.down = true
	u.mu.Unlock()
	u.endStreams()
}

func (u *sseUpstream) streamsOpened() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.opened
}

// setSSETiming shrinks the wait before a reconnect, and sets how long a
// connection must have lived to clear earlier losses.
func setSSETiming(t *testing.T, unit, settled time.Duration) {
	t.Helper()
	oldUnit, oldSettled := sseReconnectUnit, sseStreamSettled
	sseReconnectUnit, sseStreamSettled = unit, settled
	t.Cleanup(func() { sseReconnectUnit, sseStreamSettled = oldUnit, oldSettled })
}

// stateLog records every state the client was in.
type stateLog struct {
	mu   sync.Mutex
	seen []types.ConnectionState
}

func (l *stateLog) states() []types.ConnectionState {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]types.ConnectionState(nil), l.seen...)
}

func newSSEClient(t *testing.T, up *sseUpstream) (*Client, *stateLog) {
	t.Helper()
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	cfg := &config.ServerConfig{Name: "sse", Protocol: "sse", URL: up.URL + "/sse", Enabled: true}
	mc, err := NewClient("sse", cfg, zap.NewNop(), nil, &config.Config{}, nil, secret.NewTestWildcardResolver())
	require.NoError(t, err)
	log := &stateLog{}
	mc.StateManager.SetTransitionObserver(func(tr types.Transition) {
		log.mu.Lock()
		defer log.mu.Unlock()
		log.seen = append(log.seen, tr.To)
	})
	t.Cleanup(func() { _ = mc.Disconnect() })
	return mc, log
}

func requireReconnected(t *testing.T, mc *Client, oldEpoch int64) {
	t.Helper()
	require.Eventually(t, func() bool { return mc.ConnectionEpoch() != oldEpoch && mc.IsConnected() },
		10*time.Second, time.Millisecond)
	require.NoError(t, mc.probeLiveness(tctx(t), mc.coreClient), "the new stream carries answers")
}

func requireFailed(t *testing.T, mc *Client) {
	t.Helper()
	require.Eventually(t, func() bool { return mc.StateManager.GetState() == types.StateError }, 10*time.Second, time.Millisecond)
}

// A proxy that recycles the stream again and again never makes the server
// look failed.
func TestSSEStreamLost_RecycledStreamNeverShowsFailed(t *testing.T) {
	setSSETiming(t, 10*time.Millisecond, 0)
	up := newSSEUpstream(t)
	mc, log := newSSEClient(t, up)
	require.NoError(t, mc.Connect(tctx(t)))
	for range 8 {
		epoch := mc.ConnectionEpoch()
		up.endStreams()
		requireReconnected(t, mc, epoch)
	}
	assert.NotContains(t, log.states(), types.StateError)
	assert.Equal(t, 9, up.streamsOpened(), "one reconnect per lost stream")
}

// A server that keeps dropping new streams is handed to the health check,
// which reconnects at its own pace.
func TestSSEStreamLost_FastReconnectsAreBounded(t *testing.T) {
	setSSETiming(t, time.Millisecond, time.Hour)
	up := newSSEUpstream(t)
	mc, _ := newSSEClient(t, up)
	require.NoError(t, mc.Connect(tctx(t)))
	for range maxFastSSEReconnects {
		epoch := mc.ConnectionEpoch()
		up.endStreams()
		requireReconnected(t, mc, epoch)
	}
	up.endStreams()
	requireFailed(t, mc)
	info := mc.StateManager.GetConnectionInfo()
	assert.ErrorContains(t, info.LastError, "SSE event stream lost")
	assert.True(t, info.NetworkFailure, "the connectivity watcher must see it")
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 1+maxFastSSEReconnects, up.streamsOpened())
}

// A server that is really down gets one fast attempt, then the usual backoff.
func TestSSEStreamLost_DownServerIsTriedOnce(t *testing.T) {
	setSSETiming(t, time.Millisecond, 0)
	up := newSSEUpstream(t)
	mc, _ := newSSEClient(t, up)
	require.NoError(t, mc.Connect(tctx(t)))
	up.goDown()
	requireFailed(t, mc)
	assert.Equal(t, 1, mc.StateManager.GetConnectionInfo().RetryCount)
	opened := up.streamsOpened()
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, opened, up.streamsOpened(), "the next attempt belongs to the health check")
}

// A disconnect while the reconnect waits wins, also right after a connect,
// when the health loop does not run yet.
func TestSSEStreamLost_DisconnectCancelsReconnect(t *testing.T) {
	setSSETiming(t, 100*time.Millisecond, 0)
	up := newSSEUpstream(t)
	mc, _ := newSSEClient(t, up)
	require.NoError(t, mc.Connect(tctx(t)))
	up.endStreams()
	require.Eventually(t, func() bool { return mc.coreClient.SSEStreamLost() != nil }, 5*time.Second, time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	require.NoError(t, mc.Disconnect())
	time.Sleep(300 * time.Millisecond)
	assert.Equal(t, types.StateDisconnected, mc.StateManager.GetState())
	assert.Equal(t, 1, up.streamsOpened())
}

// Closing the connection on purpose is not a loss.
func TestSSEStreamLost_NotOnDisconnect(t *testing.T) {
	setSSETiming(t, time.Millisecond, 0)
	up := newSSEUpstream(t)
	mc, _ := newSSEClient(t, up)
	require.NoError(t, mc.Connect(tctx(t)))
	require.NoError(t, mc.Disconnect())
	up.endStreams()
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, types.StateDisconnected, mc.StateManager.GetState())
	assert.Equal(t, 1, up.streamsOpened())
}

// A call whose answer was lost with the stream ends at the reconnect, and its
// failure does not mark the server.
func TestSSEStreamLost_CallInFlightEndsWithoutMarking(t *testing.T) {
	setSSETiming(t, 10*time.Millisecond, 0)
	up := newSSEUpstream(t)
	mc, log := newSSEClient(t, up)
	require.NoError(t, mc.Connect(tctx(t)))
	epoch := mc.ConnectionEpoch()
	done := make(chan error, 1)
	go func() { _, err := mc.CallTool(context.Background(), "slow", nil); done <- err }()
	<-up.called
	up.endStreams()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(4 * time.Second):
		t.Fatal("the call kept waiting for an answer that cannot come")
	}
	requireReconnected(t, mc, epoch)
	assert.NotContains(t, log.states(), types.StateError)
}

// A stream lost after the handshake but before the client is Ready is noticed.
func TestSSEStreamLost_BeforeReady(t *testing.T) {
	setSSETiming(t, 10*time.Millisecond, 0)
	up := newSSEUpstream(t)
	mc, log := newSSEClient(t, up)
	var once sync.Once
	hook := func() {
		once.Do(func() {
			up.endStreams()
			require.Eventually(t, func() bool { return mc.coreClient.SSEStreamLost() != nil }, 5*time.Second, time.Millisecond)
		})
	}
	mc.connectAfterDial.Store(&hook)
	require.NoError(t, mc.Connect(tctx(t)))
	require.Eventually(t, func() bool { return up.streamsOpened() == 2 && mc.IsConnected() }, 10*time.Second, time.Millisecond)
	require.NoError(t, mc.probeLiveness(tctx(t), mc.coreClient))
	assert.NotContains(t, log.states(), types.StateError)
}

// When the reconnect may not run (a service the server needs is not ready),
// the server must not stay Ready without a stream.
func TestSSEStreamLost_MarkedWhenReconnectCannotRun(t *testing.T) {
	setSSETiming(t, time.Millisecond, 0)
	up := newSSEUpstream(t)
	mc, _ := newSSEClient(t, up)
	require.NoError(t, mc.Connect(tctx(t)))
	mc.SetConnectGate(func([]string) *types.ServiceWait { return &types.ServiceWait{} })
	up.endStreams()
	requireFailed(t, mc)
}

func TestSSEReconnectDelay(t *testing.T) {
	for n, base := range map[int]time.Duration{1: time.Second, 2: 2 * time.Second, 3: 4 * time.Second} {
		seen := map[time.Duration]bool{}
		for range 50 {
			d := sseReconnectDelay(n)
			assert.GreaterOrEqual(t, d, base*8/10)
			assert.LessOrEqual(t, d, base*12/10)
			seen[d] = true
		}
		assert.Greater(t, len(seen), 1, "jittered, so servers behind one proxy do not reconnect together")
	}
}

// The reconnect closes the transport while the client is still Ready. A
// request that fails because of that must not mark the server.
func TestSSEStreamLost_OwnTeardownIsNotAFailure(t *testing.T) {
	setSSETiming(t, time.Millisecond, 0)
	up := newSSEUpstream(t)
	mc, log := newSSEClient(t, up)
	require.NoError(t, mc.Connect(tctx(t)))
	epoch := mc.ConnectionEpoch()
	hook := func() { mc.setErrorIfCurrentConnection(coreShapedTransportClosed(), epoch) }
	mc.reconnectMidTeardown.Store(&hook)
	up.endStreams()
	requireReconnected(t, mc, epoch)
	assert.NotContains(t, log.states(), types.StateError)
}

// A server that said when to come back is not reconnected before that.
func TestSSEStreamLost_HonoursRetryAfter(t *testing.T) {
	setSSETiming(t, time.Millisecond, 0)
	up := newSSEUpstream(t)
	mc, _ := newSSEClient(t, up)
	require.NoError(t, mc.Connect(tctx(t)))
	up.rateLimit.Store(true)
	_, err := mc.CallTool(tctx(t), "slow", nil)
	require.ErrorContains(t, err, "429")
	up.endStreams()
	requireFailed(t, mc)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 1, up.streamsOpened())
	assert.False(t, mc.ShouldRetry(), "the health check waits too")
}
