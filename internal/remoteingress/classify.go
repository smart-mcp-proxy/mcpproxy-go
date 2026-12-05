// Package remoteingress holds the Spec 145 request classification: one pure
// function that decides, once per request and before any other handler,
// whether a request is local or remote (FR-005). It depends on the standard
// library only.
//
// The rule fails closed: a request is local only when it looks exactly like a
// direct local request (strict loopback authority, origin-form target,
// loopback TCP peer, and none of the forwarding or tunnel headers). Any doubt
// makes it remote, and a remote request only ever gets less access.
package remoteingress

import (
	"context"
	"net/http"
	"net/netip"
	"strings"
)

// Signal names the FR-005 rule that classified a request remote.
type Signal string

const (
	// SignalNone: the request is local.
	SignalNone Signal = ""
	// SignalAuthority: FR-005 (a), the authority is not a strict loopback
	// authority, is missing (TCP), or the authorities disagree.
	SignalAuthority Signal = "authority"
	// SignalTarget: FR-005 (b), the request target is not in origin form.
	SignalTarget Signal = "target"
	// SignalPeer: FR-005 (c), the TCP peer is not loopback.
	SignalPeer Signal = "peer"
	// SignalHeader: FR-005 (d), a forwarding or tunnel header is present.
	SignalHeader Signal = "header"
)

// Signals lists every remote signal, for counters.
var Signals = []Signal{SignalAuthority, SignalTarget, SignalPeer, SignalHeader}

// Result is the classification of one request.
type Result struct {
	Remote bool
	Signal Signal
}

// Classify applies FR-005 to r. ipc is true for a request that arrived on the
// Unix socket or Windows named pipe (no TCP peer rule there, and a missing
// authority is local). extraHeaders are client-IP header names that remote
// mode has ever been configured with; their presence also marks a request
// remote. The rules are checked in a fixed order and the first that matches
// is reported.
func Classify(r *http.Request, ipc bool, extraHeaders []string) Result {
	if !authorityIsLocal(r, ipc) {
		return Result{Remote: true, Signal: SignalAuthority}
	}
	if !targetIsOriginForm(r) {
		return Result{Remote: true, Signal: SignalTarget}
	}
	if !ipc && !peerIsLoopback(r.RemoteAddr) {
		return Result{Remote: true, Signal: SignalPeer}
	}
	if HasForwardingHeader(r.Header, extraHeaders) {
		return Result{Remote: true, Signal: SignalHeader}
	}
	return Result{}
}

// authorityIsLocal checks FR-005 (a) on every authority the request carries:
// r.Host (HTTP/1 Host field or absolute-form authority; HTTP/2 :authority, or
// the Host field when :authority is absent) and any Host field left in the
// header map (HTTP/2 keeps it there; HTTP/1 removes it after parsing). All
// must be strict loopback authorities and equal (case-insensitive, no port
// defaulting).
func authorityIsLocal(r *http.Request, ipc bool) bool {
	hostFields, hasHostField := r.Header["Host"]
	if r.Host == "" {
		// Only a truly absent authority on IPC is local: an HTTP/1.0 request
		// without Host. HTTP/1.1 requires the field, so an empty r.Host there
		// means an explicitly empty Host field (Go drops it from the map),
		// which is not a strict loopback authority.
		if !ipc || hasHostField || r.ProtoAtLeast(1, 1) {
			return false
		}
		return true
	}
	if !StrictLoopbackAuthority(r.Host) {
		return false
	}
	if hasHostField {
		if len(hostFields) != 1 {
			return false
		}
		if !strings.EqualFold(hostFields[0], r.Host) {
			return false
		}
	}
	return true
}

// targetIsOriginForm checks FR-005 (b): origin-form ("/path…") only;
// absolute-form, authority-form (CONNECT) and asterisk-form are remote.
func targetIsOriginForm(r *http.Request) bool {
	if r.Method == http.MethodConnect {
		return false
	}
	return strings.HasPrefix(r.RequestURI, "/")
}

// peerIsLoopback checks FR-005 (c) on a TCP peer address.
func peerIsLoopback(remoteAddr string) bool {
	ap, err := netip.ParseAddrPort(remoteAddr)
	if err != nil {
		return false
	}
	return ap.Addr().Unmap().IsLoopback()
}

// forwardingHeaderNames are matched exactly (lower-case, '_' read as '-').
var forwardingHeaderNames = map[string]struct{}{
	"forwarded":                {},
	"via":                      {},
	"x-real-ip":                {},
	"true-client-ip":           {},
	"cdn-loop":                 {},
	"x-forwarded":              {},
	"x-client-ip":              {},
	"x-cluster-client-ip":      {},
	"fastly-client-ip":         {},
	"x-original-forwarded-for": {},
	"x-envoy-external-address": {},
	"x-original-host":          {},
}

// forwardingHeaderPrefixes are matched as prefixes.
var forwardingHeaderPrefixes = []string{"x-forwarded-", "cf-"}

// HasForwardingHeader checks FR-005 (d): any header named Forwarded, Via,
// X-Real-IP, True-Client-IP, CDN-Loop, X-Forwarded-*, CF-*, a few other
// well-known client-address headers, or any of extra. Presence counts,
// whatever the value. Names are compared case-insensitively on the keys as
// stored, with '_' read as '-', so spellings a proxy might pass through
// unchanged are caught too.
func HasForwardingHeader(h http.Header, extra []string) bool {
	for name := range h {
		n := normalizeHeaderName(name)
		if _, ok := forwardingHeaderNames[n]; ok {
			return true
		}
		for _, p := range forwardingHeaderPrefixes {
			if strings.HasPrefix(n, p) {
				return true
			}
		}
		for _, e := range extra {
			if e != "" && n == normalizeHeaderName(e) {
				return true
			}
		}
	}
	return false
}

func normalizeHeaderName(name string) string {
	return strings.ReplaceAll(strings.ToLower(name), "_", "-")
}

// StrictLoopbackAuthority reports whether a is "host" or "host:port" where
// host is exactly "localhost" (case-insensitive), a dotted-decimal IPv4
// literal in 127.0.0.0/8 (four decimal parts, no leading zeros), or "[::1]",
// and port, if present, is 1-5 decimal digits with a value 1-65535. Nothing
// else: no userinfo, trailing dot, subdomain, other IPv6 spelling or
// percent-encoding (FR-005 (a)). It is deliberately not httpx.IsLoopbackHost,
// which accepts forms this rule must refuse.
func StrictLoopbackAuthority(a string) bool {
	host, port := a, ""
	if strings.HasPrefix(a, "[") {
		end := strings.IndexByte(a, ']')
		if end < 0 {
			return false
		}
		host, port = a[:end+1], a[end+1:]
		if port != "" {
			if port[0] != ':' {
				return false
			}
			port = port[1:]
			if port == "" {
				return false
			}
		}
		if host != "[::1]" {
			return false
		}
		return port == "" || validPort(port)
	}
	if i := strings.IndexByte(a, ':'); i >= 0 {
		host, port = a[:i], a[i+1:]
		if port == "" || !validPort(port) {
			return false
		}
	}
	if strings.EqualFold(host, "localhost") {
		return len(host) == len("localhost")
	}
	return loopbackDottedDecimal(host)
}

func validPort(p string) bool {
	if len(p) == 0 || len(p) > 5 {
		return false
	}
	n := 0
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c < '0' || c > '9' {
			return false
		}
		n = n*10 + int(c-'0')
	}
	return n >= 1 && n <= 65535
}

func loopbackDottedDecimal(h string) bool {
	parts := strings.Split(h, ".")
	if len(parts) != 4 {
		return false
	}
	for i, p := range parts {
		if len(p) == 0 || len(p) > 3 || (len(p) > 1 && p[0] == '0') {
			return false
		}
		n := 0
		for j := 0; j < len(p); j++ {
			c := p[j]
			if c < '0' || c > '9' {
				return false
			}
			n = n*10 + int(c-'0')
		}
		if n > 255 {
			return false
		}
		if i == 0 && n != 127 {
			return false
		}
	}
	return true
}

// RemoteCredentialPrefixes are the Spec 145 remote code, access-token and
// refresh-token prefixes (FR-021).
var RemoteCredentialPrefixes = []string{"mcp_rac_", "mcp_rat_", "mcp_rrt_"}

// CarriesRemoteCredential reports whether r carries a remote-prefixed
// credential anywhere a credential is read: any Authorization or X-API-Key
// field, or the query string (the apikey parameter in any spelling, decoded
// or not). FR-021: such a LOCAL request is refused before the local chain,
// so no local fallback ever sees a remote token.
func CarriesRemoteCredential(r *http.Request) bool {
	for name, vals := range r.Header {
		switch normalizeHeaderName(name) {
		case "authorization", "x-api-key":
			for _, v := range vals {
				if containsRemotePrefix(v) {
					return true
				}
			}
		}
	}
	if r.URL != nil && r.URL.RawQuery != "" {
		if containsRemotePrefix(r.URL.RawQuery) {
			return true
		}
		// Decode leniently (a malformed escape elsewhere must not hide a
		// credential) and also check what the query parser recovers.
		if containsRemotePrefix(lenientUnescape(r.URL.RawQuery)) {
			return true
		}
		for k, vs := range r.URL.Query() {
			if containsRemotePrefix(k) {
				return true
			}
			for _, v := range vs {
				if containsRemotePrefix(v) {
					return true
				}
			}
		}
	}
	return false
}

// lenientUnescape decodes every valid %XX escape and '+' and keeps anything
// else as it is.
func lenientUnescape(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '+':
			b.WriteByte(' ')
		case c == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]):
			b.WriteByte(unhex(s[i+1])<<4 | unhex(s[i+2]))
			i += 2
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func isHex(c byte) bool {
	return ('0' <= c && c <= '9') || ('a' <= c && c <= 'f') || ('A' <= c && c <= 'F')
}

func unhex(c byte) byte {
	switch {
	case '0' <= c && c <= '9':
		return c - '0'
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}

func containsRemotePrefix(v string) bool {
	lv := strings.ToLower(v)
	for _, p := range RemoteCredentialPrefixes {
		if strings.Contains(lv, p) {
			return true
		}
	}
	return false
}

type resultKey struct{}

// WithResult records the classification of a request on its context. The
// classification is fixed for the request; no later handler revises it.
func WithResult(ctx context.Context, res Result) context.Context {
	return context.WithValue(ctx, resultKey{}, res)
}

// FromContext returns the classification recorded by the choke point and
// whether one was recorded (none while remote mode was never used).
func FromContext(ctx context.Context) (Result, bool) {
	res, ok := ctx.Value(resultKey{}).(Result)
	return res, ok
}
