package stdiobridge

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// A recorded fatal cause stops new sends before Run handles it (FR-015).
func TestStopping_AfterTerminate(t *testing.T) {
	b := New(defaultOptions())
	assert.False(t, b.stopping())
	b.terminate(&ExitError{Code: 1, Line: msgLostLine})
	assert.True(t, b.stopping())
}

// A stdout failure after EOF or the first signal does not decide the exit
// code; one before it does (FR-015, AQ).
func TestStdoutCause_AfterEnd(t *testing.T) {
	ended := false
	b := New(defaultOptions())
	b.w = newWriterAfterEnd(io.Discard, nil, 10*time.Second, func() bool { return ended })
	assert.Nil(t, b.stdoutCause())
	ended = true
	b.w.fail()
	assert.Nil(t, b.stdoutCause())

	ended = false
	b = New(defaultOptions())
	b.w = newWriterAfterEnd(io.Discard, nil, 10*time.Second, func() bool { return ended })
	b.w.fail()
	ended = true
	if c := b.stdoutCause(); assert.NotNil(t, c) {
		assert.Equal(t, 1, c.Code)
	}
}

// The caller's stderr drain gets what is left of the 5 s shutdown bound.
func TestExitBudget(t *testing.T) {
	b := New(defaultOptions())
	assert.Equal(t, time.Second, b.ExitBudget(time.Second))
	b.shutdownAt.Store(time.Now().Add(-4800 * time.Millisecond).UnixNano())
	got := b.ExitBudget(time.Second)
	assert.LessOrEqual(t, got, 200*time.Millisecond)
	b.shutdownAt.Store(time.Now().Add(-6 * time.Second).UnixNano())
	assert.Equal(t, time.Duration(0), b.ExitBudget(time.Second))
}

// A /ready answer naming another instance ends the generation even when
// its framing is chunked.
func TestReadyOnConn_OtherInstanceChunked(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	go func() {
		defer server.Close()
		br := bufio.NewReader(server)
		if _, err := http.ReadRequest(br); err != nil {
			return
		}
		_, _ = io.WriteString(server, "HTTP/1.1 200 OK\r\nX-MCPProxy-Instance: inst-2\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n")
		_, _ = io.Copy(io.Discard, server)
	}()
	assert.ErrorIs(t, readyOnConn(client, "ua", "inst-1", time.Now().Add(2*time.Second)), errInstanceChanged)
}
