package upstream

import (
	"context"
	"fmt"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/managed"
)

// ServerSupportsResourceSubscriptions reports whether the named server may
// contribute resources now and announces resources.subscribe.
func (m *Manager) ServerSupportsResourceSubscriptions(serverName string) bool {
	c, _ := m.resourceClient(serverName)
	return c != nil && c.SupportsResourceSubscriptions()
}

// SubscribeResource subscribes to uri on the named server, on the connection
// and session stamp names (Spec 139 FR-028). The admin state is checked as
// for ReadResource, and again right before the send. core.ErrSessionChanged
// means the server has moved to another session: check the address against it
// and ask again with its stamp.
func (m *Manager) SubscribeResource(ctx context.Context, serverName, uri string, stamp ResourceStamp) error {
	target, err := m.resourceClient(serverName)
	if err != nil {
		return err
	}
	if target != stamp.client {
		return fmt.Errorf("server %s was replaced: %w", serverName, core.ErrSessionChanged)
	}
	ctx = core.WithResourceSendCheck(ctx, func() error { return m.resourceListLive(serverName, target) })
	return target.SubscribeResource(ctx, uri, stamp.epoch, stamp.session)
}

// UnsubscribeResource gives up a subscription made under stamp. Nothing is
// sent when that connection or session is gone, or to a server that is
// disabled or quarantined now; one opted out of resources is still told.
func (m *Manager) UnsubscribeResource(ctx context.Context, serverName, uri string, stamp ResourceStamp) error {
	if stamp.client == nil {
		return nil
	}
	cfg := stamp.client.GetConfig()
	if cfg == nil || cfg.Name != serverName || !cfg.Enabled || cfg.Quarantined {
		return nil
	}
	return stamp.client.UnsubscribeResource(ctx, uri, stamp.epoch, stamp.session)
}

// SetResourceUpdatedCallback sets the callback for an upstream
// notifications/resources/updated (Spec 139 FR-029): the server, its own URI
// and the stamp of the session it arrived on. It is applied to existing
// clients and to all clients created later, and must not block.
func (m *Manager) SetResourceUpdatedCallback(callback func(serverName, uri string, stamp ResourceStamp)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resourceUpdatedCallback = callback
	for _, client := range m.clients {
		if client != nil {
			installResourceUpdatedCallback(client, callback)
		}
	}
}

func installResourceUpdatedCallback(client *managed.Client, callback func(string, string, ResourceStamp)) {
	if callback == nil {
		client.SetResourceUpdatedCallback(nil)
		return
	}
	client.SetResourceUpdatedCallback(func(uri string, epoch int64, session uint64) {
		if cfg := client.GetConfig(); cfg != nil {
			callback(cfg.Name, uri, ResourceStamp{client: client, epoch: epoch, session: session})
		}
	})
}

// ServerDeclinesResources reports whether the connected server is known to
// offer no resources, as opposed to being unreachable for the moment.
func (m *Manager) ServerDeclinesResources(serverName string) bool {
	c, _ := m.resourceClient(serverName)
	return c != nil && c.DeclinesResources()
}
