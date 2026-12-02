package stdiobridge

import (
	"bufio"
	"io"
	"net"
	"net/http"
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
