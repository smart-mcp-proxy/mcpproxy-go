package core

import (
	"context"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/commitview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/dialgate"
)

// Spec 116 PR4 (#1564): the core client's side of the retirement barrier.
// See internal/upstream/dialgate for the barrier itself.

// Gate returns the instance's retirement barrier.
func (c *Client) Gate() *dialgate.Gate {
	if g := c.gate.Load(); g != nil {
		return g
	}
	// Hand-constructed test clients: an open gate, installed once.
	g := dialgate.New()
	if c.gate.CompareAndSwap(nil, g) {
		return g
	}
	return c.gate.Load()
}

// SetGate makes this client share g. The upstream manager uses it for the
// transient clients of a manual OAuth flow, so retiring the registered
// instance also stops the login it started (FR-024). Call it before the
// client is used.
func (c *Client) SetGate(g *dialgate.Gate) {
	if g != nil {
		c.gate.Store(g)
	}
}

// Retire closes the instance's gate (FR-022): from its return, the client
// launches nothing, dials nothing and writes nothing. The upstream manager
// calls it, through the managed client, when it unregisters the instance.
// Teardown (Disconnect: the MCP close, the process-group kill, `docker stop`)
// is not gated and still runs afterwards.
func (c *Client) Retire() {
	c.Gate().Retire()
	// GH #1827 review: an OAuth line written after a Disconnect that came
	// before this Retire may have reopened the server log; close it again.
	// From here on retiredDropCore drops those writes. It runs on its own
	// goroutine: Retire is called under the manager's locks, and the close
	// waits for a log write in progress.
	go c.closeUpstreamLog()
}

// Retired reports whether the instance's gate is retired.
func (c *Client) Retired() bool { return c.Gate().Retired() }

// innerTransport is the ONE place core asserts capabilities on an mcp-go
// client's transport (FR-023b, review R8.1): the transport core installs is
// a dialgate wrapper, and the OAuth handler lookup and the Streamable HTTP
// session snapshot need the concrete transport underneath it.
func innerTransport(cl *client.Client) transport.Interface {
	if cl == nil {
		return nil
	}
	return dialgate.Unwrap(cl.GetTransport())
}

// sendOnGatedTransport sends a JSON-RPC request the mcp-go client has no
// method for (the skills extension, Spec 125). It goes out on the transport
// the client holds, which is the dialgate wrapper core installed, so a retired
// instance sends nothing (FR-024a). It never touches the unwrapped transport;
// that one is reached only through innerTransport, and only to ask what it is.
func sendOnGatedTransport(ctx context.Context, cl *client.Client, req transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	return cl.GetTransport().SendRequest(ctx, req)
}

// oauthEnv is the OAuth environment of this instance (FR-024a): every OAuth
// preflight, resource auto-detection, metadata discovery and cache fetch, and
// the OAuth HTTP client mcp-go uses for registration, code exchange and
// refresh, run on the instance's gated transport.
func (c *Client) oauthEnv(ctx context.Context) oauth.Env {
	env := oauth.Env{Ctx: ctx, Transport: c.Gate().HTTPTransport(), Binding: c.CredentialBinding()}
	env.DefaultCallbackBaseURL = c.DefaultOAuthCallbackBaseURL()
	return env
}

// SetDefaultOAuthCallbackBaseURL pushes the global oauth_callback_base_url of
// a hot-reloaded config (issue #2253), so this instance's next sign-in uses
// the same callback address as a login client built from the new config.
func (c *Client) SetDefaultOAuthCallbackBaseURL(base string) {
	c.oauthCallbackBase.Store(&base)
}

// DefaultOAuthCallbackBaseURL is the global oauth_callback_base_url this
// instance resolves a server's callback address against: the last pushed
// value, else the one in the config the client was built with.
func (c *Client) DefaultOAuthCallbackBaseURL() string {
	if p := c.oauthCallbackBase.Load(); p != nil {
		return *p
	}
	if c.globalConfig != nil {
		return c.globalConfig.OAuthCallbackBaseURL
	}
	return ""
}

// SetCredentialBinding binds the instance's OAuth state to b, the committed
// credential binding of the view it was built for (Spec 116 PR2b, #1607).
// The upstream manager sets it before the instance becomes reachable, and on
// the transient clients of a manual OAuth flow (the registered instance's
// binding), so every token, client registration and completion record the
// instance writes, reads or clears is bound to it. Call it before the client
// is used.
func (c *Client) SetCredentialBinding(b commitview.CredentialBinding) {
	c.binding.Store(&b)
}

// CredentialBinding returns the instance's credential binding (zero: unbound,
// the CLI and hand-built test clients).
func (c *Client) CredentialBinding() commitview.CredentialBinding {
	if b := c.binding.Load(); b != nil {
		return *b
	}
	return commitview.CredentialBinding{}
}
