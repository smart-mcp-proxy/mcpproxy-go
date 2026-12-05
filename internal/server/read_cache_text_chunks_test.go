package server

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/truncate"
)

// The read_cache MCP tool must be able to hand back every byte of a truncated
// response, including a JSON answer whose arrays cannot serve as the record
// list. This drives the production path: forwardContentResult stores the full
// text behind the key the banner advertises, then the read_cache handler pages
// it out again.
//
// The fixture is synthetic: example.com URLs and generated filler text.

const (
	textChunkTailMarker = "ANSWER-TAIL-7f3a"
	textChunkLastURL    = "https://example.com/citation-last"
	textChunkLimit      = 20000
)

// textChunkedUpstreamAnswer mirrors a DataForSEO live answer: one task object
// with a short path array and one ~20 KB result whose long text and citations
// sit deeper than the truncator's array walk prefers.
func textChunkedUpstreamAnswer() string {
	answer := strings.Repeat("A synthetic answer paragraph about the topic. ", 320)
	answer += textChunkTailMarker

	annotations := make([]map[string]string, 0, 6)
	for i := 0; i < 5; i++ {
		annotations = append(annotations, map[string]string{
			"title": fmt.Sprintf("Example source %d", i),
			"url":   fmt.Sprintf("https://example.com/source-%d", i),
		})
	}
	annotations = append(annotations, map[string]string{"title": "Example last source", "url": textChunkLastURL})

	searchResults := make([]map[string]interface{}, 0, 3)
	for i := 0; i < 3; i++ {
		searchResults = append(searchResults, map[string]interface{}{
			"title":   fmt.Sprintf("Example result %d", i),
			"url":     fmt.Sprintf("https://example.com/result-%d", i),
			"snippet": strings.Repeat(fmt.Sprintf("Snippet %d filler text. ", i), 150),
		})
	}

	payload := map[string]interface{}{
		"version":     "0.1.0",
		"status_code": 20000,
		"tasks_count": 1,
		"tasks": []map[string]interface{}{{
			"id":           "12030117-example",
			"status_code":  20000,
			"result_count": 1,
			"path":         []string{"v3", "ai_optimization", "chat_gpt", "llm_responses", "live"},
			"data":         map[string]interface{}{"api": "ai_optimization", "function": "chat_gpt", "se": "google"},
			"result": []map[string]interface{}{{
				"model_name": "example-model",
				"items": []map[string]interface{}{{
					"type": "message",
					"sections": []map[string]interface{}{{
						"type":        "text",
						"text":        answer,
						"annotations": annotations,
					}},
				}},
				"fan_out_queries": []string{"synthetic query one", "synthetic query two", "synthetic query three"},
				"search_results":  searchResults,
			}},
		}},
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

// textChunkPageLimitRE reads the page size out of the truncation banner.
var textChunkPageLimitRE = regexp.MustCompile(`offset=0, limit=(\d+)`)

type readCacheTextPage struct {
	Records []string `json:"records"`
	Meta    struct {
		TotalRecords int    `json:"total_records"`
		Offset       int    `json:"offset"`
		RecordPath   string `json:"record_path"`
	} `json:"meta"`
}

// pageTextChunks asks read_cache for every page of the entry under key. A page
// that was itself re-truncated advertises a child key; the walk follows it so
// the chunks are collected wherever read_cache parked them.
func pageTextChunks(t *testing.T, proxy *MCPProxyServer, ctx context.Context, key string, pageSize int) ([]string, string) {
	t.Helper()

	var (
		chunks     []string
		recordPath string
		offset     int
	)
	for {
		result := readCachePage(t, proxy, ctx, key, offset, pageSize)
		require.False(t, result.IsError, "read_cache must serve every page: %s", resultText(t, result))

		text := resultText(t, result)
		var page readCacheTextPage
		if err := json.Unmarshal([]byte(text), &page); err != nil {
			match := cacheKeyRE.FindStringSubmatch(text)
			require.Len(t, match, 2, "a page that is not a records object must advertise the child key it was re-cached under: %s", text)
			key = match[1]
			offset = 0
			continue
		}

		require.NotEmpty(t, page.Records, "a page before the end of the record set must make progress")
		if recordPath == "" {
			recordPath = page.Meta.RecordPath
		}
		chunks = append(chunks, page.Records...)
		offset += len(page.Records)
		if offset >= page.Meta.TotalRecords {
			return chunks, recordPath
		}
	}
}

// TestReadCacheTool_RebuildsTextChunkedResponse reproduces the reported defect
// through the production path: the answer is truncated, the banner points at a
// key, and joining every page read_cache returns must reproduce the answer.
func TestReadCacheTool_RebuildsTextChunkedResponse(t *testing.T) {
	proxy := createTestMCPProxyServer(t)
	ctx := adminCtx()
	setTruncateLimit(proxy, textChunkLimit)

	content := textChunkedUpstreamAnswer()
	require.GreaterOrEqual(t, len(content), 24000, "premise: the fixture is a realistic 24-30 KB answer")
	require.LessOrEqual(t, len(content), 30000, "premise: the fixture is a realistic 24-30 KB answer")

	upstream := &mcp.CallToolResult{Content: []mcp.Content{mcp.NewTextContent(content)}}
	args := map[string]interface{}{"keyword": "synthetic"}

	forwarded, _, wasTruncated := forwardContentResult(
		upstream,
		truncate.NewTruncator(textChunkLimit),
		proxy.cacheStoreAs(proxy.cacheAuthorization(ctx)),
		zap.NewNop(),
		"synthetic:dataforseo",
		args,
	)
	require.True(t, wasTruncated, "premise: the fixture exceeds the limit")
	require.Len(t, forwarded.Content, 1)

	banner, ok := forwarded.Content[0].(mcp.TextContent)
	require.True(t, ok)

	match := cacheKeyRE.FindStringSubmatch(banner.Text)
	require.Len(t, match, 2, "the truncated response must carry a read_cache key")
	key := match[1]

	pageSize := 50
	if m := textChunkPageLimitRE.FindStringSubmatch(banner.Text); m != nil {
		size, err := strconv.Atoi(m[1])
		require.NoError(t, err)
		pageSize = size
	}

	chunks, recordPath := pageTextChunks(t, proxy, ctx, key, pageSize)
	joined := strings.Join(chunks, "")

	assert.Equal(t, content, joined, "every page read_cache serves must join back to the original response")
	assert.Equal(t, "(text)", recordPath, "the pages must report text-chunk paging")
	assert.Contains(t, joined, textChunkTailMarker, "the end of the answer must survive the round trip")
	assert.Contains(t, joined, textChunkLastURL, "the last citation must survive the round trip")

	var want, got interface{}
	require.NoError(t, json.Unmarshal([]byte(content), &want), "premise: the fixture is valid JSON")
	require.NoError(t, json.Unmarshal([]byte(joined), &got), "the rebuilt text must still be valid JSON")
	assert.Equal(t, want, got, "the rebuilt text must unmarshal to the original value")
}
