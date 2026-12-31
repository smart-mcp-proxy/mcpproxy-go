package managed

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// waitProbe runs the probe an ambiguous failure starts and waits for its verdict.
func waitProbe(t *testing.T, mc *Client) {
	t.Helper()
	mc.applyRequestFailure(context.Background(), transport.NewError(io.EOF), mc.ConnectionEpoch())
	require.Eventually(t, func() bool { return !mc.ambiguousProbeInFlight.Load() }, 10*time.Second, time.Millisecond)
}

// A server that answers the ping with an error is alive, whatever the words.
func TestLiveness_ErrorAnswerToPingIsAlive(t *testing.T) {
	for name, check := range map[string]func(*testing.T, *Client){
		"probe":        waitProbe,
		"health check": func(_ *testing.T, mc *Client) { mc.performHealthCheck() },
	} {
		t.Run(name, func(t *testing.T) {
			up := newFlakyUpstream(t)
			mc := connectedManagedTestClient(t, up.URL)
			up.answerPingWithError("storage backend: connection refused")
			check(t, mc)
			assert.Equal(t, types.StateReady, mc.StateManager.GetState())
			assert.Zero(t, mc.consecutiveHealthFailures.Load())
		})
	}
}

// An expired session is recovered by the probe, not taken for a dead server.
func TestLivenessProbe_ExpiredSessionIsRecovered(t *testing.T) {
	mc, up := newSessionClient(t)
	up.forget()
	waitProbe(t, mc)
	assert.Equal(t, types.StateReady, mc.StateManager.GetState())
	assert.Equal(t, int64(1), mc.SessionReinitCount())
}

// A failure of a connection that was replaced says nothing about the new one.
func TestLivenessProbe_NotForAReplacedConnection(t *testing.T) {
	mc := newTestClientForHealth(t)
	prober := newRecordingProber(nil)
	mc.healthProbe = prober
	mc.applyRequestFailure(context.Background(), transport.NewError(io.EOF), mc.ConnectionEpoch()-1)
	require.Eventually(t, func() bool { return !mc.ambiguousProbeInFlight.Load() }, time.Second, time.Millisecond)
	assert.Zero(t, prober.pingCount())
}

// sseUpstream is a real legacy SSE server whose event streams can be ended
// while the server itself stays up.
type sseUpstream struct {
	*httptest.Server
	mu      sync.Mutex
	streams []context.CancelFunc
}

func newSSEUpstream(t *testing.T) *sseUpstream {
	t.Helper()
	u := &sseUpstream{}
	inner := mcpserver.NewSSEServer(mcpserver.NewMCPServer("sse-up", "0", mcpserver.WithToolCapabilities(true)))
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			u.mu.Lock()
			u.streams = append(u.streams, cancel)
			u.mu.Unlock()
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

func newSSEClient(t *testing.T, up *sseUpstream) *Client {
	t.Helper()
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	cfg := &config.ServerConfig{Name: "sse", Protocol: "sse", URL: up.URL + "/sse", Enabled: true}
	mc, err := NewClient("sse", cfg, zap.NewNop(), nil, &config.Config{}, nil, secret.NewTestWildcardResolver())
	require.NoError(t, err)
	t.Cleanup(func() { _ = mc.Disconnect() })
	return mc
}

func requireStreamLoss(t *testing.T, mc *Client) {
	t.Helper()
	require.Eventually(t, func() bool { return mc.StateManager.GetState() == types.StateError }, 5*time.Second, 5*time.Millisecond,
		"no answer can arrive without the event stream")
	info := mc.StateManager.GetConnectionInfo()
	assert.ErrorContains(t, info.LastError, "SSE event stream lost")
	assert.True(t, info.NetworkFailure, "the connectivity watcher must see it")
	assert.Equal(t, 1, info.RetryCount)
}

// Every answer of a legacy SSE server arrives on its event stream: once that
// is lost the server is marked at once, not after a request waited a minute.
func TestSSEStreamLost_MarksServerAndReconnects(t *testing.T) {
	up := newSSEUpstream(t)
	mc := newSSEClient(t, up)
	require.NoError(t, mc.Connect(tctx(t)))

	up.endStreams()
	requireStreamLoss(t, mc)

	require.NoError(t, mc.TryReconnectSync(tctx(t)))
	require.NoError(t, mc.probeLiveness(tctx(t), mc.coreClient), "the new stream carries answers")
	assert.Equal(t, types.StateReady, mc.StateManager.GetState())
}

// A stream lost after the handshake but before the client is Ready is noticed.
func TestSSEStreamLost_BeforeReady(t *testing.T) {
	up := newSSEUpstream(t)
	mc := newSSEClient(t, up)
	hook := func() {
		up.endStreams()
		require.Eventually(t, func() bool { return mc.coreClient.SSEStreamLost() != nil }, 5*time.Second, time.Millisecond)
	}
	mc.connectAfterDial.Store(&hook)
	require.NoError(t, mc.Connect(tctx(t)))
	requireStreamLoss(t, mc)
}

// Closing the connection on purpose is not a loss.
func TestSSEStreamLost_NotOnDisconnect(t *testing.T) {
	up := newSSEUpstream(t)
	mc := newSSEClient(t, up)
	require.NoError(t, mc.Connect(tctx(t)))
	require.NoError(t, mc.Disconnect())
	up.endStreams()
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, types.StateDisconnected, mc.StateManager.GetState())
}

func resetByPeer(op string) error {
	return &net.OpError{Op: op, Net: "tcp", Err: errors.New("connection reset by peer")}
}

// A probe that does not show a broken connection leaves the server alone; the
// health check keeps counting.
func TestLivenessProbe_WeakEvidenceDoesNotEvict(t *testing.T) {
	for name, err := range map[string]error{
		"gateway quotes one dead backend": transport.NewError(errors.New("request failed with status 502: upstream connection refused")),
		"session renewed, listing failed": errors.Join(transport.NewError(transport.ErrSessionTerminated), errors.New("inventory unavailable")),
	} {
		t.Run(name, func(t *testing.T) {
			mc := newTestClientForHealth(t)
			prober := newRecordingProber(err)
			mc.healthProbe = prober
			waitProbe(t, mc)
			require.Equal(t, 1, prober.pingCount())
			assert.Equal(t, types.StateReady, mc.StateManager.GetState())
		})
	}
}

// A server that is gone while its session is renewed is still found.
func TestLivenessProbe_RefusedSessionRecoveryEvicts(t *testing.T) {
	mc := newTestClientForHealth(t)
	mc.healthProbe = newRecordingProber(errors.Join(transport.NewError(transport.ErrSessionTerminated),
		&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}))
	waitProbe(t, mc)
	assert.Equal(t, types.StateError, mc.StateManager.GetState())
}

// An error answer to a ping ends a run of missed pings.
func TestHealthCheck_ErrorAnswerResetsMisses(t *testing.T) {
	mc := newTestClientForHealth(t)
	missed, answered := transport.NewError(context.DeadlineExceeded), errors.New("ping not supported")
	for range healthCheckFailureThreshold {
		mc.healthProbe = &fakeProber{pingErr: missed}
		mc.performHealthCheck()
		mc.healthProbe = &fakeProber{pingErr: answered}
		mc.performHealthCheck()
	}
	assert.Equal(t, types.StateReady, mc.StateManager.GetState())
}
