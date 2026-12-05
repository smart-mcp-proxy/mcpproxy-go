package cache

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// checkTextChunkInvariants asserts everything TextChunks promises: the chunks
// join back to the input byte for byte, none is empty, none exceeds the chunk
// size, and valid UTF-8 input stays valid in every chunk.
func checkTextChunkInvariants(t *testing.T, input string, chunks []string) {
	t.Helper()

	require.NotNil(t, chunks, "chunks must be an empty slice, never nil")
	if input == "" {
		assert.Empty(t, chunks, "empty input must yield no chunks")
		return
	}

	assert.Equal(t, input, strings.Join(chunks, ""), "joining the chunks must reproduce the input byte for byte")
	for i, chunk := range chunks {
		assert.NotEmpty(t, chunk, "chunk %d must not be empty", i)
		assert.LessOrEqual(t, len(chunk), TextChunkSize, "chunk %d is %d bytes, over the chunk size", i, len(chunk))
		if utf8.ValidString(input) {
			assert.True(t, utf8.ValidString(chunk), "chunk %d splits a multi-byte sequence", i)
		}
	}
}

func TestTextChunks(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		chunks int // expected chunk count; 0 means "whatever the invariants allow"
	}{
		{name: "empty", input: "", chunks: 0},
		{name: "shorter than one chunk", input: "abc", chunks: 1},
		{name: "exactly one chunk", input: strings.Repeat("a", TextChunkSize), chunks: 1},
		{name: "one byte over a chunk", input: strings.Repeat("a", TextChunkSize+1), chunks: 2},
		{name: "exact multiple of the chunk size", input: strings.Repeat("a", 3*TextChunkSize), chunks: 3},
		{name: "just over a multiple", input: strings.Repeat("a", 3*TextChunkSize+1), chunks: 4},
		{name: "invalid utf8 non-continuation bytes", input: strings.Repeat("\xff", 2500), chunks: 3},
		{name: "invalid utf8 continuation bytes only", input: strings.Repeat("\x80", 2500), chunks: 3},
		{name: "invalid utf8 after ascii", input: "ok" + strings.Repeat("\x80", 1500), chunks: 3},
		{name: "two-byte runes at every boundary position", input: twoByteRunesAtEveryBoundary()},
		{name: "three-byte runes at every boundary position", input: threeByteRunesAtEveryBoundary()},
		{name: "four-byte runes at every boundary position", input: runeRunsAtBoundary("😀", 4)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chunks := TextChunks(tt.input)
			checkTextChunkInvariants(t, tt.input, chunks)
			if tt.chunks > 0 {
				assert.Len(t, chunks, tt.chunks)
			}
		})
	}
}

// runeRunsAtBoundary builds a string whose chunk boundary at TextChunkSize falls
// at every offset inside a rune of the given width: the ASCII padding moves the
// run of wide runes across the boundary position, one byte at a time.
func runeRunsAtBoundary(r string, width int) string {
	var b strings.Builder
	for pad := TextChunkSize - 3; pad <= TextChunkSize+3; pad++ {
		b.WriteString(strings.Repeat("a", pad))
		b.WriteString(strings.Repeat(r, 40))
		b.WriteString(fmt.Sprintf("|%d|", pad))
	}
	return b.String()
}

func twoByteRunesAtEveryBoundary() string   { return runeRunsAtBoundary("é", 2) }
func threeByteRunesAtEveryBoundary() string { return runeRunsAtBoundary("日", 3) }

// TestGetRecordsTextChunks pins the read_cache side of text-chunk entries: the
// pages are the chunks, the metadata describes them, and joining every page the
// caller is offered reproduces the stored text.
func TestGetRecordsTextChunks(t *testing.T) {
	db := setupTestDB(t)
	defer db.Close()

	manager, err := NewManager(db, zap.NewNop())
	require.NoError(t, err)
	defer manager.Close()

	// Deliberately not JSON: a text-chunk entry is stored and paged verbatim.
	content := strings.Repeat("plain text that is not JSON ", 100) // 2800 bytes
	wantChunks := TextChunks(content)
	require.Len(t, wantChunks, 3, "premise: the fixture spans three chunks")

	const key = "text-chunk-key"
	require.NoError(t, manager.Store(key, "synthetic:tool", nil, content, TextChunksRecordPath, len(wantChunks)))

	page := func(offset, limit int) *ReadCacheResponse {
		t.Helper()
		response, err := manager.GetRecords(key, offset, limit)
		require.NoError(t, err)
		require.NotNil(t, response)
		return response
	}

	first := page(0, len(wantChunks))
	require.Len(t, first.Records, len(wantChunks))
	for i, record := range first.Records {
		assert.Equal(t, wantChunks[i], record, "record %d must be chunk %d", i, i)
	}
	assert.Equal(t, len(wantChunks), first.Meta.TotalRecords)
	assert.Equal(t, len(content), first.Meta.TotalSize)
	assert.Equal(t, TextChunksRecordPath, first.Meta.RecordPath)
	assert.Equal(t, key, first.Meta.Key)
	assert.Equal(t, 0, first.Meta.Offset)
	assert.Equal(t, len(wantChunks), first.Meta.Limit)

	assert.Len(t, page(0, 2).Records, 2, "offset 0 with limit 2 is a full page")
	assert.Len(t, page(1, 2).Records, 2, "offset 1 with limit 2 is a full page")
	last := page(2, 2)
	require.Len(t, last.Records, 1, "a page that runs past the end is partial")
	assert.Equal(t, 2, last.Meta.Offset)
	assert.Equal(t, wantChunks[2], last.Records[0], "the last page carries the tail of the text")

	pastEnd := page(len(wantChunks), 3)
	assert.NotNil(t, pastEnd.Records, "records must stay non-nil past the end so they serialize as []")
	assert.Empty(t, pastEnd.Records)
	assert.Equal(t, len(wantChunks), pastEnd.Meta.Offset, "an offset past the end clamps to the record count")

	var joined []string
	for offset := 0; offset < len(wantChunks); offset += 2 {
		for _, record := range page(offset, 2).Records {
			text, ok := record.(string)
			require.True(t, ok, "every text-chunk record must be a string")
			joined = append(joined, text)
		}
	}
	assert.Equal(t, content, strings.Join(joined, ""), "paging two at a time must still rebuild the text")
}
