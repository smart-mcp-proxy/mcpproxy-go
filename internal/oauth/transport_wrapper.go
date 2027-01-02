package oauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/dialgate"
)

// OAuthTransportWrapper wraps an HTTP RoundTripper to inject extra OAuth parameters
// into authorization and token requests without modifying the mcp-go library.
//
// This wrapper intercepts HTTP requests and adds custom parameters to:
// - Authorization requests (query parameters)
// - Token exchange requests (form body parameters)
// - Token refresh requests (form body parameters)
//
// The wrapper is stateless and thread-safe for concurrent use.
type OAuthTransportWrapper struct {
	// inner is the wrapped HTTP RoundTripper (typically http.DefaultTransport)
	inner http.RoundTripper

	// extraParams contains the additional OAuth parameters to inject
	// (e.g., RFC 8707 "resource" parameter for Runlayer integration)
	extraParams map[string]string

	// logger for DEBUG level logging of parameter injection
	logger *zap.Logger

	// metadataURL is the authorization server metadata URL mcp-go asks for;
	// the wrapper answers it from snapshot. resolve takes the snapshot when
	// the config was built without one.
	metadataURL string
	resolve     func() (*Snapshot, error)

	// mu guards the snapshot and the endpoint URLs learned from it, which
	// drive FR-025 endpoint-URL matching. A snapshot, once set, stays: one
	// handler uses one document throughout (Spec 135 D3).
	mu       sync.RWMutex
	snapshot *Snapshot
	tokenURL *url.URL
	authzURL *url.URL

	// registration is the authorization server the stored client registration
	// in the config belongs to, nil when the config has none. Set at build.
	registration *storage.OAuthTokenRecord
}

// setMetadata gives the wrapper its snapshot, or the way to take one later.
// Call before the wrapper is used by a client.
func (w *OAuthTransportWrapper) setMetadata(metadataURL string, ov discoveryOverrides, snap *Snapshot, resolve func() (*Snapshot, error)) {
	w.metadataURL = metadataURL
	w.resolve = resolve
	w.mu.Lock()
	w.learnEndpointsLocked(ov.authz, ov.token)
	w.mu.Unlock()
	if snap != nil {
		w.captureSnapshot(snap)
	}
}

func (w *OAuthTransportWrapper) currentSnapshot() *Snapshot {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.snapshot
}

// captureSnapshot keeps the first snapshot and returns the one in use.
func (w *OAuthTransportWrapper) captureSnapshot(snap *Snapshot) *Snapshot {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.snapshot == nil {
		w.snapshot = snap
		w.learnEndpointsLocked(snap.AuthorizationEndpoint, snap.TokenEndpoint)
	}
	return w.snapshot
}

// learnEndpoints records the effective authorization / token endpoint URLs so
// extra_params injection and 201 normalization match on them (FR-025). Empty or
// unparsable values are ignored. w.mu must be held.
func (w *OAuthTransportWrapper) learnEndpointsLocked(authz, token string) {
	parse := func(raw string) *url.URL {
		if raw == "" {
			return nil
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return nil
		}
		return u
	}
	if a := parse(authz); a != nil {
		w.authzURL = a
	}
	if t := parse(token); t != nil {
		w.tokenURL = t
	}
}

// urlEndpointMatch compares scheme, host (with the scheme's default port) and path.
func urlEndpointMatch(a, b *url.URL) bool {
	norm := func(u *url.URL) (string, string, string) {
		port := u.Port()
		if port == "" {
			if strings.EqualFold(u.Scheme, "https") {
				port = "443"
			} else {
				port = "80"
			}
		}
		return strings.ToLower(u.Scheme), strings.ToLower(u.Hostname()) + ":" + port, strings.TrimSuffix(u.Path, "/")
	}
	as, ah, ap := norm(a)
	bs, bh, bp := norm(b)
	return as == bs && ah == bh && ap == bp
}

func (w *OAuthTransportWrapper) matchesToken(req *http.Request) bool {
	if req.Method != http.MethodPost {
		return false
	}
	w.mu.RLock()
	known := w.tokenURL
	w.mu.RUnlock()
	if known != nil {
		return urlEndpointMatch(known, req.URL)
	}
	return isTokenRequest(req)
}

func (w *OAuthTransportWrapper) matchesAuthorization(req *http.Request) bool {
	w.mu.RLock()
	known := w.authzURL
	w.mu.RUnlock()
	if known != nil {
		return urlEndpointMatch(known, req.URL)
	}
	return isAuthorizationRequest(req)
}

// NewOAuthTransportWrapper creates a new transport wrapper that injects extra params.
//
// Parameters:
//   - transport: The base HTTP RoundTripper to wrap (use http.DefaultTransport if nil)
//   - extraParams: Map of extra parameters to inject into OAuth requests
//   - logger: Logger for debug output (uses zap.L() if nil)
//
// Returns a wrapper that can be used as http.Client.Transport.
func NewOAuthTransportWrapper(transport http.RoundTripper, extraParams map[string]string, logger *zap.Logger) *OAuthTransportWrapper {
	if transport == nil {
		transport = http.DefaultTransport
	}
	if logger == nil {
		logger = zap.L().Named("oauth-wrapper")
	}

	// Make a copy to avoid external modifications
	params := make(map[string]string, len(extraParams))
	for k, v := range extraParams {
		params[k] = v
	}

	return &OAuthTransportWrapper{
		inner:       transport,
		extraParams: params,
		logger:      logger,
	}
}

// RoundTrip implements http.RoundTripper by intercepting requests and injecting extra params.
//
// This method:
// 1. Detects OAuth authorization and token requests by URL path
// 2. Clones the request to avoid modifying the original
// 3. Injects extra parameters into query string (authorization) or body (token)
// 4. Delegates to the wrapped transport for actual HTTP execution
// 5. Normalizes HTTP 201 responses to 200 for token requests (some providers like Supabase return 201)
// 6. Logs parameter injection at DEBUG level for observability
func (w *OAuthTransportWrapper) RoundTrip(req *http.Request) (*http.Response, error) {
	if w.isMetadataRequest(req) {
		return w.roundTripMetadata(req)
	}

	// Spec 135 FR-016: the registration request carries the right
	// application_type for its redirect URI.
	req = w.rewriteRegistrationApplicationType(req)

	// The endpoint matchers ignore the query, which may be all that tells the
	// registration endpoint from the other two.
	if isRegistration(req.Context()) {
		return w.roundTripParams(req, false, false, nil)
	}

	tokenReq := w.matchesToken(req)

	if tokenReq && !isJSONBody(req) {
		// GH #1827: every token request leaves one line after it returns:
		// grant type, the refresh flight that sent it, status and duration.
		// Never the query, even where both endpoints share a URL.
		grantType, parsed := peekTokenGrantType(req)
		if v, ok := w.extraParams["grant_type"]; ok && parsed {
			grantType = tokenRequestGrantType(v) // what injectFormParams sends
		}
		start := time.Now()
		var obs tokenResponseObs
		resp, err := w.roundTripParams(req, false, tokenReq, &obs)
		logErr := err
		if logErr == nil {
			logErr = obs.bodyErr // a 2xx whose body was cut short
		}
		LogTokenRequest(req.Context(), w.logger, grantType, obs.status, logErr, time.Since(start))
		return resp, err
	}
	return w.roundTripParams(req, !tokenReq && len(w.extraParams) > 0 && w.matchesAuthorization(req), tokenReq, nil)
}

// tokenResponseObs is what a token request's log line reports about the
// response: the status as the provider sent it, before any normalization, and
// a read error met while the body was buffered for normalization.
type tokenResponseObs struct {
	status  int
	bodyErr error
}

// roundTripParams injects the extra params, sends the request and normalizes
// a token response. obs, when non-nil, receives what the log line reports.
func (w *OAuthTransportWrapper) roundTripParams(req *http.Request, authz, tokenReq bool, obs *tokenResponseObs) (*http.Response, error) {
	send := req
	if len(w.extraParams) > 0 {
		// Clone request to avoid modifying original
		send = req.Clone(req.Context())

		// Detect OAuth endpoint type and inject params appropriately
		if authz {
			w.injectQueryParams(send)
		} else if tokenReq {
			w.injectFormParams(send)
		}
	}

	resp, err := w.inner.RoundTrip(send)
	if obs != nil && resp != nil {
		obs.status = resp.StatusCode
	}
	if err != nil {
		return resp, err
	}
	if req.Method == http.MethodPost {
		refuseRedirect(resp)
	}

	if tokenReq {
		bodyErr := w.normalizeTokenResponse(req, resp)
		if obs != nil {
			obs.bodyErr = bodyErr
		}
	}

	return resp, nil
}

// redirectRefused stands in for the body of a redirect that is not followed.
const redirectRefused = "the endpoint redirected the request; redirects are not followed"

// refuseRedirect makes a redirect of a token or registration request read as
// what it is (Spec 135 FR-010). Its body is not an OAuth answer: an
// "invalid_client" in it must not clear the stored registration. Without a
// Location, net/http returns the response whatever the address looked like.
func refuseRedirect(resp *http.Response) {
	if resp.StatusCode < 300 || resp.StatusCode > 399 {
		return
	}
	if resp.Body != nil {
		_ = resp.Body.Close()
	}
	resp.Body = io.NopCloser(strings.NewReader(redirectRefused))
	resp.ContentLength = int64(len(redirectRefused))
	for _, h := range []string{"Location", "Content-Encoding", "Content-Length", "Content-Type"} {
		resp.Header.Del(h)
	}
}

// maxTokenResponseBodyBytes caps how much of a token response body is buffered
// for normalization. Larger bodies are passed through unchanged.
const maxTokenResponseBodyBytes = 1 << 20

// normalizeTokenResponse post-processes a token endpoint response (code
// exchange or refresh; mcp-go uses the same HTTP client for both) so mcp-go can
// decode it:
//   - 201 Created becomes 200 OK (some providers, e.g. Supabase, return 201
//     but mcp-go only accepts 200);
//   - an "expires_at" that is not an RFC 3339 string (a numeric epoch, null or
//     any other string) is dropped from 2xx JSON bodies, and "expires_in" is
//     derived from a numeric epoch when it is missing (mcp-go decodes
//     "expires_at" into a time.Time and otherwise fails with
//     "Time.UnmarshalJSON: input is not a JSON string"; see
//     normalizeTokenResponseBody).
//
// It returns the read error met while buffering the body, if any; mcp-go
// still sees that error when it reads the body.
func (w *OAuthTransportWrapper) normalizeTokenResponse(req *http.Request, resp *http.Response) error {
	if resp.StatusCode == http.StatusCreated {
		w.logger.Debug("Normalized token response status 201→200",
			zap.String("url", logSafeURL(req.URL.String())))
		resp.StatusCode = http.StatusOK
		resp.Status = "200 OK"
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 || resp.Body == nil {
		return nil
	}
	// A still-encoded body (the transport did not transparently decode it) cannot be parsed here.
	if enc := resp.Header.Get("Content-Encoding"); enc != "" && !strings.EqualFold(enc, "identity") {
		return nil
	}

	orig := resp.Body
	buf, err := io.ReadAll(io.LimitReader(orig, maxTokenResponseBodyBytes+1))
	if err != nil || len(buf) > maxTokenResponseBodyBytes {
		// Hand mcp-go exactly what it would have seen: what we read so far,
		// then the rest of the stream (including a read error, if any).
		resp.Body = &prefixedReadCloser{
			Reader: io.MultiReader(bytes.NewReader(buf), orig),
			Closer: orig,
		}
		return err
	}
	_ = orig.Close()

	out, changed := normalizeTokenResponseBody(buf, time.Now())
	resp.Body = io.NopCloser(bytes.NewReader(out))
	if !changed {
		return nil
	}
	resp.ContentLength = int64(len(out))
	if resp.Header == nil {
		resp.Header = make(http.Header)
	}
	resp.Header.Set("Content-Length", strconv.Itoa(len(out)))
	w.logger.Debug("Normalized token response body: dropped non-RFC3339 expires_at",
		zap.String("url", logSafeURL(req.URL.String())))
	return nil
}

// prefixedReadCloser reads from Reader and closes Closer.
type prefixedReadCloser struct {
	io.Reader
	io.Closer
}

// Bounds for an "expires_in" derived from a numeric "expires_at".
const (
	// epochMillisThreshold: a numeric epoch above this (year ~5138 in seconds)
	// is taken to be in milliseconds, as JS-based providers send. A value still
	// above it after that conversion is not a plausible timestamp and derives
	// no expires_in.
	epochMillisThreshold = 1e11
	// maxDerivedExpiresInSecs caps the derived lifetime (10 years) so mcp-go's
	// time.Duration(ExpiresIn)*time.Second cannot overflow or land far in the future.
	maxDerivedExpiresInSecs = 10 * 366 * 24 * 3600
)

// normalizeTokenResponseBody makes a token response JSON body decodable by
// mcp-go's transport.Token, whose "expires_at" is a time.Time decoded with
// time.Time.UnmarshalJSON (RFC 3339 string only). Some providers (e.g. Better
// Auth) send a numeric Unix epoch, null, or another string form alongside the
// RFC 6749 "expires_in".
//
// If "expires_at" is present and is not an RFC 3339 JSON string it is dropped.
// When it was a number (seconds, or milliseconds above 1e11) or a quoted
// all-digit epoch, and "expires_in" is absent or <= 0, "expires_in" is derived
// as clamp(expires_at - now, 0, 10 years) seconds; implausible epochs derive
// nothing. All other values are carried over verbatim as json.RawMessage. It
// returns the input untouched, with changed=false, when the body is not a JSON
// object or needs no change.
func normalizeTokenResponseBody(body []byte, now time.Time) ([]byte, bool) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil || m == nil {
		return body, false
	}
	rawAt, ok := m["expires_at"]
	if !ok {
		return body, false
	}
	at := bytes.TrimSpace(rawAt)
	if len(at) > 0 && at[0] == '"' {
		// Same decoder mcp-go uses: leave only what it can parse.
		var t time.Time
		if t.UnmarshalJSON(at) == nil {
			return body, false
		}
	}
	delete(m, "expires_at")

	var epoch float64
	haveEpoch := false
	switch {
	case bytes.Equal(at, []byte("null")):
	case len(at) > 0 && at[0] == '"':
		var str string
		if json.Unmarshal(at, &str) == nil && isAllDigits(str) {
			if f, err := strconv.ParseFloat(str, 64); err == nil {
				epoch, haveEpoch = f, true
			}
		}
	default:
		haveEpoch = json.Unmarshal(at, &epoch) == nil
	}

	if haveEpoch {
		var expiresIn float64
		rawIn, hasIn := m["expires_in"]
		inOK := !hasIn || json.Unmarshal(rawIn, &expiresIn) == nil // null decodes to 0
		if inOK && expiresIn <= 0 {
			if epoch > epochMillisThreshold {
				epoch /= 1000
			}
			if epoch <= epochMillisThreshold {
				secs := int64(0)
				if epoch > 0 {
					secs = int64(epoch) - now.Unix()
				}
				if secs < 0 {
					secs = 0
				}
				if secs > maxDerivedExpiresInSecs {
					secs = maxDerivedExpiresInSecs
				}
				m["expires_in"] = json.RawMessage(strconv.FormatInt(secs, 10))
			}
		}
	}

	// Encode without HTML escaping so values such as URLs with "&" stay as sent.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return body, false
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), true
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// peekTokenGrantType returns the request's grant_type as one of a closed set
// of names, read from a copy of the body obtained through GetBody. The
// request and its body are not touched, so how it is sent (retries, Expect:
// 100-continue, streaming) does not change; a body without GetBody, or one
// that is not a form, is "unknown". parsed reports that the form was read.
func peekTokenGrantType(req *http.Request) (grant string, parsed bool) {
	if req.Body == nil || req.Body == http.NoBody {
		// An empty form: injectFormParams still sends the extra params.
		return tokenRequestGrantType(""), true
	}
	// GetBody is set by http.NewRequest for in-memory bodies (what mcp-go and
	// the stored-client refresh send), so reading the copy does not wait on
	// I/O. A body without it is not peeked.
	if req.GetBody == nil {
		return tokenRequestGrantType(""), false
	}
	body, err := req.GetBody()
	if err != nil {
		return tokenRequestGrantType(""), false
	}
	defer body.Close()
	bodyBytes, err := io.ReadAll(io.LimitReader(body, maxTokenRequestPeek+1))
	if err != nil || len(bodyBytes) > maxTokenRequestPeek {
		return tokenRequestGrantType(""), false
	}
	values, err := url.ParseQuery(string(bodyBytes))
	if err != nil {
		return tokenRequestGrantType(""), false
	}
	return tokenRequestGrantType(values.Get("grant_type")), true
}

// isJSONBody reports a JSON request body: a token request is form-encoded
// (RFC 6749 §4.1.3, §6), while a client registration that matched the token
// path pattern sends JSON and is not a token request.
func isJSONBody(req *http.Request) bool {
	mt, _, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if err != nil {
		return false
	}
	return mt == "application/json" || strings.HasSuffix(mt, "+json")
}

// maxTokenRequestPeek bounds how much of a token request body is read to
// learn its grant type; token requests are a few hundred bytes.
const maxTokenRequestPeek = 64 << 10

// tokenRequestGrantType maps a grant_type value to a name safe to log: the
// standard grants by name, anything else as "other", none as "unknown".
func tokenRequestGrantType(v string) string {
	switch v {
	case "":
		return "unknown"
	case "refresh_token", "authorization_code", "client_credentials",
		"urn:ietf:params:oauth:grant-type:device_code",
		"urn:ietf:params:oauth:grant-type:token-exchange",
		"urn:ietf:params:oauth:grant-type:jwt-bearer":
		return v
	default:
		return "other"
	}
}

// LogTokenRequest records one finished token-endpoint request (GH #1827):
// grant type, the refresh flight and trigger that sent it (from ctx; flight
// 0 outside a refresh flight), the HTTP status, an outcome class and the
// duration. outcome is "http_response" when a response arrived (its status
// says what it was), "retired" when the instance was retired under it, or the
// refresh error class of a transport failure. Redirects followed inside the
// request are not logged separately. It
// logs no URL, body, token, code or error text.
func LogTokenRequest(ctx context.Context, logger *zap.Logger, grantType string, status int, err error, d time.Duration) {
	if logger == nil {
		return
	}
	info, _ := RefreshFlightInfoFrom(ctx)
	outcome := "http_response"
	switch {
	case dialgate.IsRetired(err):
		// The instance was retired: its gate refused the request or closed
		// the connection under it, so whether the provider saw it is unknown.
		outcome = "retired"
	case err != nil:
		cls, _ := ClassifyRefreshError(err)
		outcome = string(cls)
	}
	trigger := string(info.Trigger)
	if trigger == "" {
		trigger = "none"
	}
	logger.Info("OAuth token request finished",
		zap.String("grant_type", grantType),
		zap.Uint64("flight", info.Flight),
		zap.String("trigger", trigger),
		zap.Int("http_status", status),
		zap.String("outcome", outcome),
		zap.Duration("duration", d))
}

// isAuthorizationRequest detects if this is an OAuth authorization request
// by checking for common authorization endpoint patterns.
func isAuthorizationRequest(req *http.Request) bool {
	path := req.URL.Path
	// Common OAuth authorization endpoint paths
	return contains(path, "/authorize") || contains(path, "/oauth/authorize")
}

// isTokenRequest detects if this is an OAuth token request (exchange or refresh)
// by checking for token endpoint patterns and POST method.
func isTokenRequest(req *http.Request) bool {
	if req.Method != http.MethodPost {
		return false
	}
	path := req.URL.Path
	// Common OAuth token endpoint paths
	return contains(path, "/token") || contains(path, "/oauth/token")
}

// injectQueryParams adds extra parameters to the authorization URL query string.
//
// This is used for OAuth authorization requests where params are sent as
// URL query parameters (e.g., /authorize?response_type=code&resource=...).
func (w *OAuthTransportWrapper) injectQueryParams(req *http.Request) {
	q := req.URL.Query()

	for k, v := range w.extraParams {
		q.Set(k, v)
	}

	req.URL.RawQuery = q.Encode()

	// Log at DEBUG level with selective masking
	masked := maskExtraParams(w.extraParams)
	w.logger.Debug("Injected extra params into authorization URL",
		zap.String("url", logSafeURL(req.URL.String())),
		zap.Any("extra_params", masked))
}

// injectFormParams adds extra parameters to token request form body.
//
// This is used for OAuth token exchange and refresh requests where params
// are sent as application/x-www-form-urlencoded body parameters.
func (w *OAuthTransportWrapper) injectFormParams(req *http.Request) {
	// Read existing body
	bodyBytes, err := io.ReadAll(req.Body)
	if err != nil {
		w.logger.Warn("Failed to read token request body for extra params injection",
			zap.Error(err))
		return
	}
	req.Body.Close()

	// Parse form values
	values, err := url.ParseQuery(string(bodyBytes))
	if err != nil {
		w.logger.Warn("Failed to parse token request form body",
			zap.Error(err))
		// Restore original body
		req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		return
	}

	// Add extra params
	for k, v := range w.extraParams {
		values.Set(k, v)
	}

	// Encode modified form and update request
	newBody := values.Encode()
	req.Body = io.NopCloser(bytes.NewBufferString(newBody))
	req.ContentLength = int64(len(newBody))

	// Ensure correct content type
	if req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}

	// Log at DEBUG level with selective masking
	masked := maskExtraParams(w.extraParams)
	w.logger.Debug("Injected extra params into token request body",
		zap.String("url", logSafeURL(req.URL.String())),
		zap.Any("extra_params", masked))
}

// contains is a helper to check if a string contains a substring (case-sensitive).
func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > len(substr) &&
		(bytes.Contains([]byte(s), []byte(substr))))
}

// isMetadataRequest reports whether req is the GET mcp-go issues for the
// authorization server metadata document this wrapper was configured with.
func (w *OAuthTransportWrapper) isMetadataRequest(req *http.Request) bool {
	if req.Method != http.MethodGet || w.metadataURL == "" {
		return false
	}
	// Compare parsed forms: net/url lowercases the scheme of a configured
	// "HTTPS://…", and a missed match would fetch the document unchecked.
	u, err := url.Parse(w.metadataURL)
	return err == nil && req.URL.String() == u.String()
}

// roundTripMetadata answers mcp-go's metadata GET from the snapshot, so the
// library never searches for metadata or guesses endpoints itself. Without a
// snapshot it resolves one; failures are cached for 30s by the discovery
// cache. A status failure replays its status code, any other the error.
func (w *OAuthTransportWrapper) roundTripMetadata(req *http.Request) (*http.Response, error) {
	snap := w.currentSnapshot()
	if snap == nil {
		if w.resolve == nil {
			return nil, errors.New("OAuth metadata unavailable")
		}
		resolved, err := w.resolve()
		if err != nil {
			var st errHTTPStatus
			if asMetadataRefusal(err) == nil && errors.As(err, &st) {
				return &http.Response{
					Status:     strconv.Itoa(int(st)) + " " + http.StatusText(int(st)),
					StatusCode: int(st),
					Proto:      "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
					Header:  make(http.Header),
					Body:    io.NopCloser(bytes.NewReader(nil)),
					Request: req,
				}, nil
			}
			return nil, err
		}
		snap = w.captureSnapshot(resolved)
	}
	body := snap.body

	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	return &http.Response{
		Status:        "200 OK",
		StatusCode:    http.StatusOK,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        h,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}, nil
}

// errHTTPStatus is a metadata request that was answered with another status
// than 200.
type errHTTPStatus int

func (e errHTTPStatus) Error() string {
	return "HTTP " + strconv.Itoa(int(e)) + ": " + http.StatusText(int(e))
}
