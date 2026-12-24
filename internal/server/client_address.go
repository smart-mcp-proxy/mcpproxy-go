package server

import (
	"net/http"
	"net/netip"
	"strings"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/clientaddr"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/remoteingress"
)

// cloudflareClientIPHeader is the header Cloudflare puts the visitor address
// in, for proxied hostnames and tunnels alike, spelled as Cloudflare documents
// it (Go canonicalizes it to Cf-Connecting-Ip).
const cloudflareClientIPHeader = "CF-Connecting-IP"

// tagClientAddress records where an MCP request comes from (Spec 145 FR-050)
// for the session and client records. Display only.
func (s *Server) tagClientAddress(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := resolveClientAddress(r, s.remoteConfig())
		next.ServeHTTP(w, r.WithContext(clientaddr.WithInfo(r.Context(), info)))
	})
}

// resolveClientAddress applies the FR-050 rules in order. A forwarding header
// is read only when the choke point classified the request remote (FR-031) or
// the TCP peer is in trusted_proxies (Spec 107 FR-027); any other forwarding
// header, forgeable by every local process, contributes nothing but the fact
// that it is there.
func resolveClientAddress(r *http.Request, cfg *config.Config) clientaddr.Info {
	peer, peerKnown := peerAddr(r)
	loopback := !peerKnown || peer.IsLoopback()
	forwarding := remoteingress.HasForwardingHeader(r.Header, []string{configuredClientIPHeader(cfg)})

	if res, ok := remoteingress.FromContext(r.Context()); ok && res.Remote {
		if addr, header := remoteReportedAddress(r, cfg); addr != "" {
			return clientaddr.Info{Kind: clientaddr.KindForwarded, Address: addr, Header: header}
		}
		if !loopback && !forwarding {
			return clientaddr.Info{Kind: clientaddr.KindNetwork, Address: peer.String()}
		}
		return clientaddr.Info{Kind: clientaddr.KindForwarded}
	}

	if loopback && !forwarding {
		return clientaddr.Info{Kind: clientaddr.KindLocal}
	}
	if cfg != nil && peerKnown {
		fwd := config.ForwardedHeaders(r, cfg.TrustedProxies)
		if fwd.ClientIPHeader != "" {
			if addr := clientaddr.Canonical(fwd.ClientIP); addr != "" {
				return clientaddr.Info{Kind: clientaddr.KindForwarded, Address: addr, Header: headerLabel(fwd.ClientIPHeader)}
			}
		}
	}
	if loopback {
		return clientaddr.Info{Kind: clientaddr.KindProxy}
	}
	return clientaddr.Info{Kind: clientaddr.KindNetwork, Address: peer.String()}
}

// remoteReportedAddress is the visitor address of a request classified
// remote and the header that reported it. Without a client_ip_header it falls
// back to Cloudflare's own header; that fallback is for display and does not
// reach remoteClientAddr, which rate limits use.
func remoteReportedAddress(r *http.Request, cfg *config.Config) (addr, header string) {
	if name := configuredClientIPHeader(cfg); name != "" {
		return clientaddr.Canonical(remoteClientAddr(r, cfg)), headerLabel(name)
	}
	if vals := r.Header.Values(cloudflareClientIPHeader); len(vals) == 1 {
		return clientaddr.Canonical(vals[0]), cloudflareClientIPHeader
	}
	return "", ""
}

// headerLabel is how a header name is recorded, whatever case it was
// configured in: canonical, with the usual capitals of CF-Connecting-IP,
// X-Real-IP and their like.
func headerLabel(name string) string {
	if strings.EqualFold(name, cloudflareClientIPHeader) {
		return cloudflareClientIPHeader
	}
	name = http.CanonicalHeaderKey(name)
	if base, ok := strings.CutSuffix(name, "-Ip"); ok {
		return base + "-IP"
	}
	return name
}

// peerAddr is the TCP peer without port and zone; ok is false for a socket or
// named-pipe connection.
func peerAddr(r *http.Request) (netip.Addr, bool) {
	if GetConnectionSource(r.Context()) == ConnectionSourceTray {
		return netip.Addr{}, false
	}
	ap, err := netip.ParseAddrPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		return netip.Addr{}, false
	}
	return ap.Addr().WithZone("").Unmap(), true
}
