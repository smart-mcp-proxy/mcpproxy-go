package stdiobridge

import (
	"context"
	"net/http"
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
	expireNew  bool // a session expires as soon as its GET stream opened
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
		c.mu.Unlock()
		if gone {
			http.Error(w, "Session not found", http.StatusNotFound)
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
			expireNew := c.expireNew
			c.mu.Unlock()
			if expireNew {
				time.AfterFunc(100*time.Millisecond, c.expire)
			}
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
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
	for _, name := range []string{headerSession, headerInstance, headerProtocol} {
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
	waitFor(t, "the GET that finds the session gone", func() bool { return len(c.sent(http.MethodGet, "")) > 1 })
	time.Sleep(200 * time.Millisecond)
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
	waitFor(t, "the GET that finds the session gone", func() bool { return len(c.sent(http.MethodGet, "")) > 1 })
	time.Sleep(200 * time.Millisecond)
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
	var ee *ExitError
	require.ErrorAs(t, h.wait(), &ee)
	assert.Equal(t, 1, ee.Code)
	assert.Len(t, c.inits(), 2)
	assert.Equal(t, 1, strings.Count(h.output(), `"id":1,`), "no second answer to initialize")
}

// A core that drops every new session at once is not re-opened in a loop.
func TestIdleExpiry_NoReopenLoop(t *testing.T) {
	skipUnixIPCOnWindows(t)
	c := newIdleCore(t, "inst-1", false)
	h := startBridge(t, defaultOptions(c.ipcCandidate("/mcp")))
	c.openSession(h)
	c.mu.Lock()
	c.expireNew = true
	c.mu.Unlock()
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

// A request that had not written a byte at the cutover is held for the next
// session, once; a cancelled one is not. A late loss report of the old
// generation does not end the new one.
func TestSessionExpired_UnwrittenRequestIsHeldOnce(t *testing.T) {
	b := New(defaultOptions())
	b.gateOpen = true
	send := func(p *pending) {
		p.sent, p.gen, p.ex = true, b.gen, &exchange{}
		b.pending[p.msg.idKey] = p
		b.live[p.ex] = struct{}{}
	}
	kept := &pending{msg: parsed(t, echoCall("2", "x")), request: true}
	dropped := &pending{msg: parsed(t, echoCall("3", "x")), request: true, cancelled: true}
	send(kept)
	send(dropped)
	b.inflight.closeAndWait() // no re-open is started
	old := b.gen
	b.sessionExpired(old, false, nil)
	require.False(t, b.lost)
	assert.True(t, kept.ex.isFenced())
	assert.False(t, b.requeue(dropped))
	require.True(t, b.requeue(kept))
	require.Len(t, b.queue, 1)

	b.sessionLost(old, true)
	b.sessionExpired(old, true, nil)
	assert.False(t, b.lost)
	assert.False(t, b.sessionGone)

	again := b.queue[0]
	assert.Same(t, again, b.pending[again.msg.idKey])
	again.gen = b.gen
	b.gen++
	assert.False(t, b.requeue(again), "two sends in total")
}
