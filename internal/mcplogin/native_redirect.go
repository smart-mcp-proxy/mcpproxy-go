package mcplogin

import (
	"net/url"
	"strconv"
	"strings"
)

// NativeRedirect is a loopback redirect URI of a desktop (native) remote
// client (Spec 145 "Desktop clients", RFC 8252 §7.3): the browser returns to a
// listener on the client's own machine. Only three spellings of the host are
// accepted, exactly as written: 127.0.0.1, [::1] and localhost.
type NativeRedirect struct {
	// Host is "127.0.0.1", "[::1]" or "localhost".
	Host string
	// Port is 1..65535, or 0 when the URI names none.
	Port int
	// PathQuery is the path, starting with "/". A query is refused: the
	// known desktop clients use none, and one would let a registration
	// smuggle parameters next to code, state and iss.
	PathQuery string
}

// MaxNativeRedirectLen caps the length of one native redirect URI.
const MaxNativeRedirectLen = 512

var nativeRedirectHosts = []string{"127.0.0.1", "[::1]", "localhost"}

// String returns the URI: http://host[:port]pathquery.
func (n NativeRedirect) String() string {
	var b strings.Builder
	b.WriteString("http://")
	b.WriteString(n.Host)
	if n.Port != 0 {
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(n.Port))
	}
	b.WriteString(n.PathQuery)
	return b.String()
}

// sameExceptPort reports whether two native redirects differ by port at most.
func (n NativeRedirect) sameExceptPort(o NativeRedirect) bool {
	return n.Host == o.Host && n.PathQuery == o.PathQuery
}

// IsNativeRedirectForm reports whether raw is written as an http URI, i.e.
// whether the native-redirect rule (and not the https allow-list) decides it.
func IsNativeRedirectForm(raw string) bool {
	return len(raw) >= 7 && strings.EqualFold(raw[:7], "http://")
}

// ParseNativeRedirect parses raw strictly. It is a byte-level parser, so no
// URL library normalisation (case, numeric hosts, dot segments, userinfo) can
// make two spellings mean different things; net/url must then agree with it.
func ParseNativeRedirect(raw string) (NativeRedirect, bool) {
	if len(raw) > MaxNativeRedirectLen || !strings.HasPrefix(raw, "http://") {
		return NativeRedirect{}, false
	}
	rest := raw[len("http://"):]
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		return NativeRedirect{}, false
	}
	authority, pathQuery := rest[:slash], rest[slash:]
	host, portStr, hasPort := authority, "", false
	if strings.HasPrefix(authority, "[") {
		end := strings.IndexByte(authority, ']')
		if end < 0 {
			return NativeRedirect{}, false
		}
		host = authority[:end+1]
		if tail := authority[end+1:]; tail != "" {
			if tail[0] != ':' {
				return NativeRedirect{}, false
			}
			portStr, hasPort = tail[1:], true
		}
	} else if i := strings.IndexByte(authority, ':'); i >= 0 {
		host, portStr, hasPort = authority[:i], authority[i+1:], true
	}
	if !isNativeHost(host) {
		return NativeRedirect{}, false
	}
	port := 0
	if hasPort {
		p, ok := parsePort(portStr)
		if !ok {
			return NativeRedirect{}, false
		}
		port = p
	}
	if !validPathQuery(pathQuery) {
		return NativeRedirect{}, false
	}
	// net/url must read the same authority and no userinfo, fragment or
	// opaque part: a guard against any parser differential.
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Host != authority || u.User != nil || u.Opaque != "" ||
		u.Fragment != "" || u.Hostname() != strings.Trim(host, "[]") {
		return NativeRedirect{}, false
	}
	return NativeRedirect{Host: host, Port: port, PathQuery: pathQuery}, true
}

func isNativeHost(h string) bool {
	for _, a := range nativeRedirectHosts {
		if h == a {
			return true
		}
	}
	return false
}

// parsePort accepts 1..65535 in decimal without sign or leading zero.
func parsePort(s string) (int, bool) {
	if s == "" || len(s) > 5 || s[0] == '0' {
		return 0, false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	if n < 1 || n > 65535 {
		return 0, false
	}
	return n, true
}

// validPathQuery checks "/path": RFC 3986 pchar characters only,
// well-formed percent-encoding, no query, no fragment, no dot segment and no
// empty first segment.
func validPathQuery(pq string) bool {
	if !strings.HasPrefix(pq, "/") || strings.HasPrefix(pq, "//") || strings.ContainsAny(pq, "?#") {
		return false
	}
	for i := 0; i < len(pq); i++ {
		c := pq[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("-._~!$&'()*+,;=:@/?", c) >= 0:
		case c == '%':
			if i+2 >= len(pq) || !isHex(pq[i+1]) || !isHex(pq[i+2]) {
				return false
			}
			i += 2
		default:
			return false
		}
	}
	path := pq
	if q := strings.IndexByte(pq, '?'); q >= 0 {
		path = pq[:q]
	}
	for _, seg := range strings.Split(path, "/") {
		if seg == "." || seg == ".." || strings.EqualFold(seg, "%2e") || strings.EqualFold(seg, "%2e%2e") ||
			strings.EqualFold(seg, ".%2e") || strings.EqualFold(seg, "%2e.") {
			return false
		}
	}
	return true
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// MatchNativeRedirect finds the registered native redirect that presented
// stands for: same host spelling and the same path byte for byte,
// any port (RFC 8252 §7.3). The returned target is rebuilt from the
// registered entry with the presented port; no other byte of presented is
// used. https entries are never matched here.
func MatchNativeRedirect(registered []string, presented string) (string, bool) {
	p, ok := ParseNativeRedirect(presented)
	if !ok {
		return "", false
	}
	for _, reg := range registered {
		r, ok := ParseNativeRedirect(reg)
		if !ok || !r.sameExceptPort(p) {
			continue
		}
		return NativeRedirect{Host: r.Host, Port: p.Port, PathQuery: r.PathQuery}.String(), true
	}
	return "", false
}
