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

// The wait running out after stdin closed (EOF won the race against the
// sweep's stopping check) keeps the clean exit (FR-015); other fatal causes
// recorded during the grace period still replace it.
func TestShutdown_WaitExpiryAfterEOFStaysClean(t *testing.T) {
	b := New(defaultOptions())
	b.notRunning()
	fatal := <-b.exitCh
	require.NotNil(t, fatal)
	assert.Equal(t, 1, fatal.Code)
	assert.Nil(t, graceCause(fatal), "a clean shutdown does not adopt the expired wait")
	lost := &ExitError{Code: 1, Line: msgLostLine}
	assert.Same(t, lost, graceCause(lost))
}

// An older core answers a well-formed 200 /ready without the instance
// header, possibly closing the connection: it is reported as too old, not
// as unavailable (FR-002a upgrade diagnostic).
func TestReadyOnConn_OldCoreClosingIsTooOld(t *testing.T) {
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
		}()
		return readyOnConn(client, "ua", "", time.Now().Add(2*time.Second))
	}
	err := answer("HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: 14\r\n\r\n{\"ready\":true}")
	assert.ErrorIs(t, err, errCoreTooOld)
}
