package headerfwd

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestScrub(t *testing.T) {
	long := `tenant"42\x`
	s := newSnapshot(map[string]string{"X-User-Id": "alice-wonder", "X-Tenant-Id": long, "X-Short": "ab"})
	allow := []string{"X-User-Id", "X-Tenant-Id", "X-Short"}
	cases := []struct{ name, in string }{
		{"exact", "error for alice-wonder happened"},
		{"json escaped", `{"v":"tenant\"42\\x"}`},
		{"name colon", "X-User-Id: alice-wonder"},
		{"name lower colon", "x-user-id:   alice-wonder"},
		{"json name", `{"X-User-Id" : "alice-wonder"}`},
		{"json name tight", `{"X-User-Id":"alice-wonder"}`},
		{"name equals", "X-User-Id=alice-wonder"},
		{"short value name-anchored", "X-Short: ab"},
		{"short json", `{"X-Short":"ab"}`},
		{"short equals upper", "X-SHORT=ab"},
	}
	for _, c := range cases {
		out := Scrub(c.in, s, allow)
		for _, v := range []string{"alice-wonder", "ab", `tenant"42`, `tenant\"42`} {
			if v == "ab" && !strings.Contains(c.name, "short") {
				continue
			}
			if strings.Contains(out, v) {
				t.Errorf("%s: %q still contains %q -> %q", c.name, c.in, v, out)
			}
		}
		if !strings.Contains(out, "[forwarded:") {
			t.Errorf("%s: no marker in %q", c.name, out)
		}
	}
}

func TestScrubBoundaries(t *testing.T) {
	s := newSnapshot(map[string]string{"X-User-Id": "alice-wonder", "X-Short": "ab"})
	// Short value outside a name-anchored form is not scrubbed (>=4 rule).
	if got := Scrub("about a cab", s, nil); got != "about a cab" {
		t.Errorf("short value scrubbed bare: %q", got)
	}
	// Base64 of the value is NOT caught (documented boundary).
	enc := base64.StdEncoding.EncodeToString([]byte("alice-wonder"))
	if got := Scrub("echo "+enc, s, nil); !strings.Contains(got, enc) {
		t.Errorf("base64 unexpectedly scrubbed: %q", got)
	}
	if Scrub("", s, nil) != "" || Scrub("plain", Snapshot{}, nil) != "plain" {
		t.Error("empty inputs")
	}
	if got := Scrub("no secrets here", s, nil); got != "no secrets here" {
		t.Errorf("changed clean text: %q", got)
	}
}

func TestScrubDollarInValue(t *testing.T) {
	s := newSnapshot(map[string]string{"X-A": "pa$$word1"})
	out := Scrub("X-A: pa$$word1 and pa$$word1", s, nil)
	if strings.Contains(out, "pa$$word1") || !strings.Contains(out, "[forwarded:X-A]") {
		t.Errorf("out = %q", out)
	}
}

// Chunks are consecutive cuts of one text, so a value can straddle them, fill
// whole chunks, or start before the first one or end after the last one.
func TestScrubChunks(t *testing.T) {
	const alnum = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	s := newSnapshot(map[string]string{"X-Token": alnum})
	cut := func(text string, n int) (chunks []string) {
		for len(text) > n {
			chunks, text = append(chunks, text[:n]), text[n:]
		}
		return append(chunks, text)
	}
	const before, after = "== before == ", " == after =="
	for _, size := range []int{10, 20, 30, 200} {
		all := cut(before+alnum+after, size)
		for from := range all {
			for to := from + 1; to <= len(all); to++ {
				page := all[from:to]
				got := ScrubChunks(page, s)
				if len(got) != len(page) {
					t.Fatalf("size %d [%d:%d]: %d chunks, want %d", size, from, to, len(got), len(page))
				}
				joined := strings.Join(got, "")
				for i := 0; i+minTruncatedPrefix <= len(alnum); i++ {
					if strings.Contains(joined, alnum[i:i+minTruncatedPrefix]) {
						t.Errorf("size %d [%d:%d]: %q keeps a part of the value", size, from, to, got)
						break
					}
				}
				if from == 0 && !strings.HasPrefix(joined, before[:min(size, len(before))]) {
					t.Errorf("size %d [%d:%d]: text in front of the value is gone: %q", size, from, to, got)
				}
				if to == len(all) && from == 0 && !strings.HasSuffix(joined, after) {
					t.Errorf("size %d: text behind the value is gone: %q", size, got)
				}
			}
		}
	}

	plain := []string{"nothing to", " see here"}
	if got := ScrubChunks(plain, s); strings.Join(got, "|") != "nothing to| see here" {
		t.Errorf("unrelated chunks changed: %q", got)
	}
	if got := ScrubChunks(nil, s); len(got) != 0 {
		t.Errorf("got %q for no chunks", got)
	}
}

// Matches are found in the uncut text, before anything is masked.
func TestScrubChunks_OverlapsAndShortValues(t *testing.T) {
	for name, tc := range map[string]struct {
		headers map[string]string
		chunks  []string
		gone    []string
	}{
		"overlapping matches": {
			map[string]string{"X-Token": "abcdSECRET-abcd"},
			[]string{"abcdSECRET-abcd", "SECRET-abcd rest"}, []string{"SECRET"},
		},
		"short value behind its name": {
			map[string]string{"X-Pin": "123"},
			[]string{"X-Pin: 1", "23 rest"}, []string{"1", "23"},
		},
		"value that is its own name": {
			map[string]string{"X-X": "X-X"},
			[]string{"X-X:X-X:X-", "X rest"}, []string{"|X rest"},
		},
		"name that is a value itself": {
			map[string]string{"X-Field": "X-Pin", "X-Pin": "123"},
			[]string{"X-Pin: 123 rest", " more"}, []string{"123"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := strings.Join(ScrubChunks(tc.chunks, newSnapshot(tc.headers)), "|")
			for _, g := range tc.gone {
				if strings.Contains(got, g) {
					t.Errorf("%q still has %q", got, g)
				}
			}
			if !strings.Contains(got, " rest") {
				t.Errorf("text behind the value is gone: %q", got)
			}
		})
	}
}

// Every match overlaps the next one; the cost stays linear in the text.
func TestScrubChunks_RepetitiveValue(t *testing.T) {
	s := newSnapshot(map[string]string{"X-Token": strings.Repeat("a", 4096)})
	chunks := make([]string, 1000)
	for i := range chunks {
		chunks[i] = strings.Repeat("a", 1000)
	}
	got := ScrubChunks(chunks, s)
	if strings.Contains(strings.Join(got, ""), "aa") {
		t.Error("part of the value is left")
	}
}
