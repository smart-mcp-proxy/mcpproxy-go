// Package logrelay forwards an upstream's notifications/message (MCP log
// messages) to the MCP client sessions that are calling that upstream
// (GH #1968).
//
// A log message is not tied to a request, and one upstream connection is
// shared by every client. So a message goes only to the sessions that have a
// tools/call in flight on that connection when it arrives: a session got
// there through a call the proxy authorised, so it can see the server. A
// session with no call in flight, and so every session that cannot see the
// server, gets nothing. Each session gets at most one copy, filtered by the
// level it set with logging/setLevel. The level is never sent upstream, so no
// client can silence or flood the others.
package logrelay

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

const (
	// MaxRawDataBytes is the longest upstream data that is read at all, as
	// JSON text for non-string data; a longer message is dropped whole, so the
	// output policy always sees data whole and its work stays bounded.
	MaxRawDataBytes = 4096
	// MaxDataBytes caps the data forwarded with one message, after cleaning.
	MaxDataBytes = 1024
	// Burst and RatePerSecond bound how many messages one upstream connection
	// can forward: a burst, then a steady rate. The budget is shared by every
	// receiving session; a message nobody is calling to receive uses none.
	Burst         = 20
	RatePerSecond = 10
)

// Sink sends one message to one MCP client session. Key names the session:
// two calls in flight from the same session share one copy. Send must not
// block, and reports whether the message was sent. live reports whether the
// call is still in flight; Send checks it again after its own work on the
// data, just before the message goes out, and sends nothing once it is false.
type Sink struct {
	Key  string
	Send func(level mcp.LoggingLevel, data string, live func() bool) bool
}

type sinkKey struct{}

// WithSink returns ctx carrying the sink an upstream call started with it
// forwards log messages to.
func WithSink(ctx context.Context, s *Sink) context.Context {
	if s == nil {
		return ctx
	}
	return context.WithValue(ctx, sinkKey{}, s)
}

// SinkFrom returns the sink in ctx, or nil.
func SinkFrom(ctx context.Context) *Sink {
	s, _ := ctx.Value(sinkKey{}).(*Sink)
	return s
}

// SessionSink returns a sink for the MCP client session in ctx, or nil when
// ctx carries no initialized session that keeps a log level. Each message is
// sent with logger set to serverName and only when its level is at or above
// the session's level at that moment. clean, when not nil, gets the whole
// data text and returns what is sent; it must cut it with CapData after the
// output policy has seen it. Without clean the text is only cut. Data that
// ends up empty is not sent. known, when not nil, reports whether the proxy
// still knows a session id: a session it has forgotten gets error and above,
// whatever level it set before, since its stored level outlives the proxy's
// record of it.
func SessionSink(ctx context.Context, serverName string, clean func(string) string, known func(sessionID string) bool) *Sink {
	session := mcpserver.ClientSessionFromContext(ctx)
	if session == nil || !session.Initialized() {
		return nil
	}
	logging, ok := session.(mcpserver.SessionWithLogging)
	if !ok {
		return nil
	}
	id := session.SessionID()
	minLevel := func() mcp.LoggingLevel {
		if known != nil && !known(id) {
			return mcp.LoggingLevelError
		}
		return logging.GetLogLevel()
	}
	return &Sink{Key: id, Send: func(level mcp.LoggingLevel, data string, live func() bool) bool {
		if !level.ShouldSendTo(minLevel()) {
			return false
		}
		if clean != nil {
			data = clean(data)
		} else {
			data = CapData(data)
		}
		if data == "" {
			return false
		}
		n := mcp.JSONRPCNotification{
			JSONRPC: mcp.JSONRPC_VERSION,
			Notification: mcp.Notification{
				Method: string(mcp.MethodNotificationMessage),
				Params: mcp.NotificationParams{AdditionalFields: map[string]any{
					"level":  level,
					"logger": serverName,
					"data":   data,
				}},
			},
		}
		// The session's own calls come first, so nothing but the send follows
		// the last checks.
		if up, ok := session.(mcpserver.SessionWithStreamableHTTPConfig); ok {
			up.UpgradeToSSEWhenReceiveNotification()
		}
		ch := session.NotificationChannel()
		// Checked again right before the send: the session may have raised
		// its level, or the call ended, while the data was cleaned. Liveness
		// goes last, after the level lookup (which can wait on a lock).
		if !level.ShouldSendTo(minLevel()) || (live != nil && !live()) {
			return false
		}
		select {
		case ch <- n:
			return true
		default:
			return false
		}
	}}
}

// Registry holds the calls in flight on one upstream connection whose client
// sessions receive its log messages, and that connection's rate budget. The
// zero value is ready to use.
type Registry struct {
	mu     sync.Mutex
	calls  map[*call]struct{}
	dead   bool          // Cleared: registers nothing more
	credit time.Duration // send credit: one message costs msgCost
	refill time.Time     // when credit was last topped up; zero: never
	seq    uint64        // registration order, so sends go out in call order

	// Gate, when set, is asked before every send; false sends nothing more
	// (core: the connection started forwarding client headers).
	Gate func() bool

	now         func() time.Time // tests
	clearMarked func()           // tests: Clear marked every call closed
}

type call struct {
	mu     sync.Mutex // held while the sink sends; close waits for it
	seq    uint64
	sink   *Sink
	done   <-chan struct{}
	closed atomic.Bool // set under mu
}

// live reports whether c may still receive: not ended, context not done.
func (c *call) live() bool {
	if c.closed.Load() {
		return false
	}
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

func (r *Registry) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// Begin registers the call whose context is ctx. With no sink in ctx it
// registers nothing. end must be called when the call returns; after end
// returns the sink is never called again for this call. Once ctx is done the
// call gets nothing, even before end runs.
func (r *Registry) Begin(ctx context.Context) (end func()) {
	sink := SinkFrom(ctx)
	if sink == nil {
		return func() {}
	}
	c := &call{sink: sink, done: ctx.Done()}
	r.mu.Lock()
	if r.dead {
		r.mu.Unlock()
		return func() {}
	}
	r.seq++
	c.seq = r.seq
	if r.calls == nil {
		r.calls = make(map[*call]struct{})
	}
	r.calls[c] = struct{}{}
	r.mu.Unlock()
	return func() {
		// Closed first: a Dispatch that already picked c sees it closed.
		c.close()
		r.mu.Lock()
		delete(r.calls, c)
		r.mu.Unlock()
	}
}

// close marks c closed at once, so a send in progress fails its last check,
// then waits for that send to finish.
func (c *call) close() {
	c.closed.Store(true)
	c.mu.Lock()
	c.mu.Unlock() //nolint:staticcheck // SA2001: waits for a send in progress
}

// Clear forgets every call and registers none from then on; their sinks are
// never called again. It runs when the upstream connection goes away; the
// next connection gets a Registry of its own.
func (r *Registry) Clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Every call is marked closed first, so a dispatch paused on one call's
	// send skips all the others; then each send in progress is waited for.
	for c := range r.calls {
		c.closed.Store(true)
	}
	if r.clearMarked != nil {
		r.clearMarked()
	}
	for c := range r.calls {
		c.close()
	}
	r.calls = nil
	r.dead = true
}

// Len reports how many calls are registered.
func (r *Registry) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

// Dispatch forwards one notifications/message to every session with a call
// in flight, once per session, and reports how many sessions it was sent to.
// A message with an unknown level, without data, or with data longer than
// MaxRawDataBytes is dropped, as is one past the connection's rate budget;
// every message that has a live recipient when it arrives uses the budget.
func (r *Registry) Dispatch(n mcp.JSONRPCNotification) int {
	// The recipients are the calls in flight when the message arrived: the
	// snapshot comes before any work on the message, so a call that starts
	// later, or on the next connection after a Clear, never gets it.
	// Lock order is r.mu then c.mu; nothing takes them the other way round.
	r.mu.Lock()
	var recipients []*call
	for c := range r.calls {
		if c.live() {
			recipients = append(recipients, c)
		}
	}
	if len(recipients) == 0 {
		r.mu.Unlock()
		return 0
	}
	// The budget is taken before the message is read, so an upstream past
	// its budget costs no parsing or encoding; a malformed message counts.
	if !r.takeLocked() {
		r.mu.Unlock()
		return 0
	}
	r.mu.Unlock()
	sort.Slice(recipients, func(i, j int) bool { return recipients[i].seq < recipients[j].seq })

	level, data, ok := parse(n.Params.AdditionalFields)
	if !ok {
		return 0
	}

	seen := make(map[string]bool, len(recipients))
	sentTo := 0
	for _, c := range recipients {
		if seen[c.sink.Key] {
			continue
		}
		c.mu.Lock()
		if !c.live() { // ended, or timed out, while others were sent to
			c.mu.Unlock()
			continue // another call of the same session may still take it
		}
		live := c.live
		if r.Gate != nil {
			// The call last: it can end while the gate is read.
			live = func() bool { return r.Gate() && c.live() }
		}
		if !live() {
			c.mu.Unlock()
			continue
		}
		sent := c.sink.Send(level, data, live)
		// A session whose call ended during the send may still have another
		// call in flight that takes it; otherwise it had its one chance.
		if sent || c.live() {
			seen[c.sink.Key] = true
		}
		if sent {
			sentTo++
		}
		c.mu.Unlock()
	}
	return sentTo
}

// msgCost is the credit one message takes. Credit is counted in whole
// nanoseconds, so refills add up exactly however finely they are split.
const msgCost = time.Second / RatePerSecond

// takeLocked takes one message from the token bucket.
func (r *Registry) takeLocked() bool {
	now := r.clock()
	const capacity = Burst * msgCost
	if r.refill.IsZero() {
		r.credit = capacity
	} else if dt := now.Sub(r.refill); dt > 0 {
		r.credit = min(r.credit+dt, capacity)
	}
	r.refill = now
	if r.credit < msgCost {
		return false
	}
	r.credit -= msgCost
	return true
}

var levels = map[mcp.LoggingLevel]bool{
	mcp.LoggingLevelDebug: true, mcp.LoggingLevelInfo: true, mcp.LoggingLevelNotice: true,
	mcp.LoggingLevelWarning: true, mcp.LoggingLevelError: true, mcp.LoggingLevelCritical: true,
	mcp.LoggingLevelAlert: true, mcp.LoggingLevelEmergency: true,
}

// parse reads the level and the data as text: a string as it is, anything
// else (null included) as its JSON encoding.
func parse(f map[string]any) (mcp.LoggingLevel, string, bool) {
	ls, ok := f["level"].(string)
	level := mcp.LoggingLevel(ls)
	if !ok || !levels[level] {
		return "", "", false
	}
	raw, present := f["data"]
	if !present {
		return "", "", false
	}
	var data string
	if s, ok := raw.(string); ok {
		data = s
	} else {
		if !fitsJSON(raw, MaxRawDataBytes) {
			return "", "", false // too long: not encoded at all
		}
		b, err := json.Marshal(raw)
		if err != nil {
			return "", "", false
		}
		data = string(b)
	}
	if len(data) > MaxRawDataBytes || data == "" {
		return "", "", false
	}
	return level, data, true
}

// CapData cuts d to at most MaxDataBytes on a rune boundary. The cut is a
// copy, so a queued message does not keep the upstream's whole text.
func CapData(d string) string {
	if len(d) <= MaxDataBytes {
		return d
	}
	d = d[:MaxDataBytes]
	for len(d) > 0 && !utf8.ValidString(d) {
		d = d[:len(d)-1]
	}
	return strings.Clone(d)
}

// fitsJSON reports whether v, a decoded JSON value, may encode to at most
// limit bytes. It walks v and stops as soon as a lower bound of its encoded
// size passes limit, so an oversized value costs no encoding. Values of other
// types count one byte and are left to json.Marshal and the check after it.
func fitsJSON(v any, limit int) bool {
	n := 0
	var walk func(any) bool
	walk = func(v any) bool {
		switch x := v.(type) {
		case string:
			n += len(x) + 2
		case map[string]any:
			n += 2 + max(len(x)-1, 0) // braces, commas
			for k, e := range x {
				n += len(k) + 3 // quotes, colon
				if n > limit || !walk(e) {
					return false
				}
			}
		case []any:
			n += 2 + max(len(x)-1, 0) // brackets, commas
			if n > limit {
				return false
			}
			for _, e := range x {
				if !walk(e) {
					return false
				}
			}
		default:
			n++
		}
		return n <= limit
	}
	return walk(v)
}
