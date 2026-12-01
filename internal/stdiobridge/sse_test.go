package stdiobridge

import (
	"io"
	"strings"
	"testing"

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
