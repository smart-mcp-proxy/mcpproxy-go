package stdiobridge

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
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
	"go.uber.org/zap"
)

// fixture is an mcp-go Streamable HTTP server served on a Unix socket and on
// TCP, with the same instance header the core sets (FR-009c).
type fixture struct {
	t        *testing.T
	mcp      *server.MCPServer
	instance string
	sockPath string
	tcpURL   string
	calls    atomic.Int32

	mu         sync.Mutex
	requests   []recordedRequest
	clientInfo json.RawMessage

	listeners []net.Listener
	servers   []*http.Server
	// wrap, when set, replaces the handler in front of the MCP server.
	wrap func(next http.Handler) http.Handler
}

type recordedRequest struct {
	method string
	path   string
	header http.Header
	body   string
}

type fixtureOptions struct {
	instance string // "" = no instance header (an older core)
	wrap     func(next http.Handler) http.Handler
	noSocket bool
	sockPath string
}

// skipUnixIPCOnWindows skips a test that reaches the core over a unix://
// endpoint: on Windows the core's IPC is a named pipe and the bridge's dialer
// handles only npipe://, so those paths are covered by the TCP tests there.
func skipUnixIPCOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix:// IPC is not used on Windows (the core listens on a named pipe)")
	}
}

func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sb")
	if err != nil || len(dir) > 80 {
		dir, err = os.MkdirTemp("/tmp", "sb")
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func newFixture(t *testing.T, o fixtureOptions) *fixture {
	t.Helper()
	f := &fixture{t: t, instance: o.instance, wrap: o.wrap}
	hooks := &server.Hooks{}
	hooks.AddAfterInitialize(func(_ context.Context, _ any, req *mcp.InitializeRequest, _ *mcp.InitializeResult) {
		raw, _ := json.Marshal(req.Params.ClientInfo)
		f.mu.Lock()
		f.clientInfo = raw
		f.mu.Unlock()
	})
	f.mcp = server.NewMCPServer("fixture", "1.0.0",
		server.WithToolCapabilities(true),
		server.WithHooks(hooks),
		server.WithLegacyServerInitiatedRequests(), //nolint:staticcheck // the core serves the session era, where server requests exist
	)
	f.mcp.AddTool(mcp.NewTool("echo", mcp.WithString("text")), func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText(req.GetString("text", "")), nil
	})
	f.mcp.AddTool(mcp.NewTool("count"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		n := f.calls.Add(1)
		return mcp.NewToolResultText(fmt.Sprint(n)), nil
	})
	f.mcp.AddTool(mcp.NewTool("slow"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		select {
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
		}
		return mcp.NewToolResultText("slow done"), nil
	})
	f.mcp.AddTool(mcp.NewTool("sample"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		res, err := f.mcp.RequestSampling(ctx, mcp.CreateMessageRequest{CreateMessageParams: mcp.CreateMessageParams{ //nolint:staticcheck // exercises a server→client request
			Messages:  []mcp.SamplingMessage{{Role: mcp.RoleUser, Content: mcp.NewTextContent("hi")}},
			MaxTokens: 5,
		}})
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		b, _ := json.Marshal(res.Content)
		return mcp.NewToolResultText("sampled:" + string(b)), nil
	})
	f.mcp.AddTool(mcp.NewTool("notify"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		f.mcp.SendNotificationToAllClients("notifications/tools/list_changed", nil)
		return mcp.NewToolResultText("notified"), nil
	})
	f.mcp.AddTool(mcp.NewTool("secret"), func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("value=" + req.GetString("text", "")), nil
	})

	if !o.noSocket && runtime.GOOS != "windows" {
		f.sockPath = o.sockPath
		if f.sockPath == "" {
			f.sockPath = filepath.Join(shortTempDir(t), "c.sock")
		}
		f.serveOn(t, "unix", f.sockPath)
	}
	ln := f.serveOn(t, "tcp", "127.0.0.1:0")
	f.tcpURL = "http://" + ln.Addr().String() + "/mcp"
	t.Cleanup(f.close)
	return f
}

func (f *fixture) handler() http.Handler {
	streamable := server.NewStreamableHTTPServer(f.mcp)
	var mcpHandler http.Handler = streamable
	if f.wrap != nil {
		mcpHandler = f.wrap(streamable)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/ready", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ready":true}`))
	})
	mux.Handle("/mcp", mcpHandler)
	mux.Handle("/mcp/", mcpHandler)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := ""
		if r.Method == http.MethodPost && r.Body != nil {
			raw, _ := io.ReadAll(r.Body)
			body = string(raw)
			r.Body = io.NopCloser(strings.NewReader(body))
		}
		f.mu.Lock()
		f.requests = append(f.requests, recordedRequest{method: r.Method, path: r.URL.Path, header: r.Header.Clone(), body: body})
		f.mu.Unlock()
		if f.instanceID() != "" && (r.URL.Path == "/ready" || strings.HasPrefix(r.URL.Path, "/mcp")) {
			w.Header().Set(headerInstance, f.instanceID())
		}
		mux.ServeHTTP(w, r)
	})
}

func (f *fixture) instanceID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.instance
}

func (f *fixture) setInstance(id string) {
	f.mu.Lock()
	f.instance = id
	f.mu.Unlock()
}

func (f *fixture) serveOn(t *testing.T, network, addr string) net.Listener {
	t.Helper()
	ln, err := net.Listen(network, addr)
	require.NoError(t, err)
	srv := &http.Server{Handler: f.handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	f.mu.Lock()
	f.listeners = append(f.listeners, ln)
	f.servers = append(f.servers, srv)
	f.mu.Unlock()
	return ln
}

func (f *fixture) close() {
	f.mu.Lock()
	servers := f.servers
	f.servers = nil
	f.mu.Unlock()
	for _, s := range servers {
		_ = s.Close()
	}
}

func (f *fixture) recorded() []recordedRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recordedRequest(nil), f.requests...)
}

func (f *fixture) ipcCandidate(path string) Candidate {
	skipUnixIPCOnWindows(f.t)
	return Candidate{Kind: KindIPC, IPC: "unix://" + f.sockPath, URL: "http://localhost" + path}
}

// harness runs a bridge on pipes and reads its stdout line by line.
type harness struct {
	t      *testing.T
	in     *io.PipeWriter
	lines  chan string
	done   chan error
	cancel context.CancelFunc
	raw    *rawCapture
	b      *Bridge
}

type rawCapture struct {
	mu  sync.Mutex
	buf []byte
}

func (r *rawCapture) Write(p []byte) (int, error) {
	r.mu.Lock()
	r.buf = append(r.buf, p...)
	r.mu.Unlock()
	return len(p), nil
}

func (h *harness) output() string {
	h.raw.mu.Lock()
	defer h.raw.mu.Unlock()
	return string(h.raw.buf)
}

func defaultOptions(cands ...Candidate) Options {
	return Options{
		Candidates:       func() []Candidate { return cands },
		Wait:             3 * time.Second,
		Version:          "test",
		Logger:           zap.NewNop(),
		ProtocolVersions: mcp.LegacyProtocolVersions(),
		PeerCheck:        func(net.Conn) error { return nil },
	}
}

func startBridge(t *testing.T, o Options) *harness {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	h := &harness{t: t, in: inW, lines: make(chan string, 1024), done: make(chan error, 1), raw: &rawCapture{}}
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	b := New(o)
	h.b = b
	go func() {
		err := b.Run(ctx, inR, io.MultiWriter(outW, h.raw))
		_ = outW.Close()
		h.done <- err
	}()
	go func() {
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 1<<20), 64<<20)
		for sc.Scan() {
			h.lines <- sc.Text()
		}
		close(h.lines)
	}()
	t.Cleanup(func() {
		cancel()
		_ = inW.Close()
	})
	return h
}

// send writes one line to the bridge's stdin. A bridge that stopped reading
// fails the test instead of hanging it until the package timeout.
func (h *harness) send(line string) {
	h.t.Helper()
	errc := make(chan error, 1)
	go func() {
		_, err := io.WriteString(h.in, line+"\n")
		errc <- err
	}()
	select {
	case err := <-errc:
		require.NoError(h.t, err)
	case <-time.After(10 * time.Second):
		h.t.Fatal("timed out writing to the bridge's stdin")
	}
}

// recv returns the next stdout message, decoded.
func (h *harness) recv() map[string]any {
	h.t.Helper()
	select {
	case line, ok := <-h.lines:
		require.True(h.t, ok, "stdout closed")
		var m map[string]any
		require.NoError(h.t, json.Unmarshal([]byte(line), &m), "stdout line must be JSON: %q", line)
		return m
	case <-time.After(10 * time.Second):
		h.t.Fatal("timed out waiting for stdout")
		return nil
	}
}

// recvID returns the next message carrying the given id, skipping others.
func (h *harness) recvID(id any) map[string]any {
	h.t.Helper()
	for {
		m := h.recv()
		if fmt.Sprint(m["id"]) == fmt.Sprint(id) && m["method"] == nil {
			return m
		}
	}
}

func (h *harness) wait() error {
	h.t.Helper()
	select {
	case err := <-h.done:
		return err
	case <-time.After(15 * time.Second):
		h.t.Fatal("bridge did not exit")
		return nil
	}
}

const initLine = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{"sampling":{}},"clientInfo":{"name":"claude-ai","version":"0.1"}}}`
const initializedLine = `{"jsonrpc":"2.0","method":"notifications/initialized"}`

func (h *harness) initialize() map[string]any {
	h.t.Helper()
	h.send(initLine)
	resp := h.recvID(1)
	require.NotNil(h.t, resp["result"], "initialize failed: %v", resp)
	h.send(initializedLine)
	return resp
}

func resultText(t *testing.T, m map[string]any) string {
	t.Helper()
	res, ok := m["result"].(map[string]any)
	require.True(t, ok, "no result: %v", m)
	content := res["content"].([]any)
	return content[0].(map[string]any)["text"].(string)
}

func errorMessage(t *testing.T, m map[string]any) string {
	t.Helper()
	e, ok := m["error"].(map[string]any)
	require.True(t, ok, "no error: %v", m)
	return e["message"].(string)
}
