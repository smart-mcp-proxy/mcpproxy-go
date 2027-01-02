package server

import (
	"bufio"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/mcplogin"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/remoteingress"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/reqcontext"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 145 PR-1: the remote choke point.
//
// remoteChokePoint is the outermost handler of the main listener (TCP, Unix
// socket and named pipe alike). While remote mode is on, or was ever on and
// not reset (FR-025a), it classifies every request once (FR-005) before any
// other handler runs. A local request continues into exactly the handler
// chain it used before. A remote request never reaches that chain: it is
// served by serveRemote, whose allow-list in this slice holds only the two
// metadata documents; everything else answers 404 without reading the body.
//
// With remote mode never used the choke point does nothing but pass the
// request on (and answer `OPTIONS *` exactly as net/http would, since the
// server's own handler for it is disabled so that the choke point can see
// such requests once remote mode is in use).

const (
	// remoteReadDeadline bounds header-to-end-of-body for a remote request
	// (FR-005a).
	remoteReadDeadline = 30 * time.Second
	// remoteLinger is the time-bounded lingering close of a refused remote
	// request on HTTP/1.x (FR-005a).
	remoteLinger = time.Second
	// remoteProcessingDeadline bounds every non-streaming remote route (FR-009).
	remoteProcessingDeadline = 5 * time.Second
	// remoteMaxInFlight caps concurrently served remote requests (FR-009).
	remoteMaxInFlight = 16
	// remoteMarkerRetry throttles marker re-reads after a storage error.
	remoteMarkerRetry = time.Second
)

// Refusal reasons counted per minute (FR-034).
const (
	remoteRefuseNotAllowed       = "not_allowed"       // 404: outside the allow-list
	remoteRefuseModeOff          = "mode_off"          // 404: remote mode off after use (FR-025a)
	remoteRefuseBody             = "body"              // 413: a body on a GET route
	remoteRefuseBusy             = "busy"              // 429: in-flight cap
	remoteRefuseLocalCredential  = "remote_credential" // 401: a remote credential on a local request (FR-021)
	remoteRefuseMarkerUnwritable = "marker_unwritable" // 404: remote mode on but its marker could not be written
)

const (
	remoteASMetadataPath       = "/.well-known/oauth-authorization-server"
	remoteResourceMetadataPath = "/.well-known/oauth-protected-resource/mcp/oauth/"
)

// remoteMarkerStore is the storage surface of the remote-mode marker;
// *storage.Manager implements it.
type remoteMarkerStore interface {
	RemoteOAuthMarker() (*storage.RemoteOAuthMarker, error)
	EnsureRemoteOAuthMarker(headers []string, now time.Time) (*storage.RemoteOAuthMarker, error)
	DeleteRemoteOAuthMarker() error
}

// remoteMarkerView is the cached marker state.
type remoteMarkerView struct {
	present bool
	headers []string // lower-case
	// readErr marks a view built from a failed read: it counts as present
	// (fail closed) and expires at retryAt.
	readErr bool
	retryAt time.Time
}

// remoteMode is the server's remote-mode state: the marker cache, the
// in-flight cap and the refusal counters.
type remoteMode struct {
	store  func() remoteMarkerStore
	now    func() time.Time
	logger *zap.Logger

	// mu serialises marker writes and reset, so a reset can never interleave
	// with a marker write for an enable it did not see.
	mu   sync.Mutex
	view atomic.Pointer[remoteMarkerView]

	// observedOn is the remote-mode state of the last configuration the
	// pre-publish observer saw (guarded by mu). Reset is refused while it is
	// true, so a reset cannot slip between an enable's marker write and the
	// publication of that enabled configuration.
	observedOn bool
	// sticky holds every client-IP header name this process was asked to
	// record, written to the marker or not. It is merged into the
	// classification for the life of the process, so a failed marker write
	// (or a later unreadable marker) never forgets a tunnel header.
	sticky atomic.Pointer[[]string]
	// used is set once this process has tried to switch remote mode on
	// (marker written or not) and cleared only by a successful reset, so a
	// failed first marker write never leaves the install "never used".
	used atomic.Bool

	inflight atomic.Int64
	counters *remoteCounters
	// refusals writes the bounded refusal log (issue #2247); recordRefusal
	// is the only writer of both it and counters.refuse.
	refusals *remoteRefusalLog

	// onSince is when this process last saw remote mode switched on (unix
	// milliseconds, 0 while off); everClassified is set by the first request
	// classified remote after that (doctor, FR-035 (2)).
	onSince        atomic.Int64
	everClassified atomic.Bool

	lastWriteErrLog atomic.Int64
}

func newRemoteMode(store func() remoteMarkerStore, logger *zap.Logger) *remoteMode {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &remoteMode{store: store, now: time.Now, logger: logger, counters: newRemoteCounters(time.Now),
		refusals: newRemoteRefusalLog(logger, time.Now)}
}

// remoteDecision is what the choke point needs for one request.
type remoteDecision struct {
	// classify: remote mode is on, or was used and not reset.
	classify bool
	// serve: remote mode is on, valid, and its marker is stored, so the
	// remote router may answer. Otherwise every remote request is refused.
	serve bool
	// origin is the configured public origin (serve only).
	origin string
	// headers are extra client-IP header names that mark a request remote.
	headers []string
	// markerFailed: remote mode is on but the marker could not be written.
	markerFailed bool
}

// remoteModeOn reports whether cfg switches remote mode on with a usable
// configuration. Validation refuses anything else at load and reload; this
// is the same check again, so a config that somehow bypassed validation is
// classified (fail closed) but never served.
func remoteModeOn(cfg *config.Config) (on, usable bool, origin string) {
	if !cfg.RemoteOAuthEnabled() {
		return false, false, ""
	}
	origin = cfg.RemoteOAuth.NormalizedPublicOrigin()
	usable = origin != "" && cfg.MCPOAuthEnabled && oauthLoginEditionSupported
	return true, usable, origin
}

func configuredClientIPHeader(cfg *config.Config) string {
	if cfg == nil || cfg.RemoteOAuth == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(cfg.RemoteOAuth.ClientIPHeader))
}

// decide computes the remote decision for cfg. It may write the marker (only
// when remote mode is on and the marker does not yet cover the current
// configuration).
func (m *remoteMode) decide(cfg *config.Config) remoteDecision {
	on, usable, origin := remoteModeOn(cfg)
	hdr := configuredClientIPHeader(cfg)
	if on {
		v, ok := m.ensure(hdr)
		d := remoteDecision{classify: true, headers: m.withSticky(withHeader(v.headers, hdr))}
		if !ok {
			d.markerFailed = true
			return d
		}
		d.serve = usable
		d.origin = origin
		return d
	}
	v := m.current()
	if !v.present && !m.used.Load() {
		return remoteDecision{}
	}
	if !v.present || (!v.readErr && !coversAll(v.headers, m.withSticky(withHeader(nil, hdr)))) {
		// Off after use: keep the marker written and recording every
		// client-IP header the configuration names or this process saw,
		// so removing the remote_oauth block later never forgets a
		// tunnel signal.
		v = m.ensureOffAfterUse(hdr)
	}
	return remoteDecision{classify: true, headers: m.withSticky(withHeader(v.headers, hdr))}
}

// ensureOffAfterUse is ensure for remote mode off: it writes only while the
// install is still "used" when the lock is taken, so a request that raced a
// successful reset does not recreate the marker.
func (m *remoteMode) ensureOffAfterUse(hdr string) *remoteMarkerView {
	m.mu.Lock()
	defer m.mu.Unlock()
	if v := m.loadLocked(); !v.present && !m.used.Load() {
		return v
	}
	v, _ := m.ensureLocked(hdr)
	return v
}

func coversAll(have, want []string) bool {
	for _, h := range want {
		if !slices.Contains(have, h) {
			return false
		}
	}
	return true
}

// withSticky adds the header names remembered by this process.
func (m *remoteMode) withSticky(headers []string) []string {
	if p := m.sticky.Load(); p != nil {
		for _, h := range *p {
			headers = withHeader(headers, h)
		}
	}
	return headers
}

// remember records hdr in the process-lifetime sticky set (caller holds mu).
func (m *remoteMode) remember(hdr string) {
	if hdr == "" {
		return
	}
	var cur []string
	if p := m.sticky.Load(); p != nil {
		cur = *p
	}
	if slices.Contains(cur, hdr) {
		return
	}
	next := append(slices.Clone(cur), hdr)
	m.sticky.Store(&next)
}

// observe is the pre-publish configuration observer: it records whether the
// configuration about to be published switches remote mode on and, if so,
// writes the marker before any request can see that configuration.
func (m *remoteMode) observe(cfg *config.Config) {
	m.mu.Lock()
	defer m.mu.Unlock()
	on := cfg.RemoteOAuthEnabled()
	switch {
	case on && !m.observedOn:
		m.onSince.Store(m.now().UnixMilli())
		m.everClassified.Store(false)
	case !on:
		m.onSince.Store(0)
	}
	m.observedOn = on
	hdr := configuredClientIPHeader(cfg)
	switch {
	case on:
		_, _ = m.ensureLocked(hdr)
	case hdr != "" && (m.used.Load() || m.loadLocked().present):
		_, _ = m.ensureLocked(hdr) // off after use: record the header too
	}
}

func withHeader(headers []string, h string) []string {
	if h == "" || slices.Contains(headers, h) {
		return headers
	}
	return append(slices.Clip(headers), h)
}

// current returns the cached marker view, reading storage on first use (and
// again after a failed read once remoteMarkerRetry has passed).
func (m *remoteMode) current() *remoteMarkerView {
	if v := m.view.Load(); v != nil && (!v.readErr || m.now().Before(v.retryAt)) {
		return v
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.loadLocked()
}

func (m *remoteMode) loadLocked() *remoteMarkerView {
	if v := m.view.Load(); v != nil && (!v.readErr || m.now().Before(v.retryAt)) {
		return v
	}
	st := m.storeOrNil()
	if st == nil {
		v := &remoteMarkerView{}
		return v // no storage (unit tests): never used, nothing cached
	}
	mk, err := st.RemoteOAuthMarker()
	if err != nil {
		m.logger.Warn("cannot read the remote-mode marker; classifying requests as if remote mode was used", zap.Error(err))
		v := &remoteMarkerView{present: true, readErr: true, retryAt: m.now().Add(remoteMarkerRetry)}
		m.view.Store(v)
		return v
	}
	v := &remoteMarkerView{}
	if mk != nil {
		v.present = true
		v.headers = slices.Clone(mk.ClientIPHeaders)
	}
	m.view.Store(v)
	return v
}

func (m *remoteMode) storeOrNil() remoteMarkerStore {
	if m.store == nil {
		return nil
	}
	return m.store()
}

// ensure makes sure the marker exists and records hdr. It reports false when
// the marker could not be written (remote mode must then not serve).
func (m *remoteMode) ensure(hdr string) (*remoteMarkerView, bool) {
	if v := m.view.Load(); v != nil && v.present && !v.readErr && coversAll(v.headers, m.withSticky(withHeader(nil, hdr))) {
		return v, true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ensureLocked(hdr)
}

func (m *remoteMode) ensureLocked(hdr string) (*remoteMarkerView, bool) {
	m.used.Store(true)
	m.remember(hdr)
	v := m.loadLocked()
	// Every header this process was asked to record (the sticky set holds
	// hdr too), so a header whose earlier write failed reaches the marker on
	// the next successful write.
	hs := m.withSticky(nil)
	if v.present && !v.readErr && coversAll(v.headers, hs) {
		return v, true
	}
	st := m.storeOrNil()
	if st == nil {
		return v, false
	}
	mk, err := st.EnsureRemoteOAuthMarker(hs, m.now())
	if err != nil {
		now := m.now().UnixMilli()
		if last := m.lastWriteErrLog.Load(); now-last > time.Minute.Milliseconds() && m.lastWriteErrLog.CompareAndSwap(last, now) {
			m.logger.Error("cannot write the remote-mode marker; remote requests are refused until it is written", zap.Error(err))
		}
		return v, false
	}
	nv := &remoteMarkerView{present: true, headers: slices.Clone(mk.ClientIPHeaders)}
	m.view.Store(nv)
	return nv, true
}

// errRemoteModeOn is returned by reset while remote mode is switched on.
var errRemoteModeOn = errors.New("remote mode is on: switch remote_oauth.enabled off before resetting")

// reset deletes the marker (FR-025a `mcpproxy oauth remote reset`). It is
// refused while remote mode is on in cfg (read under the same lock that
// guards marker writes, so an enable is either seen here or writes the
// marker after the reset).
func (m *remoteMode) reset(cfg func() *config.Config) error {
	_, err := m.resetWith(cfg, nil)
	return err
}

// resetWith is reset that first runs purge (the remote clients,
// registrations and logins, FR-025a). purge runs outside the remote-mode lock
// (it takes runtime locks that a config commit holds while its pre-publish
// observer takes this one); the off-check is repeated before the marker is
// deleted, which happens only after a successful purge, so a failed purge
// leaves remote mode "used" and tunnel traffic refused. The production caller
// holds the config-commit lock throughout (RemoteOAuthService.ResetGuarded),
// so remote mode cannot be switched on in between.
func (m *remoteMode) resetWith(cfg func() *config.Config, purge func() (int, error)) (int, error) {
	m.mu.Lock()
	on := m.observedOn || cfg().RemoteOAuthEnabled()
	m.mu.Unlock()
	if on {
		return 0, errRemoteModeOn
	}
	n := 0
	if purge != nil {
		var err error
		if n, err = purge(); err != nil {
			return 0, fmt.Errorf("remove remote sign-in state: %w", err)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.observedOn || cfg().RemoteOAuthEnabled() {
		return n, errRemoteModeOn
	}
	st := m.storeOrNil()
	if st == nil {
		return n, errors.New("storage is not available")
	}
	if err := st.DeleteRemoteOAuthMarker(); err != nil {
		return n, fmt.Errorf("delete the remote-mode marker: %w", err)
	}
	m.view.Store(&remoteMarkerView{})
	m.used.Store(false)
	m.sticky.Store(nil)
	return n, nil
}

// --- the choke point ------------------------------------------------------------

// remoteChokePoint wraps local, the handler chain every request used before
// Spec 145. It must be the outermost handler of the http.Server.
func (s *Server) remoteChokePoint(local http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := s.remote
		var d remoteDecision
		if m != nil {
			d = m.decide(s.remoteConfig())
		}
		if !d.classify {
			if r.Method == http.MethodOptions && r.RequestURI == "*" {
				serveGeneralOptions(w, r)
				return
			}
			local.ServeHTTP(w, r)
			return
		}
		ipc := GetConnectionSource(r.Context()) == ConnectionSourceTray
		res := remoteingress.Classify(r, ipc, d.headers)
		if !res.Remote {
			if remoteingress.CarriesRemoteCredential(r) {
				s.refuseRemote(w, r, res, remoteRefuseLocalCredential, http.StatusUnauthorized)
				return
			}
			local.ServeHTTP(w, r.WithContext(remoteingress.WithResult(r.Context(), res)))
			return
		}
		m.counters.classified(res.Signal)
		m.everClassified.Store(true)
		if !d.serve {
			reason := remoteRefuseModeOff
			if d.markerFailed {
				reason = remoteRefuseMarkerUnwritable
			}
			s.refuseRemote(w, r, res, reason, http.StatusNotFound)
			return
		}
		s.serveRemote(w, r.WithContext(remoteingress.WithResult(r.Context(), res)), d, res)
	})
}

// remoteConfig is the live config the choke point decides on.
func (s *Server) remoteConfig() *config.Config {
	if s.remoteConfigOverride != nil {
		return s.remoteConfigOverride()
	}
	return s.liveConfig()
}

// serveGeneralOptions answers `OPTIONS *` exactly as net/http's own handler
// does (the server's handler is disabled so the choke point sees these
// requests; with remote mode never used the answer must not change).
func serveGeneralOptions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Length", "0")
	if r.ContentLength != 0 {
		mb := http.MaxBytesReader(w, r.Body, 4<<10)
		_, _ = io.Copy(io.Discard, mb)
	}
}

// remoteRouteKind names one entry of the remote allow-list (FR-007).
type remoteRouteKind int

const (
	remoteRouteNone remoteRouteKind = iota
	remoteRouteASMetadata
	remoteRouteResourceMetadata
	remoteRouteRegister
	remoteRouteAuthorize
	remoteRouteToken
	remoteRouteWait
	remoteRouteMCP
)

const (
	remoteRegisterPath  = "/oauth/register"
	remoteAuthorizePath = "/oauth/authorize"
	remoteTokenPath     = "/oauth/token"
	remoteWaitPath      = "/oauth/wait"
	remoteMCPPrefix     = "/mcp/oauth/"
)

// remoteRoute is the remote router (FR-006, FR-007). It matches the method
// and the raw request target exactly: no percent-encoding, no trailing
// slash, no dot segments, and a query only on the two browser routes
// (authorize, wait), so no normalisation can make another route answer.
func remoteRoute(r *http.Request) (remoteRouteKind, string) {
	if r.URL == nil || r.URL.RawPath != "" || r.URL.Fragment != "" {
		return remoteRouteNone, ""
	}
	p := r.URL.Path
	withQuery := r.URL.RawQuery != "" || r.URL.ForceQuery
	switch {
	case r.RequestURI == p && !withQuery:
	case withQuery && r.RequestURI == p+"?"+r.URL.RawQuery && (p == remoteAuthorizePath || p == remoteWaitPath):
	default:
		return remoteRouteNone, ""
	}
	switch r.Method {
	case http.MethodGet:
		switch p {
		case remoteASMetadataPath:
			return remoteRouteASMetadata, ""
		case remoteAuthorizePath:
			return remoteRouteAuthorize, ""
		case remoteWaitPath:
			return remoteRouteWait, ""
		}
		if id, found := strings.CutPrefix(p, remoteResourceMetadataPath); found && auth.ValidClientID(id) {
			return remoteRouteResourceMetadata, id
		}
	case http.MethodPost:
		switch p {
		case remoteRegisterPath:
			return remoteRouteRegister, ""
		case remoteTokenPath:
			return remoteRouteToken, ""
		}
	}
	if r.Method == http.MethodGet || r.Method == http.MethodPost || r.Method == http.MethodDelete {
		if id, found := strings.CutPrefix(p, remoteMCPPrefix); found && auth.ValidClientID(id) && !withQuery {
			return remoteRouteMCP, id
		}
	}
	return remoteRouteNone, ""
}

// serveRemote serves one remote request on the allow-list, or refuses it.
func (s *Server) serveRemote(w http.ResponseWriter, r *http.Request, d remoteDecision, res remoteingress.Result) {
	m := s.remote
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(remoteReadDeadline))
	kind, clientID := remoteRoute(r)
	if kind == remoteRouteNone {
		// FR-007a: the upstream OAuth callback is on the allow-list only
		// while every one of its conditions holds; otherwise it is the same
		// 404 as any other path.
		if cb, ok := oauth.GetGlobalCallbackManager().AdmitRemoteCallback(r, d.origin); ok {
			s.serveRemoteUpstreamCallback(w, r, res, cb)
			return
		}
		s.refuseRemote(w, r, res, remoteRefuseNotAllowed, http.StatusNotFound)
		return
	}
	hasBody := r.ContentLength != 0 || len(r.TransferEncoding) > 0
	switch kind {
	case remoteRouteRegister, remoteRouteToken:
		if r.ContentLength > mcplogin.MaxBodyBytes {
			s.refuseRemote(w, r, res, remoteRefuseBody, http.StatusRequestEntityTooLarge)
			return
		}
	case remoteRouteMCP:
		if (r.Method != http.MethodPost && hasBody) || r.ContentLength > remoteMCPMaxBody {
			s.refuseRemote(w, r, res, remoteRefuseBody, http.StatusRequestEntityTooLarge)
			return
		}
	default:
		if hasBody {
			s.refuseRemote(w, r, res, remoteRefuseBody, http.StatusRequestEntityTooLarge)
			return
		}
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if kind == remoteRouteMCP {
		// Streaming responses have their own caps (FR-029), not the
		// in-flight cap or the processing deadline.
		s.remoteMCP(w, r, d, res, clientID)
		return
	}
	if m.inflight.Add(1) > remoteMaxInFlight {
		m.inflight.Add(-1)
		s.refuseRemote(w, r, res, remoteRefuseBusy, http.StatusTooManyRequests)
		return
	}
	defer m.inflight.Add(-1)
	// Processing deadline (FR-009): the response must be written within
	// remoteProcessingDeadline.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(remoteProcessingDeadline))
	// A failed sign-in (any 4xx a sign-in route answers, whatever exit its
	// handler took) is recorded here, once (issue #2247).
	if reason := signInFailureReason(kind); reason != "" {
		ow := &remoteOutcomeWriter{ResponseWriter: w}
		w = ow
		defer func() {
			if ow.status >= 400 && ow.status < 500 {
				s.recordRefusal(r, res, reason, ow.status, "", ow.oauthError)
			}
		}()
	}
	switch kind {
	case remoteRouteASMetadata:
		md := mcplogin.AuthorizationServerMetadata(d.origin)
		md["authorization_response_iss_parameter_supported"] = true
		oauthWriteJSON(w, http.StatusOK, md)
	case remoteRouteResourceMetadata:
		oauthWriteJSON(w, http.StatusOK, mcplogin.ProtectedResourceMetadata(d.origin, clientID))
	case remoteRouteRegister:
		s.remoteRegister(w, s.tagRemoteSignIn(r, "oauth-register"), res)
	case remoteRouteAuthorize:
		s.remoteAuthorize(w, r, d, res)
	case remoteRouteToken:
		s.remoteToken(w, s.tagRemoteSignIn(r, "oauth-token"), res)
	case remoteRouteWait:
		s.remoteWait(w, r, d, res)
	}
}

// tagRemoteSignIn gives a public sign-in request the metadata its audit lines
// need (Spec 133), as the loopback routes get: the API mount, the client IP
// under the trusted-proxy rule, and one request id. The X-MCPProxy-Client and
// X-MCPProxy-Surface headers are not read: whoever sends them is anonymous.
func (s *Server) tagRemoteSignIn(r *http.Request, door string) *http.Request {
	ctx := reqcontext.WithRequestMeta(r.Context(), reqcontext.RequestMeta{
		ClientIP: config.ForwardedHeaders(r, s.trustedProxiesProvider()()).ClientIP,
		Mount:    reqcontext.MountAPI,
		Surface:  "api",
	})
	return r.WithContext(withOAuthRequestID(ctx, door))
}

// serveRemoteUpstreamCallback serves an admitted upstream OAuth callback
// (FR-007a) under the FR-009 in-flight cap and processing deadline, with the
// headers every remote page carries: no caching, no referrer, no framing.
func (s *Server) serveRemoteUpstreamCallback(w http.ResponseWriter, r *http.Request, res remoteingress.Result, cb oauth.RemoteCallback) {
	m := s.remote
	if m.inflight.Add(1) > remoteMaxInFlight {
		m.inflight.Add(-1)
		s.refuseRemote(w, r, res, remoteRefuseBusy, http.StatusTooManyRequests)
		return
	}
	defer m.inflight.Add(-1)
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(remoteProcessingDeadline))
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	cb.Serve(w)
}

// --- refusal --------------------------------------------------------------------

// refuseRequest answers status without any handler reading the request body
// (FR-005a). On HTTP/1.x the connection is taken over: the response is
// written with Connection: close, the write side is half-closed so the
// response is delivered, bytes still arriving are discarded unread for at
// most remoteLinger, and the connection is closed. Elsewhere (HTTP/2) the
// response is written and net/http resets the stream since the body is
// unread.
func refuseRequest(w http.ResponseWriter, r *http.Request, status int) {
	if ow := outcomeWriterOf(w); ow != nil {
		ow.noteStatus(status)
	}
	body := refusalBody(status)
	if r.ProtoMajor == 1 {
		if conn, brw, err := http.NewResponseController(w).Hijack(); err == nil {
			writeRefusalAndLinger(conn, brw, r, status, body)
			return
		}
	}
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, body)
	}
}

func refusalBody(status int) string {
	switch status {
	case http.StatusNotFound:
		return "404 page not found\n"
	case http.StatusUnauthorized:
		return "401 unauthorized\n"
	case http.StatusRequestEntityTooLarge:
		return "413 request entity too large\n"
	case http.StatusTooManyRequests:
		return "429 too many requests\n"
	}
	return strconv.Itoa(status) + " " + http.StatusText(status) + "\n"
}

func writeRefusalAndLinger(conn net.Conn, brw *bufio.ReadWriter, r *http.Request, status int, body string) {
	defer conn.Close()
	var b strings.Builder
	fmt.Fprintf(&b, "HTTP/1.1 %d %s\r\n", status, http.StatusText(status))
	b.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	b.WriteString("X-Content-Type-Options: nosniff\r\n")
	b.WriteString("Cache-Control: no-store\r\n")
	fmt.Fprintf(&b, "Content-Length: %d\r\n", len(body))
	b.WriteString("Connection: close\r\n\r\n")
	if r.Method != http.MethodHead {
		b.WriteString(body)
	}
	_ = conn.SetWriteDeadline(time.Now().Add(remoteLinger))
	if _, err := brw.WriteString(b.String()); err != nil {
		return
	}
	if err := brw.Flush(); err != nil {
		return
	}
	closeWrite(conn)
	// Lingering close: discard what is still arriving, unread, for at most
	// remoteLinger, so the peer sees the response rather than a reset.
	deadline := time.Now().Add(remoteLinger)
	_ = conn.SetReadDeadline(deadline)
	_, _ = brw.Discard(brw.Reader.Buffered())
	buf := make([]byte, 4096)
	for time.Now().Before(deadline) {
		if _, err := conn.Read(buf); err != nil {
			return
		}
	}
}

// closeWrite half-closes the write side of conn when the transport allows it.
func closeWrite(conn net.Conn) {
	type closeWriter interface{ CloseWrite() error }
	for range 4 {
		switch c := conn.(type) {
		case *tls.Conn:
			_ = c.CloseWrite()
			return
		case closeWriter:
			_ = c.CloseWrite()
			return
		case *taggedConn:
			conn = c.Conn
		default:
			return
		}
	}
}

// --- counters (FR-034) ------------------------------------------------------------

// remoteCounters counts classified and refused remote requests per minute,
// by reason and by the classifying signal, for the last 24 hours. Refusals
// are counted only by recordRefusal, which also logs them (issue #2247).
type remoteCounters struct {
	mu      sync.Mutex
	now     func() time.Time
	minutes map[int64]*remoteMinute
}

type remoteMinute struct {
	classified map[remoteingress.Signal]int
	refused    map[string]int // "<reason>/<signal>"
}

func newRemoteCounters(now func() time.Time) *remoteCounters {
	return &remoteCounters{now: now, minutes: map[int64]*remoteMinute{}}
}

const remoteCounterWindow = 24 * 60 // minutes

func (c *remoteCounters) bucketLocked() *remoteMinute {
	minute := c.now().Unix() / 60
	b := c.minutes[minute]
	if b == nil {
		for k := range c.minutes {
			if k <= minute-remoteCounterWindow {
				delete(c.minutes, k)
			}
		}
		b = &remoteMinute{classified: map[remoteingress.Signal]int{}, refused: map[string]int{}}
		c.minutes[minute] = b
	}
	return b
}

func (c *remoteCounters) classified(sig remoteingress.Signal) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bucketLocked().classified[sig]++
}

func (c *remoteCounters) refuse(reason string, sig remoteingress.Signal) {
	if c == nil {
		return
	}
	key := reason + "/" + string(sig)
	if sig == remoteingress.SignalNone {
		key = reason + "/local"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bucketLocked().refused[key]++
}

// ingressProbe is what the doctor reads of the ingress state (FR-035).
func (m *remoteMode) ingressProbe() runtime.RemoteIngressProbe {
	p := runtime.RemoteIngressProbe{MarkerPresent: m.current().present || m.used.Load(), EverClassified: m.everClassified.Load()}
	if ms := m.onSince.Load(); ms != 0 {
		p.OnSince = time.UnixMilli(ms)
	}
	snap := m.counters.snapshot(24 * time.Hour)
	p.Classified = make(map[string]int, len(snap.Classified))
	for sig, n := range snap.Classified {
		p.Classified[string(sig)] = n
	}
	p.Refused = snap.Refused
	return p
}

// remoteCountersSnapshot sums the counters of the last window.
type remoteCountersSnapshot struct {
	Classified map[remoteingress.Signal]int
	Refused    map[string]int
}

func (c *remoteCounters) snapshot(window time.Duration) remoteCountersSnapshot {
	out := remoteCountersSnapshot{Classified: map[remoteingress.Signal]int{}, Refused: map[string]int{}}
	if c == nil {
		return out
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	from := (c.now().Add(-window).Unix() / 60)
	for k, b := range c.minutes {
		if k <= from {
			continue
		}
		for s, n := range b.classified {
			out.Classified[s] += n
		}
		for r, n := range b.refused {
			out.Refused[r] += n
		}
	}
	return out
}
