package core

import (
	"errors"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/stretchr/testify/assert"
)

// A connect tries several sign-in methods, each with its own SSE client. Only
// the loss of the stream in use is a loss of the connection.
func TestSSEStreamLost_OnlyTheStreamInUse(t *testing.T) {
	inUse, abandoned := &client.Client{}, &client.Client{}
	c := &Client{client: inUse}
	var reported []error
	c.SetOnSSEStreamLost(func() func(error) { return func(err error) { reported = append(reported, err) } })

	c.sseStreamLost(abandoned, errors.New("old"))
	assert.Empty(t, reported)
	assert.NoError(t, c.SSEStreamLost())

	lost := errors.New("lost")
	c.sseStreamLost(inUse, lost)
	assert.Equal(t, []error{lost}, reported)
	assert.Equal(t, lost, c.SSEStreamLost())

	c.client = &client.Client{} // reconnected
	assert.NoError(t, c.SSEStreamLost())
}

// The loss is stored before the callback reads the connection's epoch: a
// connect that becomes Ready in between either finds it or is the one told.
func TestSSEStreamLost_StoredBeforeCallback(t *testing.T) {
	c := &Client{client: &client.Client{}}
	var seen error
	c.SetOnSSEStreamLost(func() func(error) { seen = c.SSEStreamLost(); return func(error) {} })
	c.sseStreamLost(c.client, errors.New("lost"))
	assert.Error(t, seen)
}
