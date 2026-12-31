package truncate

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cache"
)

// TruncationResult represents the result of truncating a tool response
type TruncationResult struct {
	TruncatedContent string `json:"truncated_content"`
	CacheKey         string `json:"cache_key,omitempty"`
	RecordPath       string `json:"record_path,omitempty"`
	TotalRecords     int    `json:"total_records,omitempty"`
	TotalSize        int    `json:"total_size"`
	CacheAvailable   bool   `json:"cache_available"`
}

// Truncator handles truncating large tool responses
type Truncator struct {
	limit int
	// protect is a length of the content that a preview, when it is long
	// enough to hold it, is not cut back below.
	protect int
}

// NewTruncator creates a new truncator with the specified character limit
func NewTruncator(limit int) *Truncator {
	return &Truncator{limit: limit}
}

// Protecting returns a copy that does not cut a preview back to a JSON break
// point inside the first n bytes when the preview could hold all of them.
func (t *Truncator) Protecting(n int) *Truncator {
	if t == nil {
		return nil
	}
	return &Truncator{limit: t.limit, protect: n}
}

// Limit returns the character limit this truncator applies. A nil truncator
// applies none (0).
func (t *Truncator) Limit() int {
	if t == nil {
		return 0
	}
	return t.limit
}

// Truncate analyzes and truncates a tool response if it exceeds the limit.
// The record array the resulting cache handle pages is inferred from the
// payload; callers that already know which array their truncation banner
// promises should use TruncateWithRecordPath instead.
func (t *Truncator) Truncate(content, toolName string, args map[string]interface{}) *TruncationResult {
	return t.TruncateWithRecordPath(content, toolName, args, "")
}

// TruncateWithRecordPath truncates like Truncate but pins the pagination
// contract to pinnedPath instead of inferring it. Inference prefers whichever
// array has the most elements, which for a caller-composed payload can be a
// sibling array (retrieve_tools' Spec 049 "disabled" list) or an array nested
// inside a record (an input schema's "required"). read_cache would then page
// records the banner never advertised, and the records it did advertise would
// be unreachable past the cut.
//
// An empty pinnedPath keeps the inferred behaviour, which falls back to
// text-chunk paging (cache.TextChunksRecordPath) when no record list can
// rebuild the response: the arrays it found are not record lists, or one record
// is too large for a read_cache page. A pinnedPath that is not an array in
// content falls back to simple truncation with no cache handle at all, so a
// banner can never advertise a contract that does not hold.
func (t *Truncator) TruncateWithRecordPath(content, toolName string, args map[string]interface{}, pinnedPath string) *TruncationResult {
	result := &TruncationResult{
		TotalSize: len(content),
	}

	// If truncation is disabled (limit 0) or content is within limit, return as-is
	if t.limit == 0 || len(content) <= t.limit {
		result.TruncatedContent = content
		return result
	}

	analysis, err := t.analyzeJSONStructure(content, pinnedPath)

	// A pin is a contract the caller already advertised, so it never switches
	// shape: either it resolves to the array it names, or the response is cut
	// plainly with no handle.
	if pinnedPath != "" {
		if err != nil {
			result.TruncatedContent = t.simpleTruncate(content)
			return result
		}
		return t.truncateWithRecords(content, t.newCacheKey(toolName, args), analysis.best)
	}

	// Content that is not JSON keeps the plain truncation path: Spec 084's TOON
	// budget invariant (SimpleTruncateBudget) is defined against it, and a
	// text-chunk handle would not help a caller holding an encoded non-JSON
	// block anyway.
	if err != nil && !errors.Is(err, errNoRecordArray) {
		result.TruncatedContent = t.simpleTruncate(content)
		return result
	}

	cacheKey := t.newCacheKey(toolName, args)

	if err == nil && analysis.best.Path != cache.TextChunksRecordPath {
		// Below minTextChunkLimit the fallback cannot carry even one chunk, so
		// record paging stays the answer: at small limits it still returns the
		// records that fit where text chunks could return nothing at all.
		if t.limit < minTextChunkLimit || t.recordPagingCanRebuild(analysis, cacheKey) {
			return t.truncateWithRecords(content, cacheKey, analysis.best)
		}
	}

	return t.truncateWithTextChunks(content, cacheKey)
}

// newCacheKey mints a fresh read_cache key. NextUniqueTimestamp guarantees
// same-tick calls (coarse Windows clock) still produce distinct keys per block.
func (t *Truncator) newCacheKey(toolName string, args map[string]interface{}) string {
	return cache.GenerateKey(toolName, args, cache.NextUniqueTimestamp())
}

// truncateWithRecords is the record-mode result: the banner advertises
// best.Path and best.Count, and read_cache pages that array. When the limit
// cannot carry the banner, the answer is bounded plain truncation with no
// handle — a banner that itself violates the ceiling helps nobody.
func (t *Truncator) truncateWithRecords(content, cacheKey string, best ArrayInfo) *TruncationResult {
	result := &TruncationResult{TotalSize: len(content)}

	truncated := t.createTruncatedWithCache(content, cacheKey, best, len(content))
	if len(truncated) > t.limit {
		result.TruncatedContent = t.simpleTruncate(content)
		return result
	}

	result.TruncatedContent = truncated
	result.CacheKey = cacheKey
	result.RecordPath = best.Path
	result.TotalRecords = best.Count
	result.CacheAvailable = true
	return result
}

// truncateWithTextChunks is the fallback result: no record list can rebuild the
// response, so read_cache returns its full text as consecutive chunks the
// reader joins in order. The limit must be able to carry one chunk once JSON
// escaping has grown it (minTextChunkLimit); below that — and when the banner
// plus a preview would overflow — the response is cut plainly and no handle is
// minted, because a key that cannot hold a chunk only promises what it cannot
// deliver.
func (t *Truncator) truncateWithTextChunks(content, cacheKey string) *TruncationResult {
	result := &TruncationResult{TotalSize: len(content)}

	if t.limit < minTextChunkLimit {
		result.TruncatedContent = t.simpleTruncate(content)
		return result
	}

	totalChunks := len(cache.TextChunks(content))
	truncated := t.previewThenBanner(content, t.textChunkBanner(cacheKey, len(content), totalChunks))
	if len(truncated) > t.limit {
		result.TruncatedContent = t.simpleTruncate(content)
		return result
	}

	result.TruncatedContent = truncated
	result.CacheKey = cacheKey
	result.RecordPath = cache.TextChunksRecordPath
	result.TotalRecords = totalChunks
	result.CacheAvailable = true
	return result
}

// readCachePageOverhead is the room a read_cache page needs on top of its
// records for the {"records":[...],"meta":{...}} wrapper.
const readCachePageOverhead = 1024

// minTextChunkLimit is the smallest response limit that can carry one text
// chunk: cache.TextChunkSize raw bytes worst-case escaped at 6 bytes per byte
// (JSON escapes such as \u003c for "<"), plus the page wrapper.
const minTextChunkLimit = 6*cache.TextChunkSize + readCachePageOverhead

// recordPagingCanRebuild reports whether paging the array the heuristic picked
// can actually rebuild content for the agent. Both conditions must hold:
//
//   - The bytes outside the chosen array fit the preview. The agent receives a
//     preview prefix plus the records; when the rest of the payload is longer
//     than that preview, part of it can never be returned at all.
//   - Every record fits one read_cache page once the page wrapper is
//     subtracted. A page holding a single record larger than the limit is cut
//     plainly by read_cache's recursion guard, so that record could never be
//     returned.
//
// The first condition is measured in the RAW bytes of the original text: the
// preview is a raw prefix of it, so the bytes outside the chosen array are the
// whole length minus the array's own span. A re-encode answers in a different
// size space — Go rewrites whitespace and escape sequences, writing \uXXXX as
// UTF-8 (three times smaller for Cyrillic) and <, > and & as six bytes each — so
// it would miss an escaped answer and reject markup that pages fine today.
//
// The second condition stays on the compact form: read_cache encodes a page
// itself, so a record's cost in a page is its compact marshal.
//
// The first condition is skipped for an array that lives inside a JSON string
// field (a "(parsed)" path): the raw walk does not follow that syntax, so the
// page-size condition is the only judgement there and today's record paging is
// kept.
//
// When a condition fails the response is paged as text chunks instead.
func (t *Truncator) recordPagingCanRebuild(analysis *jsonAnalysis, cacheKey string) bool {
	best := analysis.best
	previewBudget := t.limit - len(t.recordBanner(cacheKey, best, analysis.size))

	if !strings.Contains(best.Path, "(parsed)") {
		raw, err := cache.RawRecordsArray(analysis.raw, best.Path)
		if err != nil {
			// Without the array's raw span there is no way to prove the response
			// is rebuildable, and text chunks are the lossless answer.
			return false
		}
		if len(analysis.raw)-len(raw) > previewBudget {
			return false
		}
	}

	records, err := cache.ExtractRecords(analysis.data, best.Path)
	if err != nil {
		return false
	}

	pageBudget := t.limit - readCachePageOverhead
	if pageBudget <= 0 {
		return false
	}
	for _, record := range records {
		encoded, err := json.Marshal(record)
		if err != nil {
			return false
		}
		if len(encoded) > pageBudget {
			return false
		}
	}
	return true
}

// ArrayInfo holds information about found arrays
type ArrayInfo struct {
	Path  string
	Count int
	Size  int // Character size of the array in JSON
}

// findArraysRecursive recursively finds all arrays in JSON structure up to maxDepth
func (t *Truncator) findArraysRecursive(data interface{}, currentPath string, depth, maxDepth int) []ArrayInfo {
	var arrays []ArrayInfo

	if depth > maxDepth {
		return arrays
	}

	switch v := data.(type) {
	case []interface{}:
		// Found an array - calculate its size
		arraySize := t.calculateArraySize(v)

		arrays = append(arrays, ArrayInfo{
			Path:  currentPath,
			Count: len(v),
			Size:  arraySize,
		})

		// If this array has only 1-2 elements, search deeper within its elements
		// This handles cases where the outer structure has few objects but each contains many records
		if len(v) <= 2 {
			for i, element := range v {
				elementPath := fmt.Sprintf("%s[%d]", currentPath, i)
				if currentPath == "" {
					elementPath = fmt.Sprintf("[%d]", i)
				}
				childArrays := t.findArraysRecursive(element, elementPath, depth+1, maxDepth)
				arrays = append(arrays, childArrays...)
			}
		}

	case map[string]interface{}:
		// Traverse object fields in sorted order: chooseBestArray keeps the
		// first of equally good arrays, so map order would otherwise pick a
		// different record path for the same payload on each call.
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			val := v[key]
			newPath := key
			if currentPath != "" {
				newPath = currentPath + "." + key
			}

			// Check if this value is a JSON string that should be parsed
			if strVal, ok := val.(string); ok && t.looksLikeJSON(strVal) {
				// Try to parse the JSON string and find arrays within it
				if parsedArrays := t.parseJSONStringForArrays(strVal, newPath, depth, maxDepth); len(parsedArrays) > 0 {
					arrays = append(arrays, parsedArrays...)
				}
			}

			childArrays := t.findArraysRecursive(val, newPath, depth+1, maxDepth)
			arrays = append(arrays, childArrays...)
		}
	}

	return arrays
}

// looksLikeJSON checks if a string looks like it contains JSON
func (t *Truncator) looksLikeJSON(s string) bool {
	s = strings.TrimSpace(s)
	return (strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}")) ||
		(strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]"))
}

// parseJSONStringForArrays attempts to parse a JSON string and find arrays within it
func (t *Truncator) parseJSONStringForArrays(jsonStr, basePath string, depth, maxDepth int) []ArrayInfo {
	// Don't exceed max depth when parsing JSON strings
	if depth >= maxDepth {
		return nil
	}

	var parsedData interface{}
	if err := json.Unmarshal([]byte(jsonStr), &parsedData); err != nil {
		return nil
	}

	// Recursively find arrays in the parsed JSON, starting from current depth
	arrays := t.findArraysRecursive(parsedData, "", depth, maxDepth)

	// Adjust the paths to indicate they're from parsed JSON and include the base path
	for i := range arrays {
		if arrays[i].Path == "" {
			arrays[i].Path = basePath + "(parsed)"
		} else {
			arrays[i].Path = basePath + "(parsed)." + arrays[i].Path
		}
	}

	return arrays
}

// calculateArraySize estimates the character size of an array in JSON
func (t *Truncator) calculateArraySize(arr []interface{}) int {
	if len(arr) == 0 {
		return 2 // "[]"
	}

	// Marshal just the array to get its size
	if jsonBytes, err := json.Marshal(arr); err == nil {
		return len(jsonBytes)
	}

	// Fallback: rough estimation
	return len(arr) * 50 // Assume ~50 chars per item on average
}

// chooseBestArray selects the best array using enhanced criteria
func (t *Truncator) chooseBestArray(arrays []ArrayInfo, _ string) ArrayInfo {
	if len(arrays) == 0 {
		return ArrayInfo{}
	}

	// Enhanced selection criteria:
	// 1. Prefer arrays with more elements (better for pagination)
	// 2. Among arrays with similar element counts, prefer larger size
	// 3. Avoid arrays with very few elements unless they're much larger

	bestArray := arrays[0]

	for _, arr := range arrays[1:] {
		// If this array has significantly more elements, prefer it
		if arr.Count > bestArray.Count*2 {
			bestArray = arr
			continue
		}

		// If counts are similar (within 2x), prefer by size
		if arr.Count >= bestArray.Count/2 && arr.Size > bestArray.Size {
			bestArray = arr
			continue
		}

		// Special case: if best array has very few elements (≤2) but current has many more
		if bestArray.Count <= 2 && arr.Count > 10 {
			bestArray = arr
			continue
		}
	}

	return bestArray
}

// jsonAnalysis is what the structure walk learned about a payload: the parsed
// value, the array record paging would use, and the raw text itself. size is the
// text length the truncation banner reports; raw is kept because the preview the
// agent receives is a RAW prefix of that text, so the bytes outside the record
// array must be counted there and not on a re-encode of the parsed value.
type jsonAnalysis struct {
	data interface{}
	best ArrayInfo
	size int
	raw  []byte
}

// errNoRecordArray reports valid JSON that holds no array the walk can page
// (within its depth). Callers distinguish it from invalid JSON: an arrayless
// response can still be cached and paged as text chunks, whereas content that
// is not JSON at all keeps the bounded plain truncation that Spec 084's TOON
// budget invariant (SimpleTruncateBudget) is defined against.
var errNoRecordArray = errors.New("no record array found")

// analyzeJSONStructure analyzes JSON content to find record arrays. A
// non-empty pinnedPath selects that array instead of the heuristic pick and
// errors when it is not one of the arrays found — the caller then falls back
// to simple truncation rather than emitting a cache handle for the wrong
// records.
func (t *Truncator) analyzeJSONStructure(content, pinnedPath string) (*jsonAnalysis, error) {
	var data interface{}
	if err := json.Unmarshal([]byte(content), &data); err != nil {
		// A valid number such as 1e400 can overflow float64. Record paging
		// needs the same decode, but text chunks preserve the original bytes.
		if _, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
			return nil, errNoRecordArray
		}
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}

	// Find all arrays recursively up to level 4 (to handle deep nesting)
	arrays := t.findArraysRecursive(data, "", 0, 4)
	if len(arrays) == 0 {
		return nil, errNoRecordArray
	}

	analysis := &jsonAnalysis{data: data, size: len(content), raw: []byte(content)}

	if pinnedPath != "" {
		for _, arr := range arrays {
			if arr.Path == pinnedPath {
				analysis.best = arr
				return analysis, nil
			}
		}
		return nil, fmt.Errorf("pinned record path %q is not an array in the payload", pinnedPath)
	}

	// Choose the largest array by size
	analysis.best = t.chooseBestArray(arrays, content)
	return analysis, nil
}

// SimpleTruncate cuts content to the limit and appends the plain
// "cache not available" notice, minting no pagination handle at all. It is the
// terminal path for a caller that has nothing left to subdivide: a cache key
// there would resolve to the same oversize payload, so the honest answer is a
// bounded response that says pagination is not on offer. Content already inside
// the limit — and any content when truncation is disabled (limit 0) — is
// returned untouched.
func (t *Truncator) SimpleTruncate(content string) string {
	if t.limit == 0 {
		return content
	}
	return t.simpleTruncate(content)
}

// simpleTruncateNotice is the suffix simpleTruncate appends. Its length is
// part of the retained-prefix math mirrored by SimpleTruncateBudget.
const simpleTruncateNotice = "\n\n... [truncated by mcpproxy, cache not available]"

// simpleTruncate performs basic truncation without caching
func (t *Truncator) simpleTruncate(content string) string {
	if len(content) <= t.limit {
		return content
	}

	const notice = simpleTruncateNotice

	messageSpace := 200
	if t.limit < messageSpace {
		messageSpace = t.limit / 2 // Use half the limit for message
	}

	truncatePoint := t.limit - messageSpace
	if truncatePoint < 0 {
		truncatePoint = 0
	}

	if truncatePoint+len(notice) > t.limit {
		// The limit is the contract; when the notice itself cannot fit under
		// it, a bare content prefix wins over an over-limit response.
		if t.limit <= len(notice) {
			return utf8Prefix(content, t.limit)
		}
		truncatePoint = t.limit - len(notice)
	}

	return utf8Prefix(content, truncatePoint) + notice
}

// recordBanner is the pagination notice appended to a record-mode truncation.
// createTruncatedWithCache appends it verbatim; the inference step measures it
// first (recordPagingCanRebuild) so the bytes outside the chosen array are
// known to fit in the preview.
func (t *Truncator) recordBanner(cacheKey string, records ArrayInfo, totalSize int) string {
	return fmt.Sprintf(`

... [truncated by mcpproxy]

Response truncated (limit: %d chars, actual: %d chars, records: %d)
Use read_cache tool: key="%s", offset=0, limit=%d
Returns: {"records": [...], "meta": {"total_records": %d, "total_size": %d}}`,
		t.limit, totalSize, records.Count, cacheKey, t.suggestedRecordPageSize(records), records.Count, totalSize)
}

// defaultRecordPageSize is the page size the record banner suggests when the
// records are small enough for that many to fit one read_cache page.
const defaultRecordPageSize = 50

// suggestedRecordPageSize is the records-per-page the record banner suggests:
// defaultRecordPageSize, lowered to the number of average-sized records that
// fit one page under the limit once the page wrapper is subtracted.
//
// A fixed suggestion loops when read_cache re-truncates its own page. The
// oversize page is cached as a child entry holding exactly the page's records,
// so a child banner that asks for the same page size again returns the same
// oversize page under yet another key. Sizing the suggestion from the records
// guarantees progress there: the child's records alone are larger than the page
// budget, so fewer of them than the child holds are suggested.
func (t *Truncator) suggestedRecordPageSize(records ArrayInfo) int {
	page := defaultRecordPageSize
	if records.Count > 0 && records.Size > 0 {
		perRecord := (records.Size + records.Count - 1) / records.Count
		if fit := (t.limit - readCachePageOverhead) / perRecord; fit < page {
			page = fit
		}
	}
	if page < 1 {
		page = 1
	}
	return page
}

// textChunkBanner is the pagination notice appended to a text-chunk
// truncation. It spells out the join order because these records are not JSON
// values an agent can iterate: they are consecutive slices of the response
// text, and only their concatenation is the original response.
func (t *Truncator) textChunkBanner(cacheKey string, totalSize, totalChunks int) string {
	return fmt.Sprintf(`

... [truncated by mcpproxy]

Response truncated (limit: %d chars, actual: %d chars, text chunks: %d)
No record list can rebuild this response, so read_cache returns its full text as consecutive chunks of up to %d chars.
Use read_cache tool: key=%q, offset=0, limit=%d
Join the "records" strings of every page in order to rebuild the full response.
Returns: {"records": ["<text>", ...], "meta": {"total_records": %d, "total_size": %d, "record_path": %q}}`,
		t.limit, totalSize, totalChunks, cache.TextChunkSize, cacheKey, t.suggestedTextChunkPageSize(), totalChunks, totalSize, cache.TextChunksRecordPath)
}

// readCacheMaxPageRecords is read_cache's own ceiling on the limit parameter:
// it refuses a page size above this, so a suggestion must never exceed it.
const readCacheMaxPageRecords = 1000

// suggestedTextChunkPageSize is the chunks-per-page the banner suggests: the
// room a page has after its wrapper divided by the typical 2x JSON escaping of
// one chunk, clamped to read_cache's ceiling. A page that still overflows is
// re-paged by read_cache's existing child-page logic, so a slightly optimistic
// suggestion costs one extra call, never a lost byte.
func (t *Truncator) suggestedTextChunkPageSize() int {
	page := (t.limit - readCachePageOverhead) / (2 * cache.TextChunkSize)
	if page > readCacheMaxPageRecords {
		page = readCacheMaxPageRecords
	}
	if page < 1 {
		page = 1
	}
	return page
}

// createTruncatedWithCache creates a truncated response with cache instructions
func (t *Truncator) createTruncatedWithCache(content, cacheKey string, records ArrayInfo, totalSize int) string {
	return t.previewThenBanner(content, t.recordBanner(cacheKey, records, totalSize))
}

// previewThenBanner returns banner preceded by as much of content as fits under
// the limit, cut back to a JSON break point when one is available.
func (t *Truncator) previewThenBanner(content, banner string) string {
	// Calculate how much content we can show (ensure result fits within limit)
	availableSize := t.limit - len(banner)

	if availableSize < 0 {
		availableSize = 0
	}

	if availableSize > len(content) {
		availableSize = len(content)
	}

	truncated := utf8Prefix(content, availableSize)

	// Try to find a good breaking point (end of JSON object/array)
	if availableSize > 0 && availableSize < len(content) {
		cut := len(truncated)
		if lastBrace := strings.LastIndex(truncated, "}"); lastBrace > availableSize/2 {
			cut = lastBrace + 1
		} else if lastBracket := strings.LastIndex(truncated, "]"); lastBracket > availableSize/2 {
			cut = lastBracket + 1
		}
		if t.protect <= len(truncated) {
			cut = max(cut, t.protect)
		}
		truncated = truncated[:cut]
	}

	return truncated + banner
}

// ShouldTruncate returns true if content should be truncated
func (t *Truncator) ShouldTruncate(content string) bool {
	return t.limit > 0 && len(content) > t.limit
}

// SimpleTruncateBudget returns the number of content bytes the simpleTruncate
// path actually retains before appending its notice, or 0 when truncation is
// disabled (limit 0 = unlimited). Spec 084 (T031b): the TOON encoder's
// too-small-budget guard must match the truncator's REAL retained prefix, not
// the raw limit — an encoded TOON block is not valid JSON, so Truncate always
// falls into simpleTruncate for it, which keeps limit - messageSpace bytes
// (messageSpace = 200, or limit/2 when limit < 200, and the limit itself is a
// hard ceiling: when the notice cannot fit under it the notice is dropped and
// a bare limit-sized prefix is kept). This mirrors simpleTruncate exactly;
// keep the two in sync. When the cut falls inside a multi-byte rune,
// simpleTruncate backs off to the rune boundary and keeps up to 3 bytes fewer.
func (t *Truncator) SimpleTruncateBudget() int {
	if t.limit == 0 {
		return 0
	}
	messageSpace := 200
	if t.limit < messageSpace {
		messageSpace = t.limit / 2
	}
	budget := t.limit - messageSpace
	if budget < 0 {
		budget = 0
	}
	if budget+len(simpleTruncateNotice) > t.limit {
		if t.limit <= len(simpleTruncateNotice) {
			return t.limit
		}
		return t.limit - len(simpleTruncateNotice)
	}
	return budget
}

// utf8Prefix returns the longest prefix of s that is at most n bytes and does
// not end in the middle of a multi-byte rune.
func utf8Prefix(s string, n int) string {
	if n >= len(s) {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
