package managed

import (
	"context"
	"errors"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
)

// SupportsResourceSubscriptions reports whether the connected server offers
// resources and announces resources.subscribe on its current session.
func (mc *Client) SupportsResourceSubscriptions() bool {
	return mc.IsConnected() && mc.coreClient != nil && mc.coreClient.SupportsResourceSubscriptions()
}

// SubscribeResource subscribes to uri on the connection epoch and session
// generation the caller checked (Spec 139 FR-028), and on no other: when
// either has moved it returns core.ErrSessionChanged with nothing sent on the
// new session. A session the upstream lost is re-initialized first, so the
// caller can check the new one and ask again.
func (mc *Client) SubscribeResource(ctx context.Context, uri string, epoch int64, session uint64) error {
	sameConnection := func() error {
		if mc.connectionEpoch.Load() != epoch {
			return core.ErrSessionChanged
		}
		return nil
	}
	if err := sameConnection(); err != nil {
		return err
	}
	if !mc.SupportsResources() {
		return fmt.Errorf("%w: server offers no resources", core.ErrResourceReadRefused)
	}
	if err := core.RunResourceSendCheck(ctx); err != nil {
		return err
	}
	ctx = core.WithSessionGeneration(ctx, session)
	err := mc.withSession(ctx, string(mcp.MethodResourcesSubscribe), func() error {
		if err := sameConnection(); err != nil {
			return err
		}
		return mc.coreClient.SubscribeResource(ctx, uri)
	})
	if err == nil {
		// A reconnect during the request: the subscription went with the old
		// connection.
		return sameConnection()
	}
	if !errors.Is(err, core.ErrResourceReadRefused) && !errors.Is(err, core.ErrSessionChanged) {
		mc.classifyResourceReadError(ctx, err, epoch)
		mc.logger.Warn("SubscribeResource failed", zap.String("server", mc.GetConfig().Name), zap.Error(err))
	}
	return err
}

// UnsubscribeResource gives up a subscription made on that connection and
// session. When either is gone the subscription went with it, and nothing is
// sent. It never starts session recovery.
func (mc *Client) UnsubscribeResource(ctx context.Context, uri string, epoch int64, session uint64) error {
	if mc.coreClient == nil || !mc.IsConnected() || mc.connectionEpoch.Load() != epoch {
		return nil
	}
	return mc.coreClient.UnsubscribeResource(core.WithSessionGeneration(ctx, session), uri)
}

// SetResourceUpdatedCallback sets the callback for an upstream
// notifications/resources/updated, with the connection epoch and session
// generation it arrived on. It must not block or take the client's locks.
func (mc *Client) SetResourceUpdatedCallback(callback func(uri string, epoch int64, session uint64)) {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	mc.resourceUpdatedCallback = callback
}

func (mc *Client) onResourceUpdated(uri string, session uint64, current func() bool) {
	mc.mu.RLock()
	callback := mc.resourceUpdatedCallback
	mc.mu.RUnlock()
	// The epoch is read before the session is confirmed: when it is still
	// current afterwards, the epoch is not that of a later connection.
	epoch := mc.connectionEpoch.Load()
	if callback != nil && current() {
		callback(uri, epoch, session)
	}
}
