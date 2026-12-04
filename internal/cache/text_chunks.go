package cache

import "unicode/utf8"

// TextChunksRecordPath is the RecordPath of an entry whose "records" are
// consecutive slices of the full response text rather than elements of a JSON
// array: read_cache returns them in order and the caller joins them to rebuild
// the response. It is the pagination shape for a response no record list can
// rebuild — one whose arrays are not record lists, or whose records are too
// large to fit a page.
//
// The value is reserved. A real JSON path is never inferred as this value
// because the truncator switches to text-chunk mode when its heuristic pick
// equals it (see the truncate package's inference step).
const TextChunksRecordPath = "(text)"

// TextChunkSize is the maximum number of BYTES in one text chunk.
const TextChunkSize = 1000

// TextChunks splits s into consecutive chunks of at most TextChunkSize bytes.
// A boundary never falls inside a multi-byte UTF-8 sequence, so joining the
// chunks reproduces s byte for byte and every chunk of valid UTF-8 input is
// itself valid UTF-8. Invalid UTF-8 stays joinable too: when a window holds no
// rune start at all, the cut falls at the window end so the scan always makes
// progress. Empty input yields an empty (non-nil) slice.
func TextChunks(s string) []string {
	// A capacity hint only: a division cannot overflow, and append grows the
	// slice for any further chunks (a remainder, or chunks cut short to keep
	// a UTF-8 sequence whole).
	chunks := make([]string, 0, len(s)/TextChunkSize)
	for len(s) > 0 {
		if len(s) <= TextChunkSize {
			chunks = append(chunks, s)
			break
		}
		cut := TextChunkSize
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		if cut == 0 {
			// Every byte of the window is a continuation byte: no rune starts
			// here, so the multi-byte rule cannot apply. Cut at the window end
			// rather than stall.
			cut = TextChunkSize
		}
		chunks = append(chunks, s[:cut])
		s = s[cut:]
	}
	return chunks
}
