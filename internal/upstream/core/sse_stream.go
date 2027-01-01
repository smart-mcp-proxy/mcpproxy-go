package core

import (
	"fmt"

	"github.com/mark3labs/mcp-go/client"
	"go.uber.org/zap"
)

// SetOnSSEStreamLost sets the callback invoked when the event stream of a
// legacy SSE server ends on its own. Every answer arrives on that stream, so
// without it the server would stay Ready while each request waits for an
// answer that cannot come. callback runs first, to note the connection it is
// about, and returns the function that gets the error; that is not called when
// the stream was replaced meanwhile (as in SetOnLauncherExit).
func (c *Client) SetOnSSEStreamLost(callback func() func(err error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onSSEStreamLost = callback
}

// SSEStreamLost returns why the current connection's event stream ended, or
// nil. A connect checks it once it is Ready: a stream lost before that was
// reported to a client that could not act on it yet.
func (c *Client) SSEStreamLost() error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.client == nil || c.sseLostClient != c.client {
		return nil
	}
	return c.sseLostErr
}

// watchSSEStream reports the loss of sse's event stream. Call it before
// sse.Start. label names the transport in the log.
func (c *Client) watchSSEStream(sse *client.Client, label string) {
	sse.OnConnectionLost(func(err error) {
		c.logger.Warn("⚠️ SSE connection lost detected",
			zap.String("server", c.config.Name),
			// #1148: a dropped-stream error quotes the stream URL.
			logSafeErrorField(err),
			zap.String("transport", label),
			zap.String("note", "Connection dropped by server or network - will attempt reconnection"))
		// In a goroutine: Connect holds mu for the whole handshake, and the
		// stream reader must be free to finish.
		go c.sseStreamLost(sse, fmt.Errorf("SSE event stream lost: %w", err))
	})
}

func (c *Client) sseStreamLost(sse *client.Client, err error) {
	c.mu.Lock()
	// Another sign-in attempt, a disconnect or a reconnect replaced it.
	if c.client != sse {
		c.mu.Unlock()
		return
	}
	// Stored before the callback reads the connection's epoch, so a connect
	// that becomes Ready meanwhile finds it or is the one told.
	c.sseLostClient, c.sseLostErr = sse, err
	onLost := c.onSSEStreamLost
	c.mu.Unlock()
	if onLost == nil {
		return
	}
	report := onLost()
	// Still in use after the epoch was read: the epoch is this stream's.
	if c.SSEStreamLost() != nil {
		report(err)
	}
}
