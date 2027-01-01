package httpapi

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/audit"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/telemetry"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/transport"
)

// TagRequestMeta is the edition-neutral request-metadata tag (Spec 107 T050):
// it stores {ClientIP, Mount} on the context for the audit line PR-D writes.
// ClientIP is config.ForwardedHeaders(r, trusted).ClientIP — the forwarded
// address only from a trusted proxy (FR-027), read through the LIVE provider
// per request — and Mount is fixed by the mount point the middleware is
// installed on, never by a header. A nil provider trusts nobody.
func TagRequestMeta(mount reqcontext.Mount, trusted config.TrustedProxiesProvider) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var list []string
			if trusted != nil {
				list = trusted()
			}
			meta := reqcontext.RequestMeta{
				ClientIP: config.ForwardedHeaders(r, list).ClientIP,
				Mount:    mount,
			}
			if mount == reqcontext.MountAPI {
				meta.Surface = string(surfaceFromRequest(r))
				meta.ClientName = r.Header.Get(XMCPProxyClientHeader)
			}
			next.ServeHTTP(w, r.WithContext(reqcontext.WithRequestMeta(r.Context(), meta)))
		})
	}
}

// XMCPProxyClientHeader is the HTTP header that clients (CLI, web UI, tray)
// set so the server can attribute requests to a surface for Tier 2 telemetry.
// Spec 042 User Story 1.
const XMCPProxyClientHeader = "X-MCPProxy-Client"

// XMCPProxyTrayWindowHeader is set to "1" by the macOS app on requests it
// makes while one of its windows (main window, Settings) is open. It carries
// no other value and is only read next to a tray/ client header. Telemetry
// only, never authorization: it feeds surface_requests.tray_window so window
// use can be told apart from menu-only use (issue #2140).
const XMCPProxyTrayWindowHeader = "X-MCPProxy-Tray-Window"

// RegistryGetter returns the current Tier 2 telemetry registry. Middlewares
// take a getter rather than the registry directly so the server can install
// the registry after route setup without re-mounting middlewares.
type RegistryGetter func() *telemetry.CounterRegistry

// SurfaceClassifierMiddleware reads the X-MCPProxy-Client header and
// increments the Tier 2 surface counter for the originating client. A tray
// request that also carries X-MCPProxy-Tray-Window: 1 is counted a second
// time under tray_window (a subset of tray). If the registry getter returns
// nil, the middleware is a no-op.
// Spec 042 User Story 1.
func SurfaceClassifierMiddleware(getReg RegistryGetter) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			surface := telemetry.ParseClientSurface(r.Header.Get(XMCPProxyClientHeader))
			if getReg != nil {
				reg := getReg()
				telemetry.RecordSurfaceOn(reg, surface)
				if surface == telemetry.SurfaceTray && reg != nil {
					if values := r.Header.Values("X-MCPProxy-Tray-Actions"); len(values) == 1 {
						recordTrayActions(reg, values[0])
					}
					if r.Header.Get(XMCPProxyTrayWindowHeader) == "1" {
						telemetry.RecordSurfaceOn(reg, telemetry.SurfaceTrayWindow)
					}
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// statusRecorder wraps http.ResponseWriter so we can capture the status code
// for the REST endpoint histogram.
type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (sr *statusRecorder) WriteHeader(code int) {
	if !sr.wrote {
		sr.status = code
		sr.wrote = true
	}
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Write(b []byte) (int, error) {
	if !sr.wrote {
		sr.status = http.StatusOK
		sr.wrote = true
	}
	return sr.ResponseWriter.Write(b)
}

// RESTEndpointHistogramMiddleware records every REST request under its Chi
// route template + status class. Templates with path parameters are recorded
// without the actual parameter values; unmatched routes are recorded under
// the literal key UNMATCHED. Spec 042 User Story 3.
func RESTEndpointHistogramMiddleware(getReg RegistryGetter) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sr := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(sr, r)

			if getReg == nil {
				return
			}
			reg := getReg()
			if reg == nil {
				return
			}

			template := "UNMATCHED"
			if rctx := chi.RouteContext(r.Context()); rctx != nil {
				if pat := rctx.RoutePattern(); pat != "" {
					template = pat
				}
			}
			cls := fmt.Sprintf("%dxx", sr.status/100)
			telemetry.RecordRESTRequestOn(reg, r.Method, template, cls)
		})
	}
}

// RequestIDMiddleware extracts or generates a request ID for each request.
// If the client provides a valid X-Request-Id header, it is used.
// Otherwise, a new UUID v4 is generated.
// The request ID is:
// - Added to the request context
// - Set in the response header (before calling next handler)
// - Available for logging via GetRequestID(ctx)
func RequestIDMiddleware(next http.Handler) http.Handler {
	return requestIDMiddleware(nil)(next)
}

// requestIDMiddleware is RequestIDMiddleware that also refuses a provided id
// containing a credential the request presents, containing the admin API key
// on a socket connection (adminKey, read per request; nil = none) or shaped
// like a credential the audit log masks: such a value would be echoed
// in the response, written to request-scoped logs and stored on activity
// rows, so the request gets a fresh id instead.
func requestIDMiddleware(adminKey func() string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return requestIDHandler(next, adminKey)
	}
}

func requestIDHandler(next http.Handler, adminKey func() string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Get or generate request ID
		providedID := r.Header.Get(reqcontext.RequestIDHeader)
		// Validate first: an invalid or oversized value is replaced anyway
		// and is never scanned.
		if !reqcontext.IsValidRequestID(providedID) || credentialRequestID(providedID, adminKey, r) ||
			carriesRequestCredential(providedID, r) {
			providedID = ""
		}
		requestID := reqcontext.GetOrGenerateRequestID(providedID)

		// Set response header BEFORE calling next handler
		// This ensures the header is present even if the handler panics
		w.Header().Set(reqcontext.RequestIDHeader, requestID)

		// Add request ID to context
		ctx := reqcontext.WithRequestID(r.Context(), requestID)

		// Call next handler with updated context
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func credentialRequestID(id string, adminKey func() string, r *http.Request) bool {
	if audit.LooksLikeCredential(id) {
		return true
	}
	// The standalone admin-key check runs only on the socket, which needs no
	// key and is authenticated by the OS. Over TCP it would run before
	// authentication and let anyone test key guesses (an echoed id means a
	// wrong guess); a TCP administrator presents the key on the request, so
	// carriesRequestCredential replaces the id there.
	if adminKey == nil || transport.GetConnectionSource(r.Context()) != transport.ConnectionSourceTray {
		return false
	}
	return containsSecret(id, adminKey())
}

// minPresentedSecretLen is the shortest cookie value treated as a
// credential: shorter ones are preferences (theme=dark). Credential slots
// (Authorization, X-API-Key, ?apikey=) count at any length, since an
// operator may configure a short admin key.
const minPresentedSecretLen = 16

// maxPresentedSecrets bounds how many presented values one request may have
// scanned before authentication; a request presenting more gets a fresh id.
const maxPresentedSecrets = 32

// maxPresentedInputBytes bounds the raw query string and Cookie headers the
// middleware parses before authentication; larger inputs get a fresh id.
const maxPresentedInputBytes = 16 << 10

// presentedFieldCost is what each Authorization, X-API-Key or Cookie header
// field, and each further cookie in a Cookie field (its "; " separator
// included), costs against maxPresentedInputBytes on top of its bytes, so many empty fields or cookies
// exhaust the budget too, over HTTP/1 and HTTP/2 alike.
const presentedFieldCost = 64

// carriesRequestCredential reports whether id contains a credential the same
// request presents (every Authorization token, X-API-Key and ?apikey= value,
// and every cookie value of at least minPresentedSecretLen bytes). A query
// string plus Authorization, X-API-Key and Cookie fields (each field, and each
// further cookie in a Cookie field, also charged presentedFieldCost) over
// maxPresentedInputBytes, or more than
// maxPresentedSecrets such values, are treated as a match without parsing or
// scanning further, which bounds the work done before authentication. A
// server-edition session id is a plain UUID, the shape of an ordinary request
// id, so only the request itself can tell a label from a live session.
func carriesRequestCredential(id string, r *http.Request) bool {
	inputBytes := len(r.URL.RawQuery)
	for _, name := range []string{"Authorization", "X-API-Key", "Cookie"} {
		for _, v := range r.Header.Values(name) {
			inputBytes += len(v) + presentedFieldCost
			if inputBytes > maxPresentedInputBytes {
				return true
			}
			if name == "Cookie" {
				// Every cookie of a field costs a field: HTTP/2 joins
				// separate Cookie fields into one with "; " before handlers
				// run, and they must cost exactly what they cost over HTTP/1,
				// so the separator already counted in len(v) comes off.
				inputBytes += strings.Count(v, ";") * (presentedFieldCost - len("; "))
				if inputBytes > maxPresentedInputBytes {
					return true
				}
			}
		}
	}
	if inputBytes > maxPresentedInputBytes {
		return true
	}
	presented := make([]string, 0, maxPresentedSecrets)
	// add reports false once the cap is exceeded, and the caller returns at
	// once: nothing further is trimmed or parsed for an id already replaced.
	add := func(v string, minLen int) bool {
		if v == "" || len(v) < minLen {
			return true
		}
		if len(presented) == maxPresentedSecrets {
			return false
		}
		presented = append(presented, v)
		return true
	}
	for _, auth := range r.Header.Values("Authorization") {
		// The scheme ends at the first space or tab (RFC 9110 allows
		// either): a token after a tab is still the one the id must not carry.
		token := auth
		if i := strings.IndexAny(auth, " \t"); i >= 0 {
			token = strings.Trim(auth[i+1:], " \t")
		}
		if !add(token, 1) {
			return true
		}
	}
	for _, v := range r.Header.Values("X-API-Key") {
		if !add(v, 1) {
			return true
		}
	}
	for _, v := range r.URL.Query()["apikey"] {
		if !add(v, 1) {
			return true
		}
	}
	for _, c := range r.Cookies() {
		if !add(c.Value, minPresentedSecretLen) {
			return true
		}
	}
	found := false
	for _, v := range presented {
		if containsSecret(id, v) {
			found = true
		}
	}
	return found
}

// containsSecret reports whether secret occurs anywhere in id (a label built
// as "trace-<key>" carries the key just the same). Every window is compared
// in constant time and the scan never stops early, so the time taken depends
// only on the two lengths. id is a validated request id (≤256 bytes).
func containsSecret(id, secret string) bool {
	if secret == "" || len(secret) > len(id) {
		return false
	}
	found := 0
	for i := 0; i+len(secret) <= len(id); i++ {
		found |= subtle.ConstantTimeCompare([]byte(id[i:i+len(secret)]), []byte(secret))
	}
	return found == 1
}

// RequestIDLoggerMiddleware creates a logger with the request ID field and adds it to context.
// This middleware should be registered AFTER RequestIDMiddleware.
func RequestIDLoggerMiddleware(logger *zap.SugaredLogger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()

			// Get request ID from context (set by RequestIDMiddleware)
			requestID := reqcontext.GetRequestID(ctx)

			// Create logger with request_id field
			requestLogger := logger.With("request_id", requestID)

			// Also add correlation_id if present
			if correlationID := reqcontext.GetCorrelationID(ctx); correlationID != "" {
				requestLogger = requestLogger.With("correlation_id", correlationID)
			}

			// Store logger in context
			ctx = WithLogger(ctx, requestLogger)

			// Call next handler with updated context
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// WithLogger adds a logger to the context
func WithLogger(ctx context.Context, logger *zap.SugaredLogger) context.Context {
	return context.WithValue(ctx, reqcontext.LoggerKey, logger)
}

// GetLogger retrieves the logger from context, or returns a nop logger if not found
func GetLogger(ctx context.Context) *zap.SugaredLogger {
	if ctx == nil {
		return zap.NewNop().Sugar()
	}
	if logger, ok := ctx.Value(reqcontext.LoggerKey).(*zap.SugaredLogger); ok && logger != nil {
		return logger
	}
	return zap.NewNop().Sugar()
}

// The app piggybacks unsigned menu, main and Settings deltas on regular
// requests. Reject the entire batch if any field is invalid. No dynamic keys.
func recordTrayActions(reg *telemetry.CounterRegistry, raw string) {
	if len(raw) < 5 || len(raw) > 17 {
		return
	}
	fields := strings.Split(raw, ",")
	var counts [3]uint16
	if len(fields) != len(counts) {
		return
	}
	for i, field := range fields {
		n, err := strconv.ParseUint(field, 10, 16)
		if err != nil {
			return
		}
		counts[i] = uint16(n)
	}
	reg.RecordTrayActions(counts[0], counts[1], counts[2])
}
