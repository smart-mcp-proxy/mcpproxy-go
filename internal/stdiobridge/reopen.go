package stdiobridge

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"math/big"
	"slices"
	"strings"
	"time"
)

// Re-opening an expired idle session (GH #2462). The core ends an HTTP session
// after 30 idle minutes. When a 404 reports that and nothing the client sent is
// still unanswered, the bridge opens a new session on the same target by
// replaying the client's own initialize and notifications/initialized. Every
// other loss (requests in flight, a core restart, session state that would have
// to be replayed, FR-009b) still ends the bridge: see sessionLost.

// minReopenInterval bounds re-opening: a session lost sooner than this after
// its re-open was complete did not expire idle, so the bridge ends instead of looping.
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
	var undelivered *pending
	if gone { // a trusted core's 404 is an answer from before dispatch
		undelivered = self
	}
	b.requeueLocked(undelivered)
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
	if !b.reopenedAt.IsZero() && time.Since(b.reopenedAt) < b.o.ReopenInterval {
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

// requeueLocked puts the messages of the ending generation that were provably
// not delivered back at the head of the queue, in stdin order, to be sent once
// more on the next session (FR-009). It runs with the cutover, so no later
// message can overtake them. One that does not fit FR-007's limits is answered
// as not delivered by its worker.
func (b *Bridge) requeueLocked(undelivered *pending) {
	var again []*pending
	for p := range b.dispatched {
		if p.gen != b.gen || p.done || p.cancelled || p.resent {
			continue
		}
		if !p.ex.fenceIfUnwritten() && p != undelivered {
			continue
		}
		again = append(again, p)
	}
	slices.SortFunc(again, func(x, y *pending) int { return cmp.Compare(x.seq, y.seq) })
	for i, p := range again {
		if len(b.queue)+i >= maxHeldMessages || b.queueBytes+len(p.msg.raw) > maxHeldBytes {
			again = again[:i]
			break
		}
		p.done, p.requeued = true, true
		again[i] = &pending{msg: p.msg, request: p.request, resent: true}
		if p.request {
			b.pending[p.msg.idKey] = again[i]
		}
		b.queueBytes += len(p.msg.raw)
	}
	b.queue = append(again, b.queue...)
}

// startReopenLocked starts the re-open an expired session waits for, once.
func (b *Bridge) startReopenLocked() {
	if !b.awaitReopen || !b.inflight.add() {
		return
	}
	b.awaitReopen = false
	// Capture the old session headers when the core did not prove the session
	// gone (for example a gateway in front of --url returned 404 while the
	// backend still holds the session). DELETE is sent only after the replayed
	// initialize confirms the same instance is still behind t (GH #2466).
	var oldSess sessionHeaders
	if !b.sessionGone && b.sess.id != "" {
		oldSess = b.sess
	}
	// The instance stays pinned: the idle case is the same core. A connection
	// or an answer of another one ends the bridge (tryInitialize).
	b.sess, b.sessionGone = sessionHeaders{instance: b.sess.instance}, false
	b.phase = phaseHandshake
	t := b.target
	p := &pending{msg: b.initReq.msg, request: true, done: true, replay: true, msgInitialized: b.initializedMsg}
	go func() {
		defer b.inflight.Done()
		b.reopen(p, t, oldSess)
	}()
}

// reopen replays the handshake on t, the target the session was made on: the
// transport kinds grant different authority, so it never moves to another one.
// It retries within --wait only while nothing was delivered.
//
// Re-opens run one at a time, each to the end of its cleanup DELETE. The core
// may give a later session the id that DELETE names, so a newer re-open must
// not initialize while it is on the wire (it lasts at most deleteTimeout).
func (b *Bridge) reopen(p *pending, t *target, oldSess sessionHeaders) {
	b.reopenMu.Lock()
	defer b.reopenMu.Unlock()
	deadline := time.Now().Add(b.o.Wait)
	backoff := sweepBackoffMin
	for !b.stopping() {
		at := attemptTimeout
		if b.o.Wait > 0 {
			at = min(at, time.Until(deadline))
		}
		attemptEnd := time.Now().Add(at)
		ready := at > 0
		// With a pinned instance the IPC dialer checks /ready on the initialize's
		// own connection and tells a replaced core from one that is not ready.
		checkedOnDial := t.cand.Kind == KindIPC && b.sessionInstance() != ""
		if ready && t.cand.Kind != KindExplicit && !checkedOnDial {
			ctx, cancel := context.WithDeadline(b.reqCtx, attemptEnd)
			ready = t.ready(ctx, b.userAgent)
			cancel()
		}
		if left := time.Until(attemptEnd); ready && left > 0 {
			if currentID, done := b.tryInitialize(p, t, left); done {
				if oldSess.id != "" && oldSess.id != currentID && !b.stopping() {
					b.deleteSessionTarget(t, oldSess)
				}
				return
			}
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
	decode := func(raw []byte, dst *contract) bool {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		return dec.Decode(dst) == nil
	}
	var a, c contract
	if !decode(first, &a) || !decode(again, &c) {
		return false
	}
	if a.ProtocolVersion != c.ProtocolVersion {
		return false
	}
	return jsonValuesEqual(a.Capabilities, c.Capabilities)
}

func jsonValuesEqual(a, b any) bool {
	switch av := a.(type) {
	case nil:
		return b == nil
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case json.Number:
		bv, ok := b.(json.Number)
		if !ok {
			return false
		}
		ra, oka := new(big.Rat).SetString(string(av))
		rb, okb := new(big.Rat).SetString(string(bv))
		if oka && okb {
			return ra.Cmp(rb) == 0
		}
		return av == bv
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !jsonValuesEqual(av[i], bv[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, val := range av {
			bval, exists := bv[k]
			if !exists || !jsonValuesEqual(val, bval) {
				return false
			}
		}
		return true
	default:
		return a == b
	}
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
			m, err := parseFrame([]byte(`{"jsonrpc":"2.0","method":"notifications/`+name+`/list_changed"}`), b.o.Credential)
			if err == nil {
				b.serverNotification(m, gen, b.reqCtx.Done()) // with its credential check
			}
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
