package managed

import (
	"context"
	"errors"
	"fmt"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
)

// ListResources returns the upstream server's resources (Spec 139) and
// whether the listing reached the server's last page. A server that offers
// no resources (no capability, opted out, announcing skills) is not asked at
// all, so a refresh never starts session recovery on it.
func (mc *Client) ListResources(ctx context.Context) ([]mcp.Resource, bool, error) {
	if !mc.IsConnected() {
		return nil, false, fmt.Errorf("client not connected (state: %s)", mc.StateManager.GetState().String())
	}
	if !mc.SupportsResources() {
		return nil, true, nil
	}
	var out []mcp.Resource
	complete := false
	err := mc.withSession(ctx, string(mcp.MethodResourcesList), func() (e error) {
		out, complete, e = mc.coreClient.ListResources(ctx)
		return e
	})
	if err != nil {
		mc.logger.Warn("Failed to list resources", zap.String("server", mc.GetConfig().Name), zap.Error(err))
		return nil, false, err
	}
	return out, complete, nil
}

// ListResourceTemplates returns the upstream server's resource templates.
func (mc *Client) ListResourceTemplates(ctx context.Context) ([]mcp.ResourceTemplate, bool, error) {
	if !mc.IsConnected() {
		return nil, false, fmt.Errorf("client not connected (state: %s)", mc.StateManager.GetState().String())
	}
	if !mc.SupportsResources() {
		return nil, true, nil
	}
	var out []mcp.ResourceTemplate
	complete := false
	err := mc.withSession(ctx, string(mcp.MethodResourcesTemplatesList), func() (e error) {
		out, complete, e = mc.coreClient.ListResourceTemplates(ctx)
		return e
	})
	if err != nil {
		mc.logger.Warn("Failed to list resource templates", zap.String("server", mc.GetConfig().Name), zap.Error(err))
		return nil, false, err
	}
	return out, complete, nil
}

// SupportsResources reports whether the connected server offers resources.
func (mc *Client) SupportsResources() bool {
	return mc.IsConnected() && mc.coreClient != nil && mc.coreClient.SupportsResources()
}

// ReadResource reads one upstream URI (Spec 139). The send check the context
// carries (core.WithResourceSendCheck) runs before session recovery starts
// and again in core right before each send, the retry on a re-initialized
// session included, so nothing reaches a session the proxy has not admitted.
func (mc *Client) ReadResource(ctx context.Context, uri string) (*mcp.ReadResourceResult, error) {
	if !mc.IsConnected() {
		return nil, fmt.Errorf("client not connected (state: %s)", mc.StateManager.GetState().String())
	}
	if !mc.SupportsResources() {
		return nil, fmt.Errorf("%w: server offers no resources", core.ErrResourceReadRefused)
	}
	if err := core.RunResourceSendCheck(ctx); err != nil {
		return nil, err
	}
	epoch := mc.connectionEpoch.Load()
	var res *mcp.ReadResourceResult
	err := mc.withSession(ctx, string(mcp.MethodResourcesRead), func() (e error) {
		res, e = mc.coreClient.ReadResource(ctx, uri)
		return e
	})
	if err != nil {
		mc.classifyResourceReadError(ctx, err, epoch)
		mc.logger.Warn("ReadResource failed", zap.String("server", mc.GetConfig().Name), zap.Error(err))
		return nil, err
	}
	return res, nil
}

// classifyResourceReadError decides what a failed read says about the
// connection. GH #965, as on the tool path: a canceled or timed-out read is
// not a dead server, and an ambiguous cancellation is probed, not trusted.
// Only an error the transport itself raised can mark the server unhealthy: a
// JSON-RPC error the server answered with (whatever its message says, e.g.
// "storage backend connection reset") means the connection works.
func (mc *Client) classifyResourceReadError(ctx context.Context, err error, epoch int64) {
	var tooLarge *core.ResourceTooLargeError
	var transportErr *transport.Error
	switch {
	case errors.As(err, &tooLarge), errors.Is(err, core.ErrResourceReadRefused), ctx.Err() != nil:
	case !errors.As(err, &transportErr) && !isDeadTransportError(err):
	case !mc.isConnectionError(err):
	case isAmbiguousCancellationError(err):
		mc.probeAfterAmbiguousCallError(err)
	default:
		mc.setErrorIfCurrentConnection(err, epoch)
	}
}
