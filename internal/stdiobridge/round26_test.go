package stdiobridge

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("bad descriptor") }

// A stdin read failure exits 1 while stdout is healthy (FR-015).
func TestRun_StdinFailureExitsOne(t *testing.T) {
	b := New(defaultOptions())
	err := b.Run(context.Background(), failingReader{}, io.Discard)
	var ee *ExitError
	require.ErrorAs(t, err, &ee)
	assert.Equal(t, msgStdinFailedLine, ee.Line)
}

// A fatal cause recorded before EOF wins over a stdout failure Run happens
// to see first.
func TestStdoutOrFatal_FatalFirstWins(t *testing.T) {
	b := New(defaultOptions())
	b.w = newWriterAfterEnd(io.Discard, nil, 10*time.Second, func() bool { return true })
	b.terminate(&ExitError{Code: 1, Line: msgLostLine})
	b.w.fail()
	cause, held := b.stdoutOrFatal()
	if assert.NotNil(t, cause) {
		assert.Equal(t, msgLostLine, cause.Line)
	}
	assert.Nil(t, held)
}

// A reply naming a server request that stdout has not started is dropped.
func TestClientResponse_BeforeStartedDropped(t *testing.T) {
	b := New(defaultOptions())
	sr := &srvReq{bridgeID: "mcpproxy-stdio-s1-1", origID: []byte("1"), gen: 1}
	b.srvByBridge[sr.bridgeID] = sr
	m, err := parseFrame([]byte(`{"jsonrpc":"2.0","id":"mcpproxy-stdio-s1-1","result":{}}`), "")
	require.NoError(t, err)
	b.clientResponse(m)
	assert.False(t, sr.replied)
}

// A frame waiting for stdout room is admitted before frames that arrive
// after it, so smaller frames cannot starve it (FR-007).
func TestWriter_FIFOAdmission(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()
	w := newWriter(pw, nil, time.Hour)
	require.True(t, w.enqueue(outFrame{data: make([]byte, stdoutQueueLimit-10)}, nil))
	bigDone := make(chan bool, 1)
	go func() { bigDone <- w.enqueue(outFrame{data: make([]byte, 20)}, nil) }()
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.nextTicket == 2
	}, 2*time.Second, 5*time.Millisecond)
	smallDone := make(chan bool, 1)
	go func() { smallDone <- w.enqueue(outFrame{data: make([]byte, 1)}, nil) }()
	select {
	case <-smallDone:
		t.Fatal("a later small frame was admitted ahead of the waiting large one")
	case <-time.After(150 * time.Millisecond):
	}
	go func() { _, _ = io.Copy(io.Discard, pr) }()
	assert.True(t, <-bigDone)
	assert.True(t, <-smallDone)
}
