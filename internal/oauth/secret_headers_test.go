package oauth

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSecretHeaders_Scrub(t *testing.T) {
	const v = `pa/ss "x" & y`
	s := NewSecretHeaders(map[string][]string{
		"x-a": {v},
		"x-b": {"value-one", "value-one-longer"},
		"x-c": {"abc"},
		"x-d": {"Bearer tok-in-scheme"},
		"x-e": {" padded-value\t"},
		"x-f": {"two words"},
		"x-g": {"café-😀"},
		"x-h": {"Token"},
		"x-i": {"token"},
		"x-j": {"password", "api_key"},
		"x-k": {"café&blue"},
	})
	for in, want := range map[string]string{
		"got " + v:                       "got [REDACTED]",
		`{"m":"pa/ss \"x\" \u0026 y"}`:   `{"m":"[REDACTED]"}`,
		`{"m":"pa\/ss \"x\" & y"}`:       `{"m":"[REDACTED]"}`,
		"q=pa%2Fss+%22x%22+%26+y":        "q=[REDACTED]",
		"p/pa%2Fss%20%22x%22%20&%20y":    "p/[REDACTED]",
		"value-one-longer value-one":     "[REDACTED] [REDACTED]",
		"code abc 401":                   "code abc 401", // below the minimum length
		"bad tok-in-scheme":              "bad [REDACTED]",
		"padded-value":                   "[REDACTED]",
		"many words":                     "many words",       // not an auth scheme
		"short padded-val":               "short padded-val", // not cut: far below the body limit
		`{"m":"caf\u00e9-\ud83d\ude00"}`: `{"m":"[REDACTED]"}`,
		"?token=opaque":                  "?token=opaque", // left for the name rule
		"rejected password":              "rejected [REDACTED]",
		"u=a%3Fapi_key%3Dopaque":         "u=a%3Fapi_key%3Dopaque",
		"password=opaque":                "password=opaque",
		`{"api_key": "opaque"}`:          `{"api_key": "opaque"}`,
		`{"m":"caf\u00e9&blue"}`:         `{"m":"[REDACTED]"}`,
		`{"m":"caf\u00e9\u0026blue"}`:    `{"m":"[REDACTED]"}`,
		"nothing here":                   "nothing here",
	} {
		assert.Equal(t, want, s.Scrub(in), in)
	}
}

func TestSecretHeaders_Mask(t *testing.T) {
	s := NewSecretHeaders(map[string][]string{"x-short": {"ab"}, "X-None": nil})
	h := http.Header{"X-Short": {"ab"}, "X-None": {"literal"}}
	got := s.Mask(h)
	assert.Equal(t, http.Header{"X-Short": {"[REDACTED]"}, "X-None": {"literal"}}, got)
	assert.Equal(t, "ab", h.Get("X-Short"), "the request header itself is not modified")
}

func TestSecretHeaders_NilMasksNothing(t *testing.T) {
	s := NewSecretHeaders(map[string][]string{"X-A": nil})
	require.Nil(t, s)
	assert.Nil(t, s.Scrubber())
	assert.Equal(t, "text", s.Scrub("text"))
	h := http.Header{"X-A": {"v"}}
	assert.Equal(t, h, s.Mask(h))
}

func TestSecretHeaders_NeverPrintsValues(t *testing.T) {
	s := NewSecretHeaders(map[string][]string{"X-A": {"hidden-value"}})
	holder := struct{ S *SecretHeaders }{s}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
		assert.NotContains(t, fmt.Sprintf(verb, s), "hidden", verb)
		assert.NotContains(t, fmt.Sprintf(verb, holder), "hidden", verb)
	}
	b, err := json.Marshal(holder)
	require.NoError(t, err)
	assert.False(t, strings.Contains(string(b), "hidden"))
}

func TestSecretHeaders_ScrubsAValueCutAtTheBodyLimit(t *testing.T) {
	s := NewSecretHeaders(map[string][]string{"X-A": {"hidden77"}, "X-B": {"abcd", "abcdefghij"}})
	filler := strings.Repeat("x", secretHeaderCutAt)
	assert.Equal(t, filler+"[REDACTED]", s.Scrub(filler+"hidden7"))
	assert.Equal(t, filler+"[REDACTED]", s.Scrub(filler+"hidden77"))
	assert.Equal(t, filler+"[REDACTED]", s.Scrub(filler+"abcdefghi"), "a shorter value must not split a cut longer one")
}

func TestSecretHeaders_ScrubsOverlappingValuesAtTheBodyLimit(t *testing.T) {
	// Two secrets that both have partial prefixes at the 64 KiB cut. A single
	// pass only strips the last one; the loop is needed to remove the earlier
	// one that is left exposed after the first strip.
	s := NewSecretHeaders(map[string][]string{"X-A": {"AAAAAAAA"}, "X-B": {"BBBBBBBB"}})
	filler := strings.Repeat("x", secretHeaderCutAt-14)
	// 7 B's followed by 7 A's: both secrets are present but truncated.
	assert.Equal(t, filler+"[REDACTED]", s.Scrub(filler+"BBBBBBB"+"AAAAAAA"))
	// Same but with the order reversed.
	assert.Equal(t, filler+"[REDACTED]", s.Scrub(filler+"AAAAAAA"+"BBBBBBB"))
}

func TestSecretHeaders_ScrubsAValueSplitByALongerCutOne(t *testing.T) {
	// The whole of the first value is in the text and its end is also the
	// start of the second, which the body limit cut. Removing the cut value
	// splits the first one, so its start has to go too.
	s := NewSecretHeaders(map[string][]string{"X-A": {"AAAAAAAZZZ"}, "X-B": {"QQQQQAAAA"}})
	filler := strings.Repeat("x", secretHeaderCutAt-12)
	assert.Equal(t, filler+"[REDACTED]", s.Scrub(filler+"QQQQQ"+"AAAAAAA"))
}

func TestSecretHeaders_ScrubsAdjacentPrefixesAtTheBodyLimit(t *testing.T) {
	// Review of #2513: prefixes of the same secrets sit next to each other
	// at the cut. One prefix per pass, stopped after len(forms)+1 passes,
	// left the leading "12345".
	s := NewSecretHeaders(map[string][]string{"X-A": {"ABCDEFGX"}, "X-B": {"12345ABCD"}})
	const end = "12345ABCDEFGABCDEABCD"
	filler := strings.Repeat("x", secretHeaderCutAt-len(end))
	got := s.Scrub(filler + end)
	assert.Equal(t, filler+"[REDACTED]", got)
	assert.NotContains(t, got, "12345")
	assert.NotContains(t, got, "ABCD")
}

func TestSecretHeaders_CutScanNeverSplitsAWholeValue(t *testing.T) {
	for name, tc := range map[string]struct {
		secrets []string
		end     string
	}{
		// The last prefix, ABCDEFG, starts inside the whole 123456AB.
		"prefixes reach into a whole value": {[]string{"ABCDEFGZ", "123456AB"}, "123456ABCDEFGABCDABCDABCD"},
		// What the strip leaves of 12ABCD is too short to be found as a prefix.
		"short rest of a whole value": {[]string{"ABCDEFGH", "12ABCD"}, "12ABCDEFG"},
		// 12ABCD is split, and removing it whole would split zyx1 in turn.
		"two whole values overlap": {[]string{"ABCDEFGH", "12ABCD", "zyx1"}, "zyx12ABCDEFG"},
	} {
		t.Run(name, func(t *testing.T) {
			s := NewSecretHeaders(map[string][]string{"X-A": tc.secrets})
			filler := strings.Repeat("x", secretHeaderCutAt-len(tc.end))
			assert.Equal(t, filler+"[REDACTED]", s.Scrub(filler+tc.end))
		})
	}
}

func TestSecretHeaders_CutScanRunsOutInsideAWholeValue(t *testing.T) {
	// More prefixes than the scan removes, each one reaching into a whole value
	// (1234ABCD): wherever it stops, no part of that value may stay.
	s := NewSecretHeaders(map[string][]string{"X-A": {"ABCDEFGZ", "1234ABCD"}})
	body := strings.Repeat("1234ABCDEFG", secretHeaderCutAt/11+1)
	// The two ends make an odd and an even number of prefixes, so one of them
	// stops the scan between 1234 and ABCDEFG.
	for _, end := range []string{"", "1234"} {
		got := s.Scrub(body + end)
		assert.False(t, strings.Contains(got, "1234"), "end %q", end)
		assert.False(t, strings.Contains(got, "ABCD"), "end %q", end)
		assert.Greater(t, strings.Count(got, "[REDACTED]EFG"), 5000, "the text between the values must survive")
	}
}

func TestSecretHeaders_CutScanBoundIgnoresTheValueLength(t *testing.T) {
	// One long value must not let a body made of its first bytes be erased.
	s := NewSecretHeaders(map[string][]string{"X-A": {"WARN" + strings.Repeat("Z", 32764)}})
	out := s.Scrub(strings.Repeat("WARN", secretHeaderCutAt/4))
	assert.Greater(t, len(out), secretHeaderCutAt-1024, "the diagnostic must survive")
	assert.True(t, strings.HasSuffix(out, "[REDACTED]"))
}

func BenchmarkSecretHeaders_CutScanOverlappingValues(b *testing.B) {
	// Every step back splits another AAAA; the long value never matches. The
	// scan must not search the long value's whole reach again at each step.
	s := NewSecretHeaders(map[string][]string{"X-A": {"AAAA", "AAB" + strings.Repeat("Z", 32765)}})
	body := strings.Repeat("A", secretHeaderCutAt)
	for b.Loop() {
		s.Scrub(body)
	}
}

func TestSecretHeaders_CutScanIsBounded(t *testing.T) {
	// An upstream controls the body. One made only of a value's first bytes
	// must not be consumed whole.
	s := NewSecretHeaders(map[string][]string{"X-A": {"0000ZZZZ"}})
	out := s.Scrub(strings.Repeat("0", secretHeaderCutAt))
	assert.Greater(t, len(out), secretHeaderCutAt/2, "the diagnostic must survive")
	assert.True(t, strings.HasSuffix(out, "[REDACTED]"))
}

func TestSecretHeaders_ScrubsAValueThatOverlapsItselfAtTheBodyLimit(t *testing.T) {
	s := NewSecretHeaders(map[string][]string{"X-A": {"ABCDEABCD"}})
	filler := strings.Repeat("x", secretHeaderCutAt)
	assert.Equal(t, filler+"[REDACTED]", s.Scrub(filler+"ABCDEABCDE"))
}

func TestSecretHeaders_ScrubsEveryOccurrenceOfAFieldNameValue(t *testing.T) {
	s := NewSecretHeaders(map[string][]string{"X-A": {"password"}})
	assert.Equal(t, "rejected [REDACTED], retry with [REDACTED] or [REDACTED]",
		s.Scrub("rejected password, retry with password or password"))
}
