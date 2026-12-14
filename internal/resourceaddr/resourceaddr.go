// Package resourceaddr is the address codec of Spec 139 (upstream resources).
//
// On aggregated surfaces every upstream resource URI is exposed as
//
//	mcpproxy://upstream/<server>/<original-uri>
//
// where <server> is the server name with every byte outside the RFC 3986
// unreserved set percent-encoded (uppercase hex) and <original-uri> is the
// upstream URI byte for byte. Templates get the same prefix in front of the
// upstream pattern; the prefix holds no RFC 6570 expression characters, so
// filling the prefixed template yields the prefix followed by what the
// upstream template yields. Decoding accepts only the canonical form.
//
// The package is a pure leaf: stdlib only.
package resourceaddr

import "strings"

// Prefix starts every proxied address.
const Prefix = "mcpproxy://upstream/"

// SkillScheme is the Spec 125 skills extension namespace. Skill files are
// never offered through the plain resource path.
const SkillScheme = "skill://"

const upperHex = "0123456789ABCDEF"

func unreserved(c byte) bool {
	return 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' ||
		c == '-' || c == '.' || c == '_' || c == '~'
}

// escape percent-encodes every byte of s outside the unreserved set.
func escape(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if unreserved(c) {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(upperHex[c>>4])
		b.WriteByte(upperHex[c&0x0F])
	}
	return b.String()
}

func unhex(c byte) (byte, bool) {
	switch {
	case '0' <= c && c <= '9':
		return c - '0', true
	case 'A' <= c && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false // lowercase hex is not canonical
}

// unescape decodes a canonical segment; ok is false for any other form.
func unescape(seg string) (string, bool) {
	var b strings.Builder
	b.Grow(len(seg))
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if c != '%' {
			if !unreserved(c) {
				return "", false
			}
			b.WriteByte(c)
			continue
		}
		if i+2 >= len(seg) {
			return "", false
		}
		hi, ok1 := unhex(seg[i+1])
		lo, ok2 := unhex(seg[i+2])
		if !ok1 || !ok2 {
			return "", false
		}
		v := hi<<4 | lo
		if unreserved(v) {
			return "", false // an encoded unreserved byte is not canonical
		}
		b.WriteByte(v)
		i += 2
	}
	return b.String(), true
}

// ServerPrefix is the address prefix of one server's resources.
func ServerPrefix(server string) string {
	return Prefix + escape(server) + "/"
}

// Encode returns the proxied address of an upstream resource.
func Encode(server, uri string) string {
	return ServerPrefix(server) + uri
}

// PrefixTemplate returns the proxied form of an upstream URI template.
func PrefixTemplate(server, pattern string) string {
	return ServerPrefix(server) + pattern
}

// Decode splits a proxied address into its server and original URI. It
// accepts only what Encode produces for a non-empty server and URI.
func Decode(addr string) (server, uri string, ok bool) {
	rest, found := strings.CutPrefix(addr, Prefix)
	if !found {
		return "", "", false
	}
	seg, original, found := strings.Cut(rest, "/")
	if !found || seg == "" || original == "" {
		return "", "", false
	}
	server, ok = unescape(seg)
	if !ok {
		return "", "", false
	}
	return server, original, true
}

// IsSkillAddress reports whether uri is in the skills extension namespace.
// URI schemes are case-insensitive, so the comparison is too.
func IsSkillAddress(uri string) bool {
	return len(uri) >= len(SkillScheme) && strings.EqualFold(uri[:len(SkillScheme)], SkillScheme)
}

// IsSkillTemplate reports whether filling pattern can yield an address in
// the skills namespace: its literal head (the text before the first
// expression) already starts with skill://, or is a prefix of skill:// and
// is followed by an expression that could complete it.
func IsSkillTemplate(pattern string) bool {
	head, _, hasExpr := strings.Cut(pattern, "{")
	if IsSkillAddress(head) {
		return true
	}
	if !hasExpr || len(head) >= len(SkillScheme) {
		return false
	}
	return strings.EqualFold(head, SkillScheme[:len(head)])
}

// pathByte reports bytes an upstream URI may carry once it sits in the path
// (and query/fragment) of a proxied address: RFC 3986 unreserved, sub-delims,
// ":", "@", "/", "?", "#" and "%" (escapes). "[" and "]" (valid only in an
// authority), spaces, controls and non-ASCII bytes are not.
func pathByte(c byte) bool {
	if unreserved(c) {
		return true
	}
	return strings.IndexByte(":/?#@!$&'()*+,;=%", c) >= 0
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

// validLiteral checks one literal run of an upstream URI or template.
func validLiteral(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !pathByte(c) {
			return false
		}
		if c == '%' && (i+2 >= len(s) || !isHex(s[i+1]) || !isHex(s[i+2])) {
			return false
		}
	}
	return true
}

// ValidOriginal reports whether uri can be exposed under the prefix as a
// valid URI. Upstream URIs that cannot (for example an IPv6 authority such as
// https://[::1]/doc) are not published.
func ValidOriginal(uri string) bool {
	return uri != "" && validLiteral(uri)
}

// ValidTemplate is ValidOriginal for an RFC 6570 template: the literal text
// outside expressions must be valid; expressions are checked by the template
// parser.
func ValidTemplate(pattern string) bool {
	if pattern == "" {
		return false
	}
	rest := pattern
	for rest != "" {
		open := strings.IndexByte(rest, '{')
		if open < 0 {
			return strings.IndexByte(rest, '}') < 0 && validLiteral(rest)
		}
		if strings.IndexByte(rest[:open], '}') >= 0 || !validLiteral(rest[:open]) {
			return false
		}
		end := strings.IndexByte(rest[open:], '}')
		if end <= 1 || strings.IndexByte(rest[open+1:open+end], '{') >= 0 {
			return false
		}
		rest = rest[open+end+1:]
	}
	return true
}
