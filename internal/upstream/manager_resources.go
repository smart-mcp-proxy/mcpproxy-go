package upstream

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/mark3labs/mcp-go/mcp"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
)

// Spec 139 FR-011 totals across all servers (per-server caps live in core).
// Variables only so tests can lower them.
var (
	maxAggregatedResources         = 2000
	maxAggregatedResourceTemplates = 500
)

// ErrResourceServerUnavailable wraps the ReadResource refusals that depend on
// the server's admin state (unknown, disabled, quarantined), so the client
// surface can answer them as "resource not found" (Spec 139 FR-015).
var ErrResourceServerUnavailable = errors.New("resource server unavailable")

// ServerResource is one upstream resource and the server that lists it. The
// URI is the server's own.
type ServerResource struct {
	Server   string
	Resource mcp.Resource
}

// ServerResourceTemplate is one upstream resource template and its server.
type ServerResourceTemplate struct {
	Server   string
	Template mcp.ResourceTemplate
}

// resourceEligibleClients returns the clients that may contribute resources
// now: enabled, not quarantined, connected (FR-003). Sorted by name so the
// total cap drops the same entries on every refresh.
func (m *Manager) resourceEligibleClients() []struct {
	name   string
	client *managed.Client
} {
	type entry = struct {
		name   string
		client *managed.Client
	}
	m.mu.RLock()
	out := make([]entry, 0, len(m.clients))
	for _, c := range m.clients {
		if c == nil {
			continue
		}
		cfg := c.GetConfig()
		if cfg == nil || !cfg.Enabled || cfg.Quarantined || !c.IsConnected() {
			continue
		}
		out = append(out, entry{name: cfg.Name, client: c})
	}
	m.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// ListResources aggregates the resources of every eligible server. A server
// that fails to list is logged and skipped.
func (m *Manager) ListResources(ctx context.Context) ([]ServerResource, error) {
	var all []ServerResource
	for _, e := range m.resourceEligibleClients() {
		res, err := e.client.ListResources(ctx)
		if err != nil {
			m.logger.Warn("Failed to list resources from server", zap.String("server", e.name), zap.Error(err))
			continue
		}
		for _, r := range res {
			all = append(all, ServerResource{Server: e.name, Resource: r})
		}
	}
	if len(all) > maxAggregatedResources {
		m.logger.Warn("aggregated upstream resource count exceeded cap; extra resources dropped",
			zap.Int("total", len(all)), zap.Int("cap", maxAggregatedResources),
			zap.Int("dropped", len(all)-maxAggregatedResources))
		all = all[:maxAggregatedResources]
	}
	return all, nil
}

// ListResourceTemplates aggregates the templates of every eligible server.
func (m *Manager) ListResourceTemplates(ctx context.Context) ([]ServerResourceTemplate, error) {
	var all []ServerResourceTemplate
	for _, e := range m.resourceEligibleClients() {
		res, err := e.client.ListResourceTemplates(ctx)
		if err != nil {
			m.logger.Warn("Failed to list resource templates from server", zap.String("server", e.name), zap.Error(err))
			continue
		}
		for _, r := range res {
			all = append(all, ServerResourceTemplate{Server: e.name, Template: r})
		}
	}
	if len(all) > maxAggregatedResourceTemplates {
		m.logger.Warn("aggregated upstream resource template count exceeded cap; extra templates dropped",
			zap.Int("total", len(all)), zap.Int("cap", maxAggregatedResourceTemplates),
			zap.Int("dropped", len(all)-maxAggregatedResourceTemplates))
		all = all[:maxAggregatedResourceTemplates]
	}
	return all, nil
}

// ReadResource reads uri from the named server with the guards GetPrompt and
// CallTool apply: the server must exist, be enabled and not quarantined, and a
// disconnected server with reconnect_on_use is recovered first (FR-016).
func (m *Manager) ReadResource(ctx context.Context, serverName, uri string) (*mcp.ReadResourceResult, error) {
	var target *managed.Client
	var targetCfg *config.ServerConfig
	m.mu.RLock()
	for _, c := range m.clients {
		if c == nil {
			continue
		}
		if cfg := c.GetConfig(); cfg != nil && cfg.Name == serverName {
			target, targetCfg = c, cfg
			break
		}
	}
	m.mu.RUnlock()

	if target == nil {
		return nil, fmt.Errorf("no client found for server: %s: %w", serverName, ErrResourceServerUnavailable)
	}
	if !targetCfg.Enabled {
		return nil, fmt.Errorf("client for server %s is disabled: %w", serverName, ErrResourceServerUnavailable)
	}
	if targetCfg.Quarantined {
		return nil, fmt.Errorf("server %s is quarantined: %w", serverName, ErrResourceServerUnavailable)
	}
	if !target.IsConnected() {
		state := target.GetState()
		if target.IsConnecting() {
			return nil, fmt.Errorf("server '%s' is currently connecting - please wait for connection to complete (state: %s)", serverName, state.String())
		}
		if !m.tryReconnectOnUse(ctx, target, serverName, "resources/read") {
			return nil, fmt.Errorf("server '%s' is not connected (state: %s)", serverName, state.String())
		}
	}
	return target.ReadResource(ctx, uri)
}
