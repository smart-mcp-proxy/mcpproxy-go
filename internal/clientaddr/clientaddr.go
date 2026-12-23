// Package clientaddr holds the client address value of Spec 145 FR-050: where
// an MCP client connects from, as shown to the administrator.
//
// It is display and record keeping only. A forwarded address is whatever a
// proxy (or a process pretending to be one) wrote, so nothing may use this
// value to authorize, classify or rate limit a request (FR-051).
package clientaddr

import (
	"context"
	"net/netip"
	"strings"
)

// Kinds of a client address.
const (
	// KindLocal: a direct loopback connection, the Unix socket or the named
	// pipe.
	KindLocal = "local"
	// KindProxy: a local connection that carries forwarding headers nobody
	// was configured to trust. The headers' values are not recorded.
	KindProxy = "proxy"
	// KindNetwork: a direct connection from another machine; Address is the
	// TCP peer.
	KindNetwork = "network"
	// KindForwarded: the request came through a tunnel or a trusted proxy.
	// Address is what Header reported, or empty when it named no address.
	KindForwarded = "forwarded"
)

// Info is where a client connects from.
type Info struct {
	// Kind is local, proxy, network or forwarded.
	Kind string `json:"kind" enums:"local,proxy,network,forwarded"`
	// Address is the canonical IP address (no port, no zone); empty for
	// local and proxy, and for forwarded when no address was reported.
	Address string `json:"address,omitempty"`
	// Header names the header Address was read from (forwarded only). The
	// address is that proxy's report, not a verified fact.
	Header string `json:"header,omitempty"`
}

// Equal reports whether a and b are the same value; two nils are equal.
func Equal(a, b *Info) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Canonical parses one IP address and returns its canonical text: RFC 5952
// for IPv6, an IPv4-mapped address as IPv4, no zone. Anything else is "".
func Canonical(s string) string {
	a, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil {
		return ""
	}
	return a.WithZone("").Unmap().String()
}

type ctxKey struct{}

// WithInfo records the client address of a request on its context.
func WithInfo(ctx context.Context, info Info) context.Context {
	return context.WithValue(ctx, ctxKey{}, info)
}

// FromContext returns the recorded client address, or nil when the request
// did not arrive over HTTP or the socket (stdio, internal calls).
func FromContext(ctx context.Context) *Info {
	info, ok := ctx.Value(ctxKey{}).(Info)
	if !ok || info.Kind == "" {
		return nil
	}
	return &info
}
