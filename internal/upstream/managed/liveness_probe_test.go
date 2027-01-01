package managed

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
