package stdiobridge

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A /ready answer must be HTTP/1.1: for HTTP/1.0 http.ReadResponse drops
// Transfer-Encoding without reporting it.
func TestReadyOnConn_RefusesHTTP10(t *testing.T) {
	answer := func(resp string) error {
		client, server := net.Pipe()
		defer client.Close()
		go func() {
			defer server.Close()
			br := bufio.NewReader(server)
			if _, err := http.ReadRequest(br); err != nil {
				return
			}
			_, _ = io.WriteString(server, resp)
			_, _ = io.Copy(io.Discard, server)
		}()
		return readyOnConn(client, "ua", "inst-1", time.Now().Add(2*time.Second))
	}
	body := `{"ready":true}`
	ok := "HTTP/1.1 200 OK\r\nX-MCPProxy-Instance: inst-1\r\nContent-Length: 14\r\n\r\n" + body
	require.NoError(t, answer(ok), "the HTTP/1.1 form is accepted")
	bad := "HTTP/1.0 200 OK\r\nConnection: keep-alive\r\nX-MCPProxy-Instance: inst-1\r\nTransfer-Encoding: chunked\r\nContent-Length: 14\r\n\r\n" + body
	assert.Error(t, answer(bad))
}

// When a dynamic part of a synthesised error (here the status) holds the
// credential, the error is written with id null and the fixed text (FR-005).
func TestBridge_WithheldErrorHasNullID(t *testing.T) {
	const key = "401)"
	f := newFixture(t, fixtureOptions{instance: "inst-1", wrap: func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(headerInstance, "inst-1")
			http.Error(w, "bad token", http.StatusUnauthorized)
		})
	}})
	o := defaultOptions(f.ipcCandidate("/mcp"))
	o.Credential = key
	h := startBridge(t, o)
	h.send(initLine)
	m := h.recv()
	assert.Nil(t, m["id"])
	assert.Equal(t, "MCPProxy refused the request", errorMessage(t, m))
	_ = h.wait()
}

// On the initialize POST stream, a matching result that is not a valid
// initialize result (a case-variant capability name) is an invalid event:
// discarded, and the valid result that follows is used (FR-014).
func TestReadPostStream_InitializeDiscardsInvalidResult(t *testing.T) {
	b := New(defaultOptions())
	bad := `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":{"Tools":{}},"serverInfo":{"name":"x","version":"1"}}}`
	good := `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"x","version":"1"}}}`
	stream := "data: " + bad + "\n\ndata: " + good + "\n\n"
	key, ok := idKey([]byte("1"), false)
	require.True(t, ok)
	res := b.readPostStream(strings.NewReader(stream), 1, key, true, 200, nil)
	require.Equal(t, resRelay, res.kind)
	_, valid := validInitializeResult(res.resp.result)
	assert.True(t, valid)
	// Outside initialize, the first matching response is used as is.
	res = b.readPostStream(strings.NewReader(stream), 1, key, false, 200, nil)
	require.Equal(t, resRelay, res.kind)
	_, valid = validInitializeResult(res.resp.result)
	assert.False(t, valid)
}
