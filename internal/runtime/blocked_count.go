package runtime

import (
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
