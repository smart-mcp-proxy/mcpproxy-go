package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Issue #2281: an explicit logout revokes the token it cleared at the
// upstream's authorization server (RFC 7009), best effort. The local logout
// has already happened when this runs; nothing here can undo or delay it
// beyond RevocationTimeout.

// RevocationTimeout bounds the whole revocation of one logout: metadata
// discovery (usually served from the discovery cache) and every request.
const RevocationTimeout = 8 * time.Second

// revocationTimeout is RevocationTimeout; tests shorten it.
var revocationTimeout = RevocationTimeout

// maxRevocationResponseBytes bounds how much of a revocation response is
// drained. The body is never read for content, logged or returned.
const maxRevocationResponseBytes = 4 << 10

// Revocation detail codes (contracts.TokenRevocation.Detail).
const (
	revokeDetailNoToken          = "no_token"
	revokeDetailNoLiveToken      = "no_live_token"
	revokeDetailUnreadable       = "token_unreadable"
	revokeDetailNoEndpoint       = "no_revocation_endpoint"
	revokeDetailMetadata         = "metadata_unavailable"
	revokeDetailInvalidEndpoint  = "invalid_endpoint"
	revokeDetailInsecureEndpoint = "insecure_endpoint"
	revokeDetailTimeout          = "timeout"
	revokeDetailNetwork          = "network_error"
	revokeDetailRedirect         = "redirect_refused"
	revokeDetailOriginMismatch   = "endpoint_origin_mismatch"
	revokeDetailUnauthorized     = "http_status_401"
	// revokeDetailInvalidClient is a 400 whose error code is invalid_client
	// (RFC 6749 §5.2 allows 400 or 401 when the credentials were in the body).
	revokeDetailInvalidClient = "http_status_400_invalid_client"
	// revokeDetailUnresolvedSecret is a client id or secret that still holds
	// a ${env:...} / ${keyring:...} reference. Sending the reference text
	// would leak the name and the provider would refuse the request.
	revokeDetailUnresolvedSecret = "unresolved_secret"
)

// Client authentication at the revocation endpoint (RFC 7009 §2.1, RFC 8414 §2).
const (
	revokeAuthPost  = "client_secret_post"
	revokeAuthBasic = "client_secret_basic"
)

// RevokeLoggedOutToken revokes, at the authorization server of serverConfig,
// the tokens of the record an explicit logout removed (issue #2281):
// the refresh token with token_type_hint=refresh_token, then the access token
// with token_type_hint=access_token when it has not expired. The client is the
// one the token requests use: the configured static client (serverConfig must
// carry resolved secrets), else the registration stored in the record. A
// client secret goes in the request body (client_secret_post, as at the token
// endpoint, Spec 135 FR-019) unless the metadata's
// revocation_endpoint_auth_methods_supported lists only client_secret_basic.
// With an oauth.token_endpoint override the revocation endpoint must share its
// origin: the refresh token is only ever sent to that origin.
//
// It never fails the logout: every outcome is a contracts.TokenRevocation.
// Requests go out on env's transport (the instance's gated transport in the
// daemon), only to an https endpoint (http on a loopback host), and never
// follow a redirect. No token, secret or response body reaches a log line or
// the result; endpoints are reported by host.
func RevokeLoggedOutToken(env Env, serverConfig *config.ServerConfig, taken storage.LoggedOutOAuthToken, logger *zap.Logger, opts ...RevokeOption) contracts.TokenRevocation {
	if logger == nil {
		logger = zap.NewNop()
	}
	options := &revokeOptions{}
	for _, opt := range opts {
		if opt != nil {
			opt(options)
		}
	}
	name := ""
	if serverConfig != nil {
		name = serverConfig.Name
	}
	res := revokeLoggedOutToken(env, serverConfig, taken, logger, options)
	logger.Info("OAuth logout: upstream token revocation",
		zap.String("server", name),
		zap.String("status", res.Status),
		zap.String("detail", res.Detail),
		zap.String("endpoint_host", res.Endpoint))
	return res
}

// UnresolvedClientCredentials is the secret-resolver verdict for the static
// OAuth client_id/client_secret fields. It is authoritative for the revocation
// guard: when supplied, revoke skips exactly the flagged fields and does not
// re-match the final values, because a successfully resolved secret can
// itself contain a ${type:name} substring (issue #2396).
type UnresolvedClientCredentials struct {
	ClientID     bool
	ClientSecret bool
}

type revokeOptions struct {
	unresolved *UnresolvedClientCredentials
}

// RevokeOption configures a revocation call.
type RevokeOption func(*revokeOptions)

// WithUnresolvedClientCredentials carries the expansion result for the
// static OAuth client credentials produced while resolving the config copy.
func WithUnresolvedClientCredentials(unresolved UnresolvedClientCredentials) RevokeOption {
	return func(o *revokeOptions) {
		o.unresolved = &unresolved
	}
}

// UnresolvedClientCredentialsFromExpansion maps the secret resolver's field
// paths for the two static OAuth credentials to the revocation verdict.
func UnresolvedClientCredentialsFromExpansion(errs []secret.SecretExpansionError) UnresolvedClientCredentials {
	var out UnresolvedClientCredentials
	for _, e := range errs {
		switch e.FieldPath {
		case "OAuth.ClientID":
			out.ClientID = true
		case "OAuth.ClientSecret":
			out.ClientSecret = true
		}
	}
	return out
}

func revokeLoggedOutToken(env Env, serverConfig *config.ServerConfig, taken storage.LoggedOutOAuthToken, logger *zap.Logger, options *revokeOptions) contracts.TokenRevocation {
	if taken.Unreadable {
		return contracts.TokenRevocation{Status: contracts.TokenRevocationSkipped, Detail: revokeDetailUnreadable}
	}
	rec := taken.Record
	if rec == nil || serverConfig == nil {
		return contracts.TokenRevocation{Status: contracts.TokenRevocationSkipped, Detail: revokeDetailNoToken}
	}
	type revocable struct{ value, hint string }
	var tokens []revocable
	if rec.RefreshToken != "" {
		tokens = append(tokens, revocable{rec.RefreshToken, "refresh_token"})
	}
	if rec.AccessToken != "" && (rec.ExpiresAt.IsZero() || time.Now().Before(rec.ExpiresAt)) {
		tokens = append(tokens, revocable{rec.AccessToken, "access_token"})
	}
	if len(tokens) == 0 {
		return contracts.TokenRevocation{Status: contracts.TokenRevocationSkipped, Detail: revokeDetailNoLiveToken}
	}

	ctx, cancel := context.WithTimeout(env.ctx(), revocationTimeout)
	defer cancel()

	// Discovery runs on its own bounded timeouts and the shared discovery
	// cache; the logout waits for it only until the deadline.
	type found struct {
		endpoint string
		methods  []string
		ok       bool
	}
	ch := make(chan found, 1)
	go func() {
		ep, methods, ok := revocationEndpoint(env, serverConfig, logger)
		ch <- found{ep, methods, ok}
	}()
	var f found
	select {
	case f = <-ch:
	case <-ctx.Done():
		return contracts.TokenRevocation{Status: contracts.TokenRevocationFailed, Detail: revokeDetailTimeout}
	}
	if !f.ok {
		return contracts.TokenRevocation{Status: contracts.TokenRevocationFailed, Detail: revokeDetailMetadata}
	}
	if f.endpoint == "" {
		return contracts.TokenRevocation{Status: contracts.TokenRevocationUnsupported, Detail: revokeDetailNoEndpoint}
	}
	u, detail := checkRevocationEndpoint(f.endpoint)
	if detail != "" {
		return contracts.TokenRevocation{Status: contracts.TokenRevocationFailed, Detail: detail}
	}
	host := u.Host
	if ov := overridesFromConfig(serverConfig); ov.token != "" {
		tu, err := url.Parse(ov.token)
		if err != nil || !sameOrigin(tu, u) {
			return contracts.TokenRevocation{Status: contracts.TokenRevocationFailed, Detail: revokeDetailOriginMismatch, Endpoint: host}
		}
	}

	clientID, clientSecret := rec.ClientID, rec.ClientSecret
	staticClient := serverConfig.OAuth != nil && serverConfig.OAuth.ClientID != ""
	if staticClient {
		clientID, clientSecret = serverConfig.OAuth.ClientID, serverConfig.OAuth.ClientSecret
	}
	// Login and refresh refuse an unresolved reference. Logout still clears
	// the local token, but the revocation must not post the reference text
	// (issue #2396). The resolver's verdict is authoritative when the caller
	// carries it; otherwise only a value that is itself one complete
	// reference is refused, so a resolved secret containing a pattern is sent.
	if clientCredentialUnresolved(clientID, clientSecret, staticClient, options) {
		return contracts.TokenRevocation{Status: contracts.TokenRevocationSkipped, Detail: revokeDetailUnresolvedSecret}
	}
	method := revocationAuthMethod(clientSecret, f.methods)
	httpClient := &http.Client{
		Transport: env.transport(),
		// A revocation request carries a token: it is never re-sent anywhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	// Every token is tried, even after a failure: the access token is still
	// worth revoking when the refresh token's request was refused.
	firstFailure := ""
	for _, tk := range tokens {
		d := postRevocation(ctx, httpClient, u.String(), tk.value, tk.hint, clientID, clientSecret, method)
		if (d == revokeDetailUnauthorized || d == revokeDetailInvalidClient) && method == revokeAuthPost && len(f.methods) == 0 {
			// The metadata names no method, and RFC 8414's default for the
			// revocation endpoint is client_secret_basic: a provider that
			// refused the secret in the body gets it once more as Basic,
			// and keeps Basic for the next token.
			method = revokeAuthBasic
			d = postRevocation(ctx, httpClient, u.String(), tk.value, tk.hint, clientID, clientSecret, method)
		}
		if d != "" && firstFailure == "" {
			firstFailure = tk.hint + ": " + d
		}
	}
	if firstFailure != "" {
		return contracts.TokenRevocation{Status: contracts.TokenRevocationFailed, Detail: firstFailure, Endpoint: host}
	}
	return contracts.TokenRevocation{Status: contracts.TokenRevocationRevoked, Endpoint: host}
}

// clientCredentialUnresolved decides whether the selected client credentials
// are still an unexpanded secret reference and must not be posted.
//
// The config expansion verdict is authoritative for the static pair only when
// the caller actually carried one: a resolved secret may contain a
// ${type:name} substring, so a clean verdict lets such a value through. When
// resolution was not verified (no verdict), the conservative substring check
// from #2415 is kept so a partly unresolved value such as prefix-${env:X} is
// still refused. The persisted DCR/stored pair is never covered by the config
// verdict (an earlier login can have persisted a static pair), so it is
// always checked with the substring rule.
func clientCredentialUnresolved(clientID, clientSecret string, staticClient bool, options *revokeOptions) bool {
	if staticClient && options != nil && options.unresolved != nil {
		return options.unresolved.ClientID || options.unresolved.ClientSecret
	}
	return secret.IsSecretRef(clientID) || secret.IsSecretRef(clientSecret)
}

// revocationAuthMethod picks how a confidential client authenticates at the
// revocation endpoint: client_secret_post (the method mcpproxy uses and
// registers at the token endpoint) unless the metadata lists methods for the
// revocation endpoint that include client_secret_basic but not
// client_secret_post. With no methods listed, a 401 (or a 400 invalid_client)
// to client_secret_post is
// retried once with client_secret_basic (RFC 8414's default for the
// revocation endpoint). A public client sends its client_id only.
func revocationAuthMethod(secret string, supported []string) string {
	if secret == "" {
		return ""
	}
	if len(supported) > 0 && !slices.Contains(supported, revokeAuthPost) && slices.Contains(supported, revokeAuthBasic) {
		return revokeAuthBasic
	}
	return revokeAuthPost
}

// revocationEndpoint finds the revocation_endpoint the way the login and
// refresh find their endpoints: the configured auth_server_metadata_url, else
// the protected-resource / RFC 8414 preflight, both through the discovery
// cache. ok is false when no metadata document could be had.
func revocationEndpoint(env Env, serverConfig *config.ServerConfig, logger *zap.Logger) (string, []string, bool) {
	ov := overridesFromConfig(serverConfig)
	var doc *asMetadataDoc
	if ov.metadataURL != "" {
		d, err := cachedASMetadataDoc(globalDiscoveryCache, serverConfig.URL, ov, ov.metadataURL, func() ([]byte, error) {
			return httpFetchRaw(env, ov.metadataURL, 5*time.Second)
		})
		if err == nil {
			doc = d
		}
	} else if serverConfig.URL != "" {
		_, doc = preflightMetadataURL(env, serverConfig, ov, logger)
	}
	if doc == nil || doc.meta == nil {
		return "", nil, false
	}
	return strings.TrimSpace(doc.meta.RevocationEndpoint), doc.meta.RevocationEndpointAuthMethodsSupported, true
}

// checkRevocationEndpoint accepts an absolute https URL, or http on a
// loopback host, with no user info (which net/http would turn into an
// Authorization header) and no fragment. It returns a detail code otherwise.
func checkRevocationEndpoint(raw string) (*url.URL, string) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.Opaque != "" {
		return nil, revokeDetailInvalidEndpoint
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		if !config.IsLoopbackHost(u.Hostname()) {
			return nil, revokeDetailInsecureEndpoint
		}
	default:
		return nil, revokeDetailInvalidEndpoint
	}
	return u, ""
}

// postRevocation sends one RFC 7009 request. It returns "" on 200 and a
// detail code otherwise. The response body is drained (bounded) and dropped.
func postRevocation(ctx context.Context, c *http.Client, endpoint, token, hint, clientID, clientSecret, method string) string {
	form := url.Values{}
	form.Set("token", token)
	form.Set("token_type_hint", hint)
	if method != revokeAuthBasic {
		if clientID != "" {
			form.Set("client_id", clientID)
		}
		if method == revokeAuthPost {
			form.Set("client_secret", clientSecret)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return revokeDetailInvalidEndpoint
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if method == revokeAuthBasic {
		// RFC 6749 §2.3.1: form-encode the id and secret before Basic.
		req.SetBasicAuth(url.QueryEscape(clientID), url.QueryEscape(clientSecret))
	}
	resp, err := c.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			return revokeDetailTimeout
		}
		return revokeDetailNetwork
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxRevocationResponseBytes))
	switch {
	case resp.StatusCode == http.StatusOK:
		return ""
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return revokeDetailRedirect
	case resp.StatusCode == http.StatusBadRequest:
		// Only the standard error code is looked at, to tell a refused
		// client authentication apart; the body is never kept or logged.
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &e) == nil && e.Error == "invalid_client" {
			return revokeDetailInvalidClient
		}
		return fmt.Sprintf("http_status_%d", resp.StatusCode)
	default:
		return fmt.Sprintf("http_status_%d", resp.StatusCode)
	}
}
