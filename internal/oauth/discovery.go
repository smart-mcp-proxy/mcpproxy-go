package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// ProtectedResourceMetadata represents RFC 9728 Protected Resource Metadata
type ProtectedResourceMetadata struct {
	Resource               string   `json:"resource"`
	ResourceName           string   `json:"resource_name,omitempty"`
	AuthorizationServers   []string `json:"authorization_servers"`
	BearerMethodsSupported []string `json:"bearer_methods_supported,omitempty"`
	ScopesSupported        []string `json:"scopes_supported,omitempty"`
}

// OAuthServerMetadata represents RFC 8414 OAuth Authorization Server Metadata
type OAuthServerMetadata struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint"`
	TokenEndpoint                     string   `json:"token_endpoint"`
	ScopesSupported                   []string `json:"scopes_supported,omitempty"`
	ResponseTypesSupported            []string `json:"response_types_supported"`
	GrantTypesSupported               []string `json:"grant_types_supported,omitempty"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported,omitempty"`
	RevocationEndpoint                string   `json:"revocation_endpoint,omitempty"`
	// RevocationEndpointAuthMethodsSupported (RFC 8414 §2) is read by the
	// logout's token revocation (issue #2281).
	RevocationEndpointAuthMethodsSupported []string `json:"revocation_endpoint_auth_methods_supported,omitempty"`
	RegistrationEndpoint                   string   `json:"registration_endpoint,omitempty"`

	// grantTypesPresent records that the document carried grant_types_supported,
	// even as an empty list (an empty list is not the same as an absent field).
	grantTypesPresent bool
}

// BuildRFC8414MetadataURLs constructs OAuth Authorization Server Metadata URLs per RFC 8414.
//
// RFC 8414 Section 3.1 specifies that when the issuer URL contains a path component,
// the well-known path should be inserted between the host and the path:
//
//	https://example.com/path → https://example.com/.well-known/oauth-authorization-server/path
//
// However, some servers (like the current codebase's test servers) expect the path appended:
//
//	https://example.com/path → https://example.com/path/.well-known/oauth-authorization-server
//
// This function returns both variants to try, with RFC 8414 compliant path first.
//
// For URLs without a path:
//
//	https://example.com → https://example.com/.well-known/oauth-authorization-server
func BuildRFC8414MetadataURLs(authServerURL string) []string {
	u, err := url.Parse(authServerURL)
	if err != nil {
		// Fallback to simple concatenation if URL parsing fails
		return []string{authServerURL + "/.well-known/oauth-authorization-server"}
	}

	// Clean the path (remove trailing slash)
	path := strings.TrimSuffix(u.Path, "/")

	// Base URL without path
	baseURL := fmt.Sprintf("%s://%s", u.Scheme, u.Host)

	var urls []string

	if path == "" || path == "/" {
		// No path - simple case
		urls = append(urls, baseURL+"/.well-known/oauth-authorization-server")
	} else {
		// Has path - RFC 8414 says insert .well-known between host and path
		// Example: https://auth.smithery.ai/googledrive
		//       → https://auth.smithery.ai/.well-known/oauth-authorization-server/googledrive
		rfc8414URL := baseURL + "/.well-known/oauth-authorization-server" + path
		urls = append(urls, rfc8414URL)

		// Also try legacy path (appending .well-known after path) for backward compatibility
		// Example: https://auth.smithery.ai/googledrive/.well-known/oauth-authorization-server
		// Strip only the query and fragment: the userinfo (basic-auth
		// credentials) must stay, as it did before.
		legacy := *u
		legacy.RawQuery = ""
		legacy.ForceQuery = false
		legacy.Fragment = ""
		legacy.RawFragment = ""
		legacyURL := strings.TrimSuffix(legacy.String(), "/") + "/.well-known/oauth-authorization-server"
		urls = append(urls, legacyURL)

		// Also try base URL without path suffix for servers like Cloudflare that host
		// metadata at the root level regardless of the MCP server path
		// Example: https://logs.mcp.cloudflare.com/mcp
		//       → https://logs.mcp.cloudflare.com/.well-known/oauth-authorization-server
		baseOnlyURL := baseURL + "/.well-known/oauth-authorization-server"
		urls = append(urls, baseOnlyURL)
	}

	return urls
}

// FindWorkingMetadataURL tries each URL from BuildRFC8414MetadataURLs and returns the first one
// that successfully returns valid OAuth metadata. This is used to pre-validate which URL format
// works for a given server before passing it to the OAuth handler.
//
// Returns the working URL and nil error on success, or empty string and error if none work.
func FindWorkingMetadataURL(serverURL string, timeout time.Duration) (string, error) {
	logger := zap.L().Named("oauth.discovery")

	urls := BuildRFC8414MetadataURLs(serverURL)
	var lastErr error

	for _, metadataURL := range urls {
		logger.Debug("Validating OAuth metadata URL",
			zap.String("server_url", logSafeURL(serverURL)),
			zap.String("metadata_url", logSafeURL(metadataURL)))

		metadata, err := fetchAuthorizationServerMetadata(defaultEnv(), metadataURL, timeout)
		if err != nil {
			lastErr = err
			logger.Debug("Metadata URL validation failed",
				zap.String("metadata_url", logSafeURL(metadataURL)),
				logSafeErrorField(err))
			continue
		}

		// Validate required fields
		if metadata.AuthorizationEndpoint == "" || metadata.TokenEndpoint == "" {
			lastErr = fmt.Errorf("metadata missing required fields")
			logger.Debug("Metadata incomplete",
				zap.String("metadata_url", logSafeURL(metadataURL)))
			continue
		}

		logger.Info("Found working OAuth metadata URL",
			zap.String("server_url", logSafeURL(serverURL)),
			zap.String("metadata_url", logSafeURL(metadataURL)),
			zap.String("issuer", metadata.Issuer))
		return metadataURL, nil
	}

	// Issue #1158 (review round 2, finding B2): this error is logged and
	// returned to REST callers, and `serverURL` is the CONFIGURED upstream URL
	// — the one that routinely carries `?token=`. The wrapped `lastErr` is left
	// wrapped so errors.Is/As still work; its own quoted URL is scrubbed at the
	// log sinks by logSafeErrorField and at the REST boundary by
	// createMetadataError.
	return "", fmt.Errorf("no working metadata URL found for %s: %w", logSafeURL(serverURL), lastErr)
}

// discoverAuthServerMetadataWithFallback attempts to discover OAuth Authorization Server Metadata
// by trying multiple URL patterns per RFC 8414 Section 3.1.
//
// It first tries the RFC 8414 compliant URL (well-known inserted between host and path),
// then falls back to the legacy URL (well-known appended after path).
//
// Returns the first successfully discovered metadata and the URL that worked.
func discoverAuthServerMetadataWithFallback(env Env, authServerURL string, timeout time.Duration) (*OAuthServerMetadata, string, error) {
	logger := zap.L().Named("oauth.discovery")

	urls := BuildRFC8414MetadataURLs(authServerURL)
	var lastErr error
	var urlsChecked []string

	for _, metadataURL := range urls {
		urlsChecked = append(urlsChecked, metadataURL)
		logger.Debug("Trying OAuth metadata URL",
			zap.String("auth_server", logSafeURL(authServerURL)),
			zap.String("metadata_url", logSafeURL(metadataURL)))

		metadata, err := fetchAuthorizationServerMetadata(env, metadataURL, timeout)
		if err == nil {
			// Validate required fields
			if metadata.AuthorizationEndpoint == "" || metadata.TokenEndpoint == "" {
				lastErr = fmt.Errorf("metadata missing required fields: authorization_endpoint=%q, token_endpoint=%q",
					metadata.AuthorizationEndpoint, metadata.TokenEndpoint)
				logger.Debug("OAuth metadata incomplete, trying next URL",
					zap.String("metadata_url", logSafeURL(metadataURL)),
					logSafeErrorField(lastErr))
				continue
			}

			logger.Info("✅ OAuth metadata discovered",
				zap.String("auth_server", logSafeURL(authServerURL)),
				zap.String("metadata_url", logSafeURL(metadataURL)),
				zap.String("issuer", metadata.Issuer),
				zap.String("authorization_endpoint", logSafeURL(metadata.AuthorizationEndpoint)),
				zap.String("token_endpoint", logSafeURL(metadata.TokenEndpoint)))
			return metadata, metadataURL, nil
		}

		lastErr = err
		logger.Debug("OAuth metadata fetch failed, trying next URL",
			zap.String("metadata_url", logSafeURL(metadataURL)),
			logSafeErrorField(err))
	}

	return nil, "", fmt.Errorf("failed to discover OAuth metadata from %v: %w", urlsChecked, lastErr)
}

// DiscoverAuthServerURL attempts to discover the OAuth authorization server URL
// by fetching the Protected Resource Metadata (RFC 9728) from the MCP server.
// Returns the first authorization server URL, or empty string if discovery fails.
//
// This is important for servers like Smithery that use separate domains:
//   - MCP Server: server.smithery.ai/googledrive
//   - Auth Server: auth.smithery.ai/googledrive
func DiscoverAuthServerURL(serverURL string, timeout time.Duration) string {
	env := defaultEnv()
	return discoverAuthServerURL(env, serverURL, timeout, func(prmURL string) (*ProtectedResourceMetadata, error) {
		return discoverProtectedResourceMetadata(env, prmURL, timeout)
	})
}

// wellKnownPRMURL is the RFC 9728 §3.1 metadata URL of a resource: the
// well-known path goes between the host and the resource's path. A trailing
// slash is dropped, as mcp-go does when it serves and requests this URL. So are
// the query and userinfo: a query can carry a token, and a resource with one
// never matches the document anyway.
func wellKnownPRMURL(resourceURL string) string {
	u, err := url.Parse(resourceURL)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host + "/.well-known/oauth-protected-resource" + strings.TrimSuffix(u.EscapedPath(), "/")
}

// wellKnownPRM reads a server's Protected Resource Metadata from its RFC 9728
// well-known URL through the discovery cache, and returns it only when it names
// the server URL as its resource (RFC 9728 §3.3, ignoring one trailing slash as
// mcp-go does). Unlike the 401 probes it sends nothing to the MCP endpoint:
// servers that count failed logins (Home Assistant, for one) report each probe
// and can ban the client's IP for them.
//
// The URL is not recorded as advertised, since no 401 named it. So when this
// document is used, a server that moves its advertised resource_metadata URL
// is picked up when the cached results expire (up to an hour), not on the next build.
func wellKnownPRM(env Env, serverURL string, ov discoveryOverrides, timeout time.Duration, logger *zap.Logger) *ProtectedResourceMetadata {
	prmURL := wellKnownPRMURL(serverURL)
	if prmURL == "" || env.ctx().Err() != nil {
		return nil
	}
	metadata, err := cachedPRM(env, serverURL, ov, prmURL, timeout)
	if err != nil {
		return nil
	}
	if strings.TrimSuffix(metadata.Resource, "/") != strings.TrimSuffix(serverURL, "/") {
		logger.Debug("Well-known Protected Resource Metadata names another resource, not using it (RFC 9728 §3.3)",
			zap.String("server_url", logSafeURL(serverURL)),
			zap.String("resource", logSafeURL(metadata.Resource)))
		return nil
	}
	return metadata
}

// discoverAuthServerURL is DiscoverAuthServerURL with an injectable Protected
// Resource Metadata fetcher, so the preflight can read PRM through the discovery cache.
func discoverAuthServerURL(env Env, serverURL string, timeout time.Duration, fetchPRM func(prmURL string) (*ProtectedResourceMetadata, error)) string {
	logger := zap.L().Named("oauth.discovery")

	// First, make a preflight request to get the WWW-Authenticate header with resource_metadata
	client := env.client(timeout)
	resp, err := client.Post(serverURL, "application/json", strings.NewReader("{}"))
	if err != nil {
		logger.Debug("Preflight request failed for auth server discovery",
			zap.String("server_url", logSafeURL(serverURL)),
			logSafeErrorField(err))
		return ""
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusUnauthorized {
		logger.Debug("Server did not return 401, cannot discover auth server",
			zap.String("server_url", logSafeURL(serverURL)),
			zap.Int("status_code", resp.StatusCode))
		return ""
	}

	// Extract resource_metadata URL from WWW-Authenticate header
	wwwAuth := resp.Header.Get("WWW-Authenticate")
	metadataURL := ExtractResourceMetadataURL(wwwAuth)
	if metadataURL == "" {
		// Try constructing PRM URL using RFC 9728 pattern
		if metadataURL = wellKnownPRMURL(serverURL); metadataURL == "" {
			return ""
		}
		logger.Debug("Constructed PRM URL from server URL",
			zap.String("server_url", logSafeURL(serverURL)),
			zap.String("prm_url", logSafeURL(metadataURL)))
	}

	// Fetch Protected Resource Metadata
	metadata, err := fetchPRM(metadataURL)
	if err != nil {
		logger.Debug("Failed to fetch Protected Resource Metadata",
			zap.String("metadata_url", logSafeURL(metadataURL)),
			logSafeErrorField(err))
		return ""
	}

	// Return first authorization server
	if len(metadata.AuthorizationServers) > 0 {
		authServer := metadata.AuthorizationServers[0]
		logger.Info("Discovered OAuth authorization server from PRM",
			zap.String("server_url", logSafeURL(serverURL)),
			zap.String("auth_server", logSafeURL(authServer)))
		return authServer
	}

	logger.Debug("PRM has no authorization_servers",
		zap.String("server_url", logSafeURL(serverURL)))
	return ""
}

// ExtractResourceMetadataURL parses WWW-Authenticate header to extract resource_metadata URL
// Format: Bearer error="invalid_request", resource_metadata="https://..."
//
// Parameters are scanned per RFC 7235 section 2.1: names are case-insensitive,
// whitespace may surround "=", and quoted values of other parameters are
// skipped rather than searched, so only a real resource_metadata parameter
// with a quoted-string value is returned.
func ExtractResourceMetadataURL(wwwAuthHeader string) string {
	h := wwwAuthHeader
	n := len(h)
	skipWS := func(i int) int {
		for i < n && (h[i] == ' ' || h[i] == '\t') {
			i++
		}
		return i
	}
	i := 0
	for i < n {
		for i < n && (h[i] == ' ' || h[i] == '\t' || h[i] == ',') {
			i++
		}
		start := i
		for i < n && isAuthTokenChar(h[i]) {
			i++
		}
		name := h[start:i]
		if name == "" {
			i++
			continue
		}
		j := skipWS(i)
		if j >= n || h[j] != '=' {
			continue
		}
		j = skipWS(j + 1)
		if j < n && h[j] == '"' {
			var b strings.Builder
			k := j + 1
			for ; k < n && h[k] != '"'; k++ {
				if h[k] == '\\' && k+1 < n {
					k++
				}
				b.WriteByte(h[k])
			}
			if k >= n {
				return ""
			}
			if strings.EqualFold(name, "resource_metadata") {
				return b.String()
			}
			i = k + 1
			continue
		}
		for j < n && h[j] != ',' && h[j] != ' ' && h[j] != '\t' {
			j++
		}
		i = j
	}
	return ""
}

// isAuthTokenChar reports whether c is an RFC 7230 tchar.
func isAuthTokenChar(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	return strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
}

// DiscoverProtectedResourceMetadata fetches RFC 9728 Protected Resource Metadata
// and returns the full metadata structure including the resource parameter.
// This is the primary function for RFC 8707 resource auto-detection.
func DiscoverProtectedResourceMetadata(metadataURL string, timeout time.Duration) (*ProtectedResourceMetadata, error) {
	return discoverProtectedResourceMetadata(defaultEnv(), metadataURL, timeout)
}

// discoverProtectedResourceMetadata is DiscoverProtectedResourceMetadata on
// env's transport (Spec 116 PR4, FR-024a).
func discoverProtectedResourceMetadata(env Env, metadataURL string, timeout time.Duration) (*ProtectedResourceMetadata, error) {
	logger := zap.L().Named("oauth.discovery")

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", metadataURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Accept", "application/json")

	// TRACE: Log HTTP request details (using standard logging function for consistent redaction)
	LogOAuthRequest(logger, req.Method, metadataURL, req.Header)

	startTime := time.Now()
	client := env.client(timeout)
	resp, err := client.Do(req)
	elapsed := time.Since(startTime)

	if err != nil {
		logger.Debug("❌ HTTP Request failed",
			zap.String("url", logSafeURL(metadataURL)),
			logSafeErrorField(err),
			zap.Duration("elapsed", elapsed))
		return nil, fmt.Errorf("failed to fetch metadata: %w", err)
	}
	defer resp.Body.Close()

	// TRACE: Log HTTP response details (using standard logging function for consistent redaction)
	LogOAuthResponse(logger, resp.StatusCode, resp.Header, elapsed)

	if resp.StatusCode != http.StatusOK {
		logger.Debug("⚠️ Non-200 status code from metadata endpoint",
			zap.String("url", logSafeURL(metadataURL)),
			zap.Int("status_code", resp.StatusCode))
		return nil, fmt.Errorf("metadata endpoint returned %d", resp.StatusCode)
	}

	raw, err := readBoundedDoc(resp.Body)
	if err != nil {
		return nil, err
	}
	var metadata ProtectedResourceMetadata
	if err := json.Unmarshal(raw, &metadata); err != nil {
		logger.Debug("❌ Failed to parse JSON response",
			zap.String("url", logSafeURL(metadataURL)),
			logSafeErrorField(err))
		return nil, fmt.Errorf("failed to parse metadata: %w", err)
	}

	// TRACE: Log parsed metadata
	logger.Debug("✅ Successfully parsed Protected Resource Metadata",
		zap.String("url", logSafeURL(metadataURL)),
		zap.String("resource", logSafeURL(metadata.Resource)),
		zap.String("resource_name", metadata.ResourceName),
		zap.Strings("scopes_supported", metadata.ScopesSupported),
		zap.Strings("authorization_servers", logSafeURLs(metadata.AuthorizationServers)),
		zap.Strings("bearer_methods_supported", metadata.BearerMethodsSupported))

	// Log resource discovery for RFC 8707 auto-detection
	if metadata.Resource != "" {
		logger.Info("Protected Resource Metadata discovered",
			zap.String("resource", logSafeURL(metadata.Resource)),
			zap.Strings("scopes", metadata.ScopesSupported),
			zap.Strings("auth_servers", logSafeURLs(metadata.AuthorizationServers)))
	}

	return &metadata, nil
}

// DiscoverScopesFromProtectedResource attempts to discover scopes from Protected Resource Metadata (RFC 9728)
// This is a convenience wrapper around DiscoverProtectedResourceMetadata for backward compatibility.
func DiscoverScopesFromProtectedResource(metadataURL string, timeout time.Duration) ([]string, error) {
	metadata, err := DiscoverProtectedResourceMetadata(metadataURL, timeout)
	if err != nil {
		return nil, err
	}

	if len(metadata.ScopesSupported) == 0 {
		logger := zap.L().Named("oauth.discovery")
		logger.Debug("Protected Resource Metadata returned empty scopes_supported",
			zap.String("metadata_url", logSafeURL(metadataURL)))
		return []string{}, nil
	}

	return metadata.ScopesSupported, nil
}

// DiscoverScopesFromAuthorizationServer attempts to discover scopes from OAuth Server Metadata (RFC 8414)
func DiscoverScopesFromAuthorizationServer(baseURL string, timeout time.Duration) ([]string, error) {
	return discoverScopesFromAuthorizationServer(defaultEnv(), baseURL, timeout)
}

// discoverScopesFromAuthorizationServer is DiscoverScopesFromAuthorizationServer
// on env's transport (Spec 116 PR4, FR-024a).
func discoverScopesFromAuthorizationServer(env Env, baseURL string, timeout time.Duration) ([]string, error) {
	logger := zap.L().Named("oauth.discovery")

	// Construct the well-known metadata URL
	metadataURL := baseURL + "/.well-known/oauth-authorization-server"

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", metadataURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Accept", "application/json")

	// TRACE: Log HTTP request details (using standard logging function for consistent redaction)
	LogOAuthRequest(logger, req.Method, metadataURL, req.Header)

	startTime := time.Now()
	client := env.client(timeout)
	resp, err := client.Do(req)
	elapsed := time.Since(startTime)

	if err != nil {
		logger.Debug("❌ HTTP Request failed",
			zap.String("url", logSafeURL(metadataURL)),
			logSafeErrorField(err),
			zap.Duration("elapsed", elapsed))
		return nil, fmt.Errorf("failed to fetch metadata: %w", err)
	}
	defer resp.Body.Close()

	// TRACE: Log HTTP response details (using standard logging function for consistent redaction)
	LogOAuthResponse(logger, resp.StatusCode, resp.Header, elapsed)

	if resp.StatusCode != http.StatusOK {
		logger.Debug("⚠️ Non-200 status code from metadata endpoint",
			zap.String("url", logSafeURL(metadataURL)),
			zap.Int("status_code", resp.StatusCode))
		return nil, fmt.Errorf("metadata endpoint returned %d", resp.StatusCode)
	}

	var metadata OAuthServerMetadata
	if err := json.NewDecoder(resp.Body).Decode(&metadata); err != nil {
		logger.Debug("❌ Failed to parse JSON response",
			zap.String("url", logSafeURL(metadataURL)),
			logSafeErrorField(err))
		return nil, fmt.Errorf("failed to parse metadata: %w", err)
	}

	// TRACE: Log parsed metadata
	logger.Debug("✅ Successfully parsed Authorization Server Metadata",
		zap.String("url", logSafeURL(metadataURL)),
		zap.String("issuer", metadata.Issuer),
		zap.String("authorization_endpoint", logSafeURL(metadata.AuthorizationEndpoint)),
		zap.String("token_endpoint", logSafeURL(metadata.TokenEndpoint)),
		zap.Strings("scopes_supported", metadata.ScopesSupported),
		zap.Strings("response_types_supported", metadata.ResponseTypesSupported),
		zap.Strings("grant_types_supported", metadata.GrantTypesSupported))

	logger.Debug("Authorization Server Metadata fetched",
		zap.String("issuer", metadata.Issuer),
		zap.String("authorization_endpoint", logSafeURL(metadata.AuthorizationEndpoint)),
		zap.String("token_endpoint", logSafeURL(metadata.TokenEndpoint)),
		zap.String("registration_endpoint", logSafeURL(metadata.RegistrationEndpoint)),
		zap.Strings("scopes_supported", metadata.ScopesSupported))

	if metadata.RegistrationEndpoint == "" {
		logger.Warn("Authorization server metadata missing registration_endpoint; clients that require DCR may keep the Login button disabled",
			zap.String("issuer", metadata.Issuer),
			zap.String("hint", "Provide oauth.client_id in config or use a proxy that emulates /register"))
	}

	if len(metadata.ScopesSupported) == 0 {
		logger.Debug("Authorization Server Metadata returned empty scopes_supported",
			zap.String("metadata_url", logSafeURL(metadataURL)))
		return []string{}, nil
	}

	return metadata.ScopesSupported, nil
}

// DetectOAuthAvailability checks if a server supports OAuth by probing the well-known endpoint
// Returns true if OAuth metadata is discoverable, false otherwise
func DetectOAuthAvailability(baseURL string, timeout time.Duration) bool {
	logger := zap.L().Named("oauth.detection")

	metadataURL := baseURL + "/.well-known/oauth-authorization-server"

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", metadataURL, nil)
	if err != nil {
		return false
	}

	req.Header.Set("Accept", "application/json")

	client := defaultEnv().client(timeout)
	resp, err := client.Do(req)
	if err != nil {
		logger.Debug("OAuth detection failed - endpoint unreachable",
			zap.String("url", logSafeURL(metadataURL)),
			logSafeErrorField(err))
		return false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		logger.Debug("OAuth detection failed - non-200 status",
			zap.String("url", logSafeURL(metadataURL)),
			zap.Int("status_code", resp.StatusCode))
		return false
	}

	var metadata OAuthServerMetadata
	if err := json.NewDecoder(resp.Body).Decode(&metadata); err != nil {
		logger.Debug("OAuth detection failed - invalid JSON",
			zap.String("url", logSafeURL(metadataURL)),
			logSafeErrorField(err))
		return false
	}

	// Verify it's valid OAuth metadata
	if metadata.AuthorizationEndpoint == "" || metadata.TokenEndpoint == "" {
		logger.Debug("OAuth detection failed - incomplete metadata",
			zap.String("url", logSafeURL(metadataURL)),
			zap.String("authorization_endpoint", logSafeURL(metadata.AuthorizationEndpoint)),
			zap.String("token_endpoint", logSafeURL(metadata.TokenEndpoint)))
		return false
	}

	logger.Info("✅ OAuth detected automatically",
		zap.String("server_url", logSafeURL(baseURL)),
		zap.String("issuer", metadata.Issuer),
		zap.String("authorization_endpoint", logSafeURL(metadata.AuthorizationEndpoint)),
		zap.String("token_endpoint", logSafeURL(metadata.TokenEndpoint)))

	return true
}

// OAuthMetadataValidationResult contains the result of OAuth metadata validation
type OAuthMetadataValidationResult struct {
	Valid                                bool
	ProtectedResourceMetadata            *ProtectedResourceMetadata
	AuthorizationServerMetadata          *OAuthServerMetadata
	ProtectedResourceMetadataURL         string
	AuthorizationServerMetadataURL       string
	AuthorizationServerMetadataURLsTried []string // All URLs tried (RFC 8414 fallback)
	ProtectedResourceError               error
	AuthorizationServerError             error
}

// ValidateOAuthMetadata performs pre-flight validation of OAuth metadata.
// It fetches and validates both protected resource metadata (RFC 9728) and
// authorization server metadata (RFC 8414) before starting the OAuth flow.
// This enables early failure with clear, actionable error messages.
//
// Parameters:
//   - serverURL: The MCP server URL to validate OAuth for
//   - serverName: The server name for error messages
//   - timeout: Timeout for HTTP requests
//
// Returns:
//   - *OAuthMetadataValidationResult: Validation result with metadata if successful
//   - error: Structured OAuthFlowError if validation fails
func ValidateOAuthMetadata(serverURL, serverName string, timeout time.Duration) (*OAuthMetadataValidationResult, error) {
	return ValidateOAuthMetadataWithEnv(defaultEnv(), serverURL, serverName, timeout)
}

// ValidateOAuthMetadataForServer is ValidateOAuthMetadataWithEnv for a
// configured upstream, the pre-flight check a sign-in runs. It skips the check
// (nil, nil) when the server's oauth block sets auth_server_metadata_url,
// authorization_endpoint or token_endpoint: the sign-in then reads that
// document, or writes the endpoints over the fetched one (or serves one built
// from them), so the unmodified discovery this check performs says nothing
// about whether the sign-in can work.
func ValidateOAuthMetadataForServer(env Env, serverConfig *config.ServerConfig, timeout time.Duration) (*OAuthMetadataValidationResult, error) {
	if o := serverConfig.OAuth; o != nil && (o.AuthServerMetadataURL != "" || o.AuthorizationEndpoint != "" || o.TokenEndpoint != "") {
		return nil, nil
	}
	return ValidateOAuthMetadataWithEnv(env, serverConfig.URL, serverConfig.Name, timeout)
}

// ValidateOAuthMetadataWithEnv is ValidateOAuthMetadata on an upstream
// instance's transport (Spec 116 PR4, FR-024a).
func ValidateOAuthMetadataWithEnv(env Env, serverURL, serverName string, timeout time.Duration) (*OAuthMetadataValidationResult, error) {
	logger := zap.L().Named("oauth.validation")
	result := &OAuthMetadataValidationResult{}

	logger.Info("🔍 Starting OAuth metadata pre-flight validation",
		zap.String("server", serverName),
		zap.String("url", logSafeURL(serverURL)))

	// Step 1: The well-known metadata first: the preflight POST below is a
	// failed login to servers that count them, even when the user is signing in.
	var metadataURL string
	protectedMetadata := wellKnownPRM(env, serverURL, discoveryOverrides{}, timeout, logger)
	fromWellKnown := protectedMetadata != nil
	if fromWellKnown {
		metadataURL = wellKnownPRMURL(serverURL)
	} else {
		// Otherwise, make preflight request to get WWW-Authenticate header
		client := env.client(timeout)
		resp, err := client.Post(serverURL, "application/json", strings.NewReader("{}"))
		if err != nil {
			logger.Debug("Preflight request failed",
				zap.String("server", serverName),
				logSafeErrorField(err))
			// This is a connection error, not a metadata error - return nil to let OAuth flow proceed
			// The actual OAuth flow will handle connection errors appropriately
			return nil, nil
		}
		defer resp.Body.Close()

		// If not 401, OAuth might not be required or server uses different auth
		if resp.StatusCode != http.StatusUnauthorized {
			logger.Debug("Server did not return 401, skipping metadata validation",
				zap.String("server", serverName),
				zap.Int("status_code", resp.StatusCode))
			return nil, nil
		}

		// Step 2: Extract protected resource metadata URL from WWW-Authenticate
		metadataURL = ExtractResourceMetadataURL(resp.Header.Get("WWW-Authenticate"))
	}

	if metadataURL == "" {
		// No resource_metadata in WWW-Authenticate - this is OK, some servers don't use RFC 9728
		logger.Debug("WWW-Authenticate header lacks resource_metadata",
			zap.String("server", serverName))

		// Try direct authorization server metadata discovery using RFC 8414 compliant paths
		// Use the full server URL to properly construct RFC 8414 paths that include the path component
		authMetadata, discoveredURL, err := discoverAuthServerMetadataWithFallback(env, serverURL, timeout)
		result.AuthorizationServerMetadataURL = discoveredURL

		if err != nil {
			result.AuthorizationServerError = err
			// Store all URLs tried for error context
			urls := BuildRFC8414MetadataURLs(serverURL)
			result.AuthorizationServerMetadataURLsTried = urls
			if len(urls) > 0 {
				result.AuthorizationServerMetadataURL = urls[0]
			}
			// Return structured error
			return result, createMetadataError(serverName, serverURL, result)
		}

		result.AuthorizationServerMetadata = authMetadata
		result.Valid = true
		return result, nil
	}

	result.ProtectedResourceMetadataURL = metadataURL

	// Step 3: Fetch protected resource metadata, unless step 1 already has it
	if protectedMetadata == nil {
		var err error
		protectedMetadata, err = discoverProtectedResourceMetadata(env, metadataURL, timeout)
		if err != nil {
			result.ProtectedResourceError = err
			logger.Debug("Failed to fetch protected resource metadata",
				zap.String("server", serverName),
				zap.String("metadata_url", logSafeURL(metadataURL)),
				logSafeErrorField(err))
			// Don't return error yet - try to get auth server metadata for better error info
		}
	}
	result.ProtectedResourceMetadata = protectedMetadata

	// Step 4: Extract authorization server URL and fetch its metadata
	var authServerBaseURL string
	if protectedMetadata != nil && len(protectedMetadata.AuthorizationServers) > 0 {
		authServerBaseURL = protectedMetadata.AuthorizationServers[0]
	} else if fromWellKnown {
		// The matching well-known document names no authorization server, so
		// the MCP URL is one: try its RFC 8414 path-inserted URL as well as the
		// origin, as the config build does.
		authServerBaseURL = serverURL
	} else {
		// Fallback to base URL of server
		baseURL, err := parseBaseURL(serverURL)
		if err != nil {
			if result.ProtectedResourceError != nil {
				return result, createMetadataError(serverName, serverURL, result)
			}
			return nil, nil
		}
		authServerBaseURL = baseURL
	}

	// Use RFC 8414 compliant discovery with fallback for servers like Smithery
	// that use non-standard well-known paths
	authMetadata, discoveredURL, err := discoverAuthServerMetadataWithFallback(env, authServerBaseURL, timeout)
	result.AuthorizationServerMetadataURL = discoveredURL // Store the URL that worked

	if err != nil {
		result.AuthorizationServerError = err
		// Store all URLs that were tried for better error messages
		urls := BuildRFC8414MetadataURLs(authServerBaseURL)
		result.AuthorizationServerMetadataURLsTried = urls
		if len(urls) > 0 {
			result.AuthorizationServerMetadataURL = urls[0] // Store first URL tried for error context
		}
		logger.Debug("Failed to fetch authorization server metadata",
			zap.String("server", serverName),
			zap.String("auth_server_base", logSafeURL(authServerBaseURL)),
			zap.Strings("urls_tried", logSafeURLs(urls)),
			logSafeErrorField(err))
		return result, createMetadataError(serverName, serverURL, result)
	}

	result.AuthorizationServerMetadata = authMetadata

	// Note: Required fields validation is already done in discoverAuthServerMetadataWithFallback

	result.Valid = true
	logger.Info("✅ OAuth metadata validation successful",
		zap.String("server", serverName),
		zap.String("authorization_endpoint", logSafeURL(authMetadata.AuthorizationEndpoint)),
		zap.String("token_endpoint", logSafeURL(authMetadata.TokenEndpoint)))

	return result, nil
}

// fetchAuthorizationServerMetadata fetches RFC 8414 OAuth Authorization Server Metadata
func fetchAuthorizationServerMetadata(env Env, metadataURL string, timeout time.Duration) (*OAuthServerMetadata, error) {
	logger := zap.L().Named("oauth.validation")

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", metadataURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Accept", "application/json")

	client := env.client(timeout)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch metadata: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}

	var metadata OAuthServerMetadata
	if err := json.NewDecoder(resp.Body).Decode(&metadata); err != nil {
		logger.Debug("Failed to parse authorization server metadata",
			zap.String("url", logSafeURL(metadataURL)),
			logSafeErrorField(err))
		return nil, fmt.Errorf("failed to parse metadata: %w", err)
	}

	return &metadata, nil
}

// createMetadataError creates a structured OAuthFlowError from validation result.
//
// Issue #1158: every URL leaf below is derived from the CONFIGURED server URL,
// so each one carries whatever credential that URL's query string holds — and
// this struct is JSON-encoded straight to the API client by
// handleServerLogin, as well as rendered by `mcpproxy auth status`. The scrub
// belongs HERE, at the build site, not at the encoder: the encoder sees an
// opaque struct and cannot know which leaves are URLs, and fixing it here means
// every present and future consumer of OAuthMetadataError inherits the safe
// rendering.
//
// The URL leaves keep their scheme, host and path — the Web UI's OAuth-failure
// panel exists to tell the operator WHICH endpoint failed discovery, so
// blanking the field would be a different bug. Only the credentials go.
func createMetadataError(serverName, serverURL string, result *OAuthMetadataValidationResult) error {
	// Import contracts for error types - using string literals to avoid import cycle
	// These match the constants in internal/contracts/types.go
	const (
		errorTypeMetadataMissing = "oauth_metadata_missing"
		errorTypeMetadataInvalid = "oauth_metadata_invalid"
		errorCodeNoMetadata      = "OAUTH_NO_METADATA"
		errorCodeBadMetadata     = "OAUTH_BAD_METADATA"
	)

	errorType := errorTypeMetadataMissing
	errorCode := errorCodeNoMetadata
	message := "OAuth authorization server metadata not available"

	// Build suggestion based on URLs tried
	var suggestion string
	if len(result.AuthorizationServerMetadataURLsTried) > 0 {
		suggestion = fmt.Sprintf(
			"MCPProxy tried the following OAuth metadata URLs but none responded: %v. "+
				"Verify the authorization server supports OAuth 2.0 discovery (RFC 8414). "+
				"If using a custom OAuth server, ensure it exposes /.well-known/oauth-authorization-server.",
			logSafeURLs(result.AuthorizationServerMetadataURLsTried))
	} else {
		suggestion = "The OAuth authorization server is not properly configured. Contact the server administrator."
	}

	// Check if metadata was found but invalid
	if result.AuthorizationServerError != nil && strings.Contains(result.AuthorizationServerError.Error(), "missing required fields") {
		errorType = errorTypeMetadataInvalid
		errorCode = errorCodeBadMetadata
		message = "OAuth authorization server metadata is incomplete"
		suggestion = "The OAuth server metadata is missing required fields (authorization_endpoint and/or token_endpoint). Contact the server administrator."
	}

	// Build details structure
	details := &metadataErrorDetails{
		ServerURL: logSafeURL(serverURL),
	}

	if result.ProtectedResourceMetadataURL != "" {
		details.ProtectedResourceMetadata = &metadataStatus{
			Found:      result.ProtectedResourceMetadata != nil,
			URLChecked: logSafeURL(result.ProtectedResourceMetadataURL),
		}
		if result.ProtectedResourceError != nil {
			details.ProtectedResourceMetadata.Error = ScrubUpstreamText(result.ProtectedResourceError.Error())
		}
		if result.ProtectedResourceMetadata != nil {
			// The PRM's own authorization_servers list is upstream-authored and
			// leaves this struct over REST alongside every sibling URL leaf,
			// each of which is scrubbed. Review round 2 flagged the
			// inconsistency; scheme/host/path survive, so the panel still says
			// WHICH authorization server was advertised.
			details.ProtectedResourceMetadata.AuthorizationServers = logSafeURLs(result.ProtectedResourceMetadata.AuthorizationServers)
		}
	}

	if result.AuthorizationServerMetadataURL != "" || len(result.AuthorizationServerMetadataURLsTried) > 0 {
		details.AuthorizationServerMetadata = &metadataStatus{
			Found:       result.AuthorizationServerMetadata != nil,
			URLChecked:  logSafeURL(result.AuthorizationServerMetadataURL),
			URLsChecked: logSafeURLs(result.AuthorizationServerMetadataURLsTried),
		}
		if result.AuthorizationServerError != nil {
			details.AuthorizationServerMetadata.Error = ScrubUpstreamText(result.AuthorizationServerError.Error())
		}
	}

	return &OAuthMetadataError{
		ErrorType:  errorType,
		ErrorCode:  errorCode,
		ServerName: serverName,
		Message:    message,
		Details:    details,
		Suggestion: suggestion,
	}
}

// OAuthMetadataError represents a metadata validation error (internal type)
// This is converted to contracts.OAuthFlowError by the caller
type OAuthMetadataError struct {
	ErrorType  string
	ErrorCode  string
	ServerName string
	Message    string
	Details    *metadataErrorDetails
	Suggestion string
}

func (e *OAuthMetadataError) Error() string {
	return e.Message
}

// metadataErrorDetails contains structured details about metadata validation failure
type metadataErrorDetails struct {
	ServerURL                   string          `json:"server_url"`
	ProtectedResourceMetadata   *metadataStatus `json:"protected_resource_metadata,omitempty"`
	AuthorizationServerMetadata *metadataStatus `json:"authorization_server_metadata,omitempty"`
}

// metadataStatus represents the status of OAuth metadata discovery
type metadataStatus struct {
	Found                bool     `json:"found"`
	URLChecked           string   `json:"url_checked"`
	URLsChecked          []string `json:"urls_checked,omitempty"` // All URLs tried (for RFC 8414 fallback)
	Error                string   `json:"error,omitempty"`
	AuthorizationServers []string `json:"authorization_servers,omitempty"`
}

// Note: parseBaseURL is defined in config.go and shared within the oauth package

// cachedPRM fetches Protected Resource Metadata through the discovery cache
// (Spec 113 FR-026): the scope preflight, the auth-server discovery and the
// resource auto-detection all read the same document.
func cachedPRM(env Env, serverURL string, ov discoveryOverrides, prmURL string, timeout time.Duration) (*ProtectedResourceMetadata, error) {
	return cachedDiscover(globalDiscoveryCache, makeDiscoveryKey("prm", serverURL, ov, prmURL), serverURL,
		func() (*ProtectedResourceMetadata, error) {
			return discoverProtectedResourceMetadata(env, prmURL, timeout)
		})
}

// findWorkingMetadataDoc is FindWorkingMetadataURL that also returns the parsed
// document it validated, so callers need no second fetch.
func findWorkingMetadataDoc(env Env, serverURL string, timeout time.Duration) (string, *asMetadataDoc, error) {
	logger := zap.L().Named("oauth.discovery")
	var lastErr error
	for _, metadataURL := range BuildRFC8414MetadataURLs(serverURL) {
		raw, err := httpFetchRaw(env, metadataURL, timeout)
		if err != nil {
			lastErr = err
			logger.Debug("Metadata URL validation failed",
				zap.String("metadata_url", logSafeURL(metadataURL)),
				logSafeErrorField(err))
			continue
		}
		doc, err := parseASMetadataDoc(raw)
		if err != nil {
			lastErr = err
			continue
		}
		if doc.meta.AuthorizationEndpoint == "" || doc.meta.TokenEndpoint == "" {
			lastErr = fmt.Errorf("metadata missing required fields")
			continue
		}
		logger.Info("Found working OAuth metadata URL",
			zap.String("server_url", logSafeURL(serverURL)),
			zap.String("metadata_url", logSafeURL(metadataURL)),
			zap.String("issuer", doc.meta.Issuer))
		return metadataURL, doc, nil
	}
	return "", nil, fmt.Errorf("no working metadata URL found for %s: %w", logSafeURL(serverURL), lastErr)
}

// refreshGrantWarned records the servers already warned about (Spec 113 FR-021).
var refreshGrantWarned sync.Map

// warnIfNoRefreshGrant logs one Warn per server per process when the AS metadata
// publishes grant_types_supported without refresh_token. An absent field is not
// a warning: RFC 8414 says the default is authorization_code + implicit and many
// servers simply omit it.
func warnIfNoRefreshGrant(logger *zap.Logger, serverName string, meta *OAuthServerMetadata) {
	if meta == nil || (len(meta.GrantTypesSupported) == 0 && !meta.grantTypesPresent) {
		return
	}
	for _, g := range meta.GrantTypesSupported {
		if g == "refresh_token" {
			return
		}
	}
	if _, loaded := refreshGrantWarned.LoadOrStore(serverName, struct{}{}); loaded {
		return
	}
	logger.Warn("Authorization server does not list refresh_token in grant_types_supported; access tokens cannot be refreshed and logins will expire",
		zap.String("server", serverName),
		zap.Strings("grant_types_supported", meta.GrantTypesSupported))
}
