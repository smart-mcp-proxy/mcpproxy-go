package oauth

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"unicode/utf16"
)

// minSecretHeaderScrubLen is the shortest secret value removed from free text.
// Shorter ones (1-3 characters) occur by chance in ordinary messages, status
// codes included, and removing them would garble every error. It matches the
// limit for forwarded headers (headerfwd.Scrub). The header itself is masked
// in trace output whatever its length.
const minSecretHeaderScrubLen = 4

// secretHeaderCutAt is the size from which text may have been cut in the
// middle of a value: mcp-go reads at most 64 KiB of an HTTP error body. Only
// such text is checked for the leading part of a value at its end.
const secretHeaderCutAt = 64 << 10

const secretHeaderMask = "[REDACTED]"

// SecretHeaders masks the headers of one upstream whose value came from a
// secret reference (${keyring:}, ${env:}, ${file:}). It goes by where the value
// came from, so it also covers credentials no name or pattern rule recognises
// (issue #2396). It is best-effort for transformed echoes (base64, hashing).
//
// It holds the resolved values: it lives in memory next to the resolved config
// and prints nothing about them. A nil *SecretHeaders masks nothing.
type SecretHeaders struct {
	names    map[string]struct{} // canonical header names
	forms    []string            // every spelling to remove, longest first
	replacer *strings.Replacer
}

// NewSecretHeaders builds the masker from the values each header's references
// resolved to, as recorded at resolution time. It returns nil for none.
func NewSecretHeaders(resolved map[string][]string) *SecretHeaders {
	s := &SecretHeaders{names: map[string]struct{}{}}
	seen := map[string]struct{}{}
	add := func(v string) {
		// A value that is itself the name of a credential field ("token") is no
		// credential, and removing it would hide that name from the name rules
		// that mask what follows it.
		if len(v) < minSecretHeaderScrubLen || slices.Contains(sensitiveParams, strings.ToLower(v)) {
			return
		}
		for _, form := range append(SentValueSpellings(v), url.PathEscape(v), asciiJSONSpelling(v)) {
			if _, ok := seen[form]; !ok {
				seen[form] = struct{}{}
				s.forms = append(s.forms, form)
			}
		}
	}
	for name, values := range resolved {
		if len(values) == 0 {
			continue
		}
		s.names[http.CanonicalHeaderKey(name)] = struct{}{}
		for _, v := range values {
			// net/http sends the value trimmed.
			v = strings.TrimSpace(v)
			add(v)
			// "Bearer <token>" stored as one secret: the token alone is one too.
			if _, credential, ok := strings.Cut(v, " "); ok && isAuthScheme(v) {
				add(strings.TrimSpace(credential))
			}
		}
	}
	if len(s.names) == 0 {
		return nil
	}
	// Longest first: a value may contain another one.
	sort.Slice(s.forms, func(i, j int) bool {
		if len(s.forms[i]) != len(s.forms[j]) {
			return len(s.forms[i]) > len(s.forms[j])
		}
		return s.forms[i] < s.forms[j]
	})
	pairs := make([]string, 0, 2*len(s.forms))
	for _, form := range s.forms {
		pairs = append(pairs, form, secretHeaderMask)
	}
	s.replacer = strings.NewReplacer(pairs...)
	return s
}

// asciiJSONSpelling is v inside a JSON string from an encoder that escapes all
// non-ASCII characters (Python's default). It adds nothing for an ASCII value.
func asciiJSONSpelling(v string) string {
	b, err := json.Marshal(v)
	if err != nil || len(b) < 2 {
		return v
	}
	var out strings.Builder
	for _, r := range string(b[1 : len(b)-1]) {
		switch {
		case r < 0x80:
			out.WriteRune(r)
		case r > 0xFFFF:
			hi, lo := utf16.EncodeRune(r)
			fmt.Fprintf(&out, `\u%04x\u%04x`, hi, lo)
		default:
			fmt.Fprintf(&out, `\u%04x`, r)
		}
	}
	return out.String()
}

func isAuthScheme(v string) bool {
	scheme, _, _ := strings.Cut(v, " ")
	switch strings.ToLower(scheme) {
	case "bearer", "basic", "token", "apikey", "api-key":
		return true
	}
	return false
}

// Scrub removes the secret values from text, as sent and in their JSON- and
// URL-escaped spellings, and a value cut off at the end of text.
func (s *SecretHeaders) Scrub(text string) string {
	if s == nil || text == "" {
		return text
	}
	whole := len(text)
	text = s.replacer.Replace(text)
	if whole < secretHeaderCutAt {
		return text
	}
	cut := 0
	for _, form := range s.forms {
		for n := min(len(form)-1, len(text)); n >= minSecretHeaderScrubLen && n > cut; n-- {
			if strings.HasSuffix(text, form[:n]) {
				cut = n
				break
			}
		}
	}
	if cut > 0 {
		text = text[:len(text)-cut] + secretHeaderMask
	}
	return text
}

// Scrubber returns Scrub as a function, or nil when there is nothing to scrub.
func (s *SecretHeaders) Scrubber() func(string) string {
	if s == nil {
		return nil
	}
	return s.Scrub
}

// Mask returns h with the whole value of every secret-backed header replaced,
// copying it only when one is present.
func (s *SecretHeaders) Mask(h http.Header) http.Header {
	if s == nil {
		return h
	}
	var c http.Header
	for name := range h {
		if _, ok := s.names[http.CanonicalHeaderKey(name)]; !ok {
			continue
		}
		if c == nil {
			c = h.Clone()
		}
		c[name] = []string{secretHeaderMask}
	}
	if c == nil {
		return h
	}
	return c
}

// Format prints a fixed text for every verb, so the values cannot reach a log
// through a struct that holds a SecretHeaders.
func (s *SecretHeaders) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, "secret_headers{…}")
}
