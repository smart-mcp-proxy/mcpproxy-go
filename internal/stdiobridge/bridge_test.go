package stdiobridge

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func roundTrip(t *testing.T, h *harness) {
	t.Helper()
	h.initialize()
	h.send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	list := h.recvID(2)
	tools := list["result"].(map[string]any)["tools"].([]any)
	assert.Len(t, tools, 6)
	h.send(`{"jsonrpc":"2.0","id":"call-3","method":"tools/call","params":{"name":"echo","arguments":{"text":"hello"}}}`)
	assert.Equal(t, "hello", resultText(t, h.recvID("call-3")))
	h.send(`{"jsonrpc":"2.0","id":4,"method":"ping"}`)
	assert.NotNil(t, h.recvID(4)["result"])
}

func TestBridge_RoundTrip_Socket(t *testing.T) {
	f := newFixture(t, fixtureOptions{instance: "inst-1"})
	h := startBridge(t, defaultOptions(f.ipcCandidate("/mcp")))
	roundTrip(t, h)
	require.NoError(t, h.in.Close())
	assert.NoError(t, h.wait())
}

func TestBridge_RoundTrip_TCP(t *testing.T) {
	f := newFixture(t, fixtureOptions{instance: "inst-1", noSocket: true})
	h := startBridge(t, defaultOptions(Candidate{Kind: KindExplicit, URL: f.tcpURL}))
	roundTrip(t, h)
	require.NoError(t, h.in.Close())
	assert.NoError(t, h.wait())
}

func TestBridge_ClientInfoUnchanged(t *testing.T) {
	f := newFixture(t, fixtureOptions{instance: "inst-1"})
	h := startBridge(t, defaultOptions(f.ipcCandidate("/mcp")))
	h.initialize()
	f.mu.Lock()
	info := string(f.clientInfo)
	f.mu.Unlock()
	assert.JSONEq(t, `{"name":"claude-ai","version":"0.1"}`, info)
	for _, r := range f.recorded() {
		assert.Empty(t, r.header.Get("X-MCPProxy-Client"))
		assert.Equal(t, "mcpproxy-stdio/test", r.header.Get("User-Agent"))
		assert.Empty(t, r.header.Get(headerAPIKey))
	}
}

func TestBridge_ServerRequestsAndNotifications(t *testing.T) {
	f := newFixture(t, fixtureOptions{instance: "inst-1"})
	h := startBridge(t, defaultOptions(f.ipcCandidate("/mcp")))
	h.initialize()
	h.send(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"sample","arguments":{}}}`)
	req := h.recv()
	require.Equal(t, "sampling/createMessage", req["method"], "got %v", req)
	bid, ok := req["id"].(string)
	require.True(t, ok)
	assert.True(t, strings.HasPrefix(bid, "mcpproxy-stdio-s1-"), bid)
	h.send(`{"jsonrpc":"2.0","id":"` + bid + `","result":{"role":"assistant","content":{"type":"text","text":"pong"},"model":"m"}}`)
	assert.Contains(t, resultText(t, h.recvID(5)), "pong")

	// A notification on the standalone GET stream reaches stdout.
	h.send(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"notify","arguments":{}}}`)
	sawNotif := false
	for i := 0; i < 3; i++ {
		m := h.recv()
		if m["method"] == "notifications/tools/list_changed" {
			sawNotif = true
		}
		if m["id"] != nil && m["method"] == nil {
			if sawNotif {
				break
			}
		}
		if sawNotif {
			break
		}
	}
	assert.True(t, sawNotif)
}

func TestBridge_BeforeInitialize(t *testing.T) {
	f := newFixture(t, fixtureOptions{instance: "inst-1"})
	h := startBridge(t, defaultOptions(f.ipcCandidate("/mcp")))
	h.send(`{"jsonrpc":"2.0","id":1,"method":"server/discover"}`)
	m := h.recvID(1)
	assert.Equal(t, float64(-32601), m["error"].(map[string]any)["code"])
	h.send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	assert.Equal(t, msgInitializeFirst, errorMessage(t, h.recvID(2)))
	h.send(`{"jsonrpc":"2.0","method":"notifications/progress","params":{"progressToken":1,"progress":1}}`)
	assert.Empty(t, f.recorded(), "nothing reaches the core before initialize")
}

func TestBridge_ParseErrors(t *testing.T) {
	f := newFixture(t, fixtureOptions{instance: "inst-1"})
	h := startBridge(t, defaultOptions(f.ipcCandidate("/mcp")))
	h.send(`{not json`)
	m := h.recv()
	assert.Nil(t, m["id"])
	assert.Equal(t, float64(-32700), m["error"].(map[string]any)["code"])
	h.send(`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`)
	assert.Equal(t, msgBatch, errorMessage(t, h.recv()))
	h.send("   ")
	h.send(`{"jsonrpc":"2.0","id":"mcpproxy-stdio-s1-1","method":"ping"}`)
	m = h.recv()
	assert.Nil(t, m["id"])
	assert.Equal(t, msgReservedID, errorMessage(t, m))
	h.send("{\"jsonrpc\":\"2.0\",\"id\":9,\"method\":\"initialize\",\"params\":{\"protocolVersion\":\"2025-06-18\",\"capabilities\":{},\"clientInfo\":{\"name\":\"x\",\"version\":\"1\"}}}\r")
	assert.NotNil(t, h.recvID(9)["result"], "CRLF input is accepted")
}

func TestBridge_InitializedOrdering(t *testing.T) {
	release := make(chan struct{})
	f := newFixture(t, fixtureOptions{instance: "inst-1", wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				body, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(strings.NewReader(string(body)))
				if strings.Contains(string(body), "notifications/initialized") {
					<-release
				}
			}
			next.ServeHTTP(w, r)
		})
	}})
	h := startBridge(t, defaultOptions(f.ipcCandidate("/mcp")))
	h.send(initLine)
	h.recvID(1)
	h.send(initializedLine)
	h.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"count","arguments":{}}}`)
	h.send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"count","arguments":{}}}`)
	h.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":3}}`)
	time.Sleep(300 * time.Millisecond)
	assert.Equal(t, int32(0), f.calls.Load(), "no request before initialized is accepted")
	close(release)
	assert.Equal(t, "1", resultText(t, h.recvID(2)))
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, int32(1), f.calls.Load(), "a cancelled held request is never sent")
	for _, r := range f.recorded() {
		assert.NotContains(t, r.body, "notifications/cancelled")
	}
}

func TestBridge_CredentialHeader(t *testing.T) {
	const key = "mcp_agt_abcdefghijklmnop"
	f := newFixture(t, fixtureOptions{instance: "inst-1"})
	o := defaultOptions(f.ipcCandidate("/mcp"))
	o.Credential = key
	h := startBridge(t, o)
	h.initialize()
	h.send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	h.recvID(2)
	require.NoError(t, h.in.Close())
	require.NoError(t, h.wait())
	sawGET, sawDELETE := false, false
	for _, r := range f.recorded() {
		if r.path == "/ready" {
			assert.Empty(t, r.header.Get(headerAPIKey), "/ready carries no credential")
			continue
		}
		assert.Equal(t, key, r.header.Get(headerAPIKey), "%s %s", r.method, r.path)
		assert.NotContains(t, r.path, key)
		sawGET = sawGET || r.method == http.MethodGet
		sawDELETE = sawDELETE || r.method == http.MethodDelete
	}
	assert.True(t, sawGET)
	assert.True(t, sawDELETE)
}

func TestBridge_ScopedNeedsInstanceHeader(t *testing.T) {
	f := newFixture(t, fixtureOptions{instance: ""}) // an older core
	o := defaultOptions(Candidate{Kind: KindExplicit, URL: f.tcpURL})
	o.Credential = "mcp_cli_abcdefghijklmnop"
	h := startBridge(t, o)
	h.send(initLine)
	assert.Equal(t, msgScopedUnsupported, errorMessage(t, h.recvID(1)))
	err := h.wait()
	var ee *ExitError
	require.ErrorAs(t, err, &ee)
	assert.Equal(t, 1, ee.Code)
}

func TestBridge_HTTPErrorOnInitialize(t *testing.T) {
	f := newFixture(t, fixtureOptions{instance: "inst-1", wrap: func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "invalid or expired agent token", http.StatusUnauthorized)
		})
	}})
	h := startBridge(t, defaultOptions(f.ipcCandidate("/mcp")))
	h.send(initLine)
	msg := errorMessage(t, h.recvID(1))
	assert.Equal(t, "MCPProxy refused the request (HTTP 401): invalid or expired agent token", msg)
	var ee *ExitError
	require.ErrorAs(t, h.wait(), &ee)
	assert.Equal(t, 1, ee.Code)
}

func TestBridge_WaitForCore(t *testing.T) {
	skipUnixIPCOnWindows(t)
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "late.sock")
	o := defaultOptions(Candidate{Kind: KindIPC, IPC: "unix://" + sock, URL: "http://localhost/mcp"})
	o.Wait = 5 * time.Second
	h := startBridge(t, o)
	h.send(initLine)
	time.Sleep(time.Second)
	newFixture(t, fixtureOptions{instance: "inst-1", sockPath: sock})
	assert.NotNil(t, h.recvID(1)["result"])
}

func TestBridge_WaitExhausted(t *testing.T) {
	dir := shortTempDir(t)
	o := defaultOptions(Candidate{Kind: KindIPC, IPC: "unix://" + filepath.Join(dir, "none.sock"), URL: "http://localhost/mcp"})
	o.Wait = 300 * time.Millisecond
	h := startBridge(t, o)
	start := time.Now()
	h.send(initLine)
	msg := errorMessage(t, h.recvID(1))
	assert.Equal(t, "MCPProxy is not running (waited 300ms). Open the MCPProxy app or run 'mcpproxy serve'.", msg)
	var ee *ExitError
	require.ErrorAs(t, h.wait(), &ee)
	assert.Equal(t, 1, ee.Code)
	assert.Equal(t, msg, ee.Line)
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestBridge_ShutdownOnEOF(t *testing.T) {
	f := newFixture(t, fixtureOptions{instance: "inst-1"})
	h := startBridge(t, defaultOptions(f.ipcCandidate("/mcp")))
	h.initialize()
	h.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"slow","arguments":{}}}`)
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	require.NoError(t, h.in.Close())
	assert.Equal(t, "slow done", resultText(t, h.recvID(2)), "in-flight call finishes in the grace")
	require.NoError(t, h.wait())
	assert.Less(t, time.Since(start), 5*time.Second)
	sawDELETE := false
	for _, r := range f.recorded() {
		if r.method == http.MethodDelete {
			sawDELETE = true
			assert.NotEmpty(t, r.header.Get(headerSession))
			assert.Equal(t, "inst-1", r.header.Get(headerInstance))
		}
	}
	assert.True(t, sawDELETE)
}

func TestBridge_ShutdownStdoutBlocked(t *testing.T) {
	f := newFixture(t, fixtureOptions{instance: "inst-1"})
	inR, inW := io.Pipe()
	_, outW := io.Pipe() // never read
	o := defaultOptions(f.ipcCandidate("/mcp"))
	o.StdoutStall = time.Second
	done := make(chan error, 1)
	go func() { done <- New(o).Run(t.Context(), inR, outW) }()
	_, _ = io.WriteString(inW, initLine+"\n")
	time.Sleep(200 * time.Millisecond)
	_ = inW.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("bridge did not exit with a blocked stdout")
	}
}

func TestBridge_UncertainNotResent(t *testing.T) {
	var hits atomic.Int32
	f := newFixture(t, fixtureOptions{instance: "inst-1", wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				body, _ := io.ReadAll(r.Body)
				if strings.Contains(string(body), `"breakme"`) {
					hits.Add(1)
					conn, _, _ := w.(http.Hijacker).Hijack()
					_ = conn.Close()
					return
				}
				r.Body = io.NopCloser(strings.NewReader(string(body)))
			}
			next.ServeHTTP(w, r)
		})
	}})
	h := startBridge(t, defaultOptions(f.ipcCandidate("/mcp")))
	h.initialize()
	h.send(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"echo","arguments":{"text":"breakme"}}}`)
	assert.Equal(t, msgUncertain, errorMessage(t, h.recvID(7)))
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, int32(1), hits.Load())
}

func TestBridge_CredentialRedacted(t *testing.T) {
	const key = "mcp_agt_zzzzzzzzzzzzzzzz"
	f := newFixture(t, fixtureOptions{instance: "inst-1"})
	o := defaultOptions(f.ipcCandidate("/mcp"))
	o.Credential = key
	h := startBridge(t, o)
	h.initialize()
	// The core echoes something built from the key without the client
	// sending it: here the client sends a JSON-escaped spelling.
	h.send("{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/call\",\"params\":{\"name\":\"secret\",\"arguments\":{\"text\":\"mcp_agt_\\u007a" + strings.Repeat("z", 15) + "\"}}}")
	assert.Equal(t, msgCredentialInBody, errorMessage(t, h.recvID(2)), "outbound credential never posted")
	for _, r := range f.recorded() {
		assert.NotContains(t, r.body, "zzzzzzzzzzzzzzz")
	}
	assert.NotContains(t, h.output(), key)
}

func TestBridge_ResponseWithheld(t *testing.T) {
	const key = "mcp_agt_wwwwwwwwwwwwwwww"
	f := newFixture(t, fixtureOptions{instance: "inst-1", wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				body, _ := io.ReadAll(r.Body)
				if strings.Contains(string(body), `"leak"`) {
					var req struct {
						ID json.RawMessage `json:"id"`
					}
					_ = json.Unmarshal(body, &req)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{"k":"mcp_agt_\u0077wwwwwwwwwwwwwww"}}`))
					return
				}
				r.Body = io.NopCloser(strings.NewReader(string(body)))
			}
			next.ServeHTTP(w, r)
		})
	}})
	o := defaultOptions(f.ipcCandidate("/mcp"))
	o.Credential = key
	h := startBridge(t, o)
	h.initialize()
	h.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"leak","arguments":{}}}`)
	assert.Equal(t, msgWithheld, errorMessage(t, h.recvID(2)))
	h.raw.mu.Lock()
	defer h.raw.mu.Unlock()
	assert.NotContains(t, string(h.raw.buf), "wwwwwwwwwwwwwww")
}

func TestBridge_ForeignPeerNoCredential(t *testing.T) {
	f := newFixture(t, fixtureOptions{instance: "inst-1"})
	o := defaultOptions(f.ipcCandidate("/mcp"))
	o.Credential = "mcp_agt_abcdefghijklmnop"
	o.PeerCheck = func(net.Conn) error { return errors.New("another user") }
	o.Wait = 300 * time.Millisecond
	h := startBridge(t, o)
	h.send(initLine)
	assert.Contains(t, errorMessage(t, h.recvID(1)), "MCPProxy is not running")
	_ = h.wait()
	assert.Empty(t, f.recorded(), "a foreign peer never receives a byte")
}

func TestBridge_SessionLostExits(t *testing.T) {
	f := newFixture(t, fixtureOptions{instance: "inst-1"})
	h := startBridge(t, defaultOptions(f.ipcCandidate("/mcp")))
	h.initialize()
	h.send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	h.recvID(2)
	f.close()
	_, _ = io.WriteString(h.in, `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`+"\n")
	var ee *ExitError
	require.ErrorAs(t, h.wait(), &ee)
	assert.Equal(t, 1, ee.Code)
	assert.Equal(t, msgLostLine, ee.Line)
	for line := range h.lines {
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &m))
		if m["id"] == float64(3) {
			assert.Contains(t, []string{msgNotDelivered, msgUncertain}, errorMessage(t, m))
		}
	}
}

func TestBridge_StdoutOnlyJSONRPC(t *testing.T) {
	f := newFixture(t, fixtureOptions{instance: "inst-1"})
	h := startBridge(t, defaultOptions(f.ipcCandidate("/mcp")))
	roundTrip(t, h)
	require.NoError(t, h.in.Close())
	require.NoError(t, h.wait())
	h.raw.mu.Lock()
	out := string(h.raw.buf)
	h.raw.mu.Unlock()
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		var m map[string]any
		require.NoError(t, json.Unmarshal(sc.Bytes(), &m))
		assert.Equal(t, "2.0", m["jsonrpc"])
	}
	assert.True(t, strings.HasSuffix(out, "\n"))
}

func TestBridge_InvalidFirstInitializeExits(t *testing.T) {
	f := newFixture(t, fixtureOptions{instance: "inst-1"})
	h := startBridge(t, defaultOptions(f.ipcCandidate("/mcp")))
	h.send(`{"jsonrpc":"2.0","id":null,"method":"initialize","params":{}}`)
	m := h.recv()
	assert.Nil(t, m["id"])
	var ee *ExitError
	require.ErrorAs(t, h.wait(), &ee)
	assert.Equal(t, 1, ee.Code)
	assert.Empty(t, f.recorded())
}

func TestBridge_Notification202WithOpenBody(t *testing.T) {
	f := newFixture(t, fixtureOptions{instance: "inst-1", wrap: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				body, _ := io.ReadAll(r.Body)
				if strings.Contains(string(body), "notifications/roots/list_changed") {
					w.WriteHeader(http.StatusAccepted)
					w.(http.Flusher).Flush()
					<-r.Context().Done() // body never ends
					return
				}
				r.Body = io.NopCloser(strings.NewReader(string(body)))
			}
			next.ServeHTTP(w, r)
		})
	}})
	h := startBridge(t, defaultOptions(f.ipcCandidate("/mcp")))
	h.initialize()
	h.send(`{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`)
	h.send(`{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	assert.NotNil(t, h.recvID(2)["result"])
	start := time.Now()
	require.NoError(t, h.in.Close())
	require.NoError(t, h.wait())
	assert.Less(t, time.Since(start), 3*time.Second, "a 2xx with an open body does not hold the notification slot")
}
