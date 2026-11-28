package managed

import (
	"context"
	"errors"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
)

// ListResources returns the upstream server's resources (Spec 139).
func (mc *Client) ListResources(ctx context.Context) ([]mcp.Resource, error) {
	if !mc.IsConnected() {
		return nil, fmt.Errorf("client not connected (state: %s)", mc.StateManager.GetState().String())
	}
	var out []mcp.Resource
	err := mc.withSession(ctx, string(mcp.MethodResourcesList), func() (e error) {
		out, e = mc.coreClient.ListResources(ctx)
		return e
	})
	if err != nil {
		mc.logger.Warn("Failed to list resources", zap.String("server", mc.GetConfig().Name), zap.Error(err))
		return nil, err
	}
	return out, nil
}

// ListResourceTemplates returns the upstream server's resource templates.
func (mc *Client) ListResourceTemplates(ctx context.Context) ([]mcp.ResourceTemplate, error) {
	if !mc.IsConnected() {
		return nil, fmt.Errorf("client not connected (state: %s)", mc.StateManager.GetState().String())
	}
	var out []mcp.ResourceTemplate
	err := mc.withSession(ctx, string(mcp.MethodResourcesTemplatesList), func() (e error) {
		out, e = mc.coreClient.ListResourceTemplates(ctx)
		return e
	})
	if err != nil {
		mc.logger.Warn("Failed to list resource templates", zap.String("server", mc.GetConfig().Name), zap.Error(err))
		return nil, err
	}
	return out, nil
}

// SupportsResources reports whether the connected server offers resources.
func (mc *Client) SupportsResources() bool {
	return mc.IsConnected() && mc.coreClient != nil && mc.coreClient.SupportsResources()
}

// ReadResource reads one upstream URI (Spec 139).
func (mc *Client) ReadResource(ctx context.Context, uri string) (*mcp.ReadResourceResult, error) {
	if !mc.IsConnected() {
		return nil, fmt.Errorf("client not connected (state: %s)", mc.StateManager.GetState().String())
	}
	epoch := mc.connectionEpoch.Load()
	var res *mcp.ReadResourceResult
	err := mc.withSession(ctx, string(mcp.MethodResourcesRead), func() (e error) {
		res, e = mc.coreClient.ReadResource(ctx, uri)
		return e
	})
	if err != nil {
		var tooLarge *core.ResourceTooLargeError
		if !errors.As(err, &tooLarge) && mc.isConnectionError(err) {
			mc.setErrorIfCurrentConnection(err, epoch)
		}
		mc.logger.Warn("ReadResource failed", zap.String("server", mc.GetConfig().Name), zap.Error(err))
		return nil, err
	}
	return res, nil
}
