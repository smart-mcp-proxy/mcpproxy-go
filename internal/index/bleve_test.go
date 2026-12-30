package index

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/blevesearch/bleve/v2"
	"github.com/blevesearch/bleve/v2/search"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

type bleveIndexBase interface {
	bleve.Index
}

type purgeFailureIndex struct {
	bleveIndexBase
	searchErr error
	batchErr  error
}

func (i purgeFailureIndex) Search(*bleve.SearchRequest) (*bleve.SearchResult, error) {
	if i.searchErr != nil {
		return nil, i.searchErr
	}
	return &bleve.SearchResult{
		Hits: search.DocumentMatchCollection{{ID: "tool-1"}},
	}, nil
}

func (i purgeFailureIndex) Batch(*bleve.Batch) error {
	return i.batchErr
}

func TestBleveIndex_IndexAndSearch_DeFiLlamaTools(t *testing.T) {
	// Create test DeFiLlama tools based on the user's data
	defiLlamaTools := createTestDeFiLlamaTools()

	tests := []struct {
		name          string
		tools         []*config.ToolMetadata
		searchQuery   string
		expectedCount int
		expectedTools []string
	}{
		{
			name:          "Search for DeFiLlama TVL tools",
			tools:         defiLlamaTools,
			searchQuery:   "DeFiLlama chains TVL historical data",
			expectedCount: 5, // Should find multiple TVL-related tools
			expectedTools: []string{
				"defillama:List_all_protocols_on_defillama_along_with_their_tvl",
				"defillama:Get_historical_TVL_of_a_protocol_and_breakdowns_by_token",
				"defillama:Get_historical_TVL_excludes_liquid_staking_and_double_co",
				"defillama:Get_historical_TVL_excludes_liquid_staking_and_double_co_2",
				"defillama:Get_current_TVL_of_all_chains",
			},
		},
		{
			name:          "Search for protocol TVL",
			tools:         defiLlamaTools,
			searchQuery:   "protocol TVL",
			expectedCount: 3,
			expectedTools: []string{
				"defillama:Get_historical_TVL_of_a_protocol_and_breakdowns_by_token",
				"defillama:Simplified_endpoint_to_get_current_TVL_of_a_protocol",
				"defillama:List_all_protocols_on_defillama_along_with_their_tvl",
			},
		},
		{
			name:          "Search for historical data",
			tools:         defiLlamaTools,
			searchQuery:   "historical",
			expectedCount: 6, // Updated to match actual results - we have 6 tools with "historical"
			expectedTools: []string{
				"defillama:Get_historical_TVL_of_a_protocol_and_breakdowns_by_token",
				"defillama:Get_historical_TVL_excludes_liquid_staking_and_double_co",
				"defillama:Get_historical_TVL_excludes_liquid_staking_and_double_co_2",
				"defillama:Get_historical_prices_of_tokens_by_contract_address",
				"defillama:Get_historical_mcap_sum_of_all_stablecoins",
				"defillama:Get_historical_mcap_sum_of_all_stablecoins_in_a_chain",
			},
		},
		{
			name:          "Search for exact tool name",
			tools:         defiLlamaTools,
			searchQuery:   "List_all_protocols_on_defillama_along_with_their_tvl",
			expectedCount: 1,
			expectedTools: []string{
				"defillama:List_all_protocols_on_defillama_along_with_their_tvl",
			},
		},
		{
			name:          "Search for stablecoins",
			tools:         defiLlamaTools,
			searchQuery:   "stablecoins",
			expectedCount: 4,
			expectedTools: []string{
				"defillama:List_all_stablecoins_along_with_their_circulating_amount",
				"defillama:Get_historical_mcap_sum_of_all_stablecoins",
				"defillama:Get_historical_mcap_sum_of_all_stablecoins_in_a_chain",
				"defillama:Get_current_mcap_sum_of_all_stablecoins_on_each_chain",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create temporary directory for test index
			tmpDir, err := os.MkdirTemp("", "bleve_test_*")
			require.NoError(t, err)
			defer os.RemoveAll(tmpDir)

			// Create logger
			logger := zap.NewNop()

			// Create index
			bleveIndex, err := NewBleveIndex(tmpDir, logger)
			require.NoError(t, err)
			defer bleveIndex.Close()

			// Index tools
			err = bleveIndex.BatchIndex(tt.tools)
			require.NoError(t, err)

			// Verify indexing worked
			docCount, err := bleveIndex.GetDocumentCount()
			require.NoError(t, err)
			assert.Equal(t, uint64(len(tt.tools)), docCount)

			// Search for tools
			results, err := bleveIndex.SearchTools(tt.searchQuery, 20)
			require.NoError(t, err)

			// Verify we found the expected number of results
			if tt.expectedCount > 0 {
				assert.GreaterOrEqual(t, len(results), tt.expectedCount,
					"Should find at least %d results for query '%s', but found %d",
					tt.expectedCount, tt.searchQuery, len(results))
			}

			// Verify specific tools are found
			foundTools := make(map[string]bool)
			for _, result := range results {
				foundTools[result.Tool.Name] = true
				t.Logf("Found tool: %s (score: %.2f)", result.Tool.Name, result.Score)
			}

			for _, expectedTool := range tt.expectedTools {
				assert.True(t, foundTools[expectedTool],
					"Expected tool '%s' not found in search results", expectedTool)
			}
		})
	}
}

func TestBleveIndex_SearchTokenization(t *testing.T) {
	// Test different tokenization scenarios
	tools := []*config.ToolMetadata{
		{
			Name:        "defillama:Get_current_TVL_of_all_chains",
			ServerName:  "defillama",
			Description: "Get current TVL of all chains",
			ParamsJSON:  `{"type":"object","properties":{},"required":[]}`,
			Hash:        "test_hash_1",
		},
		{
			Name:        "defillama:List_all_protocols_on_defillama_along_with_their_tvl",
			ServerName:  "defillama",
			Description: "List all protocols on defillama along with their tvl",
			ParamsJSON:  `{"type":"object","properties":{},"required":[]}`,
			Hash:        "test_hash_2",
		},
	}

	tmpDir, err := os.MkdirTemp("", "bleve_test_*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	logger := zap.NewNop()
	bleveIndex, err := NewBleveIndex(tmpDir, logger)
	require.NoError(t, err)
	defer bleveIndex.Close()

	err = bleveIndex.BatchIndex(tools)
	require.NoError(t, err)

	tests := []struct {
		name        string
		query       string
		shouldFind  []string
		description string
	}{
		{
			name:        "Underscore tokenization",
			query:       "Get_current_TVL",
			shouldFind:  []string{"defillama:Get_current_TVL_of_all_chains"},
			description: "Should handle underscores in tool names",
		},
		{
			name:        "Partial word match",
			query:       "TVL",
			shouldFind:  []string{"defillama:Get_current_TVL_of_all_chains", "defillama:List_all_protocols_on_defillama_along_with_their_tvl"},
			description: "Should find tools containing TVL",
		},
		{
			name:        "Multi-word query",
			query:       "current TVL chains",
			shouldFind:  []string{"defillama:Get_current_TVL_of_all_chains"},
			description: "Should handle multi-word queries",
		},
		{
			name:        "Case insensitive",
			query:       "tvl",
			shouldFind:  []string{"defillama:Get_current_TVL_of_all_chains", "defillama:List_all_protocols_on_defillama_along_with_their_tvl"},
			description: "Should be case insensitive",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			results, err := bleveIndex.SearchTools(tt.query, 20)
			require.NoError(t, err)

			foundTools := make(map[string]bool)
			for _, result := range results {
				foundTools[result.Tool.Name] = true
				t.Logf("Query '%s' found: %s (score: %.2f)", tt.query, result.Tool.Name, result.Score)
			}

			for _, expectedTool := range tt.shouldFind {
				assert.True(t, foundTools[expectedTool],
					"Query '%s' should find tool '%s' - %s", tt.query, expectedTool, tt.description)
			}
		})
	}
}

func TestBleveIndex_SearchUnderscoreSegments(t *testing.T) {
	idx, err := NewBleveIndex(t.TempDir(), zap.NewNop())
	require.NoError(t, err)
	defer idx.Close()

	require.NoError(t, idx.BatchIndex([]*config.ToolMetadata{
		{
			Name:        "work_start_task_attachment_upload",
			ServerName:  "fixture",
			Description: "Create a signed request for a local file.",
			ParamsJSON:  `{"type":"object","properties":{}}`,
			Hash:        "target",
		},
		{
			Name:        "network_upload_attachment",
			ServerName:  "fixture",
			Description: "Create a signed request for a remote file.",
			ParamsJSON:  `{"type":"object","properties":{}}`,
			Hash:        "substring-decoy",
		},
	}))

	t.Run("matches non-contiguous segments in any order", func(t *testing.T) {
		for _, query := range []string{
			"work_upload_attachment",
			"attachment_work_upload",
			"work_start_task_attachment_upload",
		} {
			results, err := idx.SearchTools(query, 10)
			require.NoError(t, err)
			require.NotEmpty(t, results, query)
			assert.Equal(t, "fixture:work_start_task_attachment_upload", results[0].Tool.Name, query)
		}
	})

	t.Run("requires segment boundaries and every query segment", func(t *testing.T) {
		for _, query := range []string{"network_work_upload_attachment", "work_missing_attachment"} {
			results, err := idx.SearchTools(query, 10)
			require.NoError(t, err)
			assert.Empty(t, results, query)
		}
	})

	t.Run("preserves a legacy prefix match ahead of an added segment match", func(t *testing.T) {
		prefixIdx, err := NewBleveIndex(t.TempDir(), zap.NewNop())
		require.NoError(t, err)
		defer prefixIdx.Close()

		require.NoError(t, prefixIdx.BatchIndex([]*config.ToolMetadata{
			{
				Name:        "work_upload_attachment_preview",
				ServerName:  "fixture",
				Description: "Preview an attachment upload for a Work task.",
				Hash:        "legacy-prefix",
			},
			{
				Name:        "work_start_task_attachment_upload",
				ServerName:  "fixture",
				Description: "Create a signed request for a local file.",
				Hash:        "segment-match",
			},
		}))

		results, err := prefixIdx.SearchTools("work_upload_attachment", 10)
		require.NoError(t, err)
		require.Len(t, results, 2)
		assert.Equal(t, "fixture:work_upload_attachment_preview", results[0].Tool.Name)
		assert.Equal(t, "fixture:work_start_task_attachment_upload", results[1].Tool.Name)
	})
}

func TestFieldsContainExactToolName(t *testing.T) {
	tests := []struct {
		name   string
		fields map[string]interface{}
		query  string
		want   bool
	}{
		{
			name:   "tool name",
			fields: map[string]interface{}{"tool_name": "work_upload_attachment", "full_tool_name": "fixture:work_upload_attachment"},
			query:  "work_upload_attachment",
			want:   true,
		},
		{
			name:   "full tool name",
			fields: map[string]interface{}{"tool_name": "work_upload_attachment", "full_tool_name": "fixture:work_upload_attachment"},
			query:  "fixture:work_upload_attachment",
			want:   true,
		},
		{
			name:   "no exact name",
			fields: map[string]interface{}{"tool_name": "work_start_task_attachment_upload", "full_tool_name": "fixture:work_start_task_attachment_upload"},
			query:  "work_upload_attachment",
			want:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, fieldsContainExactToolName(tt.fields, tt.query))
		})
	}
}

func TestBleveIndex_FieldMapping(t *testing.T) {
	// Test that all fields are properly indexed and searchable
	tool := &config.ToolMetadata{
		Name:        "defillama:Test_Tool_Name",
		ServerName:  "defillama",
		Description: "This is a test description with keywords like TVL and protocols",
		ParamsJSON:  `{"type":"object","properties":{"chain":{"type":"string","description":"chain slug"}}}`,
		Hash:        "test_hash",
	}

	tmpDir, err := os.MkdirTemp("", "bleve_test_*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	logger := zap.NewNop()
	bleveIndex, err := NewBleveIndex(tmpDir, logger)
	require.NoError(t, err)
	defer bleveIndex.Close()

	err = bleveIndex.IndexTool(tool)
	require.NoError(t, err)

	tests := []struct {
		name        string
		query       string
		shouldFind  bool
		description string
	}{
		{
			name:        "Search by tool name",
			query:       "Test_Tool_Name",
			shouldFind:  true,
			description: "Should find tool by exact name",
		},
		{
			name:        "Search by server name",
			query:       "defillama",
			shouldFind:  true,
			description: "Should find tool by server name",
		},
		{
			name:        "Search by description",
			query:       "TVL protocols",
			shouldFind:  true,
			description: "Should find tool by description content",
		},
		{
			name:        "Search by params content",
			query:       "chain slug",
			shouldFind:  true,
			description: "Should find tool by parameters description",
		},
		{
			name:        "Search by partial name",
			query:       "Test_Tool",
			shouldFind:  true,
			description: "Should find tool by partial name match",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			results, err := bleveIndex.SearchTools(tt.query, 10)
			require.NoError(t, err)

			found := len(results) > 0
			if tt.shouldFind {
				assert.True(t, found, "Query '%s' should find the tool - %s", tt.query, tt.description)
				if found {
					t.Logf("Query '%s' found: %s (score: %.2f)", tt.query, results[0].Tool.Name, results[0].Score)
				}
			} else {
				assert.False(t, found, "Query '%s' should not find the tool - %s", tt.query, tt.description)
			}
		})
	}
}

func TestBleveIndex_EmptyAndErrorCases(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "bleve_test_*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	logger := zap.NewNop()
	bleveIndex, err := NewBleveIndex(tmpDir, logger)
	require.NoError(t, err)
	defer bleveIndex.Close()

	// Test empty query
	results, err := bleveIndex.SearchTools("", 10)
	assert.Error(t, err)
	assert.Nil(t, results)

	// Test search on empty index
	results, err = bleveIndex.SearchTools("test", 10)
	require.NoError(t, err)
	assert.Empty(t, results)

	// Test document count on empty index
	count, err := bleveIndex.GetDocumentCount()
	require.NoError(t, err)
	assert.Equal(t, uint64(0), count)
}

func TestBleveIndex_GetAllIndexedServerNames(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "bleve_test_*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	logger := zap.NewNop()
	bleveIndex, err := NewBleveIndex(tmpDir, logger)
	require.NoError(t, err)
	defer bleveIndex.Close()

	// Test on empty index
	names, err := bleveIndex.GetAllIndexedServerNames()
	require.NoError(t, err)
	assert.Empty(t, names, "Empty index should return no server names")

	// Add tools from multiple servers
	tools := []*config.ToolMetadata{
		{Name: "server1:tool_a", ServerName: "server1", Description: "Tool A", Hash: "hash_a"},
		{Name: "server1:tool_b", ServerName: "server1", Description: "Tool B", Hash: "hash_b"},
		{Name: "server2:tool_x", ServerName: "server2", Description: "Tool X", Hash: "hash_x"},
		{Name: "server3:tool_y", ServerName: "server3", Description: "Tool Y", Hash: "hash_y"},
	}

	err = bleveIndex.BatchIndex(tools)
	require.NoError(t, err)

	// Verify all servers are returned
	names, err = bleveIndex.GetAllIndexedServerNames()
	require.NoError(t, err)
	assert.Len(t, names, 3, "Should find 3 unique server names")
	assert.Contains(t, names, "server1")
	assert.Contains(t, names, "server2")
	assert.Contains(t, names, "server3")
}

func TestBleveIndex_GetAllIndexedServerNames_AfterDeletion(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "bleve_test_*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	logger := zap.NewNop()
	bleveIndex, err := NewBleveIndex(tmpDir, logger)
	require.NoError(t, err)
	defer bleveIndex.Close()

	// Add tools from multiple servers
	tools := []*config.ToolMetadata{
		{Name: "server1:tool_a", ServerName: "server1", Description: "Tool A", Hash: "hash_a"},
		{Name: "server2:tool_x", ServerName: "server2", Description: "Tool X", Hash: "hash_x"},
	}

	err = bleveIndex.BatchIndex(tools)
	require.NoError(t, err)

	// Verify both servers are present
	names, err := bleveIndex.GetAllIndexedServerNames()
	require.NoError(t, err)
	assert.Len(t, names, 2)

	// Delete server1's tools
	err = bleveIndex.DeleteServerTools("server1")
	require.NoError(t, err)

	// Verify only server2 remains
	names, err = bleveIndex.GetAllIndexedServerNames()
	require.NoError(t, err)
	assert.Len(t, names, 1)
	assert.Contains(t, names, "server2")
	assert.NotContains(t, names, "server1", "server1 should be removed after deletion")
}

// Helper function to create test DeFiLlama tools based on user's data
func createTestDeFiLlamaTools() []*config.ToolMetadata {
	tools := []*config.ToolMetadata{
		{
			Name:        "defillama:List_all_protocols_on_defillama_along_with_their_tvl",
			ServerName:  "defillama",
			Description: "List all protocols on defillama along with their tvl",
			ParamsJSON:  `{"type":"object","properties":{},"required":[]}`,
			Hash:        "hash1",
			Created:     time.Now(),
			Updated:     time.Now(),
		},
		{
			Name:        "defillama:Get_historical_TVL_of_a_protocol_and_breakdowns_by_token",
			ServerName:  "defillama",
			Description: "Get historical TVL of a protocol and breakdowns by token and chain",
			ParamsJSON:  `{"type":"object","properties":{"protocol":{"type":"string","description":"protocol slug"}},"required":["protocol"]}`,
			Hash:        "hash2",
			Created:     time.Now(),
			Updated:     time.Now(),
		},
		{
			Name:        "defillama:Get_historical_TVL_excludes_liquid_staking_and_double_co",
			ServerName:  "defillama",
			Description: "Get historical TVL (excludes liquid staking and double counted tvl) of DeFi on all chains",
			ParamsJSON:  `{"type":"object","properties":{},"required":[]}`,
			Hash:        "hash3",
			Created:     time.Now(),
			Updated:     time.Now(),
		},
		{
			Name:        "defillama:Get_historical_TVL_excludes_liquid_staking_and_double_co_2",
			ServerName:  "defillama",
			Description: "Get historical TVL (excludes liquid staking and double counted tvl) of a chain",
			ParamsJSON:  `{"type":"object","properties":{"chain":{"type":"string","description":"chain slug"}},"required":["chain"]}`,
			Hash:        "hash4",
			Created:     time.Now(),
			Updated:     time.Now(),
		},
		{
			Name:        "defillama:Simplified_endpoint_to_get_current_TVL_of_a_protocol",
			ServerName:  "defillama",
			Description: "Simplified endpoint that only returns a number, the current TVL of a protocol",
			ParamsJSON:  `{"type":"object","properties":{"protocol":{"type":"string","description":"protocol slug"}},"required":["protocol"]}`,
			Hash:        "hash5",
			Created:     time.Now(),
			Updated:     time.Now(),
		},
		{
			Name:        "defillama:Get_current_TVL_of_all_chains",
			ServerName:  "defillama",
			Description: "Get current TVL of all chains",
			ParamsJSON:  `{"type":"object","properties":{},"required":[]}`,
			Hash:        "hash6",
			Created:     time.Now(),
			Updated:     time.Now(),
		},
		{
			Name:        "defillama:Get_current_prices_of_tokens_by_contract_address",
			ServerName:  "defillama",
			Description: "Get current prices of tokens by contract address. Supports pricing of exotic tokens through multiple methods including bridged tokens, LP tokens, and custom adapters.",
			ParamsJSON:  `{"type":"object","properties":{"coins":{"type":"string","description":"set of comma-separated tokens"}},"required":["coins"]}`,
			Hash:        "hash7",
			Created:     time.Now(),
			Updated:     time.Now(),
		},
		{
			Name:        "defillama:Get_historical_prices_of_tokens_by_contract_address",
			ServerName:  "defillama",
			Description: "Get historical prices of tokens by contract address at specific timestamp",
			ParamsJSON:  `{"type":"object","properties":{"coins":{"type":"string"},"timestamp":{"type":"number"}},"required":["coins","timestamp"]}`,
			Hash:        "hash8",
			Created:     time.Now(),
			Updated:     time.Now(),
		},
		{
			Name:        "defillama:List_all_stablecoins_along_with_their_circulating_amount",
			ServerName:  "defillama",
			Description: "List all stablecoins along with their circulating amounts",
			ParamsJSON:  `{"type":"object","properties":{"includePrices":{"type":"boolean"}},"required":[]}`,
			Hash:        "hash9",
			Created:     time.Now(),
			Updated:     time.Now(),
		},
		{
			Name:        "defillama:Get_historical_mcap_sum_of_all_stablecoins",
			ServerName:  "defillama",
			Description: "Get historical mcap sum of all stablecoins",
			ParamsJSON:  `{"type":"object","properties":{"stablecoin":{"type":"integer"}},"required":[]}`,
			Hash:        "hash10",
			Created:     time.Now(),
			Updated:     time.Now(),
		},
		{
			Name:        "defillama:Get_historical_mcap_sum_of_all_stablecoins_in_a_chain",
			ServerName:  "defillama",
			Description: "Get historical mcap sum of all stablecoins in a chain",
			ParamsJSON:  `{"type":"object","properties":{"chain":{"type":"string"},"stablecoin":{"type":"integer"}},"required":["chain"]}`,
			Hash:        "hash11",
			Created:     time.Now(),
			Updated:     time.Now(),
		},
		{
			Name:        "defillama:Get_current_mcap_sum_of_all_stablecoins_on_each_chain",
			ServerName:  "defillama",
			Description: "Get current mcap sum of all stablecoins on each chain",
			ParamsJSON:  `{"type":"object","properties":{},"required":[]}`,
			Hash:        "hash12",
			Created:     time.Now(),
			Updated:     time.Now(),
		},
	}

	return tools
}

// TestBleveIndex_GetToolsByServer_BeyondPageCap verifies that GetToolsByServer
// returns every tool of a server even when the server exposes more tools than a
// single search page can hold. Regression for MCP-3319: the prior single-search
// implementation hard-capped at 10000 hits, silently dropping the overflow.
func TestBleveIndex_GetToolsByServer_BeyondPageCap(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "bleve_test_*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	logger := zap.NewNop()
	bleveIndex, err := NewBleveIndex(tmpDir, logger)
	require.NoError(t, err)
	defer bleveIndex.Close()

	// Shrink the page size so the test can exercise the pagination loop with a
	// small, fast corpus instead of indexing >10k docs.
	bleveIndex.searchPageSize = 3

	// Index 7 tools for one server (spans 3 pages: 3 + 3 + 1) plus an unrelated
	// server to confirm the term filter is preserved across pages.
	const total = 7
	tools := make([]*config.ToolMetadata, 0, total+1)
	for i := 0; i < total; i++ {
		tools = append(tools, &config.ToolMetadata{
			Name:        fmt.Sprintf("paged:tool_%02d", i),
			ServerName:  "paged",
			Description: fmt.Sprintf("Paged tool %d", i),
			Hash:        fmt.Sprintf("hash_%02d", i),
		})
	}
	tools = append(tools, &config.ToolMetadata{
		Name:        "other:tool_x",
		ServerName:  "other",
		Description: "Other tool",
		Hash:        "hash_other",
	})

	require.NoError(t, bleveIndex.BatchIndex(tools))

	got, err := bleveIndex.GetToolsByServer("paged")
	require.NoError(t, err)
	assert.Len(t, got, total, "all tools across every page must be returned")

	names := make(map[string]bool, len(got))
	for _, tm := range got {
		assert.Equal(t, "paged", tm.ServerName)
		names[tm.Name] = true
	}
	for i := 0; i < total; i++ {
		assert.True(t, names[fmt.Sprintf("paged:tool_%02d", i)],
			"tool_%02d missing from paginated result", i)
	}
}

// TestBleveIndex_DeleteAll_BeyondPageCap verifies that DeleteAll clears every
// document even when the index holds more docs than a single search page.
// Regression for MCP-3319: the prior single-search implementation deleted only
// the first 100000 docs, leaving stale docs beyond the cap.
func TestBleveIndex_DeleteAll_BeyondPageCap(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "bleve_test_*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	logger := zap.NewNop()
	bleveIndex, err := NewBleveIndex(tmpDir, logger)
	require.NoError(t, err)
	defer bleveIndex.Close()

	bleveIndex.searchPageSize = 3

	// Index 10 docs (spans multiple pages of size 3).
	const total = 10
	tools := make([]*config.ToolMetadata, 0, total)
	for i := 0; i < total; i++ {
		tools = append(tools, &config.ToolMetadata{
			Name:        fmt.Sprintf("srv:tool_%02d", i),
			ServerName:  "srv",
			Description: fmt.Sprintf("Tool %d", i),
			Hash:        fmt.Sprintf("h_%02d", i),
		})
	}
	require.NoError(t, bleveIndex.BatchIndex(tools))

	count, err := bleveIndex.GetDocumentCount()
	require.NoError(t, err)
	require.Equal(t, uint64(total), count)

	require.NoError(t, bleveIndex.DeleteAll())

	count, err = bleveIndex.GetDocumentCount()
	require.NoError(t, err)
	assert.Equal(t, uint64(0), count, "DeleteAll must remove every document across all pages")
}

func TestBleveIndex_DeleteServerTools_BeyondPageCap(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "bleve_test_*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	bleveIndex, err := NewBleveIndex(tmpDir, zap.NewNop())
	require.NoError(t, err)
	defer bleveIndex.Close()

	bleveIndex.searchPageSize = 100

	const total = 1001
	tools := make([]*config.ToolMetadata, 0, total+1)
	for i := 0; i < total; i++ {
		tools = append(tools, &config.ToolMetadata{
			Name:       fmt.Sprintf("large:tool_%04d", i),
			ServerName: "large",
			Hash:       fmt.Sprintf("large_%04d", i),
		})
	}
	tools = append(tools, &config.ToolMetadata{
		Name: "other:tool", ServerName: "other", Hash: "other",
	})
	require.NoError(t, bleveIndex.BatchIndex(tools))

	require.NoError(t, bleveIndex.DeleteServerTools("large"))

	got, err := bleveIndex.GetToolsByServer("large")
	require.NoError(t, err)
	assert.Empty(t, got, "every page of the removed server's tools must be purged")
	other, err := bleveIndex.GetToolsByServer("other")
	require.NoError(t, err)
	assert.Len(t, other, 1, "purging one server must preserve unrelated tools")
}

func TestBleveIndex_DeleteServerTools_PropagatesSearchAndBatchErrors(t *testing.T) {
	searchErr := errors.New("search failed")
	batchErr := errors.New("batch failed")

	tests := []struct {
		name        string
		searchErr   error
		batchErr    error
		wantErr     error
		wantMessage string
	}{
		{
			name:        "search error",
			searchErr:   searchErr,
			wantErr:     searchErr,
			wantMessage: "failed to search for server tools",
		},
		{
			name:        "batch error",
			batchErr:    batchErr,
			wantErr:     batchErr,
			wantMessage: "failed to delete server tools",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base, err := NewBleveIndex(t.TempDir(), zap.NewNop())
			require.NoError(t, err)
			defer base.Close()

			index := &BleveIndex{
				index:          purgeFailureIndex{bleveIndexBase: base.index, searchErr: tt.searchErr, batchErr: tt.batchErr},
				logger:         zap.NewNop(),
				searchPageSize: 10,
			}

			err = index.DeleteServerTools("server")
			require.ErrorIs(t, err, tt.wantErr)
			assert.Contains(t, err.Error(), tt.wantMessage)
		})
	}
}

func TestBleveIndex_DeleteServerToolsPage_PaginatesCleanly(t *testing.T) {
	bleveIndex, err := NewBleveIndex(t.TempDir(), zap.NewNop())
	require.NoError(t, err)
	defer bleveIndex.Close()

	bleveIndex.searchPageSize = 3
	tools := []*config.ToolMetadata{
		{Name: "srv:t1", ServerName: "srv", Hash: "h1"},
		{Name: "srv:t2", ServerName: "srv", Hash: "h2"},
		{Name: "srv:t3", ServerName: "srv", Hash: "h3"},
		{Name: "srv:t4", ServerName: "srv", Hash: "h4"},
		{Name: "srv:t5", ServerName: "srv", Hash: "h5"},
		{Name: "keep:t1", ServerName: "keep", Hash: "k1"},
	}
	require.NoError(t, bleveIndex.BatchIndex(tools))

	deleted, more, err := bleveIndex.DeleteServerToolsPage("srv")
	require.NoError(t, err)
	assert.Equal(t, 3, deleted)
	assert.True(t, more, "first page leaves remaining tools")

	deleted, more, err = bleveIndex.DeleteServerToolsPage("srv")
	require.NoError(t, err)
	assert.Equal(t, 2, deleted)
	assert.False(t, more, "final page clears all remaining tools")

	got, err := bleveIndex.GetToolsByServer("srv")
	require.NoError(t, err)
	assert.Empty(t, got)
	kept, err := bleveIndex.GetToolsByServer("keep")
	require.NoError(t, err)
	assert.Len(t, kept, 1)
}

func TestManager_DeleteServerTools_PurgesOpenProfileOnPartialSharedFailure(t *testing.T) {
	mgr, err := NewManager(t.TempDir(), zap.NewNop())
	require.NoError(t, err)
	defer mgr.Close()

	require.NoError(t, mgr.BatchIndexTools([]*config.ToolMetadata{
		{Name: "doomed:a", ServerName: "doomed", Hash: "d1"},
		{Name: "kept:b", ServerName: "kept", Hash: "k1"},
	}))
	require.NoError(t, mgr.RebuildProfileFromShared("alpha", []string{"doomed", "kept"}))

	pm, err := mgr.ForProfile("alpha")
	require.NoError(t, err)
	before, err := pm.GetToolsByServer("doomed")
	require.NoError(t, err)
	require.Len(t, before, 1, "precondition: profile holds doomed server tools")

	// Inject a batch failure on the shared index so the shared purge fails
	// while the open profile sub-Manager remains healthy.
	batchErr := errors.New("shared batch failed")
	origIdx := mgr.bleveIndex.index
	mgr.bleveIndex.index = purgeFailureIndex{bleveIndexBase: origIdx, batchErr: batchErr}
	t.Cleanup(func() { mgr.bleveIndex.index = origIdx })

	err = mgr.DeleteServerTools("doomed")
	require.ErrorIs(t, err, batchErr)

	// Open profile index must not retain stale documents for "doomed".
	after, err := pm.GetToolsByServer("doomed")
	require.NoError(t, err)
	assert.Empty(t, after, "profile index must be purged even when shared index delete fails")
	kept, err := pm.GetToolsByServer("kept")
	require.NoError(t, err)
	assert.Len(t, kept, 1, "unrelated server tools in profile index must be preserved")
}

// TestBleveIndex_CanonicalToolName verifies that both index read seams return a
// canonical "server:tool" identity even when discovery stored a BARE tool name
// (the real live path: ToolMetadata{ServerName:"github", Name:"create_issue"}),
// and that an already-prefixed stored name is not double-prefixed (#871).
func TestBleveIndex_CanonicalToolName(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "bleve_canon_*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	logger := zap.NewNop()
	bleveIndex, err := NewBleveIndex(tmpDir, logger)
	require.NoError(t, err)
	defer bleveIndex.Close()

	tools := []*config.ToolMetadata{
		// Bare name — how discovery actually stores tools.
		{Name: "create_issue", ServerName: "github", Description: "Create a GitHub issue", Hash: "h_bare"},
		// Already prefixed — legacy index data / test fixtures.
		{Name: "acme:list_widgets", ServerName: "acme", Description: "List widgets", Hash: "h_pref"},
	}
	require.NoError(t, bleveIndex.BatchIndex(tools))

	t.Run("SearchTools returns canonical name for bare-stored tool", func(t *testing.T) {
		results, err := bleveIndex.SearchTools("create_issue", 10)
		require.NoError(t, err)
		require.NotEmpty(t, results)
		assert.Equal(t, "github:create_issue", results[0].Tool.Name)
		assert.Equal(t, "github", results[0].Tool.ServerName)
	})

	t.Run("SearchTools does not double-prefix an already-prefixed tool", func(t *testing.T) {
		results, err := bleveIndex.SearchTools("list_widgets", 10)
		require.NoError(t, err)
		require.NotEmpty(t, results)
		assert.Equal(t, "acme:list_widgets", results[0].Tool.Name)
	})

	t.Run("GetToolsByServer returns canonical name for bare-stored tool", func(t *testing.T) {
		tools, err := bleveIndex.GetToolsByServer("github")
		require.NoError(t, err)
		require.Len(t, tools, 1)
		assert.Equal(t, "github:create_issue", tools[0].Name)
	})

	t.Run("GetToolsByServer does not double-prefix an already-prefixed tool", func(t *testing.T) {
		tools, err := bleveIndex.GetToolsByServer("acme")
		require.NoError(t, err)
		require.Len(t, tools, 1)
		assert.Equal(t, "acme:list_widgets", tools[0].Name)
	})
}

func TestBleveIndex_SearchBareSegment(t *testing.T) {
	idx, err := NewBleveIndex(t.TempDir(), zap.NewNop())
	require.NoError(t, err)
	defer idx.Close()

	require.NoError(t, idx.BatchIndex([]*config.ToolMetadata{
		{Name: "create_issue", ServerName: "github", Description: "Open a ticket.", Hash: "a"},
		{Name: "issue_list", ServerName: "github", Description: "Enumerate things.", Hash: "b"},
		{Name: "get_issue_comments", ServerName: "github", Description: "Fetch notes.", Hash: "c"},
		{Name: "go", ServerName: "github", Description: "Short.", Hash: "d"},
		{Name: "tool_ab", ServerName: "github", Description: "Short segment.", Hash: "e"},
	}))

	t.Run("bare token matches trailing and interior segments", func(t *testing.T) {
		results, err := idx.SearchTools("issue", 10)
		require.NoError(t, err)
		var names []string
		for _, r := range results {
			names = append(names, r.Tool.Name)
		}
		assert.Contains(t, names, "github:create_issue")
		assert.Contains(t, names, "github:get_issue_comments")
		// prefix match outranks segment-only matches
		require.NotEmpty(t, names)
		assert.Equal(t, "github:issue_list", names[0])
	})

	t.Run("two-character token does not add the clause", func(t *testing.T) {
		assert.Nil(t, bareSegmentQuery("ab"))
		results, err := idx.SearchTools("ab", 10)
		require.NoError(t, err)
		assert.Empty(t, results)
	})

	t.Run("non-token shapes add no clause", func(t *testing.T) {
		assert.Nil(t, bareSegmentQuery("create_issue"))
		assert.Nil(t, bareSegmentQuery("is*ue"))
		assert.Nil(t, bareSegmentQuery("a b c"))
	})
}

func TestManager_ForProfileAfterCloseReturnsError(t *testing.T) {
	mgr, err := NewManager(t.TempDir(), zap.NewNop())
	require.NoError(t, err)

	require.NoError(t, mgr.Close())

	pm, err := mgr.ForProfile("alpha")
	assert.ErrorIs(t, err, ErrManagerClosed)
	assert.Nil(t, pm)
}

func TestBleveIndex_GetAllIndexedServerNames_CachesUntilMutation(t *testing.T) {
	idx, err := NewBleveIndex(t.TempDir(), zap.NewNop())
	require.NoError(t, err)
	closed := false
	defer func() {
		if !closed {
			_ = idx.Close()
		}
	}()

	require.NoError(t, idx.IndexTool(&config.ToolMetadata{
		Name:        "alpha:t1",
		ServerName:  "alpha",
		Description: "tool 1",
	}))

	names, err := idx.GetAllIndexedServerNames()
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"alpha"}, names)
	assert.Equal(t, int64(1), idx.facetScanCount.Load(), "first call runs a facet scan")

	// Repeated calls with no index mutations must hit the cache.
	names, err = idx.GetAllIndexedServerNames()
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"alpha"}, names)
	assert.Equal(t, int64(1), idx.facetScanCount.Load(), "unchanged index must reuse cached server names")

	// Mutating the returned slice must not corrupt the cached slice.
	names[0] = "mutated"
	names2, err := idx.GetAllIndexedServerNames()
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"alpha"}, names2)
	assert.Equal(t, int64(1), idx.facetScanCount.Load())

	// BatchIndex invalidates the cache.
	require.NoError(t, idx.BatchIndex([]*config.ToolMetadata{
		{Name: "t1", ServerName: "beta", Description: "tool b1"},
	}))
	names, err = idx.GetAllIndexedServerNames()
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"alpha", "beta"}, names)
	assert.Equal(t, int64(2), idx.facetScanCount.Load())

	// DeleteServerToolsPage invalidates the cache.
	deleted, more, err := idx.DeleteServerToolsPage("alpha")
	require.NoError(t, err)
	assert.Equal(t, 1, deleted)
	assert.False(t, more)
	names, err = idx.GetAllIndexedServerNames()
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"beta"}, names)
	assert.Equal(t, int64(3), idx.facetScanCount.Load())

	// DeleteTool invalidates the cache.
	require.NoError(t, idx.DeleteTool("beta", "t1"))
	names, err = idx.GetAllIndexedServerNames()
	require.NoError(t, err)
	assert.Empty(t, names)
	assert.Equal(t, int64(4), idx.facetScanCount.Load())

	// Close invalidates the cache so a retained handle reports a closed index
	// instead of serving cached names.
	require.NoError(t, idx.Close())
	closed = true
	_, err = idx.GetAllIndexedServerNames()
	assert.Error(t, err, "GetAllIndexedServerNames after Close must not serve stale cached results")
}

func TestManager_RebuildProfileFromSharedFiltered_PurgesServerUnadmittedMidRebuild(t *testing.T) {
	mgr, err := NewManager(t.TempDir(), zap.NewNop())
	require.NoError(t, err)
	defer func() { _ = mgr.Close() }()

	require.NoError(t, mgr.BatchIndexTools([]*config.ToolMetadata{
		{Name: "kept:t1", ServerName: "kept", Description: "kept tool"},
		{Name: "raced:t1", ServerName: "raced", Description: "quarantined mid-rebuild"},
	}))

	// Simulate "raced" losing ownership (e.g. a quarantine commit whose shared
	// purge failed) after the pre-copy check admitted it and before post-write
	// verification runs.
	racedChecks := 0
	admitted, err := mgr.RebuildProfileFromSharedFiltered("alpha", []string{"kept", "raced"}, func(srv string) bool {
		if srv == "raced" {
			racedChecks++
			return racedChecks == 1
		}
		return true
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"kept"}, admitted)
	assert.Equal(t, 2, racedChecks, "predicate must be checked both before copy and after batch write")

	pm, err := mgr.ForProfile("alpha")
	require.NoError(t, err)

	racedTools, err := pm.GetToolsByServer("raced")
	require.NoError(t, err)
	assert.Empty(t, racedTools, "server unadmitted mid-rebuild must be purged from profile index")

	keptTools, err := pm.GetToolsByServer("kept")
	require.NoError(t, err)
	assert.Len(t, keptTools, 1)
}
