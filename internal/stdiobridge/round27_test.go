package stdiobridge

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An unterminated last line arrives with EOF: nothing it asks for is sent
// (FR-015).
func TestReadLoop_UnterminatedLastLineNotSent(t *testing.T) {
	f := newFixture(t, fixtureOptions{instance: "inst-1"})
	h := startBridge(t, defaultOptions(f.ipcCandidate("/mcp")))
	h.initialize()
	_, err := io.WriteString(h.in, `{"jsonrpc":"2.0","id":99,"method":"tools/call","params":{"name":"echo","arguments":{}}}`)
	require.NoError(t, err)
	require.NoError(t, h.in.Close())
	assert.NoError(t, h.wait())
	for _, r := range f.recorded() {
		assert.NotContains(t, r.body, `"id":99`)
	}
}

type lastChunkErrReader struct {
	data []byte
	pos  int
}

func (r *lastChunkErrReader) Read(p []byte) (int, error) {
	n := copy(p, r.data[r.pos:])
	r.pos += n
	if r.pos == len(r.data) {
		return n, errors.New("framing error")
	}
	return n, nil
}

// The size reason wins over a read error arriving with the last bytes
// (FR-014).
func TestReadJSONAnswer_TooLargeWinsOverReadError(t *testing.T) {
	b := New(defaultOptions())
	res := b.readJSONAnswer(&lastChunkErrReader{data: make([]byte, maxFrame+1)}, "", 200)
	assert.True(t, res.tooLarge)
}

// An initialize failure during the shutdown records its cause, so held
// requests are told; the exit stays 0 (recorded after the end).
func TestFailInitializeDuringShutdownRecordsCause(t *testing.T) {
	b := New(defaultOptions())
	b.w = newWriter(io.Discard, nil, time.Hour)
	b.inputEnded.Store(true)
	m, err := parseFrame([]byte(strings.TrimSpace(initLine)), "")
	require.NoError(t, err)
	b.failInitializeUnlessStopping(&pending{msg: m, request: true}, msgUncertain, nil)
	select {
	case e := <-b.exitCh:
		assert.True(t, e.afterEnd)
		assert.Equal(t, 1, e.Code)
	default:
		t.Fatal("no cause recorded")
	}
}
