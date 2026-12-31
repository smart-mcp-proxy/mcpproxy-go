package stdiobridge

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// idleCore is a fixture whose sessions the test can expire, as the core does
// after 30 idle minutes (GH #2462): the open GET stream is closed and every
// later request naming the session gets a 404.
type idleCore struct {
	*fixture
	noStream bool // answer GET with 405

	mu         sync.Mutex
	live       map[string]bool
	expired    map[string]bool
	streams    map[string]context.CancelFunc
	streamCtx  map[string]context.Context
	refuseInit bool
	replaceBy  *string // the instance id of the core that takes over
	made       int     // sessions given to a replayed initialize
	onReplay   func()  // runs before a second initialize is answered
}

func newIdleCore(t *testing.T, instance string, noStream bool) *idleCore {
	t.Helper()
	c := &idleCore{noStream: noStream, live: map[string]bool{}, expired: map[string]bool{},
		streams: map[string]context.CancelFunc{}, streamCtx: map[string]context.Context{}}
	c.fixture = newFixture(t, fixtureOptions{instance: instance, wrap: c.wrapHandler})
	return c
}

func (c *idleCore) wrapHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(headerSession)
		c.mu.Lock()
		gone := c.expired[id] || (id == "" && c.refuseInit)
		if id != "" && !gone {
			c.live[id] = true
		}
		onReplay := c.onReplay
		c.mu.Unlock()
		if onReplay != nil && id == "" && r.Method == http.MethodPost && len(c.inits()) > 1 {
			onReplay()
			defer func() {
				if w.Header().Get(headerSession) != "" {
					c.mu.Lock()
					c.made++
					c.mu.Unlock()
				}
			}()
		}
		if gone {
			http.Error(w, "Session not found", http.StatusNotFound)
			c.takeOver()
			return
		}
		if r.Method == http.MethodGet {
			if c.noStream {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			c.mu.Lock()
			c.streams[id], c.streamCtx[id] = cancel, r.Context()
			c.mu.Unlock()
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}

func (c *idleCore) takeOver() {
	c.mu.Lock()
	next := c.replaceBy
	c.replaceBy = nil
	c.mu.Unlock()
	if next != nil {
		c.setInstance(*next)
	}
}

// expire ends every session seen so far.
func (c *idleCore) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range c.live {
		c.expired[id] = true
		if cancel := c.streams[id]; cancel != nil {
			cancel()
		}
	}
	c.live, c.streams = map[string]bool{}, map[string]context.CancelFunc{}
}

// replaceAfter404 makes another core run answer from the next expired-session
// 404 on: its instance guard refuses the old id before anything else, and it
// knows no session.
func (c *idleCore) replaceAfter404(instance string) {
	c.mu.Lock()
	c.replaceBy = &instance
	c.mu.Unlock()
}

func (c *idleCore) setRefuseInit() {
	c.mu.Lock()
	c.refuseInit = true
	c.mu.Unlock()
}

// sent returns the recorded requests of a method whose body contains part.
func (c *idleCore) sent(method, part string) []recordedRequest {
	var out []recordedRequest
	for _, r := range c.recorded() {
		if r.method == method && strings.HasPrefix(r.path, "/mcp") && strings.Contains(r.body, part) {
			out = append(out, r)
		}
	}
	return out
}

func (c *idleCore) inits() []recordedRequest { return c.sent(http.MethodPost, `"method":"initialize"`) }

func (c *idleCore) explicit() Candidate { return Candidate{Kind: KindExplicit, URL: c.tcpURL} }

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	require.Eventually(t, cond, 5*time.Second, 5*time.Millisecond, what)
}

// openSession initializes the bridge, makes one call and waits for the
// standalone stream's GET.
func (c *idleCore) openSession(h *harness) {
	h.t.Helper()
	h.initialize()
	h.send(`{"jsonrpc":"2.0","id":100,"method":"tools/list"}`)
	require.NotNil(h.t, h.recvID(100)["result"])
	waitFor(h.t, "the GET stream", func() bool { return len(c.sent(http.MethodGet, "")) > 0 })
}

// waitExpired waits until the bridge knows its session expired and holds the
// re-open for the next client message.
func (h *harness) waitExpired() {
	h.t.Helper()
	waitFor(h.t, "the bridge to see the session gone", func() bool {
		h.b.mu.Lock()
		defer h.b.mu.Unlock()
		return h.b.awaitReopen
	})
}

// waitReopened waits until a new session is ready.
func (h *harness) waitReopened() {
	h.t.Helper()
	waitFor(h.t, "the re-opened session", func() bool {
		h.b.mu.Lock()
		defer h.b.mu.Unlock()
		return h.b.gen > 1 && h.b.gateOpen
	})
}

func requireLostExit(t *testing.T, h *harness) {
	t.Helper()
	var ee *ExitError
	require.ErrorAs(t, h.wait(), &ee)
	assert.Equal(t, 1, ee.Code)
	assert.Equal(t, msgLostLine, ee.Line)
}

func echoCall(id, text string) string {
	return `{"jsonrpc":"2.0","id":` + id + `,"method":"tools/call","params":{"name":"echo","arguments":{"text":"` + text + `"}}}`
}

// GH #2462: a trusted core that expired the idle session is given a new one at
// once, without a client message (FR-009a, FR-009b, FR-010).
func TestIdleExpiry_TrustedStreamReopensAtOnce(t *testing.T) {
	skipUnixIPCOnWindows(t)
	c := newIdleCore(t, "inst-1", false)
	h := startBridge(t, defaultOptions(c.ipcCandidate("/mcp")))
	c.openSession(h)
	c.expire()

	// The client is told to list again, and is not sent a second answer to
	// its initialize.
	assert.Equal(t, "notifications/tools/list_changed", h.recv()["method"])

	inits := c.inits()
	require.Len(t, inits, 2)
	assert.Equal(t, inits[0].body, inits[1].body, "the client's own initialize is replayed")
	assert.Equal(t, "inst-1", inits[1].header.Get(headerInstance), "only the same core may answer")
	for _, name := range []string{headerSession, headerProtocol} {
		assert.Empty(t, inits[1].header.Get(name), "the replay names no old session: %s", name)
	}
	ready := c.sent(http.MethodPost, "notifications/initialized")
	require.Len(t, ready, 2)
	assert.NotEqual(t, ready[0].header.Get(headerSession), ready[1].header.Get(headerSession))

	h.send(echoCall("2", "after"))
	assert.Equal(t, "after", resultText(t, h.recvID(2)))

	// The new session's stream still carries server messages.
	c.mcp.SendNotificationToAllClients("notifications/tools/list_changed", nil)
	assert.Equal(t, "notifications/tools/list_changed", h.recv()["method"])

	require.NoError(t, h.in.Close())
	assert.NoError(t, h.wait())
	assert.Equal(t, 1, strings.Count(h.output(), `"protocolVersion"`), "one initialize answer on stdout")
}

// For --url the session is re-opened at the next client message, which is
// then sent once (FR-009a).
func TestIdleExpiry_ExplicitStreamReopensAtNextMessage(t *testing.T) {
	c := newIdleCore(t, "inst-1", false)
	h := startBridge(t, defaultOptions(c.explicit()))
	c.openSession(h)
	c.expire()
	h.waitExpired()
	require.Len(t, c.inits(), 1, "nothing is sent before the client speaks")

	h.send(echoCall("2", "after"))
	assert.Equal(t, "after", resultText(t, h.recvID(2)))
	assert.Len(t, c.inits(), 2)
	assert.Len(t, c.sent(http.MethodPost, `"after"`), 1)
}

// A 404 to a POST from a --url target does not prove the request was not run:
// it keeps its uncertain error and is not sent again, but the bridge lives on
// (FR-009).
func TestIdleExpiry_ExplicitPOST404(t *testing.T) {
	c := newIdleCore(t, "", true)
	h := startBridge(t, defaultOptions(c.explicit()))
	c.openSession(h)
	c.expire()

	h.send(echoCall("2", "first"))
	assert.Equal(t, msgUncertain, errorMessage(t, h.recvID(2)))
	h.send(echoCall("3", "second"))
	assert.Equal(t, "second", resultText(t, h.recvID(3)))
	assert.Len(t, c.inits(), 2)
	assert.Len(t, c.sent(http.MethodPost, `"first"`), 1)
	assert.Len(t, c.sent(http.MethodPost, `"second"`), 1)
}

// A trusted core's 404 proves non-delivery: the request that found the session
// gone is sent once more, on the new session (FR-009).
func TestIdleExpiry_TrustedPOST404IsSentAgain(t *testing.T) {
	skipUnixIPCOnWindows(t)
	c := newIdleCore(t, "inst-1", true)
	h := startBridge(t, defaultOptions(c.ipcCandidate("/mcp")))
	c.openSession(h)
	c.expire()

	h.send(echoCall("2", "again"))
	assert.Equal(t, "again", resultText(t, h.recvID(2)))
	assert.Len(t, c.inits(), 2)
	sent := c.sent(http.MethodPost, `"again"`)
	require.Len(t, sent, 2)
	assert.NotEqual(t, sent[0].header.Get(headerSession), sent[1].header.Get(headerSession))
}

// A written, unanswered request is outside the idle case: it gets its
// uncertain error, is not replayed, and the bridge exits as before.
func TestIdleExpiry_RequestInFlightStillExits(t *testing.T) {
	for _, tc := range []struct {
		name string
		cand func(*idleCore) Candidate
	}{
		{"trusted", func(c *idleCore) Candidate { return c.ipcCandidate("/mcp") }},
		{"explicit", (*idleCore).explicit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newIdleCore(t, "inst-1", false)
			started := make(chan struct{})
			c.mcp.AddTool(mcp.NewTool("hang"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				close(started)
				<-ctx.Done()
				return nil, ctx.Err()
			})
			h := startBridge(t, defaultOptions(tc.cand(c)))
			c.openSession(h)
			h.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"hang","arguments":{}}}`)
			<-started
			c.expire()
			assert.Equal(t, msgUncertain, errorMessage(t, h.recvID(2)))
			requireLostExit(t, h)
			assert.Len(t, c.inits(), 1)
			assert.Len(t, c.sent(http.MethodPost, `"hang"`), 1)
		})
	}
}

// The core is gone when the session is re-opened: held requests are told and
// the bridge exits as before.
func TestIdleExpiry_ReopenFindsNoCore(t *testing.T) {
	c := newIdleCore(t, "inst-1", false)
	o := defaultOptions(c.explicit())
	o.Wait = 300 * time.Millisecond
	h := startBridge(t, o)
	c.openSession(h)
	c.expire()
	h.waitExpired()
	c.close()
	h.send(echoCall("2", "x"))
	assert.Equal(t, msgNotDelivered, errorMessage(t, h.recvID(2)))
	requireLostExit(t, h)
}

// The core refuses the replayed initialize (e.g. the profile is gone).
func TestIdleExpiry_ReopenRefusedExits(t *testing.T) {
	skipUnixIPCOnWindows(t)
	c := newIdleCore(t, "inst-1", true)
	h := startBridge(t, defaultOptions(c.ipcCandidate("/mcp")))
	c.openSession(h)
	c.expire()
	c.setRefuseInit()
	h.send(echoCall("2", "x"))
	assert.Equal(t, msgNotDelivered, errorMessage(t, h.recvID(2)))
	requireLostExit(t, h)
	assert.Len(t, c.inits(), 2)
	assert.Equal(t, 1, strings.Count(h.output(), `"id":1,`), "no second answer to initialize")
}

// A core that drops every new session at once is not re-opened in a loop.
func TestIdleExpiry_NoReopenLoop(t *testing.T) {
	skipUnixIPCOnWindows(t)
	c := newIdleCore(t, "inst-1", false)
	h := startBridge(t, defaultOptions(c.ipcCandidate("/mcp")))
	c.openSession(h)
	c.expire()
	h.waitReopened()
	c.expire()
	requireLostExit(t, h)
	assert.Len(t, c.inits(), 2)
}

// The new session would not have the profile the client chose, so the bridge
// exits instead of going on with another one (FR-009b).
func TestIdleExpiry_ChosenProfileExits(t *testing.T) {
	skipUnixIPCOnWindows(t)
	c := newIdleCore(t, "inst-1", false)
	c.mcp.AddTool(mcp.NewTool("set_profile"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	h := startBridge(t, defaultOptions(c.ipcCandidate("/mcp")))
	c.openSession(h)
	h.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"set_profile","arguments":{"profile":"work"}}}`)
	require.NotNil(t, h.recvID(2)["result"])
	c.expire()
	requireLostExit(t, h)
	assert.Len(t, c.inits(), 1)
}

// Later idle periods are recovered too, once the interval has passed.
func TestIdleExpiry_ReopensAgainLater(t *testing.T) {
	skipUnixIPCOnWindows(t)
	c := newIdleCore(t, "inst-1", true)
	o := defaultOptions(c.ipcCandidate("/mcp"))
	o.ReopenInterval = time.Nanosecond
	h := startBridge(t, o)
	c.openSession(h)
	for _, id := range []string{"2", "3"} {
		c.expire()
		h.send(echoCall(id, "n"+id))
		assert.Equal(t, "n"+id, resultText(t, h.recvID(id)))
	}
	assert.Len(t, c.inits(), 3)
}

// A new session that offers other capabilities than the client was told ends
// the bridge (Story 5.4).
func TestIdleExpiry_CapabilitiesChangedExits(t *testing.T) {
	skipUnixIPCOnWindows(t)
	c := newIdleCore(t, "inst-1", true)
	h := startBridge(t, defaultOptions(c.ipcCandidate("/mcp")))
	c.openSession(h)
	c.mcp.AddPrompt(mcp.NewPrompt("p"), func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{}, nil
	})
	c.expire()
	h.send(echoCall("2", "x"))
	assert.Equal(t, msgNotDelivered, errorMessage(t, h.recvID(2)))
	requireLostExit(t, h)
}

// A target that leaves the expired session's stream open: the bridge closes it
// when the session is replaced.
func TestIdleExpiry_OldStreamIsClosed(t *testing.T) {
	skipUnixIPCOnWindows(t)
	c := newIdleCore(t, "inst-1", false)
	h := startBridge(t, defaultOptions(c.ipcCandidate("/mcp")))
	c.openSession(h)
	closed := make(chan struct{})
	c.mu.Lock()
	for id, cancel := range c.streams {
		c.streams[id] = nil
		context.AfterFunc(c.streamCtx[id], func() { close(closed) })
		defer cancel()
	}
	c.mu.Unlock()
	c.expire()
	h.send(echoCall("2", "x"))
	assert.Equal(t, "x", resultText(t, h.recvID(2)))
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the old stream is still open")
	}
}

func TestSameContract(t *testing.T) {
	first := `{"protocolVersion":"2025-06-18","capabilities":{"tools":{"listChanged":true},"logging":{}},"serverInfo":{"name":"a","version":"1"},"instructions":"x"}`
	for name, tc := range map[string]struct {
		again string
		want  bool
	}{
		"same, other order": {`{"capabilities":{"logging":{},"tools":{"listChanged":true}},"protocolVersion":"2025-06-18"}`, true},
		"instructions":      {strings.Replace(first, `"x"`, `"y"`, 1), true},
		"server version":    {strings.Replace(first, `"1"`, `"2"`, 1), true},
		"protocol version":  {strings.Replace(first, "2025-06-18", "2025-03-26", 1), false},
		"capability flag":   {strings.Replace(first, "true", "false", 1), false},
		"capability gone":   {strings.Replace(first, `,"logging":{}`, "", 1), false},
	} {
		assert.Equal(t, tc.want, sameContract([]byte(first), []byte(tc.again)), name)
	}
}

func parsed(t *testing.T, line string) *message {
	t.Helper()
	m, err := parseFrame([]byte(line), "")
	require.NoError(t, err)
	return m
}

func TestChangesState(t *testing.T) {
	profile := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"set_profile"}}`
	for _, tc := range []struct {
		line, path string
		trusted    bool
		want       bool
	}{
		{profile, "/mcp", true, true},
		{profile, "/mcp/s/x", true, false}, // an upstream's own tool
		{profile, "/mcp/s/x", false, true}, // the mount is not provable
		{echoCall("1", "set_profile"), "/mcp", true, false},
		{`{"jsonrpc":"2.0","id":1,"method":"logging/setLevel","params":{"level":"info"}}`, "/mcp", true, true},
		{`{"jsonrpc":"2.0","id":1,"method":"resources/subscribe","params":{"uri":"a:b"}}`, "/mcp", true, true},
		{`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, "/mcp", true, false},
	} {
		assert.Equal(t, tc.want, changesState(parsed(t, tc.line), tc.path, tc.trusted), "%s on %s", tc.line, tc.path)
	}
}

// sending registers p as dispatched but not written, as the dispatcher does.
func (b *Bridge) sending(p *pending) *pending {
	b.trackLocked(p)
	if p.request {
		b.pending[p.msg.idKey] = p
	}
	b.live[p.ex] = struct{}{}
	return p
}

// expirable is a bridge whose session can expire without a re-open starting.
func expirable() *Bridge {
	b := New(defaultOptions())
	b.gateOpen = true
	b.inflight.closeAndWait()
	return b
}

func queued(b *Bridge) []string {
	var ids []string
	for _, p := range b.queue {
		ids = append(ids, string(p.msg.id))
	}
	return ids
}

// Undelivered messages go back in stdin order, ahead of later ones, in the
// same step that ends the generation: the gate cannot open before that.
func TestSessionExpired_UndeliveredGoFirstInOrder(t *testing.T) {
	b := expirable()
	req := func(id string) *pending { return &pending{msg: parsed(t, echoCall(id, "x")), request: true} }
	found := b.sending(req("2")) // its own answer was the trusted 404
	require.NoError(t, found.ex.commit(nil))
	delete(b.live, found.ex)
	unwritten := b.sending(req("3"))
	cancelled := b.sending(req("4"))
	cancelled.cancelled = true
	b.enqueueOrdinary(req("5"))
	old := b.gen

	b.sessionExpired(old, true, found)
	require.False(t, b.lost)
	assert.Equal(t, []string{"2", "3", "5"}, queued(b))
	assert.True(t, unwritten.ex.isFenced())
	assert.True(t, found.requeued)
	assert.False(t, cancelled.requeued)
	assert.Same(t, b.queue[0], b.pending[found.msg.idKey])

	// A late loss report of the old generation does not end the new one.
	b.sessionLost(old, true)
	b.sessionExpired(old, true, nil)
	assert.False(t, b.lost)

	// Two sends in total.
	again := b.sending(b.queue[0])
	b.queue, b.gateOpen, b.o.ReopenInterval = nil, true, 0
	b.sessionExpired(b.gen, true, again)
	assert.Empty(t, b.queue)
}

func TestSessionExpired_RequeueKeepsTheHeldLimits(t *testing.T) {
	for name, fill := range map[string]func(*Bridge){
		"messages": func(b *Bridge) { b.queue = make([]*pending, maxHeldMessages) },
		"bytes":    func(b *Bridge) { b.queueBytes = maxHeldBytes },
	} {
		b := expirable()
		p := b.sending(&pending{msg: parsed(t, echoCall("2", "x")), request: true})
		fill(b)
		held, size := len(b.queue), b.queueBytes
		b.sessionExpired(b.gen, false, nil)
		assert.False(t, p.requeued, name)
		assert.Len(t, b.queue, held, name)
		assert.Equal(t, size, b.queueBytes, name)
	}
}

// Another core answers when the session is re-opened: that is a restart, not
// an idle expiry, and the new core gets nothing of the client's.
func TestIdleExpiry_ReplacedCoreExits(t *testing.T) {
	for _, tc := range []struct {
		name, credential, next string
		explicit               bool
	}{
		{name: "ipc keyless", next: "inst-2"},
		{name: "ipc scoped", next: "inst-2", credential: "mcp_agt_abcdefghijklmnop"},
		{name: "ipc without an id", next: ""},
		{name: "explicit", next: "inst-2", explicit: true},
		{name: "explicit without an id", next: "", explicit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newIdleCore(t, "inst-1", true)
			cand := c.explicit()
			if !tc.explicit {
				cand = c.ipcCandidate("/mcp")
			}
			o := defaultOptions(cand)
			o.Credential = tc.credential
			h := startBridge(t, o)
			c.openSession(h)
			c.expire()
			c.replaceAfter404(tc.next)
			h.send(echoCall("2", "first"))
			h.recvID(2)
			if tc.explicit { // re-opened at the next message
				h.send(echoCall("3", "second"))
				assert.Equal(t, msgNotDelivered, errorMessage(t, h.recvID(3)))
			}
			requireLostExit(t, h)
			assert.Len(t, c.sent(http.MethodPost, "notifications/initialized"), 1)
			assert.Empty(t, c.sent(http.MethodPost, `"second"`))
			assert.LessOrEqual(t, len(c.sent(http.MethodPost, `"first"`)), 1)
			if !tc.explicit {
				assert.Len(t, c.inits(), 1, "refused on the connection, before the initialize")
			}
		})
	}
}

// Nothing is adopted from the answer of another core: the session it made for
// the replayed initialize is not ended with the client's credential.
func TestIdleExpiry_ReplacedCoreGetsNoDelete(t *testing.T) {
	for _, next := range []string{"inst-2", ""} {
		c := newIdleCore(t, "inst-1", true)
		answered := make(chan string, 1)
		c.onReplay = func() { answered <- c.instanceID() }
		o := defaultOptions(c.explicit())
		o.Credential = "a-user-chosen-key"
		h := startBridge(t, o)
		c.openSession(h)
		c.expire()
		c.replaceAfter404(next)
		h.send(echoCall("2", "first"))
		h.recvID(2)
		h.send(echoCall("3", "second"))
		requireLostExit(t, h)
		assert.Equal(t, next, <-answered, "the other core answered the replay")
		waitFor(t, "its answer to carry a session id", func() bool {
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.made == 1
		})
		assert.Empty(t, c.sent(http.MethodDelete, ""), "instance %q", next)
	}
}

// The interval counts from when the new session was ready: a slow re-open does
// not use it up.
func TestIdleExpiry_IntervalStartsWhenReady(t *testing.T) {
	skipUnixIPCOnWindows(t)
	c := newIdleCore(t, "inst-1", false)
	o := defaultOptions(c.ipcCandidate("/mcp"))
	o.ReopenInterval = 2 * time.Second
	c.onReplay = func() { time.Sleep(2100 * time.Millisecond) }
	h := startBridge(t, o)
	c.openSession(h)
	c.expire()
	h.waitReopened()
	c.expire()
	requireLostExit(t, h)
	assert.Len(t, c.inits(), 2)
}

// The bridge's own list-change notifications pass the credential check.
func TestIdleExpiry_ListChangedWithCredentialIsWithheld(t *testing.T) {
	c := newIdleCore(t, "", true)
	o := defaultOptions(c.explicit())
	o.Credential = "list_changed"
	h := startBridge(t, o)
	c.openSession(h)
	c.expire()
	h.send(echoCall("2", "x"))
	assert.Equal(t, msgUncertain, errorMessage(t, h.recvID(2)))
	h.send(echoCall("3", "y"))
	assert.Equal(t, "y", resultText(t, h.recvID(3)))
	require.NoError(t, h.in.Close())
	assert.NoError(t, h.wait())
	assert.NotContains(t, h.output(), "list_changed")
}

// EOF during the re-open is a clean end.
func TestIdleExpiry_EOFDuringReopen(t *testing.T) {
	skipUnixIPCOnWindows(t)
	c := newIdleCore(t, "inst-1", false)
	replaying, release := make(chan struct{}), make(chan struct{})
	c.onReplay = func() { close(replaying); <-release }
	defer close(release)
	h := startBridge(t, defaultOptions(c.ipcCandidate("/mcp")))
	c.openSession(h)
	c.expire()
	<-replaying
	require.NoError(t, h.in.Close())
	assert.NoError(t, h.wait())
	assert.Len(t, c.inits(), 2)
}

// The reader of an expired session's stream ends at the cutover also while it
// waits for room on stdout.
func TestIdleExpiry_OldStreamReaderLeavesStdout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/x\"}\n\n"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	b := New(defaultOptions())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.reqCtx, b.gateOpen = ctx, true
	pr, pw := io.Pipe() // never read: stdout is stalled
	defer pr.Close()
	b.w = newWriter(pw, b.currentGen, time.Hour)
	require.True(t, b.w.enqueue(outFrame{data: make([]byte, stdoutQueueLimit)}, nil))
	var err error
	b.target, err = newTarget(Candidate{Kind: KindExplicit, URL: srv.URL}, transportOptions{
		sessionInstance: b.sessionInstance, dialTimeout: time.Second,
	})
	require.NoError(t, err)

	done := make(chan struct{})
	go func() { b.getStream(b.currentGen(), func() {}, time.Time{}); close(done) }()
	waitFor(t, "the reader to wait for stdout", func() bool {
		b.w.mu.Lock()
		defer b.w.mu.Unlock()
		return b.w.nextTicket > b.w.serving
	})
	b.sessionExpired(1, false, nil)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the old reader still waits for stdout")
	}
}

func newTestBridgeForUnit(t *testing.T) *Bridge {
	t.Helper()
	b := New(Options{})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	b.reqCtx = ctx
	b.reqCancel = cancel
	b.w = newWriterAfterEnd(io.Discard, b.currentGen, b.o.StdoutStall, func() bool { return false })
	return b
}

func TestSameContract_ExactNumberComparison(t *testing.T) {
	t.Run("distinguishes integers above 2^53", func(t *testing.T) {
		first := []byte(`{"protocolVersion":"2025-06-18","capabilities":{"experimental":{"limit":9007199254740992}}}`)
		again := []byte(`{"protocolVersion":"2025-06-18","capabilities":{"experimental":{"limit":9007199254740993}}}`)
		assert.False(t, sameContract(first, again))
	})

	t.Run("accepts equal numbers beyond float64 range", func(t *testing.T) {
		first := []byte(`{"protocolVersion":"2025-06-18","capabilities":{"experimental":{"big":1e400}}}`)
		again := []byte(`{"protocolVersion":"2025-06-18","capabilities":{"experimental":{"big":1e400}}}`)
		assert.True(t, sameContract(first, again))
	})

	t.Run("treats equivalent numeric spellings as equal", func(t *testing.T) {
		first := []byte(`{"protocolVersion":"2025-06-18","capabilities":{"experimental":{"n":1}}}`)
		again := []byte(`{"protocolVersion":"2025-06-18","capabilities":{"experimental":{"n":1.0}}}`)
		assert.True(t, sameContract(first, again))
	})
}

func TestSessionLost_StaleGenerationDoesNotSuppressDelete(t *testing.T) {
	b := newTestBridgeForUnit(t)
	b.gen = 2
	// Generation 2 is lost with gone=false (DELETE should still be sent).
	b.sessionLost(2, false)
	assert.True(t, b.lost)
	assert.False(t, b.sessionGone)

	// A late loss report from older generation 1 with gone=true must not
	// mark generation 2's session as gone.
	b.sessionLost(1, true)
	assert.False(t, b.sessionGone)

	// A loss report for the actually-lost generation 2 with gone=true does mark it gone.
	b.sessionLost(2, true)
	assert.True(t, b.sessionGone)
}

func TestServerRequest_PendingRejectionScopedToGeneration(t *testing.T) {
	b := newTestBridgeForUnit(t)
	b.gen = 2
	// Simulate an in-flight rejection from older generation 1 for original id "1".
	b.srvRejecting[srvRejectKey{gen: 1, idKey: "n:1"}] = struct{}{}

	m, err := parseFrame([]byte(`{"jsonrpc":"2.0","id":1,"method":"roots/list"}`), "")
	require.NoError(t, err)
	b.serverRequest(m, 2, b.reqCtx.Done())

	b.mu.Lock()
	_, tracked := b.srvByOrig[m.idKey]
	b.mu.Unlock()
	assert.True(t, tracked, "new generation server request must not be dropped by older generation's pending rejection")
}

func TestReopen_DeletesOldSessionAfterExplicitTarget404(t *testing.T) {
	c := newIdleCore(t, "inst-1", true)
	o := defaultOptions(c.explicit())
	h := startBridge(t, o)
	c.openSession(h)
	ready := c.sent(http.MethodPost, "notifications/initialized")
	require.NotEmpty(t, ready)
	firstSess := ready[0].header.Get(headerSession)
	require.NotEmpty(t, firstSess)

	// A 404 on an explicit --url target does not prove the backend session is
	// gone; once the replayed initialize succeeds on the same instance with a
	// new session id, the bridge should send DELETE for the old session id.
	c.expire()
	h.send(echoCall("2", "first"))
	h.recvID(2)
	h.send(echoCall("3", "after-reopen"))
	h.recvID(3)

	waitFor(t, "DELETE for old session after reopen", func() bool {
		for _, rec := range c.sent(http.MethodDelete, "") {
			if rec.header.Get(headerSession) == firstSess {
				return true
			}
		}
		return false
	})
}

func TestReopen_SkipsDeleteWhenReinitializedWithSameSessionID(t *testing.T) {
	const fixedSessionID = "same-session-id"
	c := newIdleCore(t, "inst-1", true)

	var mu sync.Mutex
	var currentBackendSess string
	var deleteCount int

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			mu.Lock()
			deleteCount++
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			return
		}
		body, _ := io.ReadAll(r.Body)
		req, err := http.NewRequestWithContext(r.Context(), r.Method, c.explicit().URL+r.URL.RequestURI(), strings.NewReader(string(body)))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		req.Header = r.Header.Clone()
		if req.Header.Get(headerSession) == fixedSessionID {
			mu.Lock()
			realID := currentBackendSess
			mu.Unlock()
			if realID != "" {
				req.Header.Set(headerSession, realID)
			}
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		if realID := resp.Header.Get(headerSession); realID != "" {
			mu.Lock()
			currentBackendSess = realID
			mu.Unlock()
			w.Header().Set(headerSession, fixedSessionID)
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxy.Close()

	o := defaultOptions(Candidate{Kind: KindExplicit, URL: proxy.URL})
	h := startBridge(t, o)
	c.openSession(h)

	c.expire()
	h.send(echoCall("2", "first"))
	h.recvID(2)
	h.send(echoCall("3", "after-reopen"))
	h.recvID(3)

	waitFor(t, "replayed initialize", func() bool {
		return len(c.inits()) >= 2
	})
	waitFor(t, "bridge in-flight work to finish", func() bool {
		h.b.inflight.mu.Lock()
		defer h.b.inflight.mu.Unlock()
		return h.b.inflight.n == 0
	})
	mu.Lock()
	gotDeletes := deleteCount
	mu.Unlock()
	assert.Zero(t, gotDeletes, "reopen must not DELETE the session when re-initialize returns the same session ID")
}

func TestReopen_WaitsForTheEarlierCleanupDelete(t *testing.T) {
	const (
		sessionA = "session-A"
		sessionB = "session-B"
	)
	c := newIdleCore(t, "inst-1", true)

	var mu sync.Mutex
	var currentBackendSess string
	var initResponses int
	deleteStarted := make(chan string, 4)
	releaseDelete := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseDelete) })

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deleteStarted <- r.Header.Get(headerSession)
			<-releaseDelete
			w.WriteHeader(http.StatusOK)
			return
		}
		body, _ := io.ReadAll(r.Body)
		req, err := http.NewRequestWithContext(r.Context(), r.Method, c.explicit().URL+r.URL.RequestURI(), strings.NewReader(string(body)))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		req.Header = r.Header.Clone()
		if sid := req.Header.Get(headerSession); sid == sessionA || sid == sessionB {
			mu.Lock()
			realID := currentBackendSess
			mu.Unlock()
			if realID != "" {
				req.Header.Set(headerSession, realID)
			}
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		if realID := resp.Header.Get(headerSession); realID != "" {
			mu.Lock()
			currentBackendSess = realID
			if strings.Contains(string(body), `"method":"initialize"`) {
				initResponses++
			}
			if initResponses == 2 {
				w.Header().Set(headerSession, sessionB)
			} else { // the third session gets the first one's id again
				w.Header().Set(headerSession, sessionA)
			}
			mu.Unlock()
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxy.Close()
	defer release() // before Close, which waits for the DELETE handler

	o := defaultOptions(Candidate{Kind: KindExplicit, URL: proxy.URL})
	o.ReopenInterval = time.Nanosecond
	h := startBridge(t, o)
	c.openSession(h)

	c.expire()
	h.send(echoCall("2", "first")) // learns of the loss; the next message re-opens
	h.recvID(2)
	h.send(echoCall("3", "after-reopen"))
	h.recvID(3)
	select {
	case id := <-deleteStarted:
		assert.Equal(t, sessionA, id)
	case <-time.After(5 * time.Second):
		t.Fatal("the re-open sent no DELETE for the old session")
	}

	// The new session expires too while that DELETE is on the wire. The next
	// re-open may be given session-A again, so it must not start before the
	// DELETE of session-A is over.
	c.expire()
	h.send(echoCall("4", "second"))
	h.recvID(4)
	h.send(echoCall("5", "after-second-reopen"))
	waitFor(t, "the second re-open to start", func() bool {
		h.b.mu.Lock()
		defer h.b.mu.Unlock()
		return h.b.sess.id == ""
	})
	assert.Never(t, func() bool { return len(c.inits()) > 2 }, 300*time.Millisecond, 5*time.Millisecond,
		"a newer re-open initialized while the DELETE of the old session was in flight")
	release()
	assert.Nil(t, h.recvID(5)["error"], "the session with the reused id must work")
	assert.Len(t, c.inits(), 3)
}
