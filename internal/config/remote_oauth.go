package config

import (
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// RemoteOAuthConfig is the Spec 145 remote mode: browser login through a
// tunnel the user runs, on the existing listener (FR-001). Personal edition
// only; it requires mcp_oauth_enabled (FR-002). Every field is live (FR-004).
//
// While remote mode is on, every request is classified before routing, and a
// request classified remote reaches only the remote allow-list
// (internal/server/remote_ingress.go).
type RemoteOAuthConfig struct {
	// Enabled switches remote mode on. Default false.
	Enabled bool `json:"enabled,omitempty" mapstructure:"enabled"`
	// PublicOrigin is the public HTTPS origin of the tunnel
	// (https://host[:port], no path, query, fragment or userinfo; the host is
	// not a loopback name or address). It is the issuer and the prefix of
	// every remote resource; request headers are never used for them (FR-010).
	PublicOrigin string `json:"public_origin,omitempty" mapstructure:"public-origin"`
	// RedirectURIs is the exact allow-list for remote client registrations
	// (FR-026). Nil means the default list; an explicit empty list is an
	// error while remote mode is on.
	RedirectURIs []string `json:"redirect_uris,omitempty" mapstructure:"redirect-uris"`
	// ClientIPHeader optionally names the header that carries the visitor
	// address (e.g. CF-Connecting-IP), used for per-address budgets and
	// display only (FR-031). Its presence also marks a request remote, and
	// every name it ever held keeps doing so (FR-025a).
	ClientIPHeader string `json:"client_ip_header,omitempty" mapstructure:"client-ip-header"`
}

// Process-only environment overrides of remote mode (Spec 145 FR-001).
const (
	EnvRemoteOAuthEnabled      = "MCPPROXY_REMOTE_OAUTH_ENABLED"
	EnvRemoteOAuthPublicOrigin = "MCPPROXY_REMOTE_OAUTH_PUBLIC_ORIGIN"
)

// DefaultRemoteOAuthRedirectURIs is the default redirect allow-list (FR-026).
// The inferred https://claude.com/api/mcp/auth_callback is not included: the
// spec ships it only once it is confirmed.
var DefaultRemoteOAuthRedirectURIs = []string{
	"https://chatgpt.com/connector_platform_oauth_redirect",
	"https://claude.ai/api/mcp/auth_callback",
}

// RemoteOAuthEnabled reports whether remote mode is switched on in c.
func (c *Config) RemoteOAuthEnabled() bool {
	return c != nil && c.RemoteOAuth != nil && c.RemoteOAuth.Enabled
}

// EffectiveRedirectURIs returns the configured allow-list, or the default list
// when the field is absent.
func (r *RemoteOAuthConfig) EffectiveRedirectURIs() []string {
	if r == nil || r.RedirectURIs == nil {
		return append([]string(nil), DefaultRemoteOAuthRedirectURIs...)
	}
	return append([]string(nil), r.RedirectURIs...)
}

// NormalizedPublicOrigin returns the configured origin with the scheme and host
// lower-cased and no trailing slash ("" when invalid or absent).
func (r *RemoteOAuthConfig) NormalizedPublicOrigin() string {
	if r == nil {
		return ""
	}
	o, err := normalizePublicOrigin(r.PublicOrigin)
	if err != nil {
		return ""
	}
	return o
}

// remoteOAuthErrors validates the remote_oauth block (FR-001, FR-002). The
// header name is checked even while remote mode is off, since a name once
// configured keeps classifying requests (FR-025a); the rest is checked only
// when remote mode is on.
func (c *Config) remoteOAuthErrors() []ValidationError {
	r := c.RemoteOAuth
	if r == nil {
		return nil
	}
	var errs []ValidationError
	if r.ClientIPHeader != "" {
		if msg := clientIPHeaderProblem(r.ClientIPHeader); msg != "" {
			errs = append(errs, ValidationError{Field: "remote_oauth.client_ip_header", Message: msg})
		}
	}
	if !r.Enabled {
		return errs
	}
	if isServerEditionBuild {
		errs = append(errs, ValidationError{Field: "remote_oauth.enabled", Message: "remote mode is not available in the server edition"})
	}
	if !c.MCPOAuthEnabled {
		errs = append(errs, ValidationError{Field: "remote_oauth.enabled", Message: "remote mode requires mcp_oauth_enabled to be on"})
	}
	if _, err := normalizePublicOrigin(r.PublicOrigin); err != nil {
		errs = append(errs, ValidationError{Field: "remote_oauth.public_origin", Message: err.Error()})
	}
	if r.RedirectURIs != nil && len(r.RedirectURIs) == 0 {
		errs = append(errs, ValidationError{Field: "remote_oauth.redirect_uris", Message: "must not be empty while remote mode is on (omit it for the default list)"})
	}
	for i, u := range r.RedirectURIs {
		if msg := remoteRedirectURIProblem(u); msg != "" {
			errs = append(errs, ValidationError{Field: "remote_oauth.redirect_uris[" + strconv.Itoa(i) + "]", Message: msg})
		}
	}
	return errs
}

type originError string

func (e originError) Error() string { return string(e) }

// normalizePublicOrigin checks the FR-001 shape and returns
// "https://host[:port]" with scheme and host lower-cased.
func normalizePublicOrigin(raw string) (string, error) {
	if raw == "" {
		return "", originError("is required while remote mode is on (https://host[:port])")
	}
	if strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, " \t\r\n\\") {
		return "", originError("must not contain spaces or backslashes")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", originError("is not a valid URL")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return "", originError("must use the https scheme")
	}
	if u.Opaque != "" || u.User != nil || strings.Contains(raw, "@") {
		return "", originError("must not contain userinfo")
	}
	if u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "?") {
		return "", originError("must not contain a query")
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return "", originError("must not contain a fragment")
	}
	if u.Path != "" || u.RawPath != "" {
		return "", originError("must not contain a path (not even \"/\")")
	}
	host := u.Hostname()
	if host == "" {
		return "", originError("must name a host")
	}
	if port := u.Port(); port != "" {
		n, perr := strconv.Atoi(port)
		if perr != nil || n < 1 || n > 65535 || len(port) > 5 {
			return "", originError("has an invalid port")
		}
	} else if strings.HasSuffix(u.Host, ":") {
		return "", originError("has an empty port")
	}
	lh := strings.ToLower(host)
	if isLoopbackOriginHost(lh) {
		return "", originError("must not be a loopback name or address")
	}
	if strings.Contains(lh, "%") {
		return "", originError("must not contain percent-encoding or a zone")
	}
	if strings.ContainsAny(u.Host, "[]") || !isDNSHostChars(lh) {
		return "", originError("must be a DNS name (letters, digits, '-' and '.')")
	}
	// A public DNS name: at least two labels and a top-level label that
	// starts with a letter. This refuses every numeric spelling a browser or
	// resolver may read as an address (0x7f000001, 2130706433, 127.1,
	// 1.2.3.0x4) and IP literals, which are no tunnel origin.
	if dot := strings.LastIndexByte(strings.TrimSuffix(lh, "."), '.'); dot <= 0 {
		return "", originError("must be a DNS name with a domain (e.g. mcp.example.com)")
	} else if tld := strings.TrimSuffix(lh, ".")[dot+1:]; tld == "" || tld[0] < 'a' || tld[0] > 'z' {
		return "", originError("must be a DNS name, not an address")
	}
	return "https://" + strings.ToLower(u.Host), nil
}

// isLoopbackOriginHost reports whether host (lower-case, no brackets) is a
// loopback name or address, in any spelling a resolver might accept.
func isLoopbackOriginHost(host string) bool {
	h := strings.TrimSuffix(host, ".")
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if a, err := netip.ParseAddr(h); err == nil {
		return a.Unmap().IsLoopback() || a.IsUnspecified()
	}
	// Short and numeric IPv4 forms (127.1, 2130706433) that net.ParseIP
	// refuses but some resolvers accept.
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback() || ip.IsUnspecified()
	}
	if h != "" && strings.Trim(h, "0123456789.xX") == "" {
		return true // fail closed on any all-numeric host
	}
	return false
}

// remoteRedirectURIProblem checks one redirect allow-list entry: https, a
// host, no userinfo, query or fragment (FR-026).
func remoteRedirectURIProblem(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || raw != strings.TrimSpace(raw) {
		return "is not a valid URL"
	}
	if u.Scheme != "https" {
		return "must be an https URL"
	}
	if u.Host == "" || u.User != nil || u.Opaque != "" {
		return "must name a host and carry no userinfo"
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(raw, "?#") {
		return "must not carry a query or fragment"
	}
	return ""
}

// clientIPHeaderProblem checks a client-IP header name: an HTTP token, and not
// a name the Go server moves out of the header map or that frames the
// message.
func clientIPHeaderProblem(name string) string {
	for _, r := range name {
		if r > 0x7e || r <= 0x20 || strings.ContainsRune("\"(),/:;<=>?@[\\]{}", r) {
			return "must be a valid HTTP header name"
		}
	}
	switch strings.ToLower(name) {
	case "host", "content-length", "transfer-encoding", "connection", "te", "trailer",
		"upgrade", "keep-alive", "proxy-connection", "authorization", "cookie", "x-api-key":
		return "cannot be used as the client address header"
	}
	return ""
}

// isDNSHostChars reports whether host holds only LDH characters and dots,
// with no empty, leading-hyphen or trailing-hyphen label.
func isDNSHostChars(host string) bool {
	for _, label := range strings.Split(strings.TrimSuffix(host, "."), ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9') && c != '-' {
				return false
			}
		}
	}
	return true
}
