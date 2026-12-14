package oauth

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// configureRemoteCallback retains the loopback listener for local callers, but
// makes the same single-use state dispatcher reachable from the main HTTP mux.
// A config reload must not move a callback while a sign-in is waiting for it,
// including one that has reserved its state and is still building its URL.
func (c *CallbackServer) configureRemoteCallback(callbackURL string) error {
	c.waitersMu.Lock()
	defer c.waitersMu.Unlock()
	if c.remoteCallbackURL != callbackURL && len(c.waiters)+len(c.reserved) > 0 {
		return fmt.Errorf("cannot change oauth.callback_base_url while a sign-in is waiting; finish or cancel that sign-in first")
	}
	c.remoteCallbackURL = callbackURL
	return nil
}

// EffectiveRedirectURI is the exact URI registered with the provider, which
// can differ from the private loopback listener behind a reverse proxy.
func (c *CallbackServer) EffectiveRedirectURI() string {
	c.waitersMu.Lock()
	defer c.waitersMu.Unlock()
	if c.remoteCallbackURL != "" {
		return c.remoteCallbackURL
	}
	return c.RedirectURI
}

// RemoteCallbackHandler is mounted outside API-key middleware: an OAuth
// provider has no API key. The unpredictable, single-use state authenticates
// the callback, and only explicitly configured remote flows can receive it.
func (m *CallbackServerManager) RemoteCallbackHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	encodedName := strings.TrimPrefix(r.URL.EscapedPath(), config.OAuthRemoteCallbackPrefix)
	serverName, err := url.PathUnescape(encodedName)
	if err != nil || encodedName == "" || strings.Contains(encodedName, "/") {
		http.NotFound(w, r)
		return
	}
	c, exists := m.GetCallbackServer(serverName)
	if !exists {
		http.NotFound(w, r)
		return
	}
	c.waitersMu.Lock()
	callbackURL := c.remoteCallbackURL
	c.waitersMu.Unlock()
	expected, err := url.Parse(callbackURL)
	if err != nil || callbackURL == "" || expected.EscapedPath() != r.URL.EscapedPath() {
		http.NotFound(w, r)
		return
	}
	// Spec 135 FR-001: reject malformed, missing or repeated parameters
	// before they can consume a waiter. Invalid public requests must not mark
	// an otherwise healthy upstream as failed; delivery still atomically
	// consumes the matching waiter once.
	query, err := ParseCallbackQuery(r.URL.RawQuery)
	if err != nil {
		http.Error(w, "invalid OAuth callback", http.StatusBadRequest)
		return
	}
	c.handleParsedCallback(w, query, false)
}

// RemoteCallback is an upstream OAuth callback that arrived through the
// remote ingress and passed every Spec 145 FR-007a condition.
type RemoteCallback struct {
	c     *CallbackServer
	query url.Values
}

// Serve delivers the admitted callback to its flow and writes the browser's
// page. A flow that finished between admission and delivery gets the same
// "unknown or expired" page as on the loopback listener; no failure is
// recorded for the upstream either way.
func (rc RemoteCallback) Serve(w http.ResponseWriter) {
	rc.c.handleParsedCallback(w, rc.query, false)
}

// AdmitRemoteCallback decides whether a request classified remote may reach
// the upstream OAuth callback (Spec 145 FR-007a, issue #2255). It does no
// work beyond lookups and writes nothing: on any failed condition it returns
// false and the caller answers the same 404 as for any path outside the
// remote allow-list, so a remote caller learns neither server names nor
// whether a sign-in is in progress. The conditions: GET; no body; origin-form
// target with no fragment; a known server whose configured callback URL has
// publicOrigin as its origin and exactly the request's escaped path; a query
// that passes the Spec 135 FR-001 parse; and a state that is a live waiter
// of that server (not reserved, consumed, expired or invalidated).
func (m *CallbackServerManager) AdmitRemoteCallback(r *http.Request, publicOrigin string) (RemoteCallback, bool) {
	if m == nil || r == nil || r.URL == nil || r.Method != http.MethodGet ||
		r.ContentLength != 0 || len(r.TransferEncoding) > 0 || r.URL.Fragment != "" {
		return RemoteCallback{}, false
	}
	want := callbackOrigin(publicOrigin)
	if want == "" {
		return RemoteCallback{}, false
	}
	// The raw request target, compared byte for byte: no normalisation may
	// make another path match.
	// net/http leaves a literal '#' of an origin-form target in RawQuery,
	// so the raw target is checked for it too.
	rawPath, rawQuery, hasQuery := strings.Cut(r.RequestURI, "?")
	if !hasQuery || rawQuery == "" || rawQuery != r.URL.RawQuery || strings.Contains(r.RequestURI, "#") ||
		!strings.HasPrefix(rawPath, config.OAuthRemoteCallbackPrefix) {
		return RemoteCallback{}, false
	}
	encodedName := strings.TrimPrefix(rawPath, config.OAuthRemoteCallbackPrefix)
	serverName, err := url.PathUnescape(encodedName)
	if err != nil || encodedName == "" || strings.Contains(encodedName, "/") {
		return RemoteCallback{}, false
	}
	// The query is parsed before the server is looked up, so the work done
	// for a known and an unknown name is the same and response timing does
	// not reveal which server names exist.
	query, err := ParseCallbackQuery(rawQuery)
	if err != nil {
		return RemoteCallback{}, false
	}
	c, exists := m.GetCallbackServer(serverName)
	if !exists {
		return RemoteCallback{}, false
	}
	state := query.Get("state")
	c.waitersMu.Lock()
	callbackURL := c.remoteCallbackURL
	_, waiting := c.waiters[state]
	c.waitersMu.Unlock()
	if callbackURL == "" || !waiting {
		return RemoteCallback{}, false
	}
	expected, err := url.Parse(callbackURL)
	if err != nil || expected.EscapedPath() != rawPath || callbackOrigin(expected.Scheme+"://"+expected.Host) != want {
		return RemoteCallback{}, false
	}
	return RemoteCallback{c: c, query: query}, true
}

// callbackOrigin is the comparable form of an https origin: lower-case
// scheme and host, the default port dropped. Anything else is "".
func callbackOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	host := strings.ToLower(u.Host)
	host = strings.TrimSuffix(host, ":443")
	return "https://" + host
}
