package logrelay

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type sent struct {
	key   string
	level mcp.LoggingLevel
	data  string
}

type recorder struct {
	mu  sync.Mutex
	got []sent
}

func (r *recorder) sink(key string) *Sink {
	return &Sink{Key: key, Send: func(level mcp.LoggingLevel, data string, _ func() bool) bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.got = append(r.got, sent{key, level, data})
		return true
	}}
}

func (r *recorder) take() []sent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.got
	r.got = nil
	return out
}

// noData stands for a message without a data field.
type noDataT struct{}

var noData = noDataT{}

func logNote(level string, data any) mcp.JSONRPCNotification {
	f := map[string]any{"level": level}
	if data != noData {
		f["data"] = data
	}
	return mcp.JSONRPCNotification{Notification: mcp.Notification{
		Method: string(mcp.MethodNotificationMessage),
		Params: mcp.NotificationParams{AdditionalFields: f},
	}}
}

// A message reaches only sessions with a call in flight on this connection,
// once per session, and nothing after the call ends.
func TestRegistry_InFlightOnly(t *testing.T) {
	var r Registry
	rec := &recorder{}
	assert.Equal(t, 0, r.Dispatch(logNote("info", "nobody calling")), "no call in flight: nobody gets it")

	endA1 := r.Begin(WithSink(context.Background(), rec.sink("a")))
	endA2 := r.Begin(WithSink(context.Background(), rec.sink("a")))
	endB := r.Begin(WithSink(context.Background(), rec.sink("b")))
	assert.Equal(t, 3, r.Len())
	assert.Equal(t, 2, r.Dispatch(logNote("info", "hello")))
	got := rec.take()
	require.Len(t, got, 2, "two calls from one session get one copy")
	keys := []string{got[0].key, got[1].key}
	assert.ElementsMatch(t, []string{"a", "b"}, keys)
	assert.Equal(t, "hello", got[0].data)

	endB()
	endA1()
	assert.Equal(t, 1, r.Dispatch(logNote("warning", "still a")))
	assert.Equal(t, []sent{{"a", mcp.LoggingLevelWarning, "still a"}}, rec.take())
	endA2()
	assert.Equal(t, 0, r.Dispatch(logNote("info", "late")))
	assert.Empty(t, rec.take())
	assert.Equal(t, 0, r.Len())
}

// No sink in ctx (a code_execution sub-call, a session that cannot take
// notifications) registers nothing.
func TestRegistry_NoSink(t *testing.T) {
	var r Registry
	end := r.Begin(context.Background())
	defer end()
	assert.Equal(t, 0, r.Len())
}

// A call whose context is done gets nothing even before end runs, and uses
// none of the budget.
func TestRegistry_DoneContext(t *testing.T) {
	now := time.Unix(1000, 0)
	r := Registry{now: func() time.Time { return now }}
	rec := &recorder{}
	ctx, cancel := context.WithCancel(WithSink(context.Background(), rec.sink("a")))
	end := r.Begin(ctx)
	defer end()
	cancel()
	for i := 0; i < 3*Burst; i++ {
		assert.Equal(t, 0, r.Dispatch(logNote("error", "x")))
	}
	assert.Empty(t, rec.take())
	endB := r.Begin(WithSink(context.Background(), rec.sink("b")))
	defer endB()
	assert.Equal(t, 1, r.Dispatch(logNote("error", "x")), "the budget is untouched")
}

// registerOnMarshal registers a call while the message's data is encoded.
type registerOnMarshal struct {
	r   *Registry
	ctx context.Context
	end *func()
}

func (m registerOnMarshal) MarshalJSON() ([]byte, error) {
	*m.end = m.r.Begin(m.ctx)
	return []byte(`"x"`), nil
}

// The recipients are the calls in flight when the message arrived: a call
// that starts while the message is read does not get it.
func TestRegistry_RecipientsFixedOnArrival(t *testing.T) {
	var r Registry
	recA, recB := &recorder{}, &recorder{}
	endA := r.Begin(WithSink(context.Background(), recA.sink("a")))
	defer endA()
	endB := func() {}
	defer func() { endB() }()
	assert.Equal(t, 1, r.Dispatch(logNote("error", registerOnMarshal{&r, WithSink(context.Background(), recB.sink("b")), &endB})))
	assert.Len(t, recA.take(), 1)
	assert.Empty(t, recB.take(), "b started after the message arrived")
	assert.Equal(t, 2, r.Len())
}

func TestRegistry_Clear(t *testing.T) {
	now := time.Unix(1000, 0)
	r := Registry{now: func() time.Time { return now }}
	rec := &recorder{}
	end := r.Begin(WithSink(context.Background(), rec.sink("a")))
	defer end()
	for i := 0; i < Burst; i++ {
		require.Equal(t, 1, r.Dispatch(logNote("error", "x")))
	}
	r.Clear()
	assert.Equal(t, 0, r.Len())
	assert.Equal(t, 0, r.Dispatch(logNote("error", "x")))

	// A call that registers late, after the connection went away, is not
	// registered at all.
	end2 := r.Begin(WithSink(context.Background(), rec.sink("a")))
	defer end2()
	assert.Equal(t, 0, r.Len())
	assert.Equal(t, 0, r.Dispatch(logNote("error", "x")))
	assert.Empty(t, rec.take()[Burst:])
}

// Malformed, unknown-level, data-less and oversized messages are dropped;
// non-string data is forwarded as its JSON text.
func TestRegistry_Parse(t *testing.T) {
	var r Registry
	rec := &recorder{}
	end := r.Begin(WithSink(context.Background(), rec.sink("a")))
	defer end()

	assert.Equal(t, 0, r.Dispatch(logNote("loud", "x")), "unknown level")
	assert.Equal(t, 0, r.Dispatch(logNote("info", noData)), "no data")
	assert.Equal(t, 0, r.Dispatch(logNote("info", strings.Repeat("x", MaxRawDataBytes+1))), "too long")
	assert.Equal(t, 0, r.Dispatch(logNote("info", map[string]any{"k": strings.Repeat("x", MaxRawDataBytes)})), "too long as JSON")
	// Structured data that encodes to exactly the limit is forwarded.
	for _, v := range []any{
		[]any{strings.Repeat("a", MaxRawDataBytes-4)},
		map[string]any{"k": strings.Repeat("a", MaxRawDataBytes-8)},
		[]any{"a", "b", strings.Repeat("a", MaxRawDataBytes-12)},
		map[string]any{"j": "a", "k": []any{strings.Repeat("a", MaxRawDataBytes-18)}},
	} {
		b, _ := json.Marshal(v)
		require.Len(t, b, MaxRawDataBytes)
		assert.True(t, fitsJSON(v, MaxRawDataBytes), "%.40s", b)
		assert.Equal(t, 1, r.Dispatch(logNote("info", v)), "%.40s", b)
		assert.Equal(t, []sent{{"a", mcp.LoggingLevelInfo, string(b)}}, rec.take())
		over := append([]any{v}, nil)[:1] // [v]: two bytes more
		assert.Equal(t, 0, r.Dispatch(logNote("info", over)))
	}
	// Small by the size estimate, but escaping makes the encoding too long.
	escaped := []any{strings.Repeat("<", 700)}
	require.True(t, fitsJSON(escaped, MaxRawDataBytes))
	assert.Equal(t, 0, r.Dispatch(logNote("info", escaped)), "too long once encoded")
	n := logNote("info", "x")
	n.Params.AdditionalFields["level"] = 3
	assert.Equal(t, 0, r.Dispatch(n), "level not a string")
	assert.Empty(t, rec.take())

	assert.Equal(t, 1, r.Dispatch(logNote("debug", map[string]any{"k": "v", "n": 1})))
	assert.Equal(t, []sent{{"a", mcp.LoggingLevelDebug, `{"k":"v","n":1}`}}, rec.take())
	assert.Equal(t, 1, r.Dispatch(logNote("emergency", strings.Repeat("y", MaxRawDataBytes))))
	assert.Len(t, rec.take(), 1)
	assert.Equal(t, 1, r.Dispatch(logNote("info", nil)))
	assert.Equal(t, []sent{{"a", mcp.LoggingLevelInfo, "null"}}, rec.take(), "JSON null is data too")
}

// The documented limits.
func TestLimits(t *testing.T) {
	assert.Equal(t, 20, Burst)
	assert.Equal(t, 10, RatePerSecond)
	assert.Equal(t, 4096, MaxRawDataBytes)
	assert.Equal(t, 1024, MaxDataBytes)
}

// A Clear during a send in progress closes every other call at once: the
// paused dispatch skips them, and Clear returns once the send is done.
func TestRegistry_ClearDuringDispatch(t *testing.T) {
	marked := make(chan struct{})
	r := Registry{clearMarked: func() { close(marked) }}
	entered, release := make(chan struct{}), make(chan struct{})
	endA := r.Begin(WithSink(context.Background(), &Sink{Key: "a", Send: func(mcp.LoggingLevel, string, func() bool) bool {
		close(entered)
		<-release
		return true
	}}))
	defer endA()
	endB := r.Begin(WithSink(context.Background(), &Sink{Key: "b", Send: func(mcp.LoggingLevel, string, func() bool) bool {
		t.Error("b: sent after Clear began")
		return true
	}}))
	defer endB()

	done := make(chan int)
	go func() { done <- r.Dispatch(logNote("error", "x")) }()
	<-entered
	cleared := make(chan struct{})
	go func() { r.Clear(); close(cleared) }()
	<-marked
	select {
	case <-cleared:
		close(release) // so the deferred ends cannot hang
		t.Fatal("Clear returned while a send was in progress")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-cleared
	assert.Equal(t, 1, <-done, "a only")
}

// end() waits for a send in progress, and once it returns the sink is never
// called again. A call that ends or times out while an earlier session is
// being sent to is skipped. Sends go out in call order.
func TestRegistry_EndDuringDispatch(t *testing.T) {
	for _, how := range []string{"end", "timeout"} {
		t.Run(how, func(t *testing.T) {
			var r Registry
			entered, release := make(chan struct{}), make(chan struct{})
			var endedA, stoppedB atomic.Bool
			blocking := &Sink{Key: "a", Send: func(mcp.LoggingLevel, string, func() bool) bool {
				if endedA.Load() {
					t.Error("a: sent after end returned")
				}
				close(entered)
				<-release
				return true
			}}
			endA := r.Begin(WithSink(context.Background(), blocking))
			ctxB, cancelB := context.WithCancel(WithSink(context.Background(), &Sink{Key: "b", Send: func(mcp.LoggingLevel, string, func() bool) bool {
				if stoppedB.Load() {
					t.Error("b: sent after its call ended")
				}
				return true
			}}))
			defer cancelB()
			endB := r.Begin(ctxB)
			defer endB()

			done := make(chan int)
			go func() { done <- r.Dispatch(logNote("error", "x")) }()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("sink a never entered")
			}
			if how == "end" {
				endB()
			} else {
				cancelB()
			}
			stoppedB.Store(true)
			endReturned := make(chan struct{})
			go func() { endA(); endedA.Store(true); close(endReturned) }()
			select {
			case <-endReturned:
				close(release) // so the deferred ends cannot hang
				t.Fatal("end returned while its sink was sending")
			case <-time.After(50 * time.Millisecond):
			}
			close(release)
			<-endReturned
			assert.Equal(t, 1, <-done, "a only")
			assert.Equal(t, 0, r.Dispatch(logNote("error", "late")))
		})
	}
}

// The rate limit is per upstream connection: a burst, then RatePerSecond.
// Messages nobody receives do not use it up.
func TestRegistry_RateLimit(t *testing.T) {
	now := time.Unix(1000, 0)
	r := Registry{now: func() time.Time { return now }}
	for i := 0; i < 3*Burst; i++ {
		r.Dispatch(logNote("info", "unheard"))
	}
	rec := &recorder{}
	end := r.Begin(WithSink(context.Background(), rec.sink("a")))
	defer end()
	endB := r.Begin(WithSink(context.Background(), rec.sink("b")))
	defer endB()

	delivered := 0
	for i := 0; i < 3*Burst; i++ {
		if r.Dispatch(logNote("info", "x")) > 0 {
			delivered++
		}
	}
	assert.Equal(t, Burst, delivered, "a burst, shared by every session")
	assert.Len(t, rec.take(), 2*Burst)

	// A token bucket: 100 ms later there is one message's worth.
	now = now.Add(100 * time.Millisecond)
	assert.Equal(t, 2, r.Dispatch(logNote("info", "x")))
	assert.Equal(t, 0, r.Dispatch(logNote("info", "x")))
	rec.take()

	now = now.Add(time.Second)
	delivered = 0
	for i := 0; i < 3*Burst; i++ {
		if r.Dispatch(logNote("info", "x")) > 0 {
			delivered++
		}
	}
	assert.Equal(t, RatePerSecond, delivered)
	rec.take()

	// Fractions of a token add up: every 50 ms, one message in two goes out.
	delivered = 0
	for i := 0; i < 20; i++ {
		now = now.Add(50 * time.Millisecond)
		if r.Dispatch(logNote("info", "x")) > 0 {
			delivered++
		}
	}
	assert.Equal(t, 10, delivered)

	// Ten refills of a tenth of a token make one, exactly.
	delivered = 0
	for i := 0; i < 100; i++ {
		now = now.Add(10 * time.Millisecond)
		if r.Dispatch(logNote("info", "x")) > 0 {
			delivered++
		}
	}
	assert.Equal(t, RatePerSecond, delivered, "every 10 ms for a second")

	// A long idle refills only the burst.
	now = now.Add(time.Minute)
	delivered = 0
	for i := 0; i < 3*Burst; i++ {
		if r.Dispatch(logNote("info", "x")) > 0 {
			delivered++
		}
	}
	assert.Equal(t, Burst, delivered)
}

// Malformed messages use the budget too: the limit is taken before any work
// on the message.
func TestRegistry_MalformedCounts(t *testing.T) {
	now := time.Unix(1000, 0)
	r := Registry{now: func() time.Time { return now }}
	rec := &recorder{}
	end := r.Begin(WithSink(context.Background(), rec.sink("a")))
	defer end()
	for i := 0; i < Burst; i++ {
		assert.Equal(t, 0, r.Dispatch(logNote("loud", "x")))
	}
	assert.Equal(t, 0, r.Dispatch(logNote("error", "x")), "budget spent on malformed messages")
}

type marshalCounter struct{ n *atomic.Int32 }

func (m marshalCounter) MarshalJSON() ([]byte, error) {
	m.n.Add(1)
	return []byte(`"x"`), nil
}

// Past the budget a message is not read at all.
func TestRegistry_NoWorkPastBudget(t *testing.T) {
	now := time.Unix(1000, 0)
	r := Registry{now: func() time.Time { return now }}
	end := r.Begin(WithSink(context.Background(), (&recorder{}).sink("a")))
	defer end()
	var n atomic.Int32
	for i := 0; i < Burst; i++ {
		assert.Equal(t, 1, r.Dispatch(logNote("error", marshalCounter{&n})))
	}
	assert.Equal(t, int32(Burst), n.Load())
	assert.Equal(t, 0, r.Dispatch(logNote("error", marshalCounter{&n})))
	assert.Equal(t, int32(Burst), n.Load(), "not encoded once the budget is spent")
}

// Two calls from one session: when the first ends while its copy is being
// cleaned, the second, still in flight, takes it.
func TestRegistry_SecondCallOfSessionTakesIt(t *testing.T) {
	var r Registry
	ctxA, cancelA := context.WithCancel(context.Background())
	endA := r.Begin(WithSink(ctxA, &Sink{Key: "s", Send: func(_ mcp.LoggingLevel, _ string, live func() bool) bool {
		cancelA() // the call times out while its data is cleaned
		return live()
	}}))
	defer endA()
	rec := &recorder{}
	endB := r.Begin(WithSink(context.Background(), rec.sink("s")))
	defer endB()
	assert.Equal(t, 1, r.Dispatch(logNote("error", "x")))
	assert.Len(t, rec.take(), 1)
}

// A message the sink did not send (filtered by level, full channel) still
// counts against the limit: the upstream produced it.
func TestRegistry_UnsentStillCounts(t *testing.T) {
	now := time.Unix(1000, 0)
	r := Registry{now: func() time.Time { return now }}
	end := r.Begin(WithSink(context.Background(), &Sink{Key: "a", Send: func(mcp.LoggingLevel, string, func() bool) bool { return false }}))
	defer end()
	for i := 0; i < Burst; i++ {
		assert.Equal(t, 0, r.Dispatch(logNote("info", "x")))
	}
	rec := &recorder{}
	endB := r.Begin(WithSink(context.Background(), rec.sink("b")))
	defer endB()
	assert.Equal(t, 0, r.Dispatch(logNote("info", "x")))
}

// fakeSession is a streamable-like session with a log level.
type fakeSession struct {
	id    string
	notes chan mcp.JSONRPCNotification
	level mcp.LoggingLevel
}

func (s *fakeSession) SessionID() string                                   { return s.id }
func (s *fakeSession) NotificationChannel() chan<- mcp.JSONRPCNotification { return s.notes }
func (s *fakeSession) Initialize()                                         {}
func (s *fakeSession) Initialized() bool                                   { return true }
func (s *fakeSession) SetLogLevel(l mcp.LoggingLevel)                      { s.level = l }
func (s *fakeSession) GetLogLevel() mcp.LoggingLevel                       { return s.level }

// plainSession cannot keep a log level.
// upgradingSession is a Streamable HTTP session whose upgrade runs onUpgrade.
type upgradingSession struct {
	fakeSession
	onUpgrade func()
}

func (s *upgradingSession) UpgradeToSSEWhenReceiveNotification() { s.onUpgrade() }

// A call that ends while the session is upgraded to a stream gets nothing:
// the last checks come after the upgrade.
func TestSessionSink_CheckedAfterTheUpgrade(t *testing.T) {
	ended := false
	s := &upgradingSession{fakeSession: fakeSession{id: "u", notes: make(chan mcp.JSONRPCNotification, 1), level: mcp.LoggingLevelDebug}}
	s.onUpgrade = func() { ended = true }
	sink := SessionSink(mcpserver.NewMCPServer("down", "1").WithContext(context.Background(), s), "up", nil, nil)
	assert.False(t, sink.Send(mcp.LoggingLevelError, "late", func() bool { return !ended }))
	assert.Empty(t, s.notes)
}

type plainSession struct{ notes chan mcp.JSONRPCNotification }

func (s *plainSession) SessionID() string                                   { return "p" }
func (s *plainSession) NotificationChannel() chan<- mcp.JSONRPCNotification { return s.notes }
func (s *plainSession) Initialize()                                         {}
func (s *plainSession) Initialized() bool                                   { return true }

func TestSessionSink(t *testing.T) {
	srv := mcpserver.NewMCPServer("down", "1")
	assert.Nil(t, SessionSink(context.Background(), "up", nil, nil), "no session")
	assert.Nil(t, SessionSink(srv.WithContext(context.Background(), &plainSession{}), "up", nil, nil), "no log level")

	s := &fakeSession{id: "s1", notes: make(chan mcp.JSONRPCNotification, 1), level: mcp.LoggingLevelWarning}
	sink := SessionSink(srv.WithContext(context.Background(), s), "github", func(d string) string { return "clean:" + d }, nil)
	require.NotNil(t, sink)
	assert.Equal(t, "s1", sink.Key)

	assert.False(t, sink.Send(mcp.LoggingLevelInfo, "below the session's level", nil))
	assert.True(t, sink.Send(mcp.LoggingLevelError, "boom", nil))
	n := <-s.notes
	assert.Equal(t, string(mcp.MethodNotificationMessage), n.Method)
	assert.Equal(t, map[string]any{"level": mcp.LoggingLevelError, "logger": "github", "data": "clean:boom"}, n.Params.AdditionalFields)

	s.SetLogLevel(mcp.LoggingLevelDebug) // read at send time
	assert.True(t, sink.Send(mcp.LoggingLevelDebug, "d", nil))
	assert.False(t, sink.Send(mcp.LoggingLevelDebug, "channel full: dropped, never blocks", nil))
	<-s.notes

	// A session that raises its level while the data is cleaned gets nothing.
	s.SetLogLevel(mcp.LoggingLevelInfo)
	raised := SessionSink(srv.WithContext(context.Background(), s), "github", func(d string) string {
		s.SetLogLevel(mcp.LoggingLevelError)
		return d
	}, nil)
	assert.False(t, raised.Send(mcp.LoggingLevelInfo, "now below the level", nil))
	assert.Empty(t, s.notes)
	s.SetLogLevel(mcp.LoggingLevelDebug)

	// A call that ends while its data is cleaned gets nothing: live is
	// checked after clean, not only before.
	callEnded := false
	ended := SessionSink(srv.WithContext(context.Background(), s), "github", func(d string) string {
		callEnded = true
		return d
	}, nil)
	assert.False(t, ended.Send(mcp.LoggingLevelError, "late", func() bool { return !callEnded }))
	assert.Empty(t, s.notes)

	// A call that ends while the session's level is read last gets nothing:
	// liveness is the very last check before the send.
	lookups, endedOnLookup := 0, false
	slowLookup := SessionSink(srv.WithContext(context.Background(), s), "github", nil, func(string) bool {
		if lookups++; lookups == 2 {
			endedOnLookup = true
		}
		return true
	})
	assert.False(t, slowLookup.Send(mcp.LoggingLevelError, "late", func() bool { return !endedOnLookup }))
	assert.Empty(t, s.notes)

	// A session this proxy no longer knows keeps no level of its own: it
	// gets error and above, whatever level it set before it was forgotten.
	forgotten := SessionSink(srv.WithContext(context.Background(), s), "github", nil, func(string) bool { return false })
	assert.False(t, forgotten.Send(mcp.LoggingLevelInfo, "below error", nil))
	assert.Empty(t, s.notes)
	assert.True(t, forgotten.Send(mcp.LoggingLevelError, "error", nil))
	<-s.notes

	empty := SessionSink(srv.WithContext(context.Background(), s), "github", func(string) string { return "" }, nil)
	assert.False(t, empty.Send(mcp.LoggingLevelError, "blocked by policy", nil))
	assert.Empty(t, s.notes)

	capped := SessionSink(srv.WithContext(context.Background(), s), "github", nil, nil)
	assert.True(t, capped.Send(mcp.LoggingLevelError, strings.Repeat("é", MaxDataBytes), nil))
	d := (<-s.notes).Params.AdditionalFields["data"].(string)
	assert.LessOrEqual(t, len(d), MaxDataBytes)
	assert.True(t, strings.HasPrefix(d, "é"))
}

func TestCapData(t *testing.T) {
	assert.Equal(t, "abc", CapData("abc"))
	s := CapData(strings.Repeat("a", MaxDataBytes-1) + "é")
	assert.Equal(t, MaxDataBytes-1, len(s), "never cuts a rune in half")
}

// end marks the call closed at once, before it waits for a send in progress,
// so the send's last check sees it: the upstream answered, the call is no
// longer in flight.
func TestRegistry_EndMarksClosedAtOnce(t *testing.T) {
	var r Registry
	entered := make(chan struct{})
	end := r.Begin(WithSink(context.Background(), &Sink{Key: "a", Send: func(_ mcp.LoggingLevel, _ string, live func() bool) bool {
		close(entered)
		deadline := time.Now().Add(5 * time.Second)
		for live() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		return live()
	}}))
	done := make(chan int)
	go func() { done <- r.Dispatch(logNote("error", "x")) }()
	<-entered
	end()
	assert.Equal(t, 0, <-done, "seen as ended before the send")
}

// An oversized structured value is turned down before it is encoded.
func TestRegistry_OversizedNotEncoded(t *testing.T) {
	var r Registry
	end := r.Begin(WithSink(context.Background(), (&recorder{}).sink("a")))
	defer end()
	var n atomic.Int32
	big := []any{strings.Repeat("x", MaxRawDataBytes), marshalCounter{&n}}
	assert.Equal(t, 0, r.Dispatch(logNote("error", big)))
	assert.Equal(t, int32(0), n.Load(), "not encoded")
	assert.Equal(t, 0, r.Dispatch(logNote("error", map[string]any{"k": []any{strings.Repeat("y", MaxRawDataBytes)}})))
	assert.True(t, fitsJSON(map[string]any{"k": []any{"v", 1.0, true, nil}}, MaxRawDataBytes))
}

// The gate is asked before every send: once it closes, a dispatch under way
// sends to no further session.
// The sink's last liveness check reads the gate first and the call last: a
// call that ends while the gate is read gets nothing.
func TestRegistry_CallCheckedAfterTheGate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gateReads := 0
	r := Registry{Gate: func() bool {
		if gateReads++; gateReads == 2 {
			cancel() // the call ends while the sink's last check reads the gate
		}
		return true
	}}
	sent := false
	end := r.Begin(WithSink(ctx, &Sink{Key: "s", Send: func(_ mcp.LoggingLevel, _ string, live func() bool) bool {
		if live() {
			sent = true
		}
		return sent
	}}))
	defer end()
	r.Dispatch(logNote("error", "x"))
	assert.False(t, sent)
}

func TestRegistry_GateStopsADispatchUnderWay(t *testing.T) {
	var open atomic.Bool
	open.Store(true)
	r := Registry{Gate: open.Load}
	endA := r.Begin(WithSink(context.Background(), &Sink{Key: "a", Send: func(_ mcp.LoggingLevel, _ string, live func() bool) bool {
		open.Store(false) // e.g. the connection starts forwarding client headers
		return live()
	}}))
	defer endA()
	endB := r.Begin(WithSink(context.Background(), &Sink{Key: "b", Send: func(mcp.LoggingLevel, string, func() bool) bool {
		t.Error("b: sent after the gate closed")
		return true
	}}))
	defer endB()
	assert.Equal(t, 0, r.Dispatch(logNote("error", "x")))
}

// Each connection's registry has a budget of its own: one exhausted leaves
// another's whole, and a new registry starts with a full burst.
func TestRegistry_BudgetPerRegistry(t *testing.T) {
	now := time.Unix(1000, 0)
	a := &Registry{now: func() time.Time { return now }}
	b := &Registry{now: func() time.Time { return now }}
	recA, recB := &recorder{}, &recorder{}
	defer a.Begin(WithSink(context.Background(), recA.sink("a")))()
	defer b.Begin(WithSink(context.Background(), recB.sink("b")))()
	for i := 0; i < 3*Burst; i++ {
		a.Dispatch(logNote("info", "x"))
	}
	assert.Len(t, recA.take(), Burst)
	for i := 0; i < 3*Burst; i++ {
		b.Dispatch(logNote("info", "x"))
	}
	assert.Len(t, recB.take(), Burst, "b untouched by a")
}

// One message to two sessions is filtered by each session's own level.
func TestRegistry_LevelPerSession(t *testing.T) {
	srv := mcpserver.NewMCPServer("down", "1")
	var r Registry
	debug := &fakeSession{id: "d", notes: make(chan mcp.JSONRPCNotification, 4), level: mcp.LoggingLevelDebug}
	errOnly := &fakeSession{id: "e", notes: make(chan mcp.JSONRPCNotification, 4), level: mcp.LoggingLevelError}
	for _, s := range []*fakeSession{errOnly, debug, errOnly} {
		defer r.Begin(WithSink(srv.WithContext(context.Background(), s), SessionSink(srv.WithContext(context.Background(), s), "up", nil, nil)))()
	}
	assert.Equal(t, 1, r.Dispatch(logNote("info", "i")))
	assert.Len(t, debug.notes, 1)
	assert.Empty(t, errOnly.notes, "info is below e's level")
	assert.Equal(t, 2, r.Dispatch(logNote("error", "x")))
	assert.Len(t, debug.notes, 2)
	assert.Len(t, errOnly.notes, 1, "once, though e has two calls")
}

// The cleaner gets the whole data, before the cut.
func TestSessionSink_CleanerSeesWholeData(t *testing.T) {
	srv := mcpserver.NewMCPServer("down", "1")
	s := &fakeSession{id: "s", notes: make(chan mcp.JSONRPCNotification, 1), level: mcp.LoggingLevelDebug}
	var seen string
	sink := SessionSink(srv.WithContext(context.Background(), s), "up", func(d string) string {
		seen = d
		return CapData(d)
	}, nil)
	long := strings.Repeat("a", MaxDataBytes) + "TAIL"
	require.True(t, sink.Send(mcp.LoggingLevelInfo, long, nil))
	assert.Equal(t, long, seen)
	assert.Len(t, (<-s.notes).Params.AdditionalFields["data"], MaxDataBytes)
}
