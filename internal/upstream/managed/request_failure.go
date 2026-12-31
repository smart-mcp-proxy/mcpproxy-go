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
//     answer (EOF or a reset: a dead server, but also a keep-alive race or a
//     load balancer) are probed, not trusted.
//   - A legacy SSE answer that never came is probed too. A lost event stream is
//     noticed when it happens (core.SetOnSSEStreamLost).
func (mc *Client) classifyRequestFailure(ctx context.Context, err error) requestFailure {
	var tooLarge *core.ResourceTooLargeError
	if err == nil || ctx.Err() != nil || errors.As(err, &tooLarge) || errors.Is(err, core.ErrResourceReadRefused) {
		return failureOfRequest
	}
	cause, raised := transportCause(err)
	if !raised {
		return failureOfRequest
	}
	if status, ok := httpErrorStatus(cause.Error()); ok {
		if status >= 500 && mc.isConnectionError(cause) {
			return failureAmbiguous
		}
		return failureOfRequest
	}
	switch {
	// Types are looked up in all of err: a failed session recovery is joined
	// to the 404 that started it.
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF),
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		isAmbiguousCancellationError(cause),
		isEstablishedSocketError(err),
		strings.Contains(cause.Error(), "SSE stream ended without a response"),
		strings.Contains(cause.Error(), "timeout waiting for SSE response"):
		return failureAmbiguous
	case mc.isConnectionError(cause):
		return failureOfConnection
	}
	return failureOfRequest
}

// isEstablishedSocketError reports a socket that failed after it was connected:
// that one connection broke, which says less than a refused dial.
func isEstablishedSocketError(err error) bool {
	opErr, ok := socketOpError(err)
	return ok && (opErr.Op == "read" || opErr.Op == "write")
}

// pingFailedOnConnection reports whether a failed ping is about the connection.
func (mc *Client) pingFailedOnConnection(err error) bool {
	if pingAnswered(err) {
		return false
	}
	// Raised here, not by the transport: the wait for a session recovery ended.
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	cause, _ := transportCause(err)
	if status, ok := httpErrorStatus(cause.Error()); ok && status < 500 {
		return false
	}
	return mc.isConnectionError(cause)
}

// pingAnswered reports whether the server itself answered the ping with err: it
// is alive, whatever words the error uses.
func pingAnswered(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return false
	}
	_, raised := transportCause(err)
	return !raised
}

// probeProvesDead reports whether the one ping sent after an ambiguous failure
// is enough to mark the server. Weaker evidence is left to the health check,
// which counts misses: a timeout, a gateway's 5xx (it may quote one of several
// backends), or a session that could not be renewed by a server that answers.
func (mc *Client) probeProvesDead(err error) bool {
	if !mc.pingFailedOnConnection(err) || isTransientHealthCheckError(err) {
		return false
	}
	if _, socket := socketOpError(err); socket {
		return true
	}
	cause, _ := transportCause(err)
	_, gateway := httpErrorStatus(cause.Error())
	return !gateway && !errors.Is(err, transport.ErrSessionTerminated)
}

// applyRequestFailure classifies err and acts on the verdict. epoch is the
// connection generation the request ran on: concurrent failures on one dead
// transport mark it once, and never a connection Disconnect already replaced.
func (mc *Client) applyRequestFailure(ctx context.Context, err error, epoch int64) {
	switch mc.classifyRequestFailure(ctx, err) {
	case failureAmbiguous:
		mc.probeAfterAmbiguousCallError(err, epoch)
	case failureOfConnection:
		mc.setErrorIfCurrentConnection(err, epoch)
	}
}

// transportCause returns the part of err the transport raised, or false when
// the server answered with err. The text around it is left out: it names the
// tool or prompt, which may be called "set_timeout".
func transportCause(err error) (error, bool) {
	var raised *transport.Error
	if errors.As(err, &raised) {
		return raised, true
	}
	// A scrubbed error (a secret in its text) hides the wrapper but still
	// yields the network error types.
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return urlErr, true
	}
	if opErr, ok := socketOpError(err); ok {
		return opErr, true
	}
	return err, isDeadTransportError(err)
}

// httpErrorStatus reads the status out of mcp-go's untyped
// "request failed with status <code>: <body>", raised as a transport.Error.
func httpErrorStatus(cause string) (int, bool) {
	rest, ok := strings.CutPrefix(cause, "transport error: request failed with status ")
	if !ok {
		return 0, false
	}
	code, _, _ := strings.Cut(rest, ":")
	status, err := strconv.Atoi(code)
	return status, err == nil
}
