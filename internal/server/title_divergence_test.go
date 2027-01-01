package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/autoroute"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Spec 137 FR-017a: a client whose tools/list was answered without a title
// the registration carries is told to list again once the title is back, even
// when the rebuild finds nothing changed.

type divergenceFixture struct {
	p        *MCPProxyServer
	single   *singleServerSurface
	mu       sync.Mutex
	title    string
	sessions map[*mcpserver.MCPServer]*notifyingSession
}

func newDivergenceFixture(t *testing.T) *divergenceFixture {
	t.Helper()
	tools := []*config.ToolMetadata{
		skewTool("gh", "create", "Create an issue", `{"type":"object"}`, &config.ToolAnnotations{Title: "Create issue", ReadOnlyHint: boolPtr(false)}),
	}
	p := newSkewFixture(t, tools).proxy
	f := &divergenceFixture{p: p, title: "Create issue", sessions: map[*mcpserver.MCPServer]*notifyingSession{}}
	p.titleSource = func(string, string) (string, string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return "", f.title
	}
	p.directDiscovery = func(context.Context) ([]*config.ToolMetadata, []string, error) { return tools, nil, nil }
	p.titleDivergence.delay = time.Hour // rebuilds are explicit unless a test shortens it
	t.Cleanup(p.titleDivergence.close)
	p.RefreshDirectModeTools()
	f.single = newSingleServerSurfaceForTest(t, p, "gh")
	p.RefreshDirectModeTools()
	for _, srv := range []*mcpserver.MCPServer{p.directServer, f.single.server} {
		sess := newNotifyingSession("watcher")
		require.NoError(t, srv.RegisterSession(context.Background(), sess))
		f.sessions[srv] = sess
	}
	return f
}

func (f *divergenceFixture) setTitle(title string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.title = title
}

func (f *divergenceFixture) told(srv *mcpserver.MCPServer) int {
	return f.sessions[srv].drainListChanged()
}

// request sends method as one HTTP request through the middleware. during runs
// after the answer is built and before the request ends.
func (f *divergenceFixture) request(t *testing.T, srv *mcpserver.MCPServer, method, params string, during func(http.ResponseWriter)) string {
	t.Helper()
	var answer string
	h := f.p.titleListingMiddleware(directRequestKindMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if !assert.NoError(t, err) {
			return
		}
		encoded, err := json.Marshal(srv.HandleMessage(auth.WithAuthContext(r.Context(), auth.AdminContext()), body))
		assert.NoError(t, err)
		answer = string(encoded)
		if during != nil {
			during(w)
		}
		_, _ = w.Write(encoded)
	})))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":`+params+`}`)))
	return answer
}

func (f *divergenceFixture) list(t *testing.T, srv *mcpserver.MCPServer, during func(http.ResponseWriter)) string {
	t.Helper()
	return f.request(t, srv, "tools/list", `{}`, during)
}

func TestTitleDivergence_RecoveryNotifiesEachSurfaceWithUnchangedListing(t *testing.T) {
	for _, mount := range []string{"/mcp/all", "/mcp/s/gh"} {
		t.Run(mount, func(t *testing.T) {
			f := newDivergenceFixture(t)
			srv, other := f.p.directServer, f.single.server
			if mount != "/mcp/all" {
				srv, other = other, srv
			}
			f.p.RefreshDirectModeTools()
			require.Zero(t, f.told(srv), "nothing changed, nothing is sent")

			// Withheld for a moment; the rebuild of that moment is dropped.
			f.setTitle("")
			require.NotContains(t, f.list(t, srv, nil), "Create issue")
			f.setTitle("Create issue")
			f.p.RefreshDirectModeTools()
			assert.Equal(t, 1, f.told(srv), "the client that listed without the title is told")
			assert.Zero(t, f.told(other), "a surface that answered nothing divergent is left alone")
			require.Contains(t, f.list(t, srv, nil), "Create issue")

			f.p.RefreshDirectModeTools()
			assert.Zero(t, f.told(srv), "told once")
		})
	}
}

func TestTitleDivergence_SchedulesItsOwnRebuild(t *testing.T) {
	f := newDivergenceFixture(t)
	f.p.titleDivergence.delay = 20 * time.Millisecond
	f.setTitle("")
	f.list(t, f.single.server, nil)
	f.setTitle("Create issue")
	// No servers.changed arrives.
	require.Eventually(t, func() bool { return f.told(f.single.server) > 0 }, 5*time.Second, 5*time.Millisecond)
}

func TestTitleDivergence_AnswerStillBeingWrittenGetsOneMore(t *testing.T) {
	endings := map[string]func(http.ResponseWriter){
		"written":   nil,
		"cancelled": func(http.ResponseWriter) { panic(http.ErrAbortHandler) },
	}
	for name, end := range endings {
		for _, mount := range []string{"/mcp/all", "/mcp/s/gh"} {
			t.Run(name+" "+mount, func(t *testing.T) {
				f := newDivergenceFixture(t)
				srv := f.p.directServer
				if mount != "/mcp/all" {
					srv = f.single.server
				}
				f.setTitle("")
				func() {
					defer func() { _ = recover() }()
					f.list(t, srv, func(w http.ResponseWriter) {
						f.setTitle("Create issue")
						f.p.RefreshDirectModeTools()
						require.Equal(t, 1, f.told(srv), "the recovery notifies while the answer is open")
						if end != nil {
							end(w)
						}
					})
				}()
				assert.Equal(t, 1, f.told(srv), "one more after the request ended")

				// The token is released: a later divergence gets exactly one.
				f.setTitle("")
				f.list(t, srv, nil)
				f.setTitle("Create issue")
				f.p.RefreshDirectModeTools()
				assert.Equal(t, 1, f.told(srv))
			})
		}
	}
}

func TestTitleDivergence_ToolCallIsNotRecorded(t *testing.T) {
	f := newDivergenceFixture(t)
	f.setTitle("")
	f.request(t, f.p.directServer, "tools/call", `{"name":"gh__create","arguments":{}}`, nil)
	f.setTitle("Create issue")
	f.p.RefreshDirectModeTools()
	assert.Zero(t, f.told(f.p.directServer))
}

// A list answered after the notification was counted but before it is sent
// must not be lost.
func TestTitleDivergence_RecordedDuringPublicationStaysPending(t *testing.T) {
	f := newDivergenceFixture(t)
	f.setTitle("")
	f.p.RefreshDirectModeTools() // registered without the title
	f.told(f.p.directServer)
	f.setTitle("Create issue")
	f.p.directRebuildPause = func() {
		f.p.directRebuildPause = nil
		f.setTitle("")
		require.NotContains(t, f.list(t, f.p.directServer, nil), "Create issue")
		f.setTitle("Create issue")
	}
	f.p.RefreshDirectModeTools()
	require.GreaterOrEqual(t, f.told(f.p.directServer), 2, "the publication, then the divergence recorded inside it")
}

func TestTitleDivergence_StoppedByCloseAndForgottenOnRetire(t *testing.T) {
	f := newDivergenceFixture(t)
	f.p.singleServersMu.Lock()
	f.p.retireSingleServerLocked("gh")
	f.p.singleServersMu.Unlock()
	assert.NotContains(t, f.p.titleDivergence.tracked(), f.single.server)

	f.p.titleDivergence.close()
	f.setTitle("")
	f.list(t, f.p.directServer, nil)
	f.p.titleDivergence.mu.Lock()
	defer f.p.titleDivergence.mu.Unlock()
	assert.Nil(t, f.p.titleDivergence.timer, "no rebuild is scheduled after close")
}

// A rebuild that changes the registration notifies by itself; the divergence
// it covers adds no second notification.
func TestTitleDivergence_ChangedListingNotifiesOnce(t *testing.T) {
	f := newDivergenceFixture(t)
	f.setTitle("")
	f.list(t, f.p.directServer, nil)
	f.list(t, f.single.server, nil)
	f.p.RefreshDirectModeTools() // now registered without the title
	assert.Equal(t, 1, f.told(f.p.directServer))
	assert.Equal(t, 1, f.told(f.single.server))
}

// The auto-routing instances announce nothing themselves: the stream of the
// client that listed without the title is made to look again. This goes
// through the middlewares every MCP route shares.
func TestTitleDivergence_AutoRoutingStreamHears(t *testing.T) {
	tool := readTool("a", "one")
	tool.Annotations.Title = "Zebra one"
	f := newAutoFixture(t, []*config.ToolMetadata{tool}, nil)
	var mu sync.Mutex
	title := "Zebra one"
	setTitle := func(v string) {
		mu.Lock()
		defer mu.Unlock()
		title = v
	}
	f.p.titleSource = func(string, string) (string, string) {
		mu.Lock()
		defer mu.Unlock()
		return "", title
	}
	f.p.titleDivergence.delay = time.Hour
	t.Cleanup(f.p.titleDivergence.close)
	f.p.RefreshDirectModeTools()
	url := f.serve(t)
	f.budget(t, autoroute.DirectFull)
	c := connectAuto(t, url, "")

	setTitle("")
	_, answer := c.rpc("tools/list", `{}`)
	require.NotContains(t, answer, "Zebra one")
	stream := c.listen()
	expectSilence(t, stream) // what it was answered is still the listing
	setTitle("Zebra one")
	f.p.RefreshDirectModeTools()
	expectNotice(t, stream, toolsChanged)
	_, answer = c.rpc("tools/list", `{}`)
	require.Contains(t, answer, "Zebra one")
}

// As above, with the answer still being written when the notice goes out: the
// stream sends one more after the request ended, and none once the client was
// answered with the current listing.
func TestTitleDivergence_AutoRoutingAnswerStillBeingWrittenGetsOneMore(t *testing.T) {
	tool := readTool("a", "one")
	tool.Annotations.Title = "Zebra one"
	f := newAutoFixture(t, []*config.ToolMetadata{tool}, nil)
	var title atomic.Value
	title.Store("Zebra one")
	f.p.titleSource = func(string, string) (string, string) { return "", title.Load().(string) }
	f.p.titleDivergence.delay = time.Hour
	t.Cleanup(f.p.titleDivergence.close)
	f.p.RefreshDirectModeTools()

	var hold atomic.Bool
	answered, release := make(chan struct{}), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(release) })
	defer letGo() // before the fixture waits for the held request
	srv := f.p.mainServer
	srv.logger = zap.NewNop()
	srv.idleSessions = newIdleSessions(func() time.Time { return f.clock })
	mcpHandler := clientFacingEraGuard(srv.defaultMCPTransport(nil))
	hs := httptest.NewServer(srv.mcpAuthMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mcpHandler.ServeHTTP(w, r)
		if r.Method == http.MethodPost && hold.CompareAndSwap(true, false) {
			close(answered) // built, and its request still open
			<-release
		}
	})))
	t.Cleanup(func() { closeHTTPFixture(hs) })
	url := hs.URL
	f.budget(t, autoroute.DirectFull)
	c := connectAuto(t, url, "")
	c.rpc("tools/list", `{}`)
	stream := c.listen()
	expectSilence(t, stream)

	hold.Store(true)
	title.Store("")
	done := make(chan string, 1)
	go func() {
		_, answer := c.rpc("tools/list", `{}`)
		done <- answer
	}()
	<-answered
	title.Store("Zebra one")
	f.p.RefreshDirectModeTools()
	expectNotice(t, stream, toolsChanged)
	for quiet := false; !quiet; { // the withdrawal may have been announced too
		select {
		case <-stream:
		case <-time.After(300 * time.Millisecond):
			quiet = true
		}
	}
	// The client follows the notice and is answered before the old answer ends.
	_, fresh := c.rpc("tools/list", `{}`)
	require.Contains(t, fresh, "Zebra one")
	expectSilence(t, stream)
	letGo()
	require.NotContains(t, <-done, "Zebra one")
	expectNotice(t, stream, toolsChanged)

	_, answer := c.rpc("tools/list", `{}`)
	require.Contains(t, answer, "Zebra one")
	expectSilence(t, stream)
}

// Divergences recorded while the scheduled rebuild waits behind a running one
// share it, and a rebuild that was waiting when the proxy closed does nothing.
func TestTitleDivergence_WaitingRebuildKeepsItsSlotAndStopsOnClose(t *testing.T) {
	f := newDivergenceFixture(t)
	var builds atomic.Int32
	discover := f.p.directDiscovery
	f.p.directDiscovery = func(ctx context.Context) ([]*config.ToolMetadata, []string, error) {
		builds.Add(1)
		return discover(ctx)
	}
	f.p.titleDivergence.delay = time.Millisecond
	f.setTitle("")

	f.p.directRefreshMu.Lock()
	for range 5 {
		f.list(t, f.p.directServer, nil)
		time.Sleep(20 * time.Millisecond) // the timer fires and waits for the lock
	}
	f.p.directRefreshMu.Unlock()
	require.Eventually(t, func() bool { return builds.Load() > 0 }, 5*time.Second, 5*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	assert.EqualValues(t, 1, builds.Load())

	f.setTitle("Create issue")
	f.p.RefreshDirectModeTools()
	before := builds.Load()
	f.setTitle("")
	f.p.directRefreshMu.Lock()
	f.list(t, f.p.directServer, nil)
	time.Sleep(20 * time.Millisecond)
	f.p.titleDivergence.close()
	f.p.directRefreshMu.Unlock()
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, before, builds.Load(), "nothing is rebuilt after close")
}
