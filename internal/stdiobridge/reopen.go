package stdiobridge

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"time"
)

// Re-opening an expired idle session (GH #2462). The core ends an HTTP session
// after 30 idle minutes. When a 404 reports that and nothing the client sent is
// still unanswered, the bridge opens a new session on the same target by
// replaying the client's own initialize and notifications/initialized. Every
// other loss (requests in flight, a core restart, session state that would have
// to be replayed, FR-009b) still ends the bridge: see sessionLost.

// minReopenInterval bounds re-opening: a session lost sooner than this after it
// was re-opened did not expire idle, so the bridge ends instead of looping.
const minReopenInterval = time.Minute

// sessionExpired handles a 404 that reports the session of generation gen gone.
// self is the client message whose own answer it was (nil for the standalone
// stream or a control frame).
func (b *Bridge) sessionExpired(gen uint64, gone bool, self *pending) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if gen != b.gen || b.lost {
		return
	}
	if !b.canReopenLocked(self) {
		b.sessionLostLocked(gone)
		return
	}
	b.gen++
	b.gateOpen = false
	b.sessionGone = gone
	for ex := range b.live {
		ex.fenceIfUnwritten() // canReopenLocked: none of them was written
	}
	if b.streamCancel != nil {
		b.streamCancel()
		b.streamCancel = nil
	}
	for _, sr := range b.srvByBridge {
		b.retireLocked(sr)
	}
	b.reserved, b.reservedFIFO = map[[32]byte]struct{}{}, nil
	b.awaitReopen = true
	// A trusted core is asked for a new session at once, so an idle client
	// keeps receiving server messages; another target at the next client
	// message (FR-009a).
	if b.trusted || len(b.queue) > 0 {
		b.startReopenLocked()
	}
}

// canReopenLocked reports whether the loss is the idle case.
func (b *Bridge) canReopenLocked(self *pending) bool {
	if !b.gateOpen || b.hasState || b.stopping() {
		return false
	}
	// Wall clock: the target may have expired the session while this machine
	// slept, which the monotonic clock does not count.
	if !b.reopenedAt.IsZero() && time.Now().Round(0).Sub(b.reopenedAt) < b.o.ReopenInterval {
		return false
	}
	for ex := range b.live {
		if ex.possiblyWritten() {
			return false
		}
	}
	// A request whose exchange returned but which is not answered yet.
	for _, p := range b.pending {
		if p != self && p.sent && p.ex.possiblyWritten() {
			return false
		}
	}
	return true
}

// requeue holds a message that was provably not delivered to an expired
// session, to be sent once more on the next one (FR-009). It reports false
// when the message has to be answered now.
func (b *Bridge) requeue(p *pending) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p.gen == b.gen || p.done || p.cancelled || p.resent || b.lost || b.heldFailed || b.stopping() {
		return false
	}
	p.done = true // its cancellation, if one waits, is not sent
	again := &pending{msg: p.msg, request: p.request, resent: true}
	if p.request {
		b.pending[p.msg.idKey] = again
	}
	b.queue = append([]*pending{again}, b.queue...)
	b.queueBytes += len(p.msg.raw)
	b.startReopenLocked()
	b.queueCond.Broadcast()
	return true
}

// startReopenLocked starts the re-open an expired session waits for, once.
func (b *Bridge) startReopenLocked() {
	if !b.awaitReopen || !b.inflight.add() {
		return
	}
	b.awaitReopen = false
	b.sess, b.sessionGone = sessionHeaders{}, false
	b.phase = phaseHandshake
	b.reopenedAt = time.Now().Round(0)
	t := b.target
	p := &pending{msg: b.initReq.msg, request: true, done: true, replay: true, msgInitialized: b.initializedMsg}
	go func() {
		defer b.inflight.Done()
		b.reopen(p, t)
	}()
}

// reopen replays the handshake on t, the target the session was made on: the
// transport kinds grant different authority, so it never moves to another one.
// It retries within --wait only while nothing was delivered.
func (b *Bridge) reopen(p *pending, t *target) {
	deadline := time.Now().Add(b.o.Wait)
	backoff := sweepBackoffMin
	for !b.stopping() {
		at := attemptTimeout
		if b.o.Wait > 0 {
			at = min(at, time.Until(deadline))
		}
		attemptEnd := time.Now().Add(at)
		ready := at > 0
		if ready && t.cand.Kind != KindExplicit {
			ctx, cancel := context.WithDeadline(b.reqCtx, attemptEnd)
			ready = t.ready(ctx, b.userAgent)
			cancel()
		}
		if left := time.Until(attemptEnd); ready && left > 0 && b.tryInitialize(p, t, left) {
			return
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if !b.stopping() {
				b.terminate(&ExitError{Code: 1, Line: msgLostLine})
			}
			return
		}
		select {
		case <-time.After(min(backoff, remaining)):
		case <-b.stopSend:
			return
		}
		backoff = min(backoff*2, sweepBackoffMax)
	}
}

// sameContract reports whether a re-opened session offers the client what its
// first initialize answer did: the protocol version and the capabilities. The
// instructions may differ: the core lists the connected upstream servers there,
// and a session that did not expire would not have learned of the change either.
func sameContract(first, again []byte) bool {
	type contract struct {
		ProtocolVersion string `json:"protocolVersion"`
		Capabilities    any    `json:"capabilities"`
	}
	var a, c contract
	if json.Unmarshal(first, &a) != nil || json.Unmarshal(again, &c) != nil {
		return false
	}
	return reflect.DeepEqual(a, c)
}

// announceLists tells the client to list again after a re-open: changes made
// while no stream was open were not reported (FR-010).
func (b *Bridge) announceLists(gen uint64) {
	b.mu.Lock()
	result := b.initResult
	b.mu.Unlock()
	var init struct {
		Capabilities map[string]json.RawMessage `json:"capabilities"`
	}
	if json.Unmarshal(result, &init) != nil {
		return
	}
	for _, name := range []string{"tools", "prompts", "resources"} {
		var c struct {
			ListChanged bool `json:"listChanged"`
		}
		if json.Unmarshal(init.Capabilities[name], &c) == nil && c.ListChanged {
			frame := []byte(`{"jsonrpc":"2.0","method":"notifications/` + name + `/list_changed"}`)
			b.w.enqueue(outFrame{data: frame, gen: gen}, b.reqCtx.Done())
		}
	}
}

// noteState records that a client request may have changed state the core keeps
// per session. A new session would silently lack it and replaying it is not
// implemented (FR-009b), so such a session is not re-opened.
func (b *Bridge) noteState(p *pending, res exchangeResult) {
	switch res.kind {
	case resRelay:
		if res.resp.errorObj != nil || string(paramMember(res.resp.result, "isError")) == "true" {
			return
		}
	case resUncertain:
	default:
		return // refused or not delivered
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if p.request && changesState(p.msg, b.target.mcpURL.Path, b.trusted) {
		b.hasState = true
	}
}

func changesState(m *message, path string, trusted bool) bool {
	switch m.method {
	case "logging/setLevel", "resources/subscribe":
		return true
	case "tools/call":
		// On a trusted core's /mcp/s/<server> the name is an upstream tool's;
		// elsewhere behind a --url the mount is not provable.
		upstreamName := trusted && strings.HasPrefix(path, "/mcp/s/")
		return !upstreamName && decodeString(paramMember(m.params, "name")) == "set_profile"
	}
	return false
}
