package managed

import (
	"context"
	"errors"
	"fmt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// wakeFlightState is the single wake of a sleeping server (Spec 144, review
// follow-up). It exists from the moment the wake starts, before dialing, until
// the initiating route finished its post-wake checks (tool re-check, prompt
// scan and approval, resource refresh and publication) or the wake failed.
//
// A failed wake is retained in this state carrying its error until the next
// successful connect of the client: every caller arriving meanwhile gets the
// stored failure instead of starting a second dial.
//
// A wake is set only by the sleeper wake path, never by an ordinary
// reconnect_on_use, a health-loop reconnect or a supervisor connect.
type wakeFlightState struct {
	// connectDone is closed when the connect attempt settled (success or
	// failure). The initiating route waits on it under its own context; a
	// context expiry abandons only its wait, never the shared connect.
	connectDone    chan struct{}
	connectSettled bool
	connectEpoch   int64
	connectErr     error

	// settled is closed when joiners may proceed: after the initiating route
	// finished its post-wake checks (Complete), or immediately when the
	// connect failed or was refused.
	settled       chan struct{}
	settledClosed bool
	settledEpoch  int64
	settledErr    error

	// failed marks a connect failure: the flight stays set (IsWakeInFlight)
	// until any successful connect clears it.
	failed bool
	// abandoned marks that the initiating route stopped waiting (its context
	// expired). The shared connect keeps running; a successful connect
	// releases the flight on its own.
	abandoned bool
}

func (s *wakeFlightState) settleLocked(epoch int64, err error) {
	if s.settledClosed {
		return
	}
	s.settledClosed = true
	s.settledEpoch = epoch
	s.settledErr = err
	close(s.settled)
}

// WakeFlight is a handle on one wake of a sleeping server. The handle returned
// with owner=true belongs to the initiating route: it runs the connect, waits
// on WaitConnect under its own context, and calls Complete after its post-wake
// checks (on success and on a per-route refusal). A joiner's handle must not
// call Complete.
type WakeFlight struct {
	mc    *Client
	state *wakeFlightState
	owner bool
}

// Owner reports whether this handle belongs to the initiating route.
func (f *WakeFlight) Owner() bool { return f != nil && f.owner }

// BeginWakeFlight starts the client's single wake flight or returns the one
// already in flight. The bool reports whether the caller owns the flight (it
// must run the connect through FinishConnect and call Complete after its
// post-wake checks). A failed flight is returned too: its stored error is what
// every caller gets until the next successful connect.
func (mc *Client) BeginWakeFlight() (*WakeFlight, bool) {
	mc.wakeFlightMu.Lock()
	defer mc.wakeFlightMu.Unlock()
	if st := mc.wakeFlight; st != nil {
		return &WakeFlight{mc: mc, state: st}, false
	}
	st := &wakeFlightState{
		connectDone: make(chan struct{}),
		settled:     make(chan struct{}),
	}
	mc.wakeFlight = st
	return &WakeFlight{mc: mc, state: st, owner: true}, true
}

// IsWakeInFlight reports whether a wake is running, is finishing its post-wake
// checks, or is retained in its failed state until the next successful
// connect. It is the admission signal for a second caller: a wake in flight is
// joined, never refused and never duplicated.
func (mc *Client) IsWakeInFlight() bool {
	if mc == nil {
		return false
	}
	mc.wakeFlightMu.Lock()
	defer mc.wakeFlightMu.Unlock()
	return mc.wakeFlight != nil
}

// JoinWakeFlight waits on the wake in flight, if any, under the caller's
// context. joined is false when no wake is in flight. On a failed wake the
// stored error is returned; on success the connection epoch the wake opened is
// returned after the initiating route completed its post-wake checks, so a
// resource reader finds the refreshed listing published.
func (mc *Client) JoinWakeFlight(ctx context.Context) (epoch int64, joined bool, err error) {
	if mc == nil {
		return 0, false, nil
	}
	mc.wakeFlightMu.Lock()
	st := mc.wakeFlight
	if st == nil {
		mc.wakeFlightMu.Unlock()
		return 0, false, nil
	}
	f := &WakeFlight{mc: mc, state: st}
	mc.wakeFlightMu.Unlock()
	epoch, err = f.waitSettled(ctx)
	return epoch, true, err
}

// WaitConnect waits for the connect phase of the flight under ctx. waitErr is
// non-nil when ctx ended first (the caller abandons its wait, not the wake).
func (f *WakeFlight) WaitConnect(ctx context.Context) (epoch int64, connectErr, waitErr error) {
	select {
	case <-f.state.connectDone:
		return f.state.connectEpoch, f.state.connectErr, nil
	default:
	}
	select {
	case <-f.state.connectDone:
		return f.state.connectEpoch, f.state.connectErr, nil
	case <-ctx.Done():
		return 0, nil, fmt.Errorf("timed out waiting for the wake connect: %w", ctx.Err())
	}
}

func (f *WakeFlight) waitSettled(ctx context.Context) (int64, error) {
	select {
	case <-f.state.settled:
		return f.state.settledEpoch, f.state.settledErr
	default:
	}
	select {
	case <-f.state.settled:
		return f.state.settledEpoch, f.state.settledErr
	case <-ctx.Done():
		return 0, fmt.Errorf("timed out waiting for the wake to settle: %w", ctx.Err())
	}
}

// FinishConnect records the connect outcome of the wake. A ServiceWait is a
// refusal, never a failed wake: the flight is cleared and the server stays
// sleeping. Any other failure keeps the flight set in its failed state until
// the next successful connect. A success with an abandoned owner releases the
// flight; otherwise the owner keeps it until Complete.
func (f *WakeFlight) FinishConnect(epoch int64, err error) {
	if f == nil || f.mc == nil {
		return
	}
	mc := f.mc
	mc.wakeFlightMu.Lock()
	defer mc.wakeFlightMu.Unlock()
	st := f.state
	if st.connectSettled {
		return
	}
	st.connectSettled = true
	st.connectEpoch, st.connectErr = epoch, err
	var wait *types.ServiceWait
	serviceWait := err != nil && errors.As(err, &wait)
	if err != nil && !serviceWait {
		st.failed = true
	}
	close(st.connectDone)
	switch {
	case err != nil:
		st.settleLocked(0, err)
		if serviceWait && mc.wakeFlight == st {
			mc.wakeFlight = nil
		}
	case st.abandoned:
		st.settleLocked(epoch, nil)
		if mc.wakeFlight == st {
			mc.wakeFlight = nil
		}
	}
}

// Complete releases the flight after the initiating route's post-wake checks,
// on success and on a per-route refusal alike. Joiners proceed with the
// connection epoch; each runs its own post-wake checks.
func (f *WakeFlight) Complete() {
	if f == nil || f.mc == nil {
		return
	}
	mc := f.mc
	mc.wakeFlightMu.Lock()
	defer mc.wakeFlightMu.Unlock()
	st := f.state
	if st.failed {
		return
	}
	if !st.connectSettled {
		// The owner gave up before the connect outcome: the connect keeps
		// running and a later success releases the flight.
		st.abandoned = true
		return
	}
	st.settleLocked(st.connectEpoch, nil)
	if mc.wakeFlight == st {
		mc.wakeFlight = nil
	}
}

// Abandon stops the initiating route's interest without cancelling the shared
// wake: the connect keeps running on its own context. A success already
// observed releases the flight now; a success still to come releases it at
// the connect edge, and a failure leaves the flight in its failed state.
func (f *WakeFlight) Abandon() {
	if f == nil || f.mc == nil {
		return
	}
	mc := f.mc
	mc.wakeFlightMu.Lock()
	defer mc.wakeFlightMu.Unlock()
	st := f.state
	st.abandoned = true
	if st.connectSettled && !st.failed {
		st.settleLocked(st.connectEpoch, nil)
		if mc.wakeFlight == st {
			mc.wakeFlight = nil
		}
	}
}

// onConnectSuccessWakeFlight runs at the connect edge of this client (every
// successful Connect). A failed wake is cleared here: it was retained only
// until the next successful connect. A flight its owner abandoned is released
// here too (deferred release on connect).
func (mc *Client) onConnectSuccessWakeFlight(epoch int64) {
	mc.wakeFlightMu.Lock()
	defer mc.wakeFlightMu.Unlock()
	st := mc.wakeFlight
	if st == nil {
		return
	}
	switch {
	case st.failed:
		mc.wakeFlight = nil
	case st.abandoned:
		st.settleLocked(epoch, nil)
		mc.wakeFlight = nil
	}
}
