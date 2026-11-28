package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	mptransport "github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
)

// Spec 139 safety ceilings for upstream resources. Constants, not
// configuration, like the prompt caps (F12/F14).
const (
	// maxListResourcePages bounds how many pages of one listing are followed,
	// so a server that returns a fresh cursor forever stops after 50 trips.
	maxListResourcePages = 50

	// MaxResourcesPerServer and MaxResourceTemplatesPerServer bound one
	// server's contribution. The manager trims to the same numbers.
	MaxResourcesPerServer         = 500
	MaxResourceTemplatesPerServer = 100

	// MaxResourceResponseBytes bounds one resources/read response (JSON as
	// received, so base64 blobs count at their encoded size). On streamable
	// HTTP the response body is cut at the limit before it is buffered; on
	// stdio and SSE, where the response shares one stream, the decoded
	// result is measured after the fact, the exposure any tool result of the
	// same server already has.
	MaxResourceResponseBytes = 8 << 20

	// MaxResourceListPageBytes bounds one page of resources/list or
	// resources/templates/list on streamable HTTP, so one huge page cannot
	// exhaust memory before the item caps apply.
	MaxResourceListPageBytes = 4 << 20
)

// ResourceTooLargeError reports a resources/read response over
// MaxResourceResponseBytes.
type ResourceTooLargeError struct {
	URI   string
	Limit int
}

func (e *ResourceTooLargeError) Error() string {
	return fmt.Sprintf("resource response exceeds the %d MiB limit", e.Limit>>20)
}

// resourcesClient returns the upstream client when the server may be asked
// for resources: connected, announcing the resources capability and not
// opted out with expose_resources:false. ok is false (and err nil) when the
// server simply has no resources to offer.
func (c *Client) resourcesClient() (cl *client.Client, transportType string, ok bool, err error) {
	c.mu.RLock()
	cl = c.client
	serverInfo := c.serverInfo
	transportType = c.transportType
	c.mu.RUnlock()

	if !c.IsConnected() || cl == nil {
		return nil, "", false, fmt.Errorf("client not connected")
	}
	if serverInfo == nil {
		return nil, "", false, fmt.Errorf("server info not available")
	}
	if serverInfo.Capabilities.Resources == nil {
		return nil, "", false, nil
	}
	if v := c.exposeResources.Load(); v != nil && !*v {
		return nil, "", false, nil
	}
	return cl, transportType, true, nil
}

// SupportsResources reports whether the connected server announces the
// resources capability and is not opted out.
func (c *Client) SupportsResources() bool {
	_, _, ok, err := c.resourcesClient()
	return ok && err == nil
}

// ListResources returns the server's resources, following pagination up to
// maxListResourcePages pages and MaxResourcesPerServer items. It returns
// (nil, nil) when the server offers no resources (FR-003).
func (c *Client) ListResources(ctx context.Context) ([]mcp.Resource, error) {
	cl, transportType, ok, err := c.resourcesClient()
	if err != nil || !ok {
		return nil, err
	}
	if transportType == "sse" {
		c.sseRequestMu.Lock()
		defer c.sseRequestMu.Unlock()
	}
	release, err := c.beginRequest(ctx, string(mcp.MethodResourcesList))
	if err != nil {
		return nil, err
	}
	defer release()

	req := mcp.ListResourcesRequest{}
	var out []mcp.Resource
	for page := 1; ; page++ {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("failed to list resources: %w", err)
		}
		res, err := cl.ListResourcesByPage(mptransport.WithResponseLimit(ctx, MaxResourceListPageBytes), req)
		if err != nil {
			return nil, fmt.Errorf("failed to list resources: %w", err)
		}
		room := MaxResourcesPerServer - len(out)
		if len(res.Resources) > room {
			c.logger.Warn("upstream resource listing reached the per-server cap; stopping",
				zap.String("server", c.config.Name), zap.Int("cap", MaxResourcesPerServer),
				zap.Int("dropped_from_page", len(res.Resources)-room))
			return append(out, res.Resources[:room]...), nil
		}
		out = append(out, res.Resources...)
		if len(out) == MaxResourcesPerServer {
			if res.NextCursor != "" {
				c.logger.Warn("upstream resource listing reached the per-server cap; stopping",
					zap.String("server", c.config.Name), zap.Int("cap", MaxResourcesPerServer))
			}
			return out, nil
		}
		if res.NextCursor == "" {
			return out, nil
		}
		if page >= maxListResourcePages {
			c.logger.Warn("upstream resource pagination reached the page cap; stopping",
				zap.String("server", c.config.Name), zap.Int("pages", page))
			return out, nil
		}
		req.Params.Cursor = res.NextCursor
	}
}

// ListResourceTemplates is ListResources for resources/templates/list, capped
// at MaxResourceTemplatesPerServer.
func (c *Client) ListResourceTemplates(ctx context.Context) ([]mcp.ResourceTemplate, error) {
	cl, transportType, ok, err := c.resourcesClient()
	if err != nil || !ok {
		return nil, err
	}
	if transportType == "sse" {
		c.sseRequestMu.Lock()
		defer c.sseRequestMu.Unlock()
	}
	release, err := c.beginRequest(ctx, string(mcp.MethodResourcesTemplatesList))
	if err != nil {
		return nil, err
	}
	defer release()

	req := mcp.ListResourceTemplatesRequest{}
	var out []mcp.ResourceTemplate
	for page := 1; ; page++ {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("failed to list resource templates: %w", err)
		}
		res, err := cl.ListResourceTemplatesByPage(mptransport.WithResponseLimit(ctx, MaxResourceListPageBytes), req)
		if err != nil {
			return nil, fmt.Errorf("failed to list resource templates: %w", err)
		}
		room := MaxResourceTemplatesPerServer - len(out)
		if len(res.ResourceTemplates) > room {
			c.logger.Warn("upstream resource template listing reached the per-server cap; stopping",
				zap.String("server", c.config.Name), zap.Int("cap", MaxResourceTemplatesPerServer),
				zap.Int("dropped_from_page", len(res.ResourceTemplates)-room))
			return append(out, res.ResourceTemplates[:room]...), nil
		}
		out = append(out, res.ResourceTemplates...)
		if len(out) == MaxResourceTemplatesPerServer {
			if res.NextCursor != "" {
				c.logger.Warn("upstream resource template listing reached the per-server cap; stopping",
					zap.String("server", c.config.Name), zap.Int("cap", MaxResourceTemplatesPerServer))
			}
			return out, nil
		}
		if res.NextCursor == "" {
			return out, nil
		}
		if page >= maxListResourcePages {
			c.logger.Warn("upstream resource template pagination reached the page cap; stopping",
				zap.String("server", c.config.Name), zap.Int("pages", page))
			return out, nil
		}
		req.Params.Cursor = res.NextCursor
	}
}

// ReadResource reads one upstream URI, bounded by MaxResourceResponseBytes.
func (c *Client) ReadResource(ctx context.Context, uri string) (*mcp.ReadResourceResult, error) {
	cl, transportType, ok, err := c.resourcesClient()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("server %s offers no resources", c.config.Name)
	}
	if transportType == "sse" {
		c.sseRequestMu.Lock()
		defer c.sseRequestMu.Unlock()
	}
	release, err := c.beginRequest(ctx, string(mcp.MethodResourcesRead))
	if err != nil {
		return nil, err
	}
	defer release()
	// Waiting for the SSE lock or for admission can take a while: ask again
	// right before sending, so an opt-out (or a lost capability) that landed
	// meanwhile is honoured.
	if _, _, ok, err := c.resourcesClient(); err != nil || !ok {
		if err == nil {
			err = fmt.Errorf("server %s offers no resources", c.config.Name)
		}
		return nil, err
	}

	req := mcp.ReadResourceRequest{}
	req.Params.URI = uri
	res, err := cl.ReadResource(mptransport.WithResponseLimit(ctx, MaxResourceResponseBytes), req)
	if err != nil {
		if errors.Is(err, mptransport.ErrResponseTooLarge) {
			return nil, &ResourceTooLargeError{URI: uri, Limit: MaxResourceResponseBytes}
		}
		return nil, fmt.Errorf("resources/read failed: %w", err)
	}
	if res == nil {
		return nil, fmt.Errorf("resources/read returned no result")
	}
	// On streamable HTTP the wire limit above is authoritative. stdio and SSE
	// deliver the response on a stream every message shares, which cannot be
	// cut per request: measure the decoded result there instead.
	if transportType == "stdio" || transportType == "sse" {
		if b, err := json.Marshal(res); err == nil && len(b) > MaxResourceResponseBytes {
			return nil, &ResourceTooLargeError{URI: uri, Limit: MaxResourceResponseBytes}
		}
	}
	return res, nil
}
