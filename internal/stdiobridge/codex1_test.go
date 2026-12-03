package stdiobridge

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// EOF is recorded before a final whitespace-only line is examined.
func TestReadLoop_EOFRecordedBeforeLastLine(t *testing.T) {
	b := New(defaultOptions())
	require.NoError(t, b.readLoop(strings.NewReader(strings.Repeat(" ", 1<<20))))
	assert.True(t, b.inputEnded.Load())
	assert.True(t, b.stopping())
}

// Reserve exhaustion recorded before the end decides the exit even when a
// stdout failure after the end is closed too.
func TestStdoutCause_ExhaustedBeforeFailedAfter(t *testing.T) {
	ended := false
	b := New(defaultOptions())
	b.w = newWriterAfterEnd(io.Discard, nil, time.Hour, func() bool { return ended })
	b.w.enqueueReserve(make([]byte, errorReserve+1))
	ended = true
	b.w.fail()
	if c := b.stdoutCause(); assert.NotNil(t, c) {
		assert.Equal(t, 1, c.Code)
	}
}

// A missing instance id ends the generation but does not prove the session
// gone, so the cleanup DELETE is still sent.
func TestClassify_MissingInstanceNotGone(t *testing.T) {
	b := New(defaultOptions())
	resp := &http.Response{StatusCode: http.StatusBadGateway, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}
	res := b.classify(resp, 1, sessionHeaders{instance: "inst-1"}, true, "", true, nil)
	assert.True(t, res.endsGen)
	assert.False(t, res.gone)

	h := http.Header{}
	h.Set(headerInstance, "inst-2")
	resp = &http.Response{StatusCode: http.StatusBadGateway, Header: h, Body: io.NopCloser(strings.NewReader(""))}
	res = b.classify(resp, 1, sessionHeaders{instance: "inst-1"}, true, "", true, nil)
	assert.True(t, res.gone)
}

// server/discover is answered by the bridge after the handshake too.
func TestBridge_ServerDiscoverAfterInitialize(t *testing.T) {
	f := newFixture(t, fixtureOptions{instance: "inst-1"})
	h := startBridge(t, defaultOptions(f.ipcCandidate("/mcp")))
	h.initialize()
	h.send(`{"jsonrpc":"2.0","id":7,"method":"server/discover"}`)
	m := h.recvID(7)
	e, ok := m["error"].(map[string]any)
	require.True(t, ok, "got %v", m)
	assert.Equal(t, float64(codeMethodNotFound), e["code"])
	for _, r := range f.recorded() {
		assert.NotContains(t, r.body, "server/discover")
	}
}

// A mostly drained queue releases the backing array of a past flood.
func TestWriter_CompactsDrainedQueue(t *testing.T) {
	pr, pw := io.Pipe()
	w := newWriter(pw, nil, time.Hour)
	for i := 0; i < 5000; i++ {
		require.True(t, w.enqueue(outFrame{data: []byte("x")}, nil))
	}
	go func() {
		buf := make([]byte, 2)
		for i := 0; i < 4500; i++ {
			if _, err := io.ReadFull(pr, buf); err != nil {
				return
			}
		}
	}()
	require.Eventually(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.queue) <= 500
	}, 5*time.Second, 5*time.Millisecond)
	w.mu.Lock()
	assert.LessOrEqual(t, cap(w.queue), 4*len(w.queue)+1024)
	w.mu.Unlock()
	_ = pr.Close()
}
