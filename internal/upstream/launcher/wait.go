// Package launcher manages locally-spawned upstream processes that expose
// their MCP endpoint over HTTP / SSE / streamable-HTTP transports.
//
// Stdio upstreams already spawn a child process — that's how the protocol
// works. HTTP/SSE upstreams have historically required the user to start
// the process themselves before mcpproxy connected. The launcher decouples
// "how to start the process" from "how to talk to it", so the same
// {command, args, env, working_dir, docker isolation} configuration that
// stdio servers use can also drive an HTTP/SSE server's lifecycle.
//
// This file owns URL-readiness probing. See launcher.go for spawn/stop.
package launcher

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/httpx"
)

// defaultDialPerAttempt is the per-dial timeout while polling. Kept short so
// each retry can fire quickly while the listener is coming up.
const defaultDialPerAttempt = 1 * time.Second

// defaultDialPollInterval is how long we sleep between failed dials. Short
// enough to feel snappy on a fast-starting server, long enough that we don't
// spin the CPU waiting on a slow one.
const defaultDialPollInterval = 200 * time.Millisecond

// WaitForURL blocks until rawURL's host:port accepts a TCP connection, or
// until the context is canceled or timeout elapses (whichever comes first).
//
// The check is deliberately a TCP dial, not an HTTP GET. SSE endpoints serve
// a streaming response that never closes; an HTTP GET against one will
// either hang or return a non-2xx status the moment the server's stream
// handler is hit, neither of which actually proves "the listener is up".
// TCP-dial just proves the bind happened, which is what we need before
// handing off to the transport-level connect.
//
// timeout=0 means "use no overall deadline beyond ctx.Done()". Negative
// timeouts are coerced to 0 to keep callers from accidentally producing an
// already-expired deadline.
func WaitForURL(ctx context.Context, rawURL string, timeout time.Duration) error {
	return WaitForURLWithDial(ctx, rawURL, timeout, nil)
}

// WaitForURLWithDial is WaitForURL with the probe dials made through dial
// (nil: a plain net.Dialer). The upstream core passes its instance's gated
// dialer (Spec 116 PR4, T4.14), so a retired instance stops probing.
func WaitForURLWithDial(ctx context.Context, rawURL string, timeout time.Duration, dial func(ctx context.Context, network, addr string) (net.Conn, error)) error {
	addr, err := addrFromURL(rawURL)
	if err != nil {
		return err
	}

	if timeout < 0 {
		timeout = 0
	}

	dialCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		dialCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	if dial == nil {
		dial = (&net.Dialer{Timeout: defaultDialPerAttempt}).DialContext
	}
	var lastErr error
	for {
		// Honor the deadline / cancel before each attempt so a cancel
		// during sleep is observed promptly.
		if err := dialCtx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				if lastErr != nil {
					return fmt.Errorf("%s not reachable in %s (last dial error: %w)", addr, timeout, lastErr)
				}
				return fmt.Errorf("%s not reachable in %s", addr, timeout)
			}
			return err
		}

		attemptCtx, attemptCancel := context.WithTimeout(dialCtx, defaultDialPerAttempt)
		conn, err := dial(attemptCtx, "tcp", addr)
		attemptCancel()
		if err == nil {
			_ = conn.Close()
			return nil
		}
		lastErr = err

		select {
		case <-dialCtx.Done():
			// Loop back so the deadline path above formats the error
			// consistently.
			continue
		case <-time.After(defaultDialPollInterval):
		}
	}
}

// PortHeld reports whether something already listens on rawURL's
// host:port, so that a child started for that URL could not bind it. Only a
// loopback host is checked: the command may serve on an address mcpproxy
// does not own the port of. A process that is still exiting (mcpproxy's own
// previous child) releases the port within settle, so the port counts as
// held only if it still accepts connections after settle. An unparseable
// URL is not held: WaitForURL reports that error. Neither is a port whose
// check ctx ended before settle.
func PortHeld(ctx context.Context, rawURL string, dial func(ctx context.Context, network, addr string) (net.Conn, error), settle time.Duration) bool {
	addr, err := addrFromURL(rawURL)
	if err != nil || !httpx.IsLoopbackHost(addr) {
		return false
	}
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	deadline := time.Now().Add(settle)
	for {
		dialCtx, cancel := context.WithTimeout(ctx, defaultDialPerAttempt)
		conn, err := dial(dialCtx, "tcp", addr)
		cancel()
		if err != nil {
			return false
		}
		_ = conn.Close()
		if !time.Now().Before(deadline) {
			return true
		}
		select {
		case <-ctx.Done():
			// Not known to be held: the caller's own launch fails on ctx.
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// ProbeAddr is the host:port WaitForURL and PortHeld probe for rawURL. Callers
// name it in their own errors instead of the URL, which may carry a token in
// its userinfo, query or fragment (issue #2222). Its error never quotes rawURL.
func ProbeAddr(rawURL string) (string, error) { return addrFromURL(rawURL) }

// addrFromURL extracts host:port from rawURL. If the URL omits a port, a
// default is inferred from the scheme (http→80, https→443). Unsupported
// schemes return an explanatory error so misconfigurations surface early.
//
// The errors never quote rawURL (issue #2222): they reach the launch error,
// the server's last_error and the manager log, and a configured URL may carry
// a token in its userinfo, query or fragment. They name the reason, and the
// host where there is one.
func addrFromURL(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("server url cannot be parsed: %s", httpx.URLParseReason(err))
	}
	if u.Host == "" {
		return "", errors.New("server url has no host component")
	}

	host := u.Hostname()
	if host == "" {
		return "", errors.New("server url has empty host")
	}

	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "http", "ws":
			port = "80"
		case "https", "wss":
			port = "443"
		case "":
			return "", fmt.Errorf("server url for host %s has no scheme — cannot infer port", host)
		default:
			return "", fmt.Errorf("server url for host %s has unsupported scheme %q for TCP probe", host, u.Scheme)
		}
	}

	return net.JoinHostPort(host, port), nil
}
