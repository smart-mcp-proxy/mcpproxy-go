package config

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

const OAuthRemoteCallbackPrefix = "/oauth/callback/"

// OAuthCallbackBaseURLLoopback is the per-server oauth.callback_base_url value
// that opts a server out of the global oauth_callback_base_url (issue #2253):
// the server keeps the loopback callback. It is not an origin, so it is valid
// only per server; an empty per-server value means "inherit the global".
const OAuthCallbackBaseURLLoopback = "loopback"

// EffectiveOAuthCallbackBaseURL is the one place that resolves the callback
// base URL a server's OAuth flow uses: the server's own
// oauth.callback_base_url when set, none when it is
// OAuthCallbackBaseURLLoopback, otherwise the global default. An empty
// result means the loopback callback.
func EffectiveOAuthCallbackBaseURL(global string, server *ServerConfig) string {
	if server != nil && server.OAuth != nil && server.OAuth.CallbackBaseURL != "" {
		if server.OAuth.CallbackBaseURL == OAuthCallbackBaseURLLoopback {
			return ""
		}
		return server.OAuth.CallbackBaseURL
	}
	return global
}

// validateServerOAuthCallbackBaseURL is ValidateOAuthCallbackBaseURL for the
// per-server field, which also accepts the loopback opt-out.
func validateServerOAuthCallbackBaseURL(raw string) error {
	if raw == OAuthCallbackBaseURLLoopback {
		return nil
	}
	return ValidateOAuthCallbackBaseURL(raw)
}

// ValidateOAuthCallbackBaseURL accepts an explicit HTTPS origin for a reverse
// proxy. It is never inferred from untrusted Host or forwarded headers.
func ValidateOAuthCallbackBaseURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || strings.TrimSpace(raw) != raw || u == nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Opaque != "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") {
		return fmt.Errorf("oauth.callback_base_url must be an absolute HTTPS origin without credentials, path, query or fragment")
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("oauth.callback_base_url port %q must be between 1 and 65535", port)
		}
	}
	if host := u.Hostname(); strings.HasPrefix(u.Host, "[") && net.ParseIP(host) == nil {
		return fmt.Errorf("oauth.callback_base_url host %q is not a valid IPv6 literal", host)
	}
	return nil
}

func OAuthRemoteCallbackURL(base, serverName string) (string, error) {
	if err := ValidateOAuthCallbackBaseURL(base); err != nil {
		return "", err
	}
	if base == "" {
		return "", nil
	}
	// "." and ".." survive PathEscape and the mux would normalise them away.
	if serverName == "." || serverName == ".." {
		return "", fmt.Errorf("server name %q cannot be used in a remote OAuth callback path", serverName)
	}
	return strings.TrimSuffix(base, "/") + OAuthRemoteCallbackPrefix + url.PathEscape(serverName), nil
}
