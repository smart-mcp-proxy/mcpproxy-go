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

// EOF and the first signal stop new sends at once, before Run starts the
// shutdown (FR-015).
func TestStopping_AfterEOFOrSignal(t *testing.T) {
	b := New(defaultOptions())
	assert.False(t, b.stopping())
	b.inputEnded.Store(true)
	assert.True(t, b.stopping())

	b = New(defaultOptions())
	ctx, cancel := context.WithCancel(context.Background())
	b.runCtx = ctx
	assert.False(t, b.stopping())
	cancel()
	assert.True(t, b.stopping())
}

// A fatal cause recorded after the first signal does not decide the exit
// code: the signal came first (FR-015, AQ).
func TestRun_FatalAfterSignalExitsZero(t *testing.T) {
	for i := 0; i < 20; i++ {
		b := New(defaultOptions())
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		b.runCtx = ctx
		b.terminate(&ExitError{Code: 1, Line: msgLostLine})
		pr, pw := io.Pipe()
		err := b.Run(ctx, pr, io.Discard)
		_ = pw.Close()
		assert.NoError(t, err)
	}
}

// The withheld error wins over the overload and progress-token refusals of a
// server request carrying the credential (FR-005).
func TestServerRefusal_CredentialWins(t *testing.T) {
	const key = "mcp_agt_cccccccccccccccc"
	o := defaultOptions()
	o.Credential = key
	b := New(o)
	tok := `"` + key + strings.Repeat("x", maxProgressToken) + `"`
	m, err := parseFrame([]byte(`{"jsonrpc":"2.0","id":3,"method":"sampling/createMessage","params":{"_meta":{"progressToken":`+tok+`}}}`), key)
	require.NoError(t, err)
	code, msg, withheld := b.serverRefusal(m, codeInvalidParams, msgProgressTooLarge)
	assert.True(t, withheld)
	assert.Equal(t, codeInternal, code)
	assert.Equal(t, msgWithheld, msg)

	m, err = parseFrame([]byte(`{"jsonrpc":"2.0","id":3,"method":"sampling/createMessage","params":{"_meta":{"progressToken":"`+strings.Repeat("x", maxProgressToken+1)+`"}}}`), key)
	require.NoError(t, err)
	code, msg, withheld = b.serverRefusal(m, codeInvalidParams, msgProgressTooLarge)
	assert.False(t, withheld)
	assert.Equal(t, codeInvalidParams, code)
	assert.Equal(t, msgProgressTooLarge, msg)
}

func oversized404() *http.Response {
	h := http.Header{}
	h.Set(headerInstance, "inst-1")
	h.Set(headerSession, strings.Repeat("s", maxSessionID+1))
	return &http.Response{StatusCode: http.StatusNotFound, Header: h, Body: io.NopCloser(strings.NewReader(""))}
}

// A standalone GET 404 ends the generation before the barrier opens, also
// when its headers exceed FR-014's bounds.
func TestHandleGETAnswer_Oversized404EndsGeneration(t *testing.T) {
	b := New(defaultOptions())
	opened := false
	var genAtOpen uint64
	done := b.handleGETAnswer(oversized404(), 1, sessionHeaders{instance: "inst-1"}, true, func() {
		opened = true
		genAtOpen = b.currentGen()
	}, nil)
	assert.True(t, done)
	assert.True(t, opened)
	assert.Equal(t, uint64(2), genAtOpen, "the generation ended before the barrier opened")
}

// A POST 404 over the header bounds is uncertain and still ends the
// generation.
func TestClassify_Oversized404EndsGeneration(t *testing.T) {
	b := New(defaultOptions())
	res := b.classify(oversized404(), 1, sessionHeaders{instance: "inst-1"}, true, "", true, nil)
	assert.Equal(t, resUncertain, res.kind)
	assert.True(t, res.endsGen)
}

// A /ready answer naming another instance ends the generation even when its
// body stalls.
func TestReadyOnConn_OtherInstanceStalledBody(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	go func() {
		defer server.Close()
		br := bufio.NewReader(server)
		if _, err := http.ReadRequest(br); err != nil {
			return
		}
		_, _ = io.WriteString(server, "HTTP/1.1 200 OK\r\nX-MCPProxy-Instance: inst-2\r\nContent-Length: 10\r\n\r\n")
		_, _ = io.Copy(io.Discard, server)
	}()
	assert.ErrorIs(t, readyOnConn(client, "ua", "inst-1", time.Now().Add(300*time.Millisecond)), errInstanceChanged)
}
