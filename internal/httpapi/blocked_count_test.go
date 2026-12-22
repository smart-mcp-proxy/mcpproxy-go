package httpapi

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

type blockedCatalogController struct {
	mockToolQuarantineController
	tools map[string]bool
	calls int
}

func (c *blockedCatalogController) DiscoveredToolNames(_ string) (map[string]bool, bool) {
	c.calls++
	return c.tools, c.tools != nil
}

func TestBlockedCountTracksAdvertisedTools(t *testing.T) {
	c := &blockedCatalogController{}
	c.approvals = []*storage.ToolApprovalRecord{
		{ServerName: "demo", ToolName: "a", Disabled: true, Status: storage.ToolApprovalStatusApproved},
		{ServerName: "demo", ToolName: "b", Disabled: true, Status: storage.ToolApprovalStatusApproved},
		{ServerName: "demo", ToolName: "c", Status: storage.ToolApprovalStatusPending},
		{ServerName: "demo", ToolName: "d", Status: storage.ToolApprovalStatusChanged},
	}
	s := &Server{controller: c}
	check := func(names []string, want int) {
		t.Helper()
		c.tools = make(map[string]bool)
		for _, name := range names {
			c.tools[name] = true
		}
		servers := []contracts.Server{{Name: "demo", Connected: true, ToolCount: len(names)}}
		s.enrichServersWithQuarantineStats(servers)
		require.Equal(t, &contracts.QuarantineStats{BlockedCount: want, PendingCount: 1, ChangedCount: 1}, servers[0].Quarantine)
	}
	check([]string{"a", "b"}, 2)
	check([]string{"b", "c"}, 1)
	check(nil, 0)
	check([]string{"a", "b"}, 2)
	require.Equal(t, 4, c.calls)
	c.approvals = c.approvals[2:]
	check([]string{"c", "d"}, 0)
	require.Equal(t, 4, c.calls)
}

func TestBlockedCountUnavailableCatalog(t *testing.T) {
	c := &blockedCatalogController{}
	c.approvals = []*storage.ToolApprovalRecord{{ServerName: "demo", ToolName: "a", Disabled: true}}
	s := &Server{controller: c}
	for _, connected := range []bool{false, true} {
		servers := []contracts.Server{{Name: "demo", Connected: connected}}
		s.enrichServersWithQuarantineStats(servers)
		require.NotNil(t, servers[0].Quarantine)
		require.Equal(t, 1, servers[0].Quarantine.BlockedCount)
		require.True(t, servers[0].Quarantine.BlockedCountStale)
	}
	require.Equal(t, 1, c.calls)
}
