package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Spec 137 FR-020: GET /index/search hits carry the stored listing extras on
// both the unscoped and the scoped path, never a title.
func TestSearchTools_CarriesListingExtras(t *testing.T) {
	srv := newSettledConsistencyServer(t)
	require.NoError(t, srv.runtime.StorageManager().SaveUpstreamServer(&config.ServerConfig{Name: "rich", Enabled: true}))
	require.NoError(t, srv.runtime.IndexManager().BatchIndexTools([]*config.ToolMetadata{
		{Name: "list_items", ServerName: "rich", Description: "lists items", Hash: "1",
			Listing: &config.ToolListingExtras{Title: "Unreviewed", TaskSupport: "optional", DeferLoading: true}},
		{Name: "plain_items", ServerName: "rich", Description: "plain items", Hash: "2"},
	}))
	unscoped, err := srv.SearchTools("items", 10)
	require.NoError(t, err)
	scoped, err := srv.SearchToolsScoped("items", 10, func(string) bool { return true })
	require.NoError(t, err)
	for path, maps := range map[string][]map[string]interface{}{"unscoped": unscoped, "scoped": scoped} {
		require.Len(t, maps, 2, path)
		for _, m := range maps {
			tool := m["tool"].(map[string]interface{})
			if tool["name"] == "rich:plain_items" {
				assert.NotContains(t, tool, "listing", path)
				continue
			}
			assert.Equal(t, &config.ToolListingExtras{TaskSupport: "optional", DeferLoading: true}, tool["listing"], path)
		}
	}
}

// describe_tool answers from the index while the StateView is empty after a
// disconnect; the flags come from there too.
func TestDescribeEntry_ListingFlagsFromIndex(t *testing.T) {
	srv := newSettledConsistencyServer(t)
	require.NoError(t, srv.runtime.IndexManager().IndexTool(&config.ToolMetadata{
		Name: "list_items", ServerName: "rich", Description: "lists items", Hash: "1",
		Listing: &config.ToolListingExtras{TaskSupport: "optional", DeferLoading: true},
	}))
	hit := srv.mcpProxy.lookupIndexedTool("rich", "list_items")
	require.NotNil(t, hit)
	entry := srv.mcpProxy.buildFullToolEntry(&config.SearchResult{Tool: hit}, toolEntryOpts{describe: true})
	assert.Equal(t, true, entry["defer_loading"])
	assert.Equal(t, "optional", entry["task_support"])
	assert.Nil(t, hit.Listing, "the hit itself is not changed")
}
