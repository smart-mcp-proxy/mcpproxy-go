package managed

import (
	"context"
	"math/rand/v2"
	"time"

	"go.uber.org/zap"
)

// Every answer of a legacy SSE server arrives on its event stream, so a lost
// stream is a lost connection. Some proxies end long streams as a matter of
// course while the server is fine. A client therefore reconnects about a
// second later and shows no error unless that fails.

// maxFastSSEReconnects is how many streams may be lost in a row, each before
// its connection settled, before the client is marked failed and left to the
// health check's slower reconnects.
const maxFastSSEReconnects = 3

// Vars, not consts, so tests need not wait. sseReconnectUnit is the wait after
// the first loss (it doubles with each further one); a connection that lived
// for sseStreamSettled clears the losses before it.
var (
	sseReconnectUnit = time.Second
	sseStreamSettled = time.Minute
)

// sseReconnectDelay is the wait after the n-th loss in a row, give or take a
// fifth so that servers behind one proxy do not reconnect together.
func sseReconnectDelay(n int) time.Duration {
	base := sseReconnectUnit << (n - 1)
	return base*4/5 + rand.N(base*2/5+1) //nolint:gosec // jitter, not a secret
}

// sseRecovery is the state of reconnects after a lost stream. Guarded by
// Client.mu.
type sseRecovery struct {
	// stop is closed to call off the pending reconnect; nil when none is.
	stop        chan struct{}
	losses      int // in a row, see sseStreamSettled
	connectedAt time.Time
}

// cancel calls off a pending reconnect.
func (r *sseRecovery) cancel() {
	if r.stop != nil {
		close(r.stop)
		r.stop = nil
	}
}

// connected notes a new connection, opened by the pending reconnect itself
// (by is its stop channel) or by someone else, which makes that one needless.
func (r *sseRecovery) connected(by <-chan struct{}) {
	if r.stop != nil && by == r.stop {
		r.stop = nil
	}
	r.cancel()
	r.connectedAt = time.Now()
}

// sseStreamLostLocked schedules a reconnect after the stream of connection
// generation epoch was lost. The caller holds mc.mu, as Disconnect does: a
// disconnect either came first (the epoch moved) or calls this off.
func (mc *Client) sseStreamLostLocked(err error, epoch int64) {
	r := &mc.sseRecovery
	if mc.retired.Load() || mc.unregistered.Load() || !mc.IsConnected() || mc.connectionEpoch.Load() != epoch || r.stop != nil {
		return
	}
	if time.Since(r.connectedAt) >= sseStreamSettled {
		r.losses = 0
	}
	r.losses++
	if r.losses > maxFastSSEReconnects {
		mc.setErrorIfCurrentConnection(err, epoch)
		return
	}
	stop := make(chan struct{})
	r.stop = stop
	go mc.reconnectSSEStream(err, epoch, sseReconnectDelay(r.losses), stop)
}

func (mc *Client) reconnectSSEStream(lost error, epoch int64, delay time.Duration, stop chan struct{}) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-stop:
		return
	case <-timer.C:
	}
	// A rate-limited server said when to come back (#1040). Until then it is
	// marked below, and the health check waits for that time.
	mc.syncRetryAfterFromTransport()
	if !time.Now().Before(mc.StateManager.RetryAfter()) {
		mc.logger.Info("Reconnecting after the SSE event stream was lost",
			zap.String("server", mc.GetConfig().Name),
			zap.NamedError("lost", lost))
		mc.tryReconnectWithin(context.Background(), stop)
	}

	mc.mu.Lock()
	defer mc.mu.Unlock()
	if mc.sseRecovery.stop == stop {
		mc.sseRecovery.stop = nil
	}
	// The reconnect was not allowed to run (rate limited, or a service the
	// server needs is not ready): do not stay Ready on a connection that cannot answer.
	mc.setErrorIfCurrentConnection(lost, epoch)
}
