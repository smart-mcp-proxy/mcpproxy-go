package truncate

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cache"
)

// read_cache must be able to rebuild every truncated response it hands out a
// key for. These tests drive that contract end to end: build the response,
// truncate it, store it in a real cache, page it back out and join the pages.
//
// All fixtures are synthetic: example.com URLs and generated filler text, no
// real business, URL or personal data.

const (
	rebuildTailMarker = "ANSWER-TAIL-7f3a"
	rebuildLastURL    = "https://example.com/citation-last"
	rebuildLimit      = 20000
)

// suggestedPageSize reads the page size the truncation banner tells the agent
// to ask for, falling back to read_cache's own default of 50.
func suggestedPageSize(t *testing.T, banner string) int {
	t.Helper()
	match := suggestedLimitRE.FindStringSubmatch(banner)
	if match == nil {
		return 50
	}
	size, err := strconv.Atoi(match[1])
	require.NoError(t, err)
	require.Positive(t, size, "the banner must suggest a usable page size")
	return size
}

var suggestedLimitRE = regexp.MustCompile(`offset=0, limit=(\d+)`)

// newRebuildCache opens a real bbolt-backed cache manager in a temp directory,
// the same storage read_cache pages from in production.
func newRebuildCache(t *testing.T) *cache.Manager {
	t.Helper()
	db, err := bbolt.Open(filepath.Join(t.TempDir(), "cache.db"), 0o644, &bbolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	manager, err := cache.NewManager(db, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(manager.Close)
	return manager
}

// joinAllPages pages every record out of the cache under key, requiring that
// each one is a string, and returns them in order.
func joinAllPages(t *testing.T, manager *cache.Manager, key string, pageSize int) []string {
	t.Helper()

	var (
		joined []string
		offset int
	)
	for {
		page, err := manager.GetRecords(key, offset, pageSize)
		require.NoError(t, err)
		require.NotNil(t, page)
		require.NotEmpty(t, page.Records, "a page before the end of the record set must make progress")
		for i, record := range page.Records {
			text, ok := record.(string)
			require.True(t, ok, "page offset=%d record %d is a %T, not a text chunk: whatever read_cache returns must be joinable", offset, i, record)
			joined = append(joined, text)
		}
		offset += len(page.Records)
		if offset >= page.Meta.TotalRecords {
			break
		}
	}
	return joined
}

// assertRebuilds is the whole read_cache contract in one place: the stored
// entry is in text-chunk mode, every page is a string, and joining the pages in
// order reproduces the original response byte for byte. markers name the
// content that must survive the round trip besides the shared tail marker.
func assertRebuilds(t *testing.T, content string, result *TruncationResult, markers ...string) {
	t.Helper()

	require.True(t, result.CacheAvailable, "an oversize response must be retrievable through read_cache")
	require.Equal(t, "(text)", result.RecordPath, "the response must be paged as text chunks when no record list can rebuild it")

	manager := newRebuildCache(t)
	require.NoError(t, manager.Store(result.CacheKey, "synthetic:tool", nil, content, result.RecordPath, result.TotalRecords))

	records := joinAllPages(t, manager, result.CacheKey, suggestedPageSize(t, result.TruncatedContent))
	joined := strings.Join(records, "")

	assert.Equal(t, content, joined, "the pages must join back to the exact original response")
	assert.Equal(t, result.TotalRecords, len(records), "the banner's chunk count must match the pages read_cache serves")
	assert.Contains(t, joined, rebuildTailMarker, "the end of the answer must survive the round trip")
	for _, marker := range markers {
		assert.Contains(t, joined, marker, "content past the cut must survive the round trip")
	}

	var want, got interface{}
	require.NoError(t, json.Unmarshal([]byte(content), &want), "premise: the fixture is valid JSON")
	require.NoError(t, json.Unmarshal([]byte(joined), &got), "the rebuilt text must still be valid JSON")
	assert.Equal(t, want, got, "the rebuilt text must unmarshal to the original value")
}

// dataForSEOShapedResponse mirrors the shape of a DataForSEO live answer: one
// task object holding a five-element path array and one ~20 KB result whose
// long answer text and citations sit several levels deeper.
func dataForSEOShapedResponse() string {
	answer := strings.Repeat("A synthetic answer paragraph about the topic. ", 320)
	answer += rebuildTailMarker

	annotations := make([]map[string]string, 0, 6)
	for i := 0; i < 5; i++ {
		annotations = append(annotations, map[string]string{
			"title": fmt.Sprintf("Example source %d", i),
			"url":   fmt.Sprintf("https://example.com/source-%d", i),
		})
	}
	annotations = append(annotations, map[string]string{
		"title": "Example last source",
		"url":   rebuildLastURL,
	})

	searchResults := make([]map[string]interface{}, 0, 3)
	for i := 0; i < 3; i++ {
		searchResults = append(searchResults, map[string]interface{}{
			"title":   fmt.Sprintf("Example result %d", i),
			"url":     fmt.Sprintf("https://example.com/result-%d", i),
			"snippet": strings.Repeat(fmt.Sprintf("Snippet %d filler text. ", i), 150),
		})
	}

	payload := map[string]interface{}{
		"version":        "0.1.0",
		"status_code":    20000,
		"status_message": "Ok.",
		"time":           "0.42 sec.",
		"cost":           0.002,
		"tasks_count":    1,
		"tasks_error":    0,
		"tasks": []map[string]interface{}{{
			"id":             "12030117-example",
			"status_code":    20000,
			"status_message": "Ok.",
			"time":           "0.42 sec.",
			"cost":           0.002,
			"result_count":   1,
			"path":           []string{"v3", "ai_optimization", "chat_gpt", "llm_responses", "live"},
			"data": map[string]interface{}{
				"api":      "ai_optimization",
				"function": "chat_gpt",
				"se":       "google",
			},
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
				"fan_out_queries": []string{
					"synthetic query one",
					"synthetic query two",
					"synthetic query three",
				},
				"search_results": searchResults,
			}},
		}},
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

// jsonWithoutArraysResponse is a valid JSON answer whose only payload field is
// one long description: there is no record array at all to page.
func jsonWithoutArraysResponse() string {
	payload := map[string]interface{}{
		"id":          "X-1",
		"title":       "Synthetic single object",
		"description": strings.Repeat("Generated filler text for one long description. ", 500) + rebuildTailMarker,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

// oversizeRecordResponse is a record list whose first record alone is larger
// than the response limit, so no single read_cache page can carry it.
func oversizeRecordResponse() string {
	payload := map[string]interface{}{
		"items": []map[string]interface{}{
			{"id": 1, "blob": strings.Repeat("b", 28000) + rebuildTailMarker},
			{"id": 2, "blob": "x"},
			{"id": 3, "blob": "y"},
		},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

// TestReadCacheRebuildsDataForSEOShapedResponse pins the reported defect: the
// inference picks the five-element path array, so read_cache returns five path
// strings and the answer text past the cut is never returned.
func TestReadCacheRebuildsDataForSEOShapedResponse(t *testing.T) {
	content := dataForSEOShapedResponse()
	require.GreaterOrEqual(t, len(content), 24000, "premise: the fixture is a realistic 24-30 KB answer")
	require.LessOrEqual(t, len(content), 30000, "premise: the fixture is a realistic 24-30 KB answer")

	result := NewTruncator(rebuildLimit).Truncate(content, "synthetic:dataforseo", map[string]interface{}{"keyword": "synthetic"})
	assertRebuilds(t, content, result, rebuildLastURL)
}

// TestReadCacheRebuildsJSONWithoutArrays pins the second reported defect: a
// valid JSON answer with no array anywhere gets "cache not available" today, so
// its tail is lost.
func TestReadCacheRebuildsJSONWithoutArrays(t *testing.T) {
	content := jsonWithoutArraysResponse()
	require.Greater(t, len(content), rebuildLimit, "premise: the fixture must exceed the limit")

	result := NewTruncator(rebuildLimit).Truncate(content, "synthetic:single_object", nil)
	assertRebuilds(t, content, result)
}

// TestReadCacheRebuildsRecordLargerThanPage pins the third defect: record paging
// on "items" cannot return record 1, because one record alone overflows a page
// and read_cache refuses to subdivide a single record any further.
func TestReadCacheRebuildsRecordLargerThanPage(t *testing.T) {
	content := oversizeRecordResponse()
	require.Greater(t, len(content), rebuildLimit, "premise: the fixture must exceed the limit")

	result := NewTruncator(rebuildLimit).Truncate(content, "synthetic:oversize_record", nil)
	assertRebuilds(t, content, result)
}
