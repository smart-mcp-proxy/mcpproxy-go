package upstream

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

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

// resourceListTimeout bounds one server's listing in a refresh, so one slow
// server cannot use up the time of the others.
const resourceListTimeout = 10 * time.Second

// ListResources aggregates the resources of every eligible server. A server
// that fails or times out is logged and skipped; the others still count.
// Entries past the total cap are not kept (only counted).
func (m *Manager) ListResources(ctx context.Context) ([]ServerResource, error) {
	var all []ServerResource
	dropped := 0
	for _, e := range m.resourceEligibleClients() {
		sctx, cancel := context.WithTimeout(ctx, resourceListTimeout)
		res, err := e.client.ListResources(sctx)
		cancel()
		if err != nil {
			m.logger.Warn("Failed to list resources from server", zap.String("server", e.name), zap.Error(err))
			continue
		}
		for _, r := range res {
			if len(all) >= maxAggregatedResources {
				dropped++
				continue
			}
			all = append(all, ServerResource{Server: e.name, Resource: r})
		}
	}
	if dropped > 0 {
		m.logger.Warn("aggregated upstream resource count exceeded cap; extra resources dropped",
			zap.Int("cap", maxAggregatedResources), zap.Int("dropped", dropped))
	}
	return all, nil
}

// ListResourceTemplates aggregates the templates of every eligible server.
func (m *Manager) ListResourceTemplates(ctx context.Context) ([]ServerResourceTemplate, error) {
	var all []ServerResourceTemplate
	dropped := 0
	for _, e := range m.resourceEligibleClients() {
		sctx, cancel := context.WithTimeout(ctx, resourceListTimeout)
		res, err := e.client.ListResourceTemplates(sctx)
		cancel()
		if err != nil {
			m.logger.Warn("Failed to list resource templates from server", zap.String("server", e.name), zap.Error(err))
			continue
		}
		for _, r := range res {
			if len(all) >= maxAggregatedResourceTemplates {
				dropped++
				continue
			}
			all = append(all, ServerResourceTemplate{Server: e.name, Template: r})
		}
	}
	if dropped > 0 {
		m.logger.Warn("aggregated upstream resource template count exceeded cap; extra templates dropped",
			zap.Int("cap", maxAggregatedResourceTemplates), zap.Int("dropped", dropped))
	}
	return all, nil
}

// ServerOffersResources reports whether the named server is enabled, not
// quarantined, not opted out with expose_resources:false, connected and
// announcing the resources capability.
func (m *Manager) ServerOffersResources(serverName string) bool {
	c, _ := m.resourceClient(serverName)
	return c != nil && c.SupportsResources()
}

// resourceClient finds the named server's client and applies the admin-state
// and opt-out guards. Every refusal wraps ErrResourceServerUnavailable.
func (m *Manager) resourceClient(serverName string) (*managed.Client, error) {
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
	switch {
	case target == nil:
		return nil, fmt.Errorf("no client found for server: %s: %w", serverName, ErrResourceServerUnavailable)
	case !targetCfg.Enabled:
		return nil, fmt.Errorf("client for server %s is disabled: %w", serverName, ErrResourceServerUnavailable)
	case targetCfg.Quarantined:
		return nil, fmt.Errorf("server %s is quarantined: %w", serverName, ErrResourceServerUnavailable)
	case targetCfg.ExposeResources != nil && !*targetCfg.ExposeResources:
		return nil, fmt.Errorf("server %s does not expose resources: %w", serverName, ErrResourceServerUnavailable)
	case !target.IsConnected():
		return nil, fmt.Errorf("server %s is not connected: %w", serverName, ErrResourceServerUnavailable)
	}
	return target, nil
}

// ReadResource reads uri from the named server. The server must exist, be
// enabled, not quarantined, not opted out and connected; a disconnected
// server is not reconnected for a resource read, because its announced
// capabilities (which the skills gate depends on) are unknown until it is.
// Every such refusal wraps ErrResourceServerUnavailable.
func (m *Manager) ReadResource(ctx context.Context, serverName, uri string) (*mcp.ReadResourceResult, error) {
	target, err := m.resourceClient(serverName)
	if err != nil {
		return nil, err
	}
	return target.ReadResource(ctx, uri)
}
