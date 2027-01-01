package managed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/headerfwd"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// flakyUpstream is a real MCP server whose tools/call and prompts/get answers
// can be replaced at the HTTP level; everything else (ping included) works.
type flakyUpstream struct {
	*httptest.Server
	fail      atomic.Pointer[func(http.ResponseWriter)]
	pingError atomic.Pointer[string]
}

// answerPingWithError makes the server answer ping with a JSON-RPC error.
func (f *flakyUpstream) answerPingWithError(message string) { f.pingError.Store(&message) }

func (f *flakyUpstream) failWith(answer func(http.ResponseWriter)) { f.fail.Store(&answer) }

func newFlakyUpstream(t *testing.T) *flakyUpstream {
	t.Helper()
	srv := mcpserver.NewMCPServer("up", "0", mcpserver.WithToolCapabilities(true), mcpserver.WithPromptCapabilities(true))
	srv.AddTool(mcp.NewTool("t"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, errors.New("database timeout")
	})
	srv.AddPrompt(mcp.NewPrompt("p"), func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return nil, errors.New("database timeout")
	})
	inner := mcpserver.NewStreamableHTTPServer(srv)
	f := &flakyUpstream{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if fail := f.fail.Load(); fail != nil &&
			(bytes.Contains(body, []byte(`"tools/call"`)) || bytes.Contains(body, []byte(`"prompts/get"`))) {
			(*fail)(w)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if msg := f.pingError.Load(); msg != nil && json.Unmarshal(body, &req) == nil && req.Method == "ping" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32603, "message": *msg}})
			return
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { closeHTTPFixture(f.Server) })
	return f
}

// dropConnection closes the connection after the request was read, which the
// client sees as an EOF.
func dropConnection(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

// resetConnection aborts the connection after the request was read (TCP RST).
func resetConnection(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		_ = conn.(*net.TCPConn).SetLinger(0)
		_ = conn.Close()
	}
}

// requestsUnderTest are the managed calls that share one classifier.
var requestsUnderTest = map[string]func(*Client) error{
	"tools/call":  func(mc *Client) error { _, err := mc.CallTool(context.Background(), "t", nil); return err },
	"prompts/get": func(mc *Client) error { _, err := mc.GetPrompt(context.Background(), "p", nil); return err },
}

// One failed request on a server that still answers pings must not take the
// server away from every other client.
func TestRequestFailure_LiveServerStaysReady(t *testing.T) {
	for name, tc := range map[string]struct {
		fail    func(http.ResponseWriter)
		wantErr string
		probes  int
	}{
		"error answer that mentions a timeout": {wantErr: "database timeout"},
		"gateway timeout": {wantErr: "504", probes: 1, fail: func(w http.ResponseWriter) {
			http.Error(w, "upstream request timeout", http.StatusGatewayTimeout)
		}},
		"dropped connection": {wantErr: "EOF", probes: 1, fail: dropConnection},
		"reset connection":   {wantErr: "tcp", probes: 1, fail: resetConnection},
	} {
		for method, request := range requestsUnderTest {
			t.Run(name+"/"+method, func(t *testing.T) {
				up := newFlakyUpstream(t)
				mc := connectedManagedTestClient(t, up.URL)
				prober := newRecordingProber(nil)
				mc.healthProbe = prober
				if tc.fail != nil {
					up.failWith(tc.fail)
				}
				require.ErrorContains(t, request(mc), tc.wantErr)
				if tc.probes > 0 {
					prober.waitForPing(t)
				} else {
					time.Sleep(50 * time.Millisecond)
				}
				assert.Equal(t, tc.probes, prober.pingCount())
				assert.Equal(t, types.StateReady, mc.StateManager.GetState())
			})
		}
	}
}

// A server that drops the connection because it is gone is still found: the
// probe that follows is refused.
func TestRequestFailure_DroppedConnectionOfDeadServerIsMarked(t *testing.T) {
	for method, request := range requestsUnderTest {
		t.Run(method, func(t *testing.T) {
			up := newFlakyUpstream(t)
			mc := connectedManagedTestClient(t, up.URL)
			up.failWith(func(w http.ResponseWriter) {
				_ = up.Listener.Close() // no new connection from here on
				up.Config.SetKeepAlivesEnabled(false)
				dropConnection(w)
			})
			require.ErrorContains(t, request(mc), "EOF")
			assert.Eventually(t, func() bool { return mc.StateManager.GetState() == types.StateError },
				10*time.Second, 10*time.Millisecond)
			assert.True(t, mc.StateManager.GetConnectionInfo().NetworkFailure, "the connectivity watcher must see it")
		})
	}
}

func TestClassifyRequestFailure(t *testing.T) {
	raised := func(err error) error { return fmt.Errorf("X failed: %w", transport.NewError(err)) }
	for name, tc := range map[string]struct {
		err  error
		want requestFailure
	}{
		"json-rpc error with network words": {errors.New("storage backend connection reset"), failureOfRequest},
		// A lost SSE stream is noticed when it happens, so this is one slow answer.
		"SSE response timeout":  {raised(errors.New("timeout waiting for SSE response after 1m0s")), failureAmbiguous},
		"stream without answer": {raised(errors.New("SSE stream ended without a response")), failureAmbiguous},
		"tool name with a network word": {
			fmt.Errorf("CallTool failed for 'set_timeout': %w", transport.NewError(errors.New("failed to decode response"))), failureOfRequest},
		"504 with timeout text": {raised(errors.New("request failed with status 504: upstream request timeout")), failureAmbiguous},
		"502 quoting the gateway's own dial": {
			raised(errors.New("request failed with status 502: dial tcp 10.0.0.1:80: connection refused")), failureAmbiguous},
		"400 mentioning a timeout": {raised(errors.New("request failed with status 400: bad timeout value")), failureOfRequest},
		"EOF":                      {raised(fmt.Errorf(`Post "http://x": %w`, io.EOF)), failureAmbiguous},
		"unexpected EOF":           {raised(io.ErrUnexpectedEOF), failureAmbiguous},
		"canceled inside":          {raised(context.Canceled), failureAmbiguous},
		"session recovery timed out": {
			errors.Join(raised(transport.ErrSessionTerminated), context.DeadlineExceeded), failureAmbiguous},
		"reset while waiting":      {raised(&url.Error{Op: "Post", URL: "http://x", Err: resetByPeer("read")}), failureAmbiguous},
		"reset while sending":      {raised(&url.Error{Op: "Post", URL: "http://x", Err: resetByPeer("write")}), failureAmbiguous},
		"reset while dialing":      {raised(&url.Error{Op: "Post", URL: "http://x", Err: resetByPeer("dial")}), failureOfConnection},
		"broken pipe to a process": {raised(&os.PathError{Op: "write", Path: "|1", Err: syscall.EPIPE}), failureOfConnection},
		"refused":                  {raised(errors.New("dial tcp 127.0.0.1:1: connect: connection refused")), failureOfConnection},
		"dial timeout":             {raised(errors.New("dial tcp 10.0.0.1:443: i/o timeout")), failureOfConnection},
		"closed stdio transport":   {raised(transport.ErrTransportClosed), failureOfConnection},
	} {
		t.Run(name, func(t *testing.T) {
			mc := newTestClientForHealth(t)
			assert.Equal(t, tc.want, mc.classifyRequestFailure(context.Background(), tc.err))
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			assert.Equal(t, failureOfRequest, mc.classifyRequestFailure(ctx, tc.err), "the caller gave up")
		})
	}
}

// A server whose address holds a masked secret is still marked when refused:
// scrubbing hides the transport wrapper, not the network error.
func TestClassifyRequestFailure_ScrubbedRefusalStillCounts(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}
	err := headerfwd.ScrubErrorFunc(
		transport.NewError(&url.Error{Op: "Post", URL: "http://tenant-s3cret.test/mcp", Err: refused}),
		func(s string) string { return strings.ReplaceAll(s, "s3cret", "***") })
	require.NotContains(t, err.Error(), "s3cret")
	mc := newTestClientForHealth(t)
	assert.Equal(t, failureOfConnection, mc.classifyRequestFailure(context.Background(), err))
}
