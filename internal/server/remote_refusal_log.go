package server

import (
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/logs"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/remoteingress"
)

// Issue #2247: refused remote requests and failed remote sign-ins are logged.
//
// recordRefusal is the one place a remote refusal is counted (FR-034) and
// logged, so the counters `mcpproxy doctor` and `oauth remote status` show
// and the log lines cannot drift. A line carries the reason, the classifying
// signal, the status, the method, the request path (raw target without its
// query, escaped and bounded), the client IP from the configured
// client_ip_header ("unknown" when absent or not one address), the TCP peer,
// and, where known, the remote client id and the OAuth error code. Never a
// credential, code, query string or body.
//
// The endpoint faces the internet, so the log is bounded: per client IP and
// reason, the first remoteRefusalBurst refusals of a minute are written at
// once (a ban tool sees the first hits promptly) and the rest collapse into
// one "suppressed" line when the minute ends; all lines share a budget of
// remoteRefusalGlobalBudget per minute and at most remoteRefusalMaxKeys
// client/reason pairs are tracked; whatever neither could hold is reported
// in one overflow line per minute. Counters are never collapsed.

const (
	remoteRefusalMessage           = "remote request refused"
	remoteRefusalSuppressedMessage = "remote requests refused (repeats suppressed)"
	remoteRefusalOverflowMessage   = "remote requests refused (log budget exceeded)"

	remoteRefusalWindow       = time.Minute
	remoteRefusalBurst        = 5
	remoteRefusalGlobalBudget = 240
	remoteRefusalMaxKeys      = 1024
	remoteRefusalMaxPath      = 200
	remoteRefusalMaxMethod    = 16
	// remoteRefusalSweepEvery bounds how often a refusal sweeps expired keys.
	remoteRefusalSweepEvery = 5 * time.Second
)

// Reasons of failed sign-ins on the allow-list (in addition to the choke
// point's refusal reasons in remote_ingress.go).
const (
	remoteRefuseUnauthorized    = "unauthorized"     // 401: no or a rejected bearer on /mcp/oauth/<client>
	remoteRefuseForbidden       = "forbidden"        // 403: the login may not reach the remote surface
	remoteRefuseUnavailable     = "unavailable"      // 404: the remote sign-in service is not running
	remoteRefuseRegisterFailed  = "register_failed"  // 4xx from /oauth/register
	remoteRefuseAuthorizeFailed = "authorize_failed" // 4xx from /oauth/authorize
	remoteRefuseWaitFailed      = "wait_failed"      // 4xx from /oauth/wait
	remoteRefuseTokenFailed     = "token_failed"     // 4xx from /oauth/token
)

// remoteRefusalEvent is one refusal as it is logged.
type remoteRefusalEvent struct {
	reason, signal string
	status         int
	method, path   string
	pathTruncated  bool
	clientIP, peer string
	clientID       string
	oauthError     string
}

func (e remoteRefusalEvent) fields() []zap.Field {
	f := []zap.Field{
		logs.StructuredEventField(logs.EventRemoteRequestRefused),
		logs.StructuredCategoryField(logs.CategorySecurityAuth),
		logs.StructuredOutcomeField(logs.OutcomeRefused),
		zap.String("reason", e.reason),
		zap.String("signal", e.signal),
		zap.Int("status", e.status),
		zap.String("method", e.method),
		zap.String("path", e.path),
		zap.String("client_ip", e.clientIP),
		zap.String("peer", e.peer),
	}
	if e.pathTruncated {
		f = append(f, zap.Bool("path_truncated", true))
	}
	if e.clientID != "" {
		f = append(f, zap.String("client_id", e.clientID))
	}
	if e.oauthError != "" {
		f = append(f, zap.String("oauth_error", e.oauthError))
	}
	return f
}

// recordRefusal counts one remote refusal and logs it. res is the request's
// classification (SignalNone for a local request refused for a remote
// credential).
func (s *Server) recordRefusal(r *http.Request, res remoteingress.Result, reason string, status int, clientID, oauthError string) {
	m := s.remote
	if m == nil {
		return
	}
	m.counters.refuse(reason, res.Signal)
	signal := string(res.Signal)
	if res.Signal == remoteingress.SignalNone {
		signal = "local"
	}
	path, truncated := logSafeToken(requestPathForLog(r), remoteRefusalMaxPath)
	method, _ := logSafeToken(r.Method, remoteRefusalMaxMethod)
	if !auth.ValidClientID(clientID) {
		clientID = ""
	}
	m.refusals.log(remoteRefusalEvent{
		reason: reason, signal: signal, status: status,
		method: method, path: path, pathTruncated: truncated,
		clientIP: remoteClientAddr(r, s.remoteConfig()), peer: peerIPForLog(r.RemoteAddr),
		clientID: clientID, oauthError: oauthErrorForLog(oauthError),
	})
}

// refuseRemote counts, logs and answers a refusal (see refuseRequest).
func (s *Server) refuseRemote(w http.ResponseWriter, r *http.Request, res remoteingress.Result, reason string, status int) {
	s.recordRefusal(r, res, reason, status, "", "")
	refuseRequest(w, r, status)
}

// requestPathForLog is the raw request target without its query or fragment.
// An absolute-form target is logged as scheme://host/path with any userinfo
// dropped (a target such as http://user:secret@host/ must not put the
// password in the log); one that does not parse is logged as "-".
func requestPathForLog(r *http.Request) string {
	p := r.RequestURI
	if p == "" && r.URL != nil {
		p = r.URL.EscapedPath()
	}
	if i := strings.IndexAny(p, "?#"); i >= 0 {
		p = p[:i]
	}
	if p == "" || p[0] == '/' || p == "*" {
		return p
	}
	u, err := url.Parse(p)
	if err != nil || u.Scheme == "" || u.Opaque != "" {
		if !strings.ContainsAny(p, "@/") {
			return p // authority-form (CONNECT host:port)
		}
		return "-"
	}
	return u.Scheme + "://" + u.Host + u.EscapedPath()
}

// logSafeToken percent-encodes every byte outside printable ASCII, and the
// quote and backslash, so a value can never break a log line or a parser's
// quoting, and bounds the result to max bytes without splitting an escape. A
// percent sign is kept: a raw request target is already percent-encoded, so
// "%0d" sent and a raw CR logged as "%0D" read the same, as the probe they
// are.
func logSafeToken(s string, maxLen int) (string, bool) {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		var piece string
		if c > 0x20 && c < 0x7f && c != '"' && c != '\\' {
			piece = string(c)
		} else {
			piece = string([]byte{'%', hex[c>>4], hex[c&0xf]})
		}
		if b.Len()+len(piece) > maxLen {
			return b.String(), true
		}
		b.WriteString(piece)
	}
	return b.String(), false
}

// peerIPForLog is the TCP peer's address without its port, or "unknown"
// (Unix socket, named pipe).
func peerIPForLog(remoteAddr string) string {
	if ap, err := netip.ParseAddrPort(remoteAddr); err == nil {
		return ap.Addr().Unmap().String()
	}
	return "unknown"
}

// oauthErrorForLog keeps an OAuth error code only when it has the shape of
// one (RFC 6749 error codes are lower-case words joined by underscores).
func oauthErrorForLog(code string) string {
	if code == "" || len(code) > 64 {
		return ""
	}
	for i := 0; i < len(code); i++ {
		if c := code[i]; (c < 'a' || c > 'z') && c != '_' {
			return ""
		}
	}
	return code
}

// --- the bounded log ---------------------------------------------------------------

type remoteRefusalKey struct{ ip, reason string }

type remoteRefusalCount struct {
	start      time.Time
	logged     int
	suppressed int
}

// remoteRefusalLog writes refusal lines within the bounds described above.
type remoteRefusalLog struct {
	logger *zap.Logger
	now    func() time.Time
	// afterFunc arms the flush timer (time.AfterFunc; replaced in tests).
	afterFunc func(time.Duration, func()) func() bool

	burst, globalBudget, maxKeys int

	mu           sync.Mutex
	keys         map[remoteRefusalKey]*remoteRefusalCount
	windowStart  time.Time // of the global budget
	windowLines  int
	overflow     int // events neither written nor held by a tracked key
	overflowFrom time.Time
	lastSweep    time.Time
	stopTimer    func() bool
	// pending holds lines decided under mu; they are written after mu is
	// released, so a slow log sink never holds up the refusal bookkeeping.
	pending []remoteRefusalLine
}

type remoteRefusalLine struct {
	msg    string
	fields []zap.Field
}

func (l *remoteRefusalLog) emitLocked(msg string, fields ...zap.Field) {
	l.pending = append(l.pending, remoteRefusalLine{msg: msg, fields: fields})
}

// unlockAndWrite releases mu and writes the lines decided under it.
func (l *remoteRefusalLog) unlockAndWrite() {
	lines := l.pending
	l.pending = nil
	l.mu.Unlock()
	for _, ln := range lines {
		l.logger.Warn(ln.msg, ln.fields...)
	}
}

func newRemoteRefusalLog(logger *zap.Logger, now func() time.Time) *remoteRefusalLog {
	if logger == nil {
		logger = zap.NewNop()
	}
	if now == nil {
		now = time.Now
	}
	return &remoteRefusalLog{
		logger: logger, now: now,
		afterFunc: func(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop },
		burst:     remoteRefusalBurst, globalBudget: remoteRefusalGlobalBudget, maxKeys: remoteRefusalMaxKeys,
		keys: map[remoteRefusalKey]*remoteRefusalCount{},
	}
}

// identity is what a line is collapsed on: the client IP when the header
// gave one, else the TCP peer.
func (e remoteRefusalEvent) identity() string {
	if e.clientIP != "" && e.clientIP != "unknown" {
		return e.clientIP
	}
	return "peer:" + e.peer
}

func (l *remoteRefusalLog) log(e remoteRefusalEvent) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.unlockAndWrite()
	now := l.now()
	l.rollWindowLocked(now)
	if now.Sub(l.lastSweep) >= remoteRefusalSweepEvery {
		l.sweepLocked(now)
	}
	k := remoteRefusalKey{ip: e.identity(), reason: e.reason}
	c := l.keys[k]
	if c != nil && now.Sub(c.start) >= remoteRefusalWindow {
		l.summarizeLocked(k, c)
		delete(l.keys, k)
		c = nil
	}
	if c == nil {
		if len(l.keys) >= l.maxKeys {
			l.addOverflowLocked(now, 1)
			return
		}
		c = &remoteRefusalCount{start: now}
		l.keys[k] = c
	}
	if c.logged < l.burst && l.windowLines < l.globalBudget {
		c.logged++
		l.windowLines++
		l.emitLocked(remoteRefusalMessage, e.fields()...)
		return
	}
	c.suppressed++
	l.armLocked()
}

// rollWindowLocked starts a new global budget window when the current one
// has ended, reporting the previous window's overflow first.
func (l *remoteRefusalLog) rollWindowLocked(now time.Time) {
	if !l.windowStart.IsZero() && now.Sub(l.windowStart) < remoteRefusalWindow {
		return
	}
	l.windowStart = now
	l.windowLines = 0
	if l.overflow > 0 {
		l.emitLocked(remoteRefusalOverflowMessage,
			logs.StructuredEventField(logs.EventRemoteRequestSummary),
			logs.StructuredCategoryField(logs.CategorySecurityAuth),
			logs.StructuredOutcomeField(logs.OutcomeSuppressedSummary),
			zap.Int("suppressed", l.overflow),
			zap.Time("since", l.overflowFrom))
		l.overflow = 0
		l.overflowFrom = time.Time{}
	}
}

func (l *remoteRefusalLog) addOverflowLocked(now time.Time, n int) {
	if l.overflow == 0 {
		l.overflowFrom = now
	}
	l.overflow += n
	l.armLocked()
}

// summarizeLocked writes the suppressed line of an ended key, within the
// global budget; past it the count joins the overflow.
func (l *remoteRefusalLog) summarizeLocked(k remoteRefusalKey, c *remoteRefusalCount) {
	l.summarizeForcedLocked(k, c, false)
}

// summarizeForcedLocked is summarizeLocked; forced (flushAll only) writes
// past the budget.
func (l *remoteRefusalLog) summarizeForcedLocked(k remoteRefusalKey, c *remoteRefusalCount, forced bool) {
	if c.suppressed == 0 {
		return
	}
	if !forced && l.windowLines >= l.globalBudget {
		l.addOverflowLocked(c.start, c.suppressed)
		return
	}
	l.windowLines++
	clientIP, peer := k.ip, ""
	if p, ok := strings.CutPrefix(k.ip, "peer:"); ok {
		// No client IP: the key is the TCP peer (the tunnel connector),
		// which must never be offered to a ban tool as the visitor.
		clientIP, peer = "unknown", p
	}
	fields := []zap.Field{
		logs.StructuredEventField(logs.EventRemoteRequestSummary),
		logs.StructuredCategoryField(logs.CategorySecurityAuth),
		logs.StructuredOutcomeField(logs.OutcomeSuppressedSummary),
		zap.String("client_ip", clientIP),
	}
	if peer != "" {
		fields = append(fields, zap.String("peer", peer))
	}
	l.emitLocked(remoteRefusalSuppressedMessage, append(fields,
		zap.String("reason", k.reason),
		zap.Int("suppressed", c.suppressed),
		zap.Time("since", c.start))...)
}

// sweepLocked closes every key whose minute has ended.
func (l *remoteRefusalLog) sweepLocked(now time.Time) {
	l.lastSweep = now
	for k, c := range l.keys {
		if now.Sub(c.start) >= remoteRefusalWindow {
			l.summarizeLocked(k, c)
			delete(l.keys, k)
		}
	}
}

// armLocked arms the flush timer once something is held back, so a burst
// followed by silence is still reported.
func (l *remoteRefusalLog) armLocked() {
	if l.stopTimer != nil {
		return
	}
	l.stopTimer = l.afterFunc(remoteRefusalWindow+time.Second, l.flush)
}

// flush reports what ended windows held back and re-arms while anything is
// still held.
func (l *remoteRefusalLog) flush() {
	l.mu.Lock()
	defer l.unlockAndWrite()
	l.stopTimer = nil
	now := l.now()
	l.rollWindowLocked(now)
	l.sweepLocked(now)
	if l.overflow > 0 {
		l.armLocked()
		return
	}
	for _, c := range l.keys {
		if c.suppressed > 0 {
			l.armLocked()
			return
		}
	}
}

// flushAll reports everything still held back, ended windows or not and
// past the budget, and stops the flush timer. The server calls it once its
// HTTP listener has drained (Shutdown, StopServer), so no refusal counted by
// this process is missing from the log; the log keeps working afterwards
// (a restarted listener).
func (l *remoteRefusalLog) flushAll() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.unlockAndWrite()
	if l.stopTimer != nil {
		l.stopTimer()
		l.stopTimer = nil
	}
	for k, c := range l.keys {
		l.summarizeForcedLocked(k, c, true)
		delete(l.keys, k)
	}
	// The overflow is reported now, but the budget window keeps running: a
	// listener restarted in the same minute gets no fresh budget.
	if l.overflow > 0 {
		l.emitLocked(remoteRefusalOverflowMessage,
			logs.StructuredEventField(logs.EventRemoteRequestSummary),
			logs.StructuredCategoryField(logs.CategorySecurityAuth),
			logs.StructuredOutcomeField(logs.OutcomeSuppressedSummary),
			zap.Int("suppressed", l.overflow),
			zap.Time("since", l.overflowFrom))
		l.overflow = 0
		l.overflowFrom = time.Time{}
	}
}

// --- sign-in outcomes ------------------------------------------------------------

// remoteOutcomeWriter records the status and, for an error, the OAuth error
// code a remote sign-in handler answered with, so serveRemote can record a
// failed sign-in in one place whatever exit the handler took. It only
// observes: it never sees or writes the response body (Write is the embedded
// writer's own), and the error code is reported by oauthJSONError, which
// chose it, not read back from the body.
type remoteOutcomeWriter struct {
	http.ResponseWriter
	status     int
	oauthError string
}

func (w *remoteOutcomeWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *remoteOutcomeWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// noteStatus is how refuseRequest reports a status it writes on a hijacked
// connection, which never passes through WriteHeader.
func (w *remoteOutcomeWriter) noteStatus(status int) {
	if w.status == 0 {
		w.status = status
	}
}

// noteOAuthError is how oauthJSONError reports the error code it answers.
func (w *remoteOutcomeWriter) noteOAuthError(code string) {
	if w.oauthError == "" {
		w.oauthError = code
	}
}

// bodyLimitWriter is the writer to hand http.MaxBytesReader: net/http learns
// of an oversized body through an unexported method of its own
// ResponseWriter (it then closes the connection instead of draining the
// body before the answer), which remoteOutcomeWriter would hide.
func bodyLimitWriter(w http.ResponseWriter) http.ResponseWriter {
	if ow, ok := w.(*remoteOutcomeWriter); ok {
		return ow.ResponseWriter
	}
	return w
}

// outcomeWriterOf finds a remoteOutcomeWriter in w's wrapper chain.
func outcomeWriterOf(w http.ResponseWriter) *remoteOutcomeWriter {
	for range 8 {
		switch x := w.(type) {
		case *remoteOutcomeWriter:
			return x
		case interface{ Unwrap() http.ResponseWriter }:
			w = x.Unwrap()
		default:
			return nil
		}
	}
	return nil
}

// signInFailureReason names a failed answer of a sign-in route.
func signInFailureReason(kind remoteRouteKind) string {
	switch kind {
	case remoteRouteRegister:
		return remoteRefuseRegisterFailed
	case remoteRouteAuthorize:
		return remoteRefuseAuthorizeFailed
	case remoteRouteWait:
		return remoteRefuseWaitFailed
	case remoteRouteToken:
		return remoteRefuseTokenFailed
	}
	return ""
}
