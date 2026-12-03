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

// A non-2xx answer whose SSE body holds the matching response relays it.
func TestMatchingBodyResponse_SSE(t *testing.T) {
	key, ok := idKey([]byte("7"), false)
	require.True(t, ok)
	body := []byte("data: {\"jsonrpc\":\"2.0\",\"id\":7,\"result\":{\"ok\":true}}\n\n")
	assert.NotNil(t, matchingBodyResponse(body, true, true, key, "", false))
	assert.Nil(t, matchingBodyResponse(body, true, true, key, "", true), "an initialize refusal relays only an error")
	assert.Nil(t, matchingBodyResponse(body, false, true, key, "", false), "an incomplete body is classified by status")
}

// A /ready answer from another instance ends the generation whatever its
// status.
func TestReadyOnConn_OtherInstanceOn503(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	go func() {
		defer server.Close()
		br := bufio.NewReader(server)
		if _, err := http.ReadRequest(br); err != nil {
			return
		}
		_, _ = io.WriteString(server, "HTTP/1.1 503 Service Unavailable\r\nX-MCPProxy-Instance: inst-2\r\nContent-Length: 0\r\n\r\n")
		_, _ = io.Copy(io.Discard, server)
	}()
	assert.ErrorIs(t, readyOnConn(client, "ua", "inst-1", time.Now().Add(2*time.Second)), errInstanceChanged)
}
