package upstream

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/dialgate"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
)

// Spec 116 PR4 test fixtures (quickstart §T4): a counting MCP upstream (every
// HTTP request and every Authorization header it receives), a stdio marker
// command (one marker file per launch) and a one-shot park on an instance's
// dial gate.

// countingUpstream is an in-process MCP server (streamable HTTP or SSE)
// behind a handler that counts requests and Authorization headers.
//
// The endpoint lives under a path unique to this fixture. A request is counted
// when its path carries that token (with or without credentials), when it
// carries this fixture's own credential on any path, or when it is for an
// origin-level OAuth path (/.well-known/*, /authorize, /token, /register),
// which an OAuth attempt may reach without the token or a credential; those
// are counted whoever sent them, so the fixture fails closed. If this fixture
// ever advertises OAuth metadata, originOAuthPath must grow with it.
//
// The port is shared with whoever held it before: `go test ./...` runs
// packages in parallel, and other packages' test clients keep reconnecting to
// their own closed fixtures' ports (POST / initialize, GET / listen stream,
// DELETE / close). When the OS hands such a port to this fixture, that
// traffic is a stranger's, not a request to this endpoint (CI job
// 135134947938). It is answered 404 and kept in strays. Anything an instance sends to this endpoint, in any auth
// strategy, starts with a request to its URL (or a path-suffixed well-known
// document for it), and a credential sent to the wrong path is still caught by
// its fixture-specific value, so the zero-request invariants stay exact.
type countingUpstream struct {
	srv      *httptest.Server
	url      string
	token    string
	requests atomic.Int64
	auth     atomic.Int64
	strayMu  sync.Mutex
	stray    []string
	// holdCall, when set, blocks the `slow` tool until it is closed.
	holdCall chan struct{}
	inCall   chan struct{}
	callOnce sync.Once
	// holdList, when set, holds every tools/list request until the request
	// ends (the client side closes it); inList is closed by the first one.
	holdList atomic.Bool
	inList   chan struct{}
	listOnce sync.Once
	// open is every connection the server has accepted and not yet closed,
	// with whether each one has carried only stray requests so far (see
	// awaitQuiet).
	openMu sync.Mutex
	open   map[net.Conn]*fixtureConn
}

// fixtureConn is what the fixture knows about one open connection.
type fixtureConn struct {
	served    bool // carried a request to this endpoint
	strayOnly bool // carried requests, all of them strays
}

type fixtureConnKey struct{}

func newCountingUpstream(t *testing.T, kind string) *countingUpstream {
	t.Helper()
	up := &countingUpstream{holdCall: make(chan struct{}), inCall: make(chan struct{}), inList: make(chan struct{}), open: make(map[net.Conn]*fixtureConn)}
	mcpSrv := server.NewMCPServer("retire-fixture", "1.0.0", server.WithToolCapabilities(true))
	mcpSrv.AddTool(mcp.NewTool("echo", mcp.WithDescription("echo")), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	mcpSrv.AddTool(mcp.NewTool("slow", mcp.WithDescription("blocks until released")), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		up.callOnce.Do(func() { close(up.inCall) })
		select {
		case <-up.holdCall:
		case <-ctx.Done():
		}
		return mcp.NewToolResultText("slow done"), nil
	})

	// Every field and the handler are in place before Start: a stray request
	// may arrive the moment the port is listening.
	up.srv = httptest.NewUnstartedServer(nil)
	up.srv.Config.ConnState = func(c net.Conn, st http.ConnState) {
		up.openMu.Lock()
		defer up.openMu.Unlock()
		switch st {
		case http.StateNew:
			up.open[c] = &fixtureConn{}
		case http.StateClosed, http.StateHijacked:
			delete(up.open, c)
		}
	}
	up.srv.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		return context.WithValue(ctx, fixtureConnKey{}, c)
	}
	base := "http://" + up.srv.Listener.Addr().String()
	up.token = "fx-" + rand.Text()
	var inner http.Handler
	switch kind {
	case "sse":
		inner = server.NewSSEServer(mcpSrv, server.WithBaseURL(base), server.WithStaticBasePath("/"+up.token))
		up.url = base + "/" + up.token + "/sse"
	default:
		inner = server.NewStreamableHTTPServer(mcpSrv)
		up.url = base + "/" + up.token + "/mcp"
	}
	up.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, up.token) && r.Header.Get("Authorization") != fixtureBearer(up.url) && !originOAuthPath(r.URL.Path) {
			up.strayMu.Lock()
			up.stray = append(up.stray, r.Method+" "+r.URL.RequestURI())
			up.strayMu.Unlock()
			up.markConn(r, false)
			http.NotFound(w, r)
			return
		}
		up.markConn(r, true)
		up.requests.Add(1)
		if r.Header.Get("Authorization") != "" {
			up.auth.Add(1)
		}
		if up.holdList.Load() && r.Body != nil {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			if bytes.Contains(body, []byte(`"tools/list"`)) {
				up.listOnce.Do(func() { close(up.inList) })
				<-r.Context().Done()
				return
			}
		}
		inner.ServeHTTP(w, r)
	})
	up.srv.Start()
	t.Cleanup(func() {
		up.release()
		up.srv.CloseClientConnections()
		up.srv.Close()
	})
	return up
}

func (u *countingUpstream) release() {
	select {
	case <-u.holdCall:
	default:
		close(u.holdCall)
	}
}

// markConn records that r's connection carried a request, to this endpoint
// (served) or a stray.
func (u *countingUpstream) markConn(r *http.Request, served bool) {
	c, _ := r.Context().Value(fixtureConnKey{}).(net.Conn)
	u.openMu.Lock()
	defer u.openMu.Unlock()
	fc := u.open[c]
	if fc == nil {
		return
	}
	if served {
		fc.served, fc.strayOnly = true, false
	} else if !fc.served {
		fc.strayOnly = true
	}
}

// awaitQuiet waits until no open connection can still deliver a request to
// this endpoint: every connection that carried one, or that has carried
// nothing yet, is closed (connections that carried only strays are left
// alone). A request an instance wrote before it was retired can sit in the
// server's socket buffer and be counted only when the server reads it (the
// list_changed GET stream is opened asynchronously after connect, #2168).
// The server reads such a request before it sees the close (or loses it to
// a reset), so once the connection is closed here it was counted or never
// will be. Call it after the instance's
// connections are closed (Retire), before reading a baseline with counts.
func (u *countingUpstream) awaitQuiet(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		u.openMu.Lock()
		defer u.openMu.Unlock()
		for _, fc := range u.open {
			if !fc.strayOnly {
				return false
			}
		}
		return true
	}, 10*time.Second, 5*time.Millisecond, "the fixture still has a connection that may carry a request")
}

func (u *countingUpstream) counts() (requests, auth int64) {
	return u.requests.Load(), u.auth.Load()
}

// strays lists the requests that reached this port for some other endpoint
// ("METHOD request-uri"); they are not counted.
func (u *countingUpstream) strays() []string {
	u.strayMu.Lock()
	defer u.strayMu.Unlock()
	return append([]string(nil), u.stray...)
}

// originOAuthPath reports an origin-level path an OAuth attempt may request
// without the endpoint's path or a credential: RFC 8414 / RFC 9728 well-known
// documents and the default endpoints mcp-go falls back to without metadata.
func originOAuthPath(path string) bool {
	if strings.HasPrefix(path, "/.well-known/") {
		return true
	}
	switch path {
	case "/authorize", "/token", "/register":
		return true
	}
	return false
}

// fixtureBearer is the static credential httpServerConfig gives an instance
// of the fixture at url: unique to that fixture, so the fixture can tell its
// own instance's credential from a stranger's on any path.
func fixtureBearer(url string) string {
	for _, seg := range strings.Split(url, "/") {
		if strings.HasPrefix(seg, "fx-") {
			return "Bearer qa-secret-" + seg
		}
	}
	return "Bearer qa-secret"
}

func httpServerConfig(name, url, kind string) *config.ServerConfig {
	proto := "streamable-http"
	if kind == "sse" {
		proto = "sse"
	}
	return &config.ServerConfig{
		Name:     name,
		URL:      url,
		Protocol: proto,
		Enabled:  true,
		Headers:  map[string]string{"Authorization": fixtureBearer(url)},
	}
}

// markerCommand returns a stdio server config whose command creates a fresh
// marker file in dir every time it is launched, starts a descendant that
// creates a child-* file, then idles. Neither the shell nor the descendant
// execs away its command line, so both keep dir in their arguments for
// processAlive to find (the trailing `:` stops sh from exec'ing its last
// command), and the descendant shows whether the whole process group, not
// only the immediate child, is killed.
func markerCommand(t *testing.T, name, dir string) *config.ServerConfig {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("marker launcher uses sh")
	}
	return &config.ServerConfig{
		Name:     name,
		Command:  "/bin/sh",
		Args:     []string{"-c", `touch "` + dir + `/marker-$$"; /bin/sh -c 'touch "` + dir + `/child-$$"; sleep 30; :' & wait; :`},
		Protocol: "stdio",
		Enabled:  true,
	}
}

func markers(t *testing.T, dir string) int {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, "marker-*"))
	require.NoError(t, err)
	return len(m)
}

// descendants counts the child-* files markerCommand's descendants created.
func descendants(t *testing.T, dir string) int {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, "child-*"))
	require.NoError(t, err)
	return len(m)
}

// parkFirstAdmit parks the first admitted section (a launch or a dial) of
// inst's gate before it takes the gate's read lock: the window after the
// instance's last registry lookup and before it launches or sends anything.
func parkFirstAdmit(inst *managed.Client) (parked <-chan struct{}, release func()) {
	p := make(chan struct{})
	r := make(chan struct{})
	var once atomic.Bool
	inst.Gate().SetHooks(&dialgate.Hooks{BeforeAdmit: func() {
		if once.CompareAndSwap(false, true) {
			close(p)
			<-r
		}
	}})
	var relOnce sync.Once
	return p, func() { relOnce.Do(func() { close(r) }) }
}

func connectAsync(inst *managed.Client) <-chan error {
	errc := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		errc <- inst.Connect(ctx)
	}()
	return errc
}

// waitHook waits for a parked operation to reach its hook. A Connect that
// fails before the hook ends the wait with its error instead of hanging the
// suite, and so does a hook that is never reached.
func waitHook(t *testing.T, hook <-chan struct{}, errc <-chan error) {
	t.Helper()
	select {
	case <-hook:
	case err := <-errc:
		t.Fatalf("the operation ended before reaching its hook: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for the operation to reach its hook")
	}
}

func waitErr(t *testing.T, errc <-chan error) error {
	t.Helper()
	select {
	case err := <-errc:
		return err
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for the parked operation")
		return nil
	}
}

func setStdioLaunchHookForTest(fn func()) (restore func()) {
	return core.SetStdioLaunchHookForTest(fn)
}

// processAlive reports whether a live (non-zombie) process has needle in its
// command line.
func processAlive(t *testing.T, needle string) bool {
	t.Helper()
	out, err := exec.Command("ps", "-axo", "stat=,command=").Output()
	require.NoError(t, err)
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || !strings.Contains(line, needle) || strings.HasPrefix(line, "Z") {
			continue
		}
		if strings.Contains(line, "ps -axo") {
			continue
		}
		return true
	}
	return false
}
