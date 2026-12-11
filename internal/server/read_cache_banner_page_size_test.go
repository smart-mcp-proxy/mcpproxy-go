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

// An agent that follows the record banner literally must be able to read every
// record. The banner used to suggest limit=50 whatever the record size, so with
// large records the suggested page overflowed the limit and read_cache
// re-truncated it under a child key whose banner suggested limit=50 again: the
// child held exactly those records, so the agent got the same oversize page
// under a new key on every call.

const (
	bannerPageLimit   = 20000
	bannerPageRecords = 120
)

// bannerRecordCountRE reads the record count out of a record banner.
var bannerRecordCountRE = regexp.MustCompile(`records: (\d+)\)`)

// largeRecordsAnswer is a record list whose records are large enough that 50
// of them do not fit one page under bannerPageLimit.
func largeRecordsAnswer() string {
	items := make([]string, 0, bannerPageRecords)
	for i := 0; i < bannerPageRecords; i++ {
		items = append(items, fmt.Sprintf(`{"id":%d,"body":%q}`, i, strings.Repeat(fmt.Sprintf("record %d filler. ", i), 35)))
	}
	return `{"items":[` + strings.Join(items, ",") + `]}`
}

// truncatedLargeRecordsBanner forwards largeRecordsAnswer through the
// production truncation path and returns the banner the agent receives.
func truncatedLargeRecordsBanner(t *testing.T, proxy *MCPProxyServer, ctx context.Context) string {
	t.Helper()
	setTruncateLimit(proxy, bannerPageLimit)

	upstream := &mcp.CallToolResult{Content: []mcp.Content{mcp.NewTextContent(largeRecordsAnswer())}}
	forwarded, _, wasTruncated := forwardContentResult(
		upstream,
		truncate.NewTruncator(bannerPageLimit),
		proxy.cacheStoreAs(proxy.cacheAuthorization(ctx)),
		zap.NewNop(),
		"synthetic:list_records",
		map[string]interface{}{"q": "synthetic"},
	)
	require.True(t, wasTruncated, "premise: the fixture exceeds the limit")
	require.Len(t, forwarded.Content, 1)
	banner, ok := forwarded.Content[0].(mcp.TextContent)
	require.True(t, ok)
	require.Contains(t, banner.Text, fmt.Sprintf("records: %d)", bannerPageRecords), "premise: the response is paged by record")
	return banner.Text
}

// bannerHandle reads the key, suggested page size and record count a record
// banner advertises.
func bannerHandle(t *testing.T, banner string) (key string, limit, records int) {
	t.Helper()
	keyMatch := cacheKeyRE.FindStringSubmatch(banner)
	require.Len(t, keyMatch, 2, "the banner must name a key: %s", banner)
	limitMatch := textChunkPageLimitRE.FindStringSubmatch(banner)
	require.Len(t, limitMatch, 2, "the banner must suggest a page size: %s", banner)
	countMatch := bannerRecordCountRE.FindStringSubmatch(banner)
	require.Len(t, countMatch, 2, "the banner must name the record count: %s", banner)

	limit, err := strconv.Atoi(limitMatch[1])
	require.NoError(t, err)
	records, err = strconv.Atoi(countMatch[1])
	require.NoError(t, err)
	return keyMatch[1], limit, records
}

// followRecordBanner reads every record behind a record banner exactly as the
// banner says: its key, its page size, consecutive offsets. A page read_cache
// re-truncates is read through its own banner, then the walk resumes after
// it. calls counts read_cache calls across the whole walk; retruncated counts
// the pages read_cache had to re-truncate.
func followRecordBanner(t *testing.T, proxy *MCPProxyServer, ctx context.Context, banner string, calls, retruncated *int) []json.RawMessage {
	t.Helper()
	key, limit, total := bannerHandle(t, banner)

	var records []json.RawMessage
	for len(records) < total {
		*calls++
		require.LessOrEqual(t, *calls, 40, "following the banners must reach every record in a bounded number of calls")

		result := readCachePage(t, proxy, ctx, key, len(records), limit)
		require.False(t, result.IsError, "read_cache must serve the page the banner suggests: %s", resultText(t, result))
		text := resultText(t, result)

		var page struct {
			Records []json.RawMessage `json:"records"`
		}
		if err := json.Unmarshal([]byte(text), &page); err != nil {
			*retruncated++
			records = append(records, followRecordBanner(t, proxy, ctx, text, calls, retruncated)...)
			continue
		}
		require.NotEmpty(t, page.Records, "a page before the end of the records must make progress")
		records = append(records, page.Records...)
	}
	return records
}

func requireLargeRecordsInOrder(t *testing.T, records []json.RawMessage) {
	t.Helper()
	require.Len(t, records, bannerPageRecords, "every record must be read exactly once")
	for i, raw := range records {
		var record struct {
			ID int `json:"id"`
		}
		require.NoError(t, json.Unmarshal(raw, &record))
		require.Equal(t, i, record.ID, "records must come back in order")
	}
}

// TestReadCache_RecordBannerSuggestsAPageThatFits: the page size the banner
// suggests must fit one read_cache page, so following it never re-truncates.
func TestReadCache_RecordBannerSuggestsAPageThatFits(t *testing.T) {
	proxy := createTestMCPProxyServer(t)
	ctx := adminCtx()
	banner := truncatedLargeRecordsBanner(t, proxy, ctx)

	_, limit, _ := bannerHandle(t, banner)
	assert.Less(t, limit, 50, "50 of these records do not fit one page, so the banner must suggest fewer")

	var calls, retruncated int
	records := followRecordBanner(t, proxy, ctx, banner, &calls, &retruncated)
	requireLargeRecordsInOrder(t, records)
	assert.Zero(t, retruncated, "a page of the suggested size must not be re-truncated")
}

// TestReadCache_ChildBannerMakesProgress: an agent that asks for a page larger
// than the limit allows gets a child key. The child's banner must suggest
// fewer records than the child holds, or reading it as suggested returns the
// same oversize page under yet another key.
func TestReadCache_ChildBannerMakesProgress(t *testing.T) {
	proxy := createTestMCPProxyServer(t)
	ctx := adminCtx()
	key, _, _ := bannerHandle(t, truncatedLargeRecordsBanner(t, proxy, ctx))

	oversize := resultText(t, readCachePage(t, proxy, ctx, key, 0, 50))
	childKey, childLimit, childRecords := bannerHandle(t, oversize)
	require.NotEqual(t, key, childKey, "premise: a 50-record page overflows and is re-cached under a child key")
	require.Equal(t, 50, childRecords, "premise: the child holds the oversize page's records")
	assert.Less(t, childLimit, childRecords, "the child banner must suggest fewer records than the child holds")

	var calls, retruncated int
	records := followRecordBanner(t, proxy, ctx, oversize, &calls, &retruncated)
	require.Len(t, records, 50, "following the child banner must return every record of the oversize page")
	for i, raw := range records {
		var record struct {
			ID int `json:"id"`
		}
		require.NoError(t, json.Unmarshal(raw, &record))
		require.Equal(t, i, record.ID)
	}
	assert.Zero(t, retruncated, "a page of the child's suggested size must not be re-truncated")
}

// TestReadCache_SkewedRecordsResumeAfterAnOverflowingPage: the suggested page
// size is sized from the AVERAGE record, so with tiny records first and large
// ones last a page of the suggested size overflows. read_cache re-truncates it
// under a child key; reading the child through its own banner and then
// resuming the parent right after the child's records must still return every
// record once, in order (#2220).
func TestReadCache_SkewedRecordsResumeAfterAnOverflowingPage(t *testing.T) {
	proxy := createTestMCPProxyServer(t)
	ctx := adminCtx()
	setTruncateLimit(proxy, bannerPageLimit)

	items := make([]string, 0, bannerPageRecords)
	for i := 0; i < bannerPageRecords; i++ {
		body := "x"
		if i >= bannerPageRecords/2 {
			body = strings.Repeat(fmt.Sprintf("record %d filler. ", i), 90)
		}
		items = append(items, fmt.Sprintf(`{"id":%d,"body":%q}`, i, body))
	}
	upstream := &mcp.CallToolResult{Content: []mcp.Content{mcp.NewTextContent(`{"items":[` + strings.Join(items, ",") + `]}`)}}
	forwarded, _, wasTruncated := forwardContentResult(
		upstream,
		truncate.NewTruncator(bannerPageLimit),
		proxy.cacheStoreAs(proxy.cacheAuthorization(ctx)),
		zap.NewNop(),
		"synthetic:list_skewed_records",
		map[string]interface{}{"q": "skewed"},
	)
	require.True(t, wasTruncated, "premise: the fixture exceeds the limit")
	banner, ok := forwarded.Content[0].(mcp.TextContent)
	require.True(t, ok)
	require.Contains(t, banner.Text, fmt.Sprintf("records: %d)", bannerPageRecords), "premise: the response is paged by record")

	var calls, retruncated int
	records := followRecordBanner(t, proxy, ctx, banner.Text, &calls, &retruncated)
	assert.Positive(t, retruncated, "premise: a page of the suggested size overflowed and was re-truncated")
	requireLargeRecordsInOrder(t, records)
}
