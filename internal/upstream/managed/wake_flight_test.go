package managed

// wake_flight_test.go - unit tests for the wake flight state machine
// (Spec 144): one wake per sleeping server, set at wake start, cleared only
// after the initiating route's post-wake checks, failed wake retained until
// the next successful connect, callers join instead of redialing.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
	"go.uber.org/zap"
)

func newWakeFlightClient(t *testing.T) *Client {
	t.Helper()
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	cfg := &config.ServerConfig{Name: "wf", Protocol: "streamable-http", URL: "http://127.0.0.1:1", Enabled: true}
	mc, err := NewClient("wf", cfg, zap.NewNop(), nil, nil, nil, secret.NewTestWildcardResolver())
	require.NoError(t, err)
	t.Cleanup(func() { _ = mc.Disconnect() })
	return mc
}

// TestWakeFlightBeginJoinAndSettle: the initiating route owns the flight, a
// second caller joins it, and both proceed with the connection epoch once the
// owner finishes its post-wake checks (Complete).
func TestWakeFlightBeginJoinAndSettle(t *testing.T) {
	mc := newWakeFlightClient(t)

	flight, owned := mc.BeginWakeFlight()
	require.True(t, owned, "the first caller must own the flight")
	require.True(t, mc.IsWakeInFlight(), "the wake is in flight from the start")

	joined := make(chan struct{}, 1)
	go func() {
		epoch, joinedOk, err := mc.JoinWakeFlight(context.Background())
		require.NoError(t, err)
		require.True(t, joinedOk, "a wake in flight is joined")
		require.Equal(t, int64(7), epoch, "the joiner proceeds with the opened epoch")
		close(joined)
	}()

	// Give the joiner a moment to block on the unsettled flight.
	select {
	case <-joined:
		t.Fatal("the joiner must not proceed before the owner completes")
	case <-time.After(100 * time.Millisecond):
	}

	flight.FinishConnect(7, nil)
	flight.Complete()

	select {
	case <-joined:
	case <-time.After(15 * time.Second):
		t.Fatal("the joiner never proceeded after the owner completed")
	}
	assert.False(t, mc.IsWakeInFlight(), "the flight is cleared after the owner's post-wake checks")
}

// TestWakeFlightFailedRetainedUntilConnectSuccess: a failed wake stays set
// (IsWakeInFlight) carrying its error until the next successful connect;
// every caller meanwhile gets the stored failure.
func TestWakeFlightFailedRetainedUntilConnectSuccess(t *testing.T) {
	mc := newWakeFlightClient(t)

	flight, owned := mc.BeginWakeFlight()
	require.True(t, owned)

	connectErr := errors.New("upstream refused the dial")
	flight.FinishConnect(0, connectErr)
	assert.True(t, mc.IsWakeInFlight(), "a failed wake is retained until the next successful connect")

	// A caller arriving in the failed window gets the stored failure, no
	// second dial.
	epoch, joined, err := mc.JoinWakeFlight(context.Background())
	require.True(t, joined)
	require.ErrorIs(t, err, connectErr)
	require.Zero(t, epoch)

	// The next successful connect clears the failed flight.
	mc.onConnectSuccessWakeFlight(11)
	assert.False(t, mc.IsWakeInFlight(), "a successful connect clears the retained failure")
}

// TestWakeFlightServiceWaitClearsFlight: a ServiceWait (refusal) clears the
// flight at once; the server stays sleeping and no failure is retained.
func TestWakeFlightServiceWaitClearsFlight(t *testing.T) {
	mc := newWakeFlightClient(t)

	flight, _ := mc.BeginWakeFlight()
	wait := &types.ServiceWait{Service: "backend", Detail: "starting"}
	flight.FinishConnect(0, fmtServiceWait(wait))

	assert.False(t, mc.IsWakeInFlight(), "a ServiceWait is a refusal, never a failed wake")
	assert.False(t, mc.IsWakeInFlight())
}

// TestWakeFlightAbandonThenConnectSuccessReleases: the initiating route gives
// up (its context expires), the shared connect keeps running on its own
// context, and a later success releases the flight at the connect edge.
func TestWakeFlightAbandonThenConnectSuccessReleases(t *testing.T) {
	mc := newWakeFlightClient(t)

	flight, owned := mc.BeginWakeFlight()
	require.True(t, owned)
	flight.Abandon()
	assert.True(t, mc.IsWakeInFlight(), "abandoning the wait does not tear the wake down")

	// The connect keeps running and succeeds; the deferred release at the
	// connect edge clears the flight.
	flight.FinishConnect(9, nil)
	assert.False(t, mc.IsWakeInFlight(), "a success after abandon releases the flight at the connect edge")
}

// TestWakeFlightDoubleCompleteIdempotent: Complete is safe to call twice.
func TestWakeFlightDoubleCompleteIdempotent(t *testing.T) {
	mc := newWakeFlightClient(t)

	flight, _ := mc.BeginWakeFlight()
	flight.FinishConnect(3, nil)
	flight.Complete()
	assert.False(t, mc.IsWakeInFlight())

	// A second Complete must not panic or double-settle.
	flight.Complete()
	assert.False(t, mc.IsWakeInFlight())
}

// TestWakeFlightJoinCtxExpiryKeepsWake: a joiner whose context expires
// abandons only its own wait; the shared wake continues and a later success
// still releases the flight.
func TestWakeFlightJoinCtxExpiryKeepsWake(t *testing.T) {
	mc := newWakeFlightClient(t)

	flight, owned := mc.BeginWakeFlight()
	require.True(t, owned)

	joinerCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, _, err := mc.JoinWakeFlight(joinerCtx)
	require.Error(t, err, "the expiring joiner gets a deadline error")
	assert.True(t, mc.IsWakeInFlight(), "the shared wake survives one caller giving up")

	flight.FinishConnect(4, nil)
	flight.Complete()
	assert.False(t, mc.IsWakeInFlight())
}

// TestWakeFlightConcurrentJoinersAllSettle: many joiners wait on the same
// flight and all proceed together once the owner completes.
func TestWakeFlightConcurrentJoinersAllSettle(t *testing.T) {
	mc := newWakeFlightClient(t)

	flight, _ := mc.BeginWakeFlight()

	const joiners = 8
	done := make(chan struct{}, joiners)
	var wg sync.WaitGroup
	for i := 0; i < joiners; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			epoch, joined, err := mc.JoinWakeFlight(context.Background())
			require.NoError(t, err)
			require.True(t, joined)
			require.Equal(t, int64(42), epoch)
			done <- struct{}{}
		}()
	}

	select {
	case <-done:
		t.Fatal("joiners must not proceed before the owner completes")
	case <-time.After(100 * time.Millisecond):
	}

	flight.FinishConnect(42, nil)
	flight.Complete()

	wg.Wait()
	for i := 0; i < joiners; i++ {
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Fatalf("joiner %d never proceeded", i)
		}
	}
	assert.False(t, mc.IsWakeInFlight())
}

func fmtServiceWait(w *types.ServiceWait) error {
	return &serviceWaitErr{wait: w}
}

type serviceWaitErr struct {
	wait *types.ServiceWait
}

func (e *serviceWaitErr) Error() string { return "service wait: " + e.wait.Service }
func (e *serviceWaitErr) Unwrap() error { return e.wait }
