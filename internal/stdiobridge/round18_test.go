package stdiobridge

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A wait expiry recorded before the first signal is handled keeps exit 1,
// even when the signal and the cause are ready together.
func TestRun_SignalKeepsRecordedWaitExpiry(t *testing.T) {
	for i := 0; i < 20; i++ {
		b := New(defaultOptions())
		b.notRunning()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		pr, pw := io.Pipe()
		err := b.Run(ctx, pr, io.Discard)
		_ = pw.Close()
		var ee *ExitError
		require.ErrorAs(t, err, &ee)
		assert.Equal(t, 1, ee.Code)
	}
}

// Uninterpreted notification params are opaque: a case variant of _meta
// does not make the frame invalid (FR-001); in a request it still does.
func TestValidParams_OpaqueNotificationMetaAlias(t *testing.T) {
	params := []byte(`{"_META":{"vendor":true}}`)
	assert.True(t, validParams("notifications/tools/list_changed", params, false))
	assert.False(t, validParams("tools/list", params, true))
}

// An informational /ready answer is bound by the same header limits as the
// final one (FR-014): an oversized instance header in a 103 skips the
// candidate.
func TestReadyOnConn_InterimHeaderLimits(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	go func() {
		defer server.Close()
		br := bufio.NewReader(server)
		if _, err := http.ReadRequest(br); err != nil {
			return
		}
		long := strings.Repeat("a", maxInstanceID+1)
		_, _ = io.WriteString(server, "HTTP/1.1 103 Early Hints\r\nX-MCPProxy-Instance: "+long+"\r\n\r\n"+
			"HTTP/1.1 200 OK\r\nX-MCPProxy-Instance: inst-1\r\nContent-Length: 14\r\n\r\n{\"ready\":true}")
		_, _ = io.Copy(io.Discard, server)
	}()
	assert.Error(t, readyOnConn(client, "ua", "inst-1", time.Now().Add(2*time.Second)))
}
