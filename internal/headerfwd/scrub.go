package headerfwd

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
)

func jsonEscaped(v string) string {
	b, err := json.Marshal(v)
	if err != nil || len(b) < 2 {
		return v
	}
	return string(b[1 : len(b)-1])
}

// Scrub removes forwarded values from upstream-echoed text (FR-016). It is
// best-effort: transformed echoes (base64, URL-encoding, hashing) are not caught.
// allow lists additional allowlisted names; names present in s are always used.
func Scrub(text string, s Snapshot, allow []string) string {
	if text == "" || s.IsEmpty() {
		return text
	}
	names := s.Names()
	_ = allow // names without a forwarded value have nothing to scrub
	// Name-anchored forms first: they catch values shorter than 4.
	for _, n := range names {
		marker := "[forwarded:" + n + "]"
		for _, v := range uniq(s.h[n], jsonEscaped(s.h[n])) {
			qn, qv := regexp.QuoteMeta(n), regexp.QuoteMeta(v)
			re := regexp.MustCompile(`(?i)((?:"` + qn + `"|` + qn + `)\s*[:=]\s*"?)` + qv)
			text = re.ReplaceAllString(text, "${1}"+strings.ReplaceAll(marker, "$", "$$"))
		}
	}
	// Exact values of length >= 4, longest first.
	type nv struct{ n, v string }
	var vals []nv
	for _, n := range names {
		for _, v := range uniq(s.h[n], jsonEscaped(s.h[n])) {
			if len(s.h[n]) >= 4 && v != "" {
				vals = append(vals, nv{n, v})
			}
		}
	}
	sort.SliceStable(vals, func(i, j int) bool { return len(vals[i].v) > len(vals[j].v) })
	for _, x := range vals {
		text = strings.ReplaceAll(text, x.v, "[forwarded:"+x.n+"]")
	}
	return text
}

func uniq(a, b string) []string {
	if a == b {
		return []string{a}
	}
	return []string{a, b}
}

// minTruncatedPrefix is the shortest cut-off prefix ScrubRecord removes; shorter
// fragments are too common in ordinary text to scrub safely.
const minTruncatedPrefix = 8

// ScrubRecord is Scrub for recording sinks. Response truncation cuts text at a
// raw offset, so a forwarded value straddling the cut survives as a prefix that
// Scrub cannot match; ScrubRecord additionally masks such prefixes (FR-016.3).
func ScrubRecord(text string, s Snapshot) string {
	text = Scrub(text, s, nil)
	if text == "" || s.IsEmpty() {
		return text
	}
	for _, n := range s.Names() {
		for _, v := range uniq(s.h[n], jsonEscaped(s.h[n])) {
			for k := len(v) - 1; k >= minTruncatedPrefix; k-- {
				if strings.Contains(text, v[:k]) {
					text = strings.ReplaceAll(text, v[:k], "[forwarded:"+n+"]")
				}
			}
		}
	}
	return text
}

// ScrubChunks masks forwarded values in consecutive cuts of one text, where a
// value can be split between chunks and neither part matches on its own. The
// text may itself be a cut of a longer one, so a value that starts before the
// first chunk or ends after the last one is masked too, from
// minTruncatedPrefix bytes on. The number of chunks stays the same.
func ScrubChunks(chunks []string, s Snapshot) []string {
	text := strings.Join(chunks, "")
	if text == "" || s.IsEmpty() {
		return chunks
	}
	names := s.Names()
	owner := make([]int, len(text)) // 1 + the index of the name whose value covers the byte
	found := false
	mark := func(name, from, to int) {
		found = true
		for i := from; i < to; i++ {
			owner[i] = name + 1
		}
	}
	for n, name := range names {
		// Name-anchored forms first, as in Scrub: they catch short values.
		qn := regexp.QuoteMeta(name)
		for _, v := range uniq(s.h[name], jsonEscaped(s.h[name])) {
			if v == "" {
				continue
			}
			re := regexp.MustCompile(`(?i)(?:"` + qn + `"|` + qn + `)\s*[:=]\s*"?(` + regexp.QuoteMeta(v) + `)`)
			for from := 0; ; {
				m := re.FindStringSubmatchIndex(text[from:])
				if m == nil {
					break
				}
				mark(n, from+m[2], from+m[3])
				from += m[2] // the value can hold the name of the next match
			}
		}
		if len(s.h[name]) < 4 {
			continue // too short to tell from ordinary text
		}
		for _, v := range uniq(s.h[name], jsonEscaped(s.h[name])) {
			tail := markAll(text, v, func(from, to int) { mark(n, from, to) })
			if tail >= minTruncatedPrefix {
				mark(n, len(text)-tail, len(text))
			}
			if len(text) >= minTruncatedPrefix && len(text) < len(v) && strings.Contains(v, text) {
				mark(n, 0, len(text))
			}
			for k := min(len(v)-1, len(text)); k >= minTruncatedPrefix; k-- {
				if strings.HasPrefix(text, v[len(v)-k:]) {
					mark(n, 0, k)
					break
				}
			}
		}
	}
	if !found {
		return chunks
	}
	out := make([]string, len(chunks))
	at := 0
	for c, chunk := range chunks {
		var b strings.Builder
		for i := 0; i < len(chunk); {
			end := i + 1
			for end < len(chunk) && owner[at+end] == owner[at+i] {
				end++
			}
			if o := owner[at+i]; o == 0 {
				b.WriteString(chunk[i:end])
			} else {
				b.WriteString("[forwarded:" + names[o-1] + "]")
			}
			i = end
		}
		out[c] = b.String()
		at += len(chunk)
	}
	return out
}

// markAll calls mark for the bytes covered by each occurrence of v in text,
// overlapping ones too, each byte once. It returns the length of the longest
// proper prefix of v that ends the text. Knuth-Morris-Pratt, so a repetitive
// value costs no more than any other.
func markAll(text, v string, mark func(from, to int)) (tail int) {
	border := make([]int, len(v)) // longest proper prefix of v[:i+1] that also ends it
	for i, k := 1, 0; i < len(v); i++ {
		for k > 0 && v[i] != v[k] {
			k = border[k-1]
		}
		if v[i] == v[k] {
			k++
		}
		border[i] = k
	}
	k, marked := 0, 0
	for i := range len(text) {
		for k > 0 && text[i] != v[k] {
			k = border[k-1]
		}
		if text[i] == v[k] {
			k++
		}
		if k == len(v) {
			mark(max(marked, i+1-len(v)), i+1)
			marked, k = i+1, border[k-1]
		}
	}
	return k
}
