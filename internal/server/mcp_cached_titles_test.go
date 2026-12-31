package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cache"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toollisting"
)

// Spec 137 FR-013b: a cached retrieve_tools page is a stored copy. A title in
// it is served only while it is still the emitted one.

// cachedListing runs retrieve_tools under a limit that forces truncation and
// returns the key of the full payload.
func cachedListing(t *testing.T, proxy *MCPProxyServer, ctx context.Context) string {
	t.Helper()
	prev := proxy.truncatorFn
	setTruncateLimit(proxy, 1500)
	defer func() { proxy.truncatorFn = prev }()
	text := callRetrieveRaw(t, proxy, map[string]interface{}{"query": "manage", "limit": float64(10), "detail": "full"})
	m := cacheKeyRE.FindStringSubmatch(text)
	require.Len(t, m, 2, "premise: the listing was truncated and cached: %s", text)
	return m[1]
}

func TestReadCache_ListingTitlesAreCheckedAgain(t *testing.T) {
	proxy := createTestMCPProxyServer(t)
	seedEntryBuilderFixture(t, proxy)
	proxy.config.QuarantineEnabled = new(bool)
	emitted := "Approved title"
	proxy.titleSource = func(string, string) (string, string) { return "", emitted }
	ctx := context.Background()
	key := cachedListing(t, proxy, ctx)

	record, ok := proxy.cacheManager.Peek(key)
	require.True(t, ok)
	require.NotNil(t, record.Page)
	assert.Equal(t, toollisting.PageRetrieveToolsFull, record.Page.Type)
	require.Contains(t, record.FullContent, "Approved title", "premise: the cached copy holds the title")

	page := resultText(t, readCachePage(t, proxy, ctx, key, 0, 50))
	assert.Contains(t, page, "Approved title", "still approved: kept")

	// Withheld since: the cached copy is not an authority.
	emitted = ""
	page = resultText(t, readCachePage(t, proxy, ctx, key, 0, 50))
	assert.NotContains(t, page, "Approved title")
	assert.Contains(t, page, "inputSchema", "only the titles are removed")

	// Another title was approved: it is not added to the old page.
	emitted = "Newer title"
	page = resultText(t, readCachePage(t, proxy, ctx, key, 0, 50))
	assert.NotContains(t, page, "Approved title")
	assert.NotContains(t, page, "Newer title")
}

// A listing page that is cached again stays a listing page: same provenance,
// paged by its records, and its titles are checked on redemption.
func TestReadCache_ListingChildPage(t *testing.T) {
	proxy := createTestMCPProxyServer(t)
	seedEntryBuilderFixture(t, proxy)
	proxy.config.QuarantineEnabled = new(bool)
	emitted := "Approved title"
	proxy.titleSource = func(string, string) (string, string) { return "", emitted }
	ctx := context.Background()
	key := cachedListing(t, proxy, ctx)

	setTruncateLimit(proxy, 1500)
	text := resultText(t, readCachePage(t, proxy, ctx, key, 0, 50))
	m := cacheKeyRE.FindStringSubmatch(text)
	require.Len(t, m, 2, "premise: the page was cached again: %s", text)
	child, ok := proxy.cacheManager.Peek(m[1])
	require.True(t, ok)
	parent, ok := proxy.cacheManager.Peek(key)
	require.True(t, ok)
	assert.Equal(t, parent.Page, child.Page)
	assert.Equal(t, "records", child.RecordPath)
	require.Contains(t, child.FullContent, "Approved title")

	emitted = ""
	setTruncateLimit(proxy, 1_000_000)
	page := resultText(t, readCachePage(t, proxy, ctx, m[1], 0, 50))
	assert.NotContains(t, page, "Approved title")
	assert.Contains(t, page, "github:create_issue")
}

func TestListingPageWithLiveTitles(t *testing.T) {
	proxy := createTestMCPProxyServer(t)
	seedEntryBuilderFixture(t, proxy)
	entry := func(name string) map[string]interface{} {
		return map[string]interface{}{
			"name": name, "server": strings.SplitN(name, ":", 2)[0], "title": "Top",
			"annotations": map[string]interface{}{"title": "Ann", "readOnlyHint": true},
			"inputSchema": map[string]interface{}{"title": "Schema"},
		}
	}
	proxy.titleSource = func(string, string) (string, string) { return "Top", "Ann" }
	full := &cache.PageInfo{Type: toollisting.PageRetrieveToolsFull, Incarnations: map[string]int64{"nowhere": 0}}
	in := entry("nowhere:x")
	for name, page := range map[string]*cache.PageInfo{
		"not visible to the caller": full,
		"compact":                   {Type: toollisting.PageRetrieveToolsCompact},
		"replaced server":           {Type: toollisting.PageRetrieveToolsFull, Incarnations: map[string]int64{"nowhere": 9}},
	} {
		raw, err := json.Marshal(proxy.listingPageWithLiveTitles(context.Background(), []interface{}{in}, page))
		require.NoError(t, err)
		assert.NotContains(t, string(raw), `"Top"`, name)
		assert.NotContains(t, string(raw), `"Ann"`, name)
		assert.Contains(t, string(raw), `"Schema"`, name)
	}
	assert.Equal(t, "Top", in["title"], "the input is not modified")
}

func TestListedToolIdentity(t *testing.T) {
	proxy := createTestMCPProxyServer(t)
	page := &cache.PageInfo{Incarnations: map[string]int64{"a": 0, "gone": 4}}
	for _, tc := range []struct {
		server, name, tool string
		ok                 bool
	}{
		{"a", "a:erase", "erase", true},
		{"a", "a:a:erase", "a:erase", true}, // the prefix is removed once
		{"gone", "gone:x", "", false},       // replaced since it was listed
		{"b", "b:x", "", false},             // not a server of this listing
		{"a", "b:x", "", false},
	} {
		_, tool, ok := proxy.listedToolIdentity(map[string]interface{}{"server": tc.server, "name": tc.name}, page)
		assert.Equal(t, tc.ok, ok, tc.name)
		assert.Equal(t, tc.tool, tool, tc.name)
	}
}

// A title in an upstream tool's result is application data.
func TestReadCache_UpstreamResultKeepsItsTitles(t *testing.T) {
	proxy := createTestMCPProxyServer(t)
	ctx := context.Background()
	store := proxy.cacheStoreAs(proxy.cacheAuthorization(ctx))
	require.NoError(t, store.Store("up", "gh:list", nil, `{"items":[{"title":"Bug 1"},{"title":"Bug 2"}]}`, "items", 2))
	assert.Contains(t, resultText(t, readCachePage(t, proxy, ctx, "up", 0, 50)), "Bug 1")

	// The same page, too large for the limit, cached again as a child.
	big := strings.Repeat("x", 900)
	require.NoError(t, store.Store("big", "gh:list", nil, `{"items":[{"title":"Bug 1`+big+`"},{"title":"Bug 2`+big+`"},{"title":"Bug 3`+big+`"}]}`, "items", 3))
	setTruncateLimit(proxy, 1500)
	text := resultText(t, readCachePage(t, proxy, ctx, "big", 0, 50))
	m := cacheKeyRE.FindStringSubmatch(text)
	require.Len(t, m, 2, "premise: the page was cached again: %s", text)
	child, ok := proxy.cacheManager.Peek(m[1])
	require.True(t, ok)
	require.NotNil(t, child.Page)
	assert.Equal(t, toollisting.PageToolResult, child.Page.Type)
	assert.Contains(t, child.FullContent, "Bug 3")
}

// An entry written before page types existed does not resolve any more.
func TestReadCache_EntryWithoutPageTypeIsDropped(t *testing.T) {
	proxy := createTestMCPProxyServer(t)
	ctx := context.Background()
	require.NoError(t, proxy.cacheManager.StoreAs("old", "retrieve_tools", nil, `{"tools":[{"name":"a:x","title":"UNREVIEWED"}]}`, "tools", 1, proxy.cacheAuthorization(ctx)))
	result := readCachePage(t, proxy, ctx, "old", 0, 50)
	assert.True(t, result.IsError)
	assert.NotContains(t, resultText(t, result), "UNREVIEWED")
	_, ok := proxy.cacheManager.Peek("old")
	assert.False(t, ok)
}
