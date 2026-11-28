package upstream

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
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

// MaxAggregatedResources and MaxAggregatedResourceTemplates report the
// total caps, so callers can tell a cut listing.
func MaxAggregatedResources() int         { return maxAggregatedResources }
func MaxAggregatedResourceTemplates() int { return maxAggregatedResourceTemplates }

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
// eligibleClient is one server that may contribute resources now.
type eligibleClient struct {
	name   string
	client *managed.Client
}

func (m *Manager) resourceEligibleClients() []eligibleClient {
	m.mu.RLock()
	out := make([]eligibleClient, 0, len(m.clients))
	for _, c := range m.clients {
		if c == nil {
			continue
		}
		cfg := c.GetConfig()
		if cfg == nil || !cfg.Enabled || cfg.Quarantined || !c.IsConnected() {
			continue
		}
		out = append(out, eligibleClient{name: cfg.Name, client: c})
	}
	m.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// resourceListTimeout bounds one server's listing in a refresh, so one slow
// server cannot use up the time of the others; resourceListParallel bounds
// how many servers are listed at once.
const (
	resourceListTimeout  = 10 * time.Second
	resourceListParallel = 4
)

// listEach calls list for every eligible server, at most resourceListParallel
// at a time, each under its own deadline, and returns the results in server
// name order. A server that fails or times out is logged and left out.
func listEach[T any](ctx context.Context, m *Manager, clients []eligibleClient, what string, list func(context.Context, *managed.Client) ([]T, error)) [][]T {
	out := make([][]T, len(clients))
	sem := make(chan struct{}, resourceListParallel)
	var wg sync.WaitGroup
	for i, e := range clients {
		wg.Add(1)
		go func(i int, name string, c *managed.Client) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			sctx, cancel := context.WithTimeout(ctx, resourceListTimeout)
			defer cancel()
			res, err := list(sctx, c)
			if err != nil {
				m.logger.Warn("Failed to list "+what+" from server", zap.String("server", name), zap.Error(err))
				return
			}
			out[i] = res
		}(i, e.name, e.client)
	}
	wg.Wait()
	return out
}

// ListResources aggregates the resources of every eligible server. Entries
// past the total cap are not kept (only counted).
func (m *Manager) ListResources(ctx context.Context) ([]ServerResource, error) {
	clients := m.resourceEligibleClients()
	per := listEach(ctx, m, clients, "resources", func(c context.Context, mc *managed.Client) ([]mcp.Resource, error) {
		return mc.ListResources(c)
	})
	var all []ServerResource
	dropped := 0
	for i, res := range per {
		for _, r := range res {
			if len(all) >= maxAggregatedResources {
				dropped++
				continue
			}
			all = append(all, ServerResource{Server: clients[i].name, Resource: r})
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
	clients := m.resourceEligibleClients()
	per := listEach(ctx, m, clients, "resource templates", func(c context.Context, mc *managed.Client) ([]mcp.ResourceTemplate, error) {
		return mc.ListResourceTemplates(c)
	})
	var all []ServerResourceTemplate
	dropped := 0
	for i, res := range per {
		for _, r := range res {
			if len(all) >= maxAggregatedResourceTemplates {
				dropped++
				continue
			}
			all = append(all, ServerResourceTemplate{Server: clients[i].name, Template: r})
		}
	}
	if dropped > 0 {
		m.logger.Warn("aggregated upstream resource template count exceeded cap; extra templates dropped",
			zap.Int("cap", maxAggregatedResourceTemplates), zap.Int("dropped", dropped))
	}
	return all, nil
}

// ServerConnectionEpoch returns the connection epoch of the named server's
// client, and false when the server is unknown or not connected.
func (m *Manager) ServerConnectionEpoch(serverName string) (int64, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, c := range m.clients {
		if c == nil {
			continue
		}
		if cfg := c.GetConfig(); cfg != nil && cfg.Name == serverName {
			if !c.IsConnected() {
				return 0, false
			}
			return c.ConnectionEpoch(), true
		}
	}
	return 0, false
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
