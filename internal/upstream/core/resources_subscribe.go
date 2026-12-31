package core

import (
	"context"
	"errors"
	"fmt"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	mptransport "github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/dialgate"
)

// Resource subscriptions of one upstream session (Spec 139 PR-3, FR-027 to
// FR-029). The client keeps no list of them: a subscription lives and ends
// with the upstream session it was made on, and the caller owns who wants it.

// ErrResourceSubscriptionsUnsupported is returned, with nothing sent, for a
// server whose current session does not announce resources.subscribe.
var ErrResourceSubscriptionsUnsupported = errors.New("server does not support resource subscriptions")

// maxSubscriptionResponseBytes bounds the (empty) answer to a subscription
// request on streamable HTTP.
const maxSubscriptionResponseBytes = 1 << 20

// SupportsResourceSubscriptions reports whether the server may be asked for
// resources and its current session announces resources.subscribe.
func (c *Client) SupportsResourceSubscriptions() bool {
	return c.SupportsResources() && c.announcesResourceSubscriptions()
}

func (c *Client) announcesResourceSubscriptions() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	info := c.serverInfo
	// The 2026-07-28 era has no resources/subscribe; mcp-go would accept the
	// call and send nothing.
	return info != nil && !mcp.IsModernProtocol(info.ProtocolVersion) &&
		info.Capabilities.Resources != nil && info.Capabilities.Resources.Subscribe
}

// SubscribeResource asks the upstream for updates of uri, under the same
// admission as ReadResource. A refusal before the send wraps
// ErrResourceReadRefused. Any other error leaves it unknown whether the
// upstream holds the subscription. Pin ctx with WithSessionGeneration to
// refuse, instead of subscribing on, a session the caller has not checked.
// sameConnection, when set, does that for the connection: it runs once the
// connection to send on is fixed, and its error refuses the request.
func (c *Client) SubscribeResource(ctx context.Context, uri string, sameConnection func() error) error {
	cl, _, release, err := c.admitResourceRequest(ctx, string(mcp.MethodResourcesSubscribe), func() error {
		if !c.announcesResourceSubscriptions() {
			return ErrResourceSubscriptionsUnsupported
		}
		if sameConnection != nil {
			return sameConnection()
		}
		return nil
	})
	if err != nil {
		return err
	}
	defer release()
	req := mcp.SubscribeRequest{}
	req.Params.URI = uri
	//nolint:staticcheck // SA1019: Listen is 2026-07-28 only; legacy sessions have this RPC.
	err = c.scrubSecretHeaders(cl.Subscribe(mptransport.WithResponseLimit(ctx, maxSubscriptionResponseBytes), req))
	if errors.Is(err, dialgate.ErrNotSent) {
		return fmt.Errorf("%w: %w", ErrResourceReadRefused, err)
	}
	if err != nil {
		return fmt.Errorf("resources/subscribe failed: %w", err)
	}
	return nil
}

// UnsubscribeResource gives up the subscription to uri on the current
// session. It needs no resource admission, since it hands nothing out: a
// server that was opted out is still told. When the session the subscription
// was made on is gone (ctx pinned with WithSessionGeneration, sameConnection
// says so, or the upstream no longer knows it) there is nothing to give up,
// and it returns nil.
func (c *Client) UnsubscribeResource(ctx context.Context, uri string, sameConnection func() error) error {
	c.mu.RLock()
	cl, transportType := c.client, c.transportType
	c.mu.RUnlock()
	if cl == nil || !c.IsConnected() || c.retiredNow() {
		return nil
	}
	release, err := c.acquireResourceSend(ctx, transportType, string(mcp.MethodResourcesUnsubscribe))
	if errors.Is(err, ErrSessionChanged) {
		return nil
	}
	if err != nil {
		return err
	}
	defer release()
	c.mu.RLock()
	replaced := c.client != cl
	c.mu.RUnlock()
	if replaced || c.retiredNow() || (sameConnection != nil && sameConnection() != nil) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	req := mcp.UnsubscribeRequest{}
	req.Params.URI = uri
	//nolint:staticcheck // SA1019: Listen is 2026-07-28 only; legacy sessions have this RPC.
	err = c.scrubSecretHeaders(cl.Unsubscribe(mptransport.WithResponseLimit(ctx, maxSubscriptionResponseBytes), req))
	if err != nil && !errors.Is(err, transport.ErrSessionTerminated) {
		return fmt.Errorf("resources/unsubscribe failed: %w", err)
	}
	return nil
}

// SetOnResourceUpdatedCallback sets the callback for an upstream
// notifications/resources/updated. session is the session generation it
// arrived on, and current reports whether that session is still the client's.
// The callback runs on the notification goroutine and must not block.
func (c *Client) SetOnResourceUpdatedCallback(callback func(uri string, session uint64, current func() bool)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onResourceUpdated = callback
}

// updatedResourceURI is the URI a notifications/resources/updated names, or
// "" when it names none or one too long to keep.
func updatedResourceURI(n mcp.JSONRPCNotification) string {
	uri, _ := n.Params.AdditionalFields["uri"].(string)
	if len(uri) > maxResourceUpdateURIBytes {
		return ""
	}
	return uri
}

func (c *Client) handleResourceUpdated(n mcp.JSONRPCNotification, stamp notificationStamp) {
	c.mu.RLock()
	callback := c.onResourceUpdated
	c.mu.RUnlock()
	uri := updatedResourceURI(n)
	if callback == nil || uri == "" {
		return
	}
	c.logger.Debug("Received resources/updated notification from upstream server",
		zap.String("server", c.config.Name))
	callback(uri, stamp.gen, func() bool { return c.stampCurrent(stamp) })
}

// DeclinesResources reports whether the connected server is known to offer
// no resources: it does not announce them, is opted out or has skills. After
// a failed session re-initialize it is not known, and the answer is false.
func (c *Client) DeclinesResources() bool {
	_, _, ok, err := c.resourcesClient()
	return err == nil && !ok && !c.capsUnknown.Load()
}
