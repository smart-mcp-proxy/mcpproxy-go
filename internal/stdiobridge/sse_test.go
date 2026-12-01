package stdiobridge

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSSE_MultiLineDataCRLFComments(t *testing.T) {
	in := ": comment\r\nid: 42\r\ndata: {\"a\":\r\ndata: 1}\r\n\r\nevent: message\ndata:{\"b\":2}\n\n\rdata: x\r\r"
	r := newSSEReader(strings.NewReader(in))
	ev, err := r.next()
	require.NoError(t, err)
	assert.Equal(t, "{\"a\":\n1}", string(ev))
	ev, err = r.next()
	require.NoError(t, err)
	assert.Equal(t, `{"b":2}`, string(ev))
	ev, err = r.next()
	require.NoError(t, err)
	assert.Equal(t, "x", string(ev))
	_, err = r.next()
	assert.ErrorIs(t, err, io.ErrUnexpectedEOF)
}

func TestSSE_MidEventDropYieldsNothing(t *testing.T) {
	r := newSSEReader(strings.NewReader("data: {\"a\":1}\n"))
	_, err := r.next()
	assert.Error(t, err)
}

func TestSSE_ContentTypeParams(t *testing.T) {
	assert.True(t, isEventStream("text/event-stream"))
	assert.True(t, isEventStream("text/event-stream; charset=utf-8"))
	assert.True(t, isEventStream("Text/Event-Stream"))
	assert.False(t, isEventStream("application/json"))
	assert.False(t, isEventStream(""))
}

func TestSSE_CRDispatchDoesNotWaitForNextByte(t *testing.T) {
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	go func() { _, _ = io.WriteString(pw, "data: ping\r\r") }()
	r := newSSEReader(pr)
	done := make(chan []byte, 1)
	go func() {
		ev, _ := r.next()
		done <- ev
	}()
	select {
	case ev := <-done:
		assert.Equal(t, "ping", string(ev))
	case <-time.After(2 * time.Second):
		t.Fatal("a CR-terminated event waited for the next byte")
	}
}

func TestSSE_LeadingBOM(t *testing.T) {
	r := newSSEReader(strings.NewReader("\xEF\xBB\xBFdata: {\"a\":1}\n\n"))
	ev, err := r.next()
	require.NoError(t, err)
	assert.Equal(t, `{"a":1}`, string(ev))
}

func TestSSE_IgnoredFieldsDoNotConsumePayloadBudget(t *testing.T) {
	payload := strings.Repeat("a", maxFrame)
	r := newSSEReader(strings.NewReader("data: " + payload + "\nid: 42\nevent: message\nretry: 10\n\n"))
	ev, err := r.next()
	require.NoError(t, err)
	assert.Len(t, ev, maxFrame)
}

func TestSSE_FieldNamesMustBeExactlyData(t *testing.T) {
	r := newSSEReader(strings.NewReader("dat: x\ndatax: y\nDATA: z\ndata\n\n"))
	ev, err := r.next()
	require.NoError(t, err)
	assert.Equal(t, "", string(ev))
}
