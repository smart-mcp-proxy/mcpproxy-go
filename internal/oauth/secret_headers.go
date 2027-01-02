package oauth

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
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

// secretHeaderExtraCutPasses is how many prefixes cutEnd removes beyond one per
// form.
const secretHeaderExtraCutPasses = 16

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
	replacer *strings.Replacer   // forms, without fieldNames
	// fieldNames are the forms that are also the plain name of a credential
	// field ("token"); see scrubFieldNames.
	fieldNames []string
}

// NewSecretHeaders builds the masker from the values each header's references
// resolved to, as recorded at resolution time. It returns nil for none.
func NewSecretHeaders(resolved map[string][]string) *SecretHeaders {
	s := &SecretHeaders{names: map[string]struct{}{}}
	seen := map[string]struct{}{}
	add := func(v string) {
		// A bare scheme word is no credential, and the Bearer rule needs it.
		if len(v) < minSecretHeaderScrubLen || strings.EqualFold(v, "bearer") || strings.EqualFold(v, "basic") {
			return
		}
		forms := append(SentValueSpellings(v), url.PathEscape(v))
		for _, form := range forms {
			forms = append(forms, asciiEscaped(form))
		}
		for _, form := range forms {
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
		if slices.Contains(credentialFieldNames, strings.ToLower(form)) {
			s.fieldNames = append(s.fieldNames, form)
			continue
		}
		pairs = append(pairs, form, secretHeaderMask)
	}
	s.replacer = strings.NewReplacer(pairs...)
	return s
}

// asciiEscaped is form with every non-ASCII character as a JSON \u escape, the
// way an ASCII-only encoder (Python's default) writes it.
func asciiEscaped(form string) string {
	var out strings.Builder
	for _, r := range form {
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

// credentialFieldNames are the exact names the name rules mask a value after.
// It holds whole names only: a longer value that merely contains one of these
// words is an ordinary secret.
var credentialFieldNames = append([]string{
	"api_key", "apikey", "api-key", "x-api-key", "access_key", "secret", "secret_key",
	"passwd", "auth", "authorization",
}, sensitiveParams...)

// usedAsFieldName matches what follows a field name, percent-encoded any number
// of times when a URL is nested in another one.
var usedAsFieldName = regexp.MustCompile(`^(?:[=:]|%(?:25)*3[DdAa])`)

// scrubFieldNames removes the values that are also a credential field name,
// except where text uses the word as such a name (`token=…`, `"token": …`).
// Removing it there would hide the name from the name rules that run next, and
// they would then print the credential that follows it.
func (s *SecretHeaders) scrubFieldNames(text string) string {
	for _, name := range s.fieldNames {
		var out strings.Builder
		rest := text
		for {
			i := strings.Index(rest, name)
			if i < 0 {
				break
			}
			end := i + len(name)
			out.WriteString(rest[:i])
			after := strings.TrimLeft(rest[end:], "\"'\\ ")
			if usedAsFieldName.MatchString(after) {
				out.WriteString(name)
			} else {
				out.WriteString(secretHeaderMask)
			}
			rest = rest[end:]
		}
		out.WriteString(rest)
		text = out.String()
	}
	return text
}

func isAuthScheme(v string) bool {
	scheme, _, _ := strings.Cut(v, " ")
	switch strings.ToLower(scheme) {
	case "bearer", "basic", "token", "apikey", "api-key":
		return true
	}
	return false
}

// cutEnd returns where the text to keep ends once the secret prefixes at the
// end of text are removed.
//
// It works inward: removing one prefix can leave another at the end (#2497).
// The passes are bounded by the number of forms plus a fixed number, whatever
// the values' lengths: the upstream writes this text, and an unbounded loop
// would let it both spend CPU on a body made of repeated prefixes and erase the
// whole diagnostic.
func (s *SecretHeaders) cutEnd(text string) int {
	end := len(text)
	for pass := 0; pass < len(s.forms)+secretHeaderExtraCutPasses; pass++ {
		cut := 0
		for _, form := range s.forms {
			for n := min(len(form), end); n >= minSecretHeaderScrubLen && n > cut; n-- {
				if strings.HasSuffix(text[:end], form[:n]) {
					cut = n
					break
				}
			}
		}
		if cut == 0 {
			break
		}
		end -= cut
	}
	if end == len(text) {
		return end
	}
	// A removed prefix may start inside a whole value. The replacer would no
	// longer find that value, so remove the rest of it too, and then the rest of
	// a value this splits in turn. Going back one byte at a time looks at each
	// position once, however many values overlap.
	longest := 0
	for _, form := range s.forms {
		longest = max(longest, len(form))
	}
	for i := end - 1; i >= 0 && i+longest > end; i-- {
		for _, form := range s.forms {
			if i+len(form) > end && strings.HasPrefix(text[i:], form) {
				end = i
				break
			}
		}
	}
	return end
}

// Scrub removes the secret values from text, as sent and in their JSON- and
// URL-escaped spellings, and a value cut off at the end of text.
func (s *SecretHeaders) Scrub(text string) string {
	if s == nil || text == "" {
		return text
	}
	tail := ""
	if len(text) >= secretHeaderCutAt {
		if end := s.cutEnd(text); end < len(text) {
			text, tail = text[:end], secretHeaderMask
		}
	}
	return s.scrubFieldNames(s.replacer.Replace(text)) + tail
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
