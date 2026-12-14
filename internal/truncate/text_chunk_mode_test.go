package truncate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cache"
)

// recordListResponse is a plain, well-behaved record list: every record fits a
// read_cache page and the bytes outside the array are tiny, so record paging
// must stay the answer.
func recordListResponse(records int) string {
	items := make([]string, 0, records)
	for i := 0; i < records; i++ {
		items = append(items, fmt.Sprintf(`{"id":%d,"name":"item-%d","status":"ok"}`, i, i))
	}
	return `{"items":[` + strings.Join(items, ",") + `],"total":` + fmt.Sprint(records) + `}`
}

// rootRecordListResponse is the same list at the top level, so the inferred
// record path is the empty string.
func rootRecordListResponse(records int) string {
	items := make([]string, 0, records)
	for i := 0; i < records; i++ {
		items = append(items, fmt.Sprintf(`{"id":%d,"name":"item-%d","status":"ok"}`, i, i))
	}
	return `[` + strings.Join(items, ",") + `]`
}

// TestTruncate_TextChunkModeForUnrebuildableResponse pins the fallback for the
// reported shape: the answer's arrays are a one-element task list, a five
// element path and a one-element result, so no record list can rebuild it.
func TestTruncate_TextChunkModeForUnrebuildableResponse(t *testing.T) {
	content := dataForSEOShapedResponse()
	tr := NewTruncator(rebuildLimit)

	result := tr.Truncate(content, "synthetic:dataforseo", map[string]interface{}{"keyword": "synthetic"})

	require.True(t, result.CacheAvailable, "an oversize JSON answer must page through read_cache")
	assert.Equal(t, cache.TextChunksRecordPath, result.RecordPath)
	assert.Equal(t, len(cache.TextChunks(content)), result.TotalRecords, "the chunk count must match what read_cache will page")
	assert.NotEmpty(t, result.CacheKey)
	assert.LessOrEqual(t, len(result.TruncatedContent), rebuildLimit, "the banner must respect the limit")

	banner := result.TruncatedContent
	assert.Contains(t, banner, result.CacheKey, "the banner must name the key it minted")
	assert.Contains(t, banner, "text chunks:", "the banner must say the response is chunked text")
	assert.Contains(t, banner, fmt.Sprintf("text chunks: %d", result.TotalRecords))
	assert.Contains(t, banner, fmt.Sprintf("limit=%d", (rebuildLimit-readCachePageOverhead)/(2*cache.TextChunkSize)),
		"the banner must suggest the page size the limit affords")
	assert.Contains(t, banner, cache.TextChunksRecordPath, "the banner must name the record_path it pages")
	assert.Contains(t, banner, "Join the \"records\" strings", "the banner must explain how to rebuild the response")
}

// TestTruncate_TextChunkModeForJSONWithoutArrays pins the second reported shape:
// valid JSON with no array at all still gets a pagination handle.
func TestTruncate_TextChunkModeForJSONWithoutArrays(t *testing.T) {
	content := jsonWithoutArraysResponse()
	result := NewTruncator(rebuildLimit).Truncate(content, "synthetic:single_object", nil)

	require.True(t, result.CacheAvailable, "valid JSON with no array must still be retrievable")
	assert.Equal(t, cache.TextChunksRecordPath, result.RecordPath)
	assert.Equal(t, len(cache.TextChunks(content)), result.TotalRecords)
	assert.Contains(t, result.TruncatedContent, "text chunks:")
}

func TestTruncate_TextChunksPreserveOutOfRangeNumber(t *testing.T) {
	content := `{"description":"` + strings.Repeat("x", rebuildLimit) + `","value":1e400}`
	require.True(t, json.Valid([]byte(content)))

	result := NewTruncator(rebuildLimit).Truncate(content, "synthetic:large_number", nil)
	require.True(t, result.CacheAvailable)
	require.Equal(t, cache.TextChunksRecordPath, result.RecordPath)
	require.NotEmpty(t, result.CacheKey)

	manager := newRebuildCache(t)
	require.NoError(t, manager.Store(result.CacheKey, "synthetic:large_number", nil, content, result.RecordPath, result.TotalRecords))
	chunks := joinAllPages(t, manager, result.CacheKey, suggestedPageSize(t, result.TruncatedContent))
	assert.Equal(t, content, strings.Join(chunks, ""))
}

// TestTruncate_RecordModeStaysForPagedLists is the regression guard: a response
// record paging can rebuild must keep the record banner and the array it names.
func TestTruncate_RecordModeStaysForPagedLists(t *testing.T) {
	tests := []struct {
		name        string
		content     string
		recordPath  string
		totalRecord int
	}{
		{name: "named array", content: recordListResponse(500), recordPath: "items", totalRecord: 500},
		{name: "root array", content: rootRecordListResponse(500), recordPath: "", totalRecord: 500},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Greater(t, len(tt.content), rebuildLimit, "premise: the fixture exceeds the limit")

			result := NewTruncator(rebuildLimit).Truncate(tt.content, "synthetic:list", nil)

			require.True(t, result.CacheAvailable)
			assert.Equal(t, tt.recordPath, result.RecordPath, "record paging must keep the array it always used")
			assert.Equal(t, tt.totalRecord, result.TotalRecords)
			assert.Contains(t, result.TruncatedContent, fmt.Sprintf("records: %d", tt.totalRecord),
				"a rebuildable list keeps the record-mode banner")
			assert.Contains(t, result.TruncatedContent, `offset=0, limit=50`, "the record banner's page size is unchanged")
			assert.NotContains(t, result.TruncatedContent, "text chunks:", "record paging must not switch to text chunks")
		})
	}
}

// TestTruncate_NonJSONStaysSimpleTruncation is the Spec 084 regression guard:
// neither plain text nor invalid JSON may reach the cache path, so the TOON
// budget invariant that SimpleTruncateBudget mirrors keeps holding.
func TestTruncate_NonJSONStaysSimpleTruncation(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{name: "plain text", content: strings.Repeat("plain text response ", 2000)},
		{name: "invalid JSON", content: `{"broken": ` + strings.Repeat("x", 30000)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := NewTruncator(rebuildLimit).Truncate(tt.content, "synthetic:text", nil)

			assert.False(t, result.CacheAvailable, "content that is not JSON keeps plain truncation")
			assert.Empty(t, result.CacheKey)
			assert.Empty(t, result.RecordPath)
			assert.Contains(t, result.TruncatedContent, "cache not available")
			assert.LessOrEqual(t, len(result.TruncatedContent), rebuildLimit)
		})
	}
}

// TestTruncate_TextChunkModeNeedsRoomForOneChunk: below minTextChunkLimit the
// fallback cannot deliver even one chunk, so the response is cut plainly and no
// handle is promised.
func TestTruncate_TextChunkModeNeedsRoomForOneChunk(t *testing.T) {
	content := jsonWithoutArraysResponse()

	for _, limit := range []int{5000, minTextChunkLimit - 1} {
		t.Run(fmt.Sprintf("limit=%d", limit), func(t *testing.T) {
			require.Greater(t, len(content), limit, "premise: the fixture exceeds the limit")

			result := NewTruncator(limit).Truncate(content, "synthetic:single_object", nil)

			assert.False(t, result.CacheAvailable, "a limit that cannot carry one chunk must not advertise a handle")
			assert.Contains(t, result.TruncatedContent, "cache not available")
			assert.LessOrEqual(t, len(result.TruncatedContent), limit)
		})
	}
}

// TestTruncate_ReservedRecordPathFallsBackToTextChunks: a payload whose top
// level key is the reserved "(text)" path cannot be paged as records, because
// read_cache would read the path as text-chunk mode. The inference detects the
// collision and takes text-chunk mode itself.
func TestTruncate_ReservedRecordPathFallsBackToTextChunks(t *testing.T) {
	records := make([]string, 0, 40)
	for i := 0; i < 300; i++ {
		records = append(records, fmt.Sprintf(`{"id":%d,"note":%q}`, i, strings.Repeat("padding ", 80)))
	}
	content := `{"` + cache.TextChunksRecordPath + `":[` + strings.Join(records, ",") + `]}`
	require.Greater(t, len(content), rebuildLimit, "premise: the fixture exceeds the limit")

	result := NewTruncator(rebuildLimit).Truncate(content, "synthetic:reserved", nil)

	require.True(t, result.CacheAvailable)
	assert.Equal(t, cache.TextChunksRecordPath, result.RecordPath)
	assert.Equal(t, len(cache.TextChunks(content)), result.TotalRecords)
	assert.Contains(t, result.TruncatedContent, "text chunks:")
}

// TestTruncate_PinnedPathKeepsRecordMode: a caller that pinned its array keeps
// exactly the behaviour it had before the fallback existed — the pin is a
// contract the banner already advertised.
func TestTruncate_PinnedPathKeepsRecordMode(t *testing.T) {
	content := dataForSEOShapedResponse()

	result := NewTruncator(rebuildLimit).TruncateWithRecordPath(content, "synthetic:dataforseo", nil, "tasks[0].path")

	require.True(t, result.CacheAvailable)
	assert.Equal(t, "tasks[0].path", result.RecordPath, "the pin wins even when inference would fall back")
	assert.Equal(t, 5, result.TotalRecords)
	assert.Contains(t, result.TruncatedContent, "records: 5")
	assert.NotContains(t, result.TruncatedContent, "text chunks:")
}

// TestRecordPagingCanRebuild pins the two conditions directly, so a future
// tweak to the preview budget or the page overhead has to face them.
func TestRecordPagingCanRebuild(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    bool
	}{
		{name: "small records with a small outside part", content: recordListResponse(500), want: true},
		{name: "a record larger than a page", content: oversizeRecordResponse(), want: false},
		{name: "outside part larger than the preview", content: dataForSEOShapedResponse(), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := NewTruncator(rebuildLimit)
			analysis, err := tr.analyzeJSONStructure(tt.content, "")
			require.NoError(t, err)

			assert.Equal(t, tt.want, tr.recordPagingCanRebuild(analysis, "probe-key"))
		})
	}
}

// prettyPrintedRecordListResponse is a perfectly pageable record list stored
// pretty-printed: its raw text is far longer than the compact JSON the
// truncator measures arrays in, so the formatting whitespace must not be
// mistaken for bytes outside the record array.
func prettyPrintedRecordListResponse(t *testing.T) string {
	t.Helper()

	records := make([]map[string]interface{}, 0, 500)
	for i := 0; i < 500; i++ {
		records = append(records, map[string]interface{}{
			"id":   i,
			"name": fmt.Sprintf("item-%d", i),
			"tags": []string{"a", "b"},
			"desc": strings.Repeat("x", 100),
		})
	}
	encoded, err := json.MarshalIndent(map[string]interface{}{"items": records, "total": 500}, "", "  ")
	require.NoError(t, err)
	return string(encoded)
}

// TestTruncate_PrettyPrintedRecordListStaysInRecordMode pins the formatting
// rule: the preview budget is compared in compact JSON form, so a pretty-printed
// record list keeps the record paging it always had.
func TestTruncate_PrettyPrintedRecordListStaysInRecordMode(t *testing.T) {
	content := prettyPrintedRecordListResponse(t)
	require.Greater(t, len(content), rebuildLimit, "premise: the fixture exceeds the limit")
	require.Contains(t, content, "\n", "premise: the fixture is pretty-printed")

	result := NewTruncator(rebuildLimit).Truncate(content, "synthetic:list", nil)

	require.True(t, result.CacheAvailable)
	assert.Equal(t, "items", result.RecordPath, "formatting whitespace must not force a pageable list into text chunks")
	assert.Equal(t, 500, result.TotalRecords)
	assert.Contains(t, result.TruncatedContent, "records: 500")
	assert.NotContains(t, result.TruncatedContent, "text chunks:")
}

// TestTruncate_PrettyPrintedUnrebuildableResponseStaysTextChunks: indentation
// changes nothing about whether a record list can rebuild the payload.
func TestTruncate_PrettyPrintedUnrebuildableResponseStaysTextChunks(t *testing.T) {
	var payload interface{}
	require.NoError(t, json.Unmarshal([]byte(dataForSEOShapedResponse()), &payload))
	indented, err := json.MarshalIndent(payload, "", "  ")
	require.NoError(t, err)
	content := string(indented)
	require.Greater(t, len(content), rebuildLimit, "premise: the fixture exceeds the limit")

	result := NewTruncator(rebuildLimit).Truncate(content, "synthetic:dataforseo", nil)
	assertRebuilds(t, content, result, rebuildLastURL)
}

// TestTruncate_ParsedRecordListSkipsOutsideCheck: an array that lives inside a
// JSON string field is measured in a different space (the unescaped inner JSON)
// from the escaped text that carries it, so the outside-part check cannot judge
// it. Record paging is kept there; the per-record page check still applies.
func TestTruncate_ParsedRecordListSkipsOutsideCheck(t *testing.T) {
	records := make([]string, 0, 300)
	for i := 0; i < 300; i++ {
		records = append(records, fmt.Sprintf(`{"id":%d,"note":"ratings <5 & >2 are \"quoted\" %s"}`, i, strings.Repeat("y", 40)))
	}
	inner := `{"items":[` + strings.Join(records, ",") + `]}`
	encoded, err := json.Marshal(map[string]interface{}{
		"content": []map[string]interface{}{{"type": "text", "text": inner}},
	})
	require.NoError(t, err)
	content := string(encoded)
	require.Greater(t, len(content), rebuildLimit, "premise: the fixture exceeds the limit")

	result := NewTruncator(rebuildLimit).Truncate(content, "synthetic:parsed", nil)

	require.True(t, result.CacheAvailable)
	assert.Equal(t, "content[0].text(parsed).items", result.RecordPath,
		"a record list inside a JSON string keeps record paging")
	assert.Equal(t, 300, result.TotalRecords)
	assert.Contains(t, result.TruncatedContent, "records: 300")
	assert.NotContains(t, result.TruncatedContent, "text chunks:")
}

// TestSuggestedTextChunkPageSize pins the page size the banner suggests,
// including the clamp to read_cache's own limit ceiling.
func TestSuggestedTextChunkPageSize(t *testing.T) {
	tests := []struct {
		name  string
		limit int
		want  int
	}{
		{name: "large limit clamps to read_cache's ceiling", limit: 5_000_000, want: 1000},
		{name: "default limit", limit: rebuildLimit, want: 9},
		{name: "smallest text-chunk limit", limit: minTextChunkLimit, want: 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, NewTruncator(tt.limit).suggestedTextChunkPageSize())
		})
	}
}

// unescapedJSON marshals v the way a JavaScript or Python caller serialises it:
// without Go's HTML escaping, so <, > and & stay one byte each.
func unescapedJSON(t *testing.T, v interface{}) string {
	t.Helper()

	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	require.NoError(t, encoder.Encode(v))
	return strings.TrimRight(buf.String(), "\n")
}

// asciiEscaped rewrites every non-ASCII rune as a \uXXXX escape, the way
// Python's json.dumps(ensure_ascii=True) and PHP's json_encode serialise text.
func asciiEscaped(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 0x80 {
			b.WriteRune(r)
			continue
		}
		fmt.Fprintf(&b, `\u%04x`, r)
	}
	return b.String()
}

// escapedNonASCIIResponse is the reported DataForSEO shape with a non-Latin
// answer serialised with \u escapes. Its raw text is up to three times longer
// than the same payload re-encoded as UTF-8, so a size check measured on a
// re-encode under-counts the bytes outside the record array.
func escapedNonASCIIResponse(t *testing.T, repetitions int, indent bool) string {
	t.Helper()

	answer := strings.Repeat("Синтетический ответ о теме. ", repetitions) + rebuildTailMarker
	payload := map[string]interface{}{
		"status_code": 20000,
		"tasks": []map[string]interface{}{{
			"id":   "t-1",
			"path": []string{"v3", "ai_optimization", "chat_gpt", "llm_responses", "live"},
			"data": map[string]interface{}{"api": "ai_optimization"},
			"result": []map[string]interface{}{{
				"items": []map[string]interface{}{{
					"type": "message",
					"sections": []map[string]interface{}{{
						"type":        "text",
						"text":        answer,
						"annotations": []map[string]string{{"title": "Example last source", "url": rebuildLastURL}},
					}},
				}},
				"search_results": []map[string]interface{}{{"title": "Example result", "url": "https://example.com/result-0"}},
			}},
		}},
	}

	var encoded string
	if indent {
		b, err := json.MarshalIndent(payload, "", "  ")
		require.NoError(t, err)
		encoded = string(b)
	} else {
		encoded = unescapedJSON(t, payload)
	}
	return asciiEscaped(encoded)
}

// TestTruncate_EscapedNonASCIIUnrebuildableResponseStaysTextChunks: with the
// answer serialised as \u escapes, the raw text outside the short path array is
// far larger than its re-encoded size, so the outside part must be measured on
// the raw text or the reported bug survives for this encoding.
func TestTruncate_EscapedNonASCIIUnrebuildableResponseStaysTextChunks(t *testing.T) {
	content := escapedNonASCIIResponse(t, 150, false)
	require.Greater(t, len(content), rebuildLimit, "premise: the fixture exceeds the limit")

	result := NewTruncator(rebuildLimit).Truncate(content, "synthetic:dataforseo", nil)
	assertRebuilds(t, content, result, rebuildLastURL)
}

// TestTruncate_EscapedNonASCIIIndentedResponseStaysTextChunks is the same shape
// written like Python's json.dumps(indent=2): escapes and indentation together.
func TestTruncate_EscapedNonASCIIIndentedResponseStaysTextChunks(t *testing.T) {
	content := escapedNonASCIIResponse(t, 300, true)
	require.Greater(t, len(content), rebuildLimit, "premise: the fixture exceeds the limit")

	result := NewTruncator(rebuildLimit).Truncate(content, "synthetic:dataforseo", nil)
	assertRebuilds(t, content, result, rebuildLastURL)
}

// TestTruncate_HTMLOutsidePartKeepsRecordMode: markup outside a pageable record
// list is one byte per character in the raw text but six bytes per character in
// a Go re-encode, so measuring on the re-encode wrongly rejects the record list.
func TestTruncate_HTMLOutsidePartKeepsRecordMode(t *testing.T) {
	links := make([]map[string]interface{}, 0, 300)
	for i := 0; i < 300; i++ {
		links = append(links, map[string]interface{}{"id": i, "href": fmt.Sprintf("https://example.com/p%d", i)})
	}
	html := strings.Repeat(`<p><a href="https://example.com/a?x=1&y=2">link</a></p>`, 230) + "HTML-TAIL"
	content := unescapedJSON(t, map[string]interface{}{"html": html, "links": links})
	require.Greater(t, len(content), rebuildLimit, "premise: the fixture exceeds the limit")

	result := NewTruncator(rebuildLimit).Truncate(content, "synthetic:html", nil)

	require.True(t, result.CacheAvailable)
	assert.Equal(t, "links", result.RecordPath, "markup outside the array must not push a pageable list into text chunks")
	assert.Equal(t, 300, result.TotalRecords)
	assert.Contains(t, result.TruncatedContent, "records: 300")
	assert.NotContains(t, result.TruncatedContent, "text chunks:")
	assert.Contains(t, result.TruncatedContent, "HTML-TAIL", "the whole outside part must reach the agent in the preview")
}
