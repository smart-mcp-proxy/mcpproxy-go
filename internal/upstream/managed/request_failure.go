package managed

import (
	"context"
	"errors"
	"io"
	"net/url"
	"strconv"
	"strings"

	"github.com/mark3labs/mcp-go/client/transport"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
)

// requestFailure is what one failed request (tools/call, prompts/get,
// resources/read, resources/subscribe) says about the connection it ran on.
type requestFailure int

const (
	// failureOfRequest: the connection works, or nothing is known about it.
	failureOfRequest requestFailure = iota
	// failureAmbiguous: a dead server or just a lost request; probe to tell.
	failureAmbiguous
	// failureOfConnection: hard evidence that the connection is broken.
	failureOfConnection
)

// classifyRequestFailure is the one rule for every request (GH #965, #2547).
//   - A caller that canceled or hit its own deadline is not a dead server.
//   - Only an error the transport raised can speak about the connection. A
//     JSON-RPC error the server answered with means the connection works,
//     whatever words its message uses ("database timeout").
//   - An HTTP error status came from something that is alive. A 5xx whose body
//     uses network words may be a gateway in front of a dead server: probe.
//   - A cancellation inside the transport, a connection closed without an
//     answer (EOF: a dead server, but also a keep-alive race or a load
//     balancer) and an SSE answer that never came are probed, not trusted.
func (mc *Client) classifyRequestFailure(ctx context.Context, err error) requestFailure {
	var tooLarge *core.ResourceTooLargeError
	if err == nil || ctx.Err() != nil || errors.As(err, &tooLarge) || errors.Is(err, core.ErrResourceReadRefused) {
		return failureOfRequest
	}
	cause, raised := transportCause(err)
	if !raised {
		return failureOfRequest
	}
	if status, ok := httpErrorStatus(cause); ok {
		if status >= 500 && mc.isConnectionError(err) {
			return failureAmbiguous
		}
		return failureOfRequest
	}
	switch {
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF),
		isAmbiguousCancellationError(err),
		strings.HasPrefix(cause, "timeout waiting for SSE response"):
		return failureAmbiguous
	case mc.isConnectionError(err):
		return failureOfConnection
	}
	return failureOfRequest
}

// applyRequestFailure classifies err and acts on the verdict. epoch is the
// connection generation the request ran on: concurrent failures on one dead
// transport mark it once, and never a connection Disconnect already replaced.
func (mc *Client) applyRequestFailure(ctx context.Context, err error, epoch int64) {
	switch mc.classifyRequestFailure(ctx, err) {
	case failureAmbiguous:
		mc.probeAfterAmbiguousCallError(err)
	case failureOfConnection:
		mc.setErrorIfCurrentConnection(err, epoch)
	}
}

// transportCause reports whether the transport raised err, as opposed to the
// server answering with it, and the text of what the transport raised.
func transportCause(err error) (string, bool) {
	var raised *transport.Error
	if errors.As(err, &raised) && raised.Err != nil {
		return raised.Err.Error(), true
	}
	// A scrubbed error (a secret in its text) hides the wrapper but still
	// yields the network error types.
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr.Error(), true
	}
	if opErr, ok := socketOpError(err); ok {
		return opErr.Error(), true
	}
	return err.Error(), isDeadTransportError(err)
}

// httpErrorStatus reads the status out of mcp-go's untyped
// "request failed with status <code>: <body>".
func httpErrorStatus(cause string) (int, bool) {
	rest, ok := strings.CutPrefix(cause, "request failed with status ")
	if !ok {
		return 0, false
	}
	code, _, _ := strings.Cut(rest, ":")
	status, err := strconv.Atoi(code)
	return status, err == nil
}
