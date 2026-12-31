package runtime

import (
	"maps"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// DiscoveredToolProvider distinguishes a known empty catalog from incomplete discovery.
type DiscoveredToolProvider interface {
	DiscoveredToolNames(serverName string) (map[string]bool, bool)
}

// DiscoveredToolNames returns the cached catalog before policy filtering.
// Avoid building schemas or contacting upstreams on the server list path.
func (r *Runtime) DiscoveredToolNames(name string) (map[string]bool, bool) {
	inc, ok := r.ServerIncarnation(name)
	if !ok || r.Supervisor() == nil {
		return nil, false
	}
	status, ok := r.Supervisor().StateView().GetServer(name)
	if !ok || status == nil || !status.Connected || !status.ToolsDiscovered || status.Incarnation != inc {
		return nil, false
	}
	// A connection edit can retire a client before StateView catches up.
	if r.upstreamManager != nil {
		client, found := r.upstreamManager.GetClient(name)
		if !found || client == nil || !client.IsConnected() || client.ConnectionEpoch() != status.DiscoveryEpoch {
			return nil, false
		}
	}
	if status.RetainedAfterEmptyList {
		return map[string]bool{}, true
	}
	names := make(map[string]bool, len(status.Tools))
	for _, tool := range status.Tools {
		names[tool.Name] = true
	}
	return names, true
}

// ServerQuarantineStats computes the same counts for REST and servers.changed.
// A nil provider retains all disabled policies and marks their count stale.
func ServerQuarantineStats(server *contracts.Server, records []*storage.ToolApprovalRecord, provider DiscoveredToolProvider) *contracts.QuarantineStats {
	var pending, changed, blocked int
	var advertised map[string]bool
	var checked, current bool
	for _, rec := range records {
		if rec.Disabled {
			// Retain the policy if a tool disappears and later returns (#2379).
			if !checked {
				checked = true
				if provider != nil && server.Connected {
					advertised, current = provider.DiscoveredToolNames(server.Name)
				}
			}
			if !current || advertised[rec.ToolName] {
				blocked++
			}
		}
		switch rec.Status {
		case storage.ToolApprovalStatusPending:
			pending++
		case storage.ToolApprovalStatusChanged:
			changed++
		}
	}

	if pending > 0 || changed > 0 || blocked > 0 {
		return &contracts.QuarantineStats{
			PendingCount:      pending,
			ChangedCount:      changed,
			BlockedCount:      blocked,
			BlockedCountStale: checked && !current,
		}
	}
	return nil
}

// blockedCountBasis is what blocked_count is counted against for one server.
type blockedCountBasis struct {
	names   map[string]bool
	current bool
}

func (r *Runtime) blockedCountBasis(serverName string) blockedCountBasis {
	names, current := r.DiscoveredToolNames(serverName)
	return blockedCountBasis{names: names, current: current}
}

// emitIfBlockedCountBasisChanged tells open clients about a discovery that
// moved blocked_count or its stale mark without changing the index: an empty
// list over retained tools, the same tools listed again, or the first list of
// a new connection (#2490). It says nothing when no tool is disabled. Call it
// without the server's approval lock: an emit may build the payload inline.
func (r *Runtime) emitIfBlockedCountBasisChanged(serverName string, before blockedCountBasis) {
	after := r.blockedCountBasis(serverName)
	if before.current == after.current && maps.Equal(before.names, after.names) {
		return
	}
	if r.storageManager == nil {
		return
	}
	records, err := r.storageManager.ListToolApprovals(serverName)
	if err != nil {
		r.logger.Debug("Failed to load tool approvals after a catalog change",
			zap.String("server", serverName), zap.Error(err))
		return
	}
	for _, rec := range records {
		if rec.Disabled {
			r.emitServersChanged("tool_catalog_changed", map[string]any{"server": serverName})
			return
		}
	}
}
