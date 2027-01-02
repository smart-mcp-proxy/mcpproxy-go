package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/mcplogin"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/remoteingress"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// Spec 145 PR-2: the remote sign-in endpoints and the remote MCP address.
// Every handler here is reached only through serveRemote (the choke point's
// remote router), so only for a request classified remote while remote mode
// is on, usable and its marker stored. Issuer and resource always come from
// the configured public origin (d.origin), never from request headers.

const (
	// remoteMCPMaxBody bounds one remote MCP request body.
	remoteMCPMaxBody = 4 << 20
	// remoteStreamsPerGrant and remoteStreamsTotal cap remote MCP requests
	// in progress (FR-029). A client such as ChatGPT runs 10 tool calls at
	// once, each with its own handshake: 16 carries such a wave; the total
	// is four sign-ins at full width.
	remoteStreamsPerGrant = 16
	remoteStreamsTotal    = 64
	// remoteListensPerGrant and remoteListensTotal cap open listening
	// streams (GET) apart from requests: clients such as ChatGPT open a new
	// session and stream per conversation and never close the old ones, so
	// past the per-grant cap a sign-in's new stream ends its own oldest one.
	remoteListensPerGrant = 16
	remoteListensTotal    = 64
	// remoteTokenUnauthInflight caps token requests without an authentic
	// refresh token in flight at once (FR-027).
	remoteTokenUnauthInflight = 4
	// remoteFailureBudget is the shared token-endpoint failure budget
	// (FR-027): this many failures, refilled over one minute.
	remoteFailureBudget = 10
	// remoteWaitRefresh is the waiting page's refresh period.
	remoteWaitRefresh = 3
	// remoteCookiePrefix starts the name of a waiting page's binding cookie.
	remoteCookiePrefix = "__Host-mcpproxy-wait-"
	// remoteSessionsPerGrant and remoteSessionsTotal bound the MCP sessions
	// remote logins keep; past them the oldest is ended.
	// A wave of parallel calls opens one session each: 32 keeps a wave's
	// sessions (and the previous wave's) from ending each other mid-call.
	remoteSessionsPerGrant = 32
	remoteSessionsTotal    = 256
)

// remoteSession records which grant created a remote MCP session.
type remoteSession struct {
	grant string
	at    time.Time
}

// remoteState is the server's per-process remote sign-in state: rate
// buckets, the token endpoint's admission counters and the stream slots.
type remoteState struct {
	limiter *mcplogin.Limiter

	mu            sync.Mutex
	tokenInflight int
	failTokens    float64
	failUpdated   time.Time
	streams       map[string]int
	streamsTotal  int
	// listens holds each grant's open listening streams, oldest first;
	// listensClosing counts its evicted ones still running. listensTotal
	// counts the live streams of all grants, listensClosingTotal the
	// evicted ones still running.
	listens             map[string][]*remoteListen
	listensClosing      map[string]int
	listensTotal        int
	listensClosingTotal int
	// sessions binds every MCP session id a remote login created to its
	// grant: the MCP server's session table is shared with the local
	// transports, so a remote request may only name a session its own grant
	// created (FR-021).
	sessions map[string]remoteSession
	// grantLimiter holds the authenticated budgets (per grant), apart from
	// the unauthenticated endpoints' buckets so those cannot crowd it out.
	grantLimiter *mcplogin.Limiter
}

// sessionOwnedBy reports whether sid was created by grantID.
func (st *remoteState) sessionOwnedBy(sid, grantID string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	rs, ok := st.sessions[sid]
	return ok && rs.grant == grantID
}

// bindSession records sid for grantID and returns the session ids to end:
// the grant's oldest past remoteSessionsPerGrant, the oldest overall past
// remoteSessionsTotal.
func (st *remoteState) bindSession(sid, grantID string, now time.Time) []string {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.sessions == nil {
		st.sessions = map[string]remoteSession{}
	}
	st.sessions[sid] = remoteSession{grant: grantID, at: now}
	var evict []string
	oldest := func(match func(remoteSession) bool) (string, int) {
		id, n := "", 0
		var at time.Time
		for k, v := range st.sessions {
			if !match(v) {
				continue
			}
			n++
			if id == "" || v.at.Before(at) {
				id, at = k, v.at
			}
		}
		return id, n
	}
	for {
		id, n := oldest(func(v remoteSession) bool { return v.grant == grantID })
		if n <= remoteSessionsPerGrant {
			break
		}
		delete(st.sessions, id)
		evict = append(evict, id)
	}
	for len(st.sessions) > remoteSessionsTotal {
		id, _ := oldest(func(remoteSession) bool { return true })
		delete(st.sessions, id)
		evict = append(evict, id)
	}
	return evict
}

func (st *remoteState) unbindSession(sid string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.sessions, sid)
}

// remoteSIDWriter sees the response status and headers once, before they
// are sent (to learn the session id an initialize created). It has no Write
// of its own: the body goes straight to the underlying writer. The MCP
// transport always calls WriteHeader before a body that carries a new
// session; a body written without it is simply not bound, so the next
// request naming that session gets 404 (fail closed).
type remoteSIDWriter struct {
	http.ResponseWriter
	onHeader func(h http.Header, status int)
	done     bool
}

func (w *remoteSIDWriter) WriteHeader(status int) {
	if !w.done {
		w.done = true
		h := w.Header()
		// The remote MCP surface answers JSON or an event stream, never a
		// page a browser would render.
		h.Set("X-Content-Type-Options", "nosniff")
		if !remoteMCPContentTypeOK(h.Get("Content-Type")) {
			h.Set("Content-Type", "text/plain; charset=utf-8")
		}
		w.onHeader(h, status)
	}
	w.ResponseWriter.WriteHeader(status)
}

// remoteMCPContentTypeOK reports whether a remote MCP response's content
// type is one the transport legitimately sends: JSON, an event stream or a
// plain-text error. Anything else (none, HTML) is answered as plain text.
func remoteMCPContentTypeOK(ct string) bool {
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	switch mt {
	case "application/json", "text/event-stream", "text/plain":
		return true
	}
	return false
}

func (w *remoteSIDWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		if !w.done {
			w.WriteHeader(http.StatusOK)
		}
		f.Flush()
	}
}

func (w *remoteSIDWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *Server) remoteSvc() *runtime.RemoteOAuthService {
	if s == nil || s.runtime == nil {
		return nil
	}
	return s.runtime.RemoteOAuthService()
}

func (s *Server) remoteRuntimeState() *remoteState {
	s.remoteStateOnce.Do(func() {
		s.remoteStateV = &remoteState{limiter: mcplogin.NewLimiter(nil), grantLimiter: mcplogin.NewLimiter(nil),
			failTokens: remoteFailureBudget, failUpdated: time.Now(), streams: map[string]int{},
			sessions: map[string]remoteSession{}}
	})
	return s.remoteStateV
}

// remoteClientAddr is the visitor address the tunnel reported in the
// configured client_ip_header (FR-031): exactly one address (the rightmost
// entry for X-Forwarded-For), else "unknown". It is used for rate-limit
// buckets and display only.
func remoteClientAddr(r *http.Request, cfg *config.Config) string {
	name := configuredClientIPHeader(cfg)
	if name == "" {
		return "unknown"
	}
	vals := r.Header.Values(name)
	if len(vals) != 1 {
		return "unknown"
	}
	v := strings.TrimSpace(vals[0])
	if strings.EqualFold(name, "x-forwarded-for") {
		if i := strings.LastIndexByte(v, ','); i >= 0 {
			v = strings.TrimSpace(v[i+1:])
		}
	}
	if ip := net.ParseIP(v); ip != nil {
		return ip.String()
	}
	return "unknown"
}

// remoteAllow charges one call of endpoint against key and answers 429 when
// the budget is spent.
func (s *Server) remoteAllow(w http.ResponseWriter, r *http.Request, endpoint, key string, asHTML bool) bool {
	st := s.remoteRuntimeState()
	lim := st.limiter
	if endpoint == mcplogin.EndpointRemoteGrant || endpoint == mcplogin.EndpointRemoteMCP {
		lim = st.grantLimiter
	}
	ok, retry := lim.Allow(endpoint, key)
	if ok {
		return true
	}
	w.Header().Set("Retry-After", strconv.Itoa(retry))
	if asHTML {
		remotePage(w, http.StatusTooManyRequests, remotePageData{Title: "Too many requests", Paras: []string{"Try again in a little while."}}, 0)
	} else {
		oauthJSONError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many requests")
	}
	_ = r
	return false
}

// remoteMCPAllow charges one remote MCP request to its grant's budget. A
// refusal is answered the MCP way: a JSON-RPC error with Retry-After. It is
// decided before the body is read, so the id is null (JSON-RPC 2.0 allows
// that when the request id cannot be determined).
func (s *Server) remoteMCPAllow(w http.ResponseWriter, grantID string) bool {
	ok, retry := s.remoteRuntimeState().grantLimiter.Allow(mcplogin.EndpointRemoteMCP, "grant:"+grantID)
	if ok {
		return true
	}
	w.Header().Set("Retry-After", strconv.Itoa(retry))
	remoteJSONRPCError(w, http.StatusTooManyRequests, -32002, "too many requests for this sign-in")
	return false
}

// --- register ---------------------------------------------------------------------

func (s *Server) remoteRegister(w http.ResponseWriter, r *http.Request, _ remoteingress.Result) {
	svc := s.remoteSvc()
	if svc == nil {
		refuseRequest(w, r, http.StatusNotFound)
		return
	}
	if !s.remoteAllow(w, r, mcplogin.EndpointRemoteRegister, remoteClientAddr(r, s.remoteConfig()), false) ||
		!s.remoteAllow(w, r, mcplogin.EndpointRemoteRegisterAll, "all", false) {
		return
	}
	if !oauthMediaType(r, "application/json") {
		oauthJSONError(w, http.StatusUnsupportedMediaType, "invalid_request", "the body must be application/json")
		return
	}
	var req mcplogin.RegistrationRequest
	dec := json.NewDecoder(http.MaxBytesReader(bodyLimitWriter(w), r.Body, mcplogin.MaxBodyBytes))
	err := dec.Decode(&req)
	if err == nil {
		var extra json.RawMessage
		if err = dec.Decode(&extra); errors.Is(err, io.EOF) {
			err = nil
		} else if err == nil {
			oauthJSONError(w, http.StatusBadRequest, mcplogin.ErrCodeInvalidClientMetadata, "the body must be a single JSON object")
			return
		}
	}
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			oauthJSONError(w, http.StatusRequestEntityTooLarge, mcplogin.ErrCodeInvalidClientMetadata, "the request is too large")
			return
		}
		oauthJSONError(w, http.StatusBadRequest, mcplogin.ErrCodeInvalidClientMetadata, "the body must be a JSON object")
		return
	}
	resp, regErr, err := svc.Register(s.tagRemoteSignIn(r, "oauth-register"), req)
	switch {
	case errors.Is(err, runtime.ErrRemoteDisabled):
		oauthJSONError(w, http.StatusNotFound, "not_found", "not found")
	case err != nil:
		s.logger.Error("remote login: registration failed", zap.Error(err))
		oauthJSONError(w, http.StatusInternalServerError, "server_error", "the server could not complete the request")
	case regErr != nil:
		oauthJSONError(w, http.StatusBadRequest, regErr.Code, regErr.Description)
	default:
		oauthWriteJSON(w, http.StatusCreated, resp)
	}
}

// --- authorize ----------------------------------------------------------------------

// remoteCookieName derives the binding cookie's name from the request handle,
// so two pending requests in one browser keep separate cookies (FR-014).
func remoteCookieName(handle string) string {
	sum := sha256.Sum256([]byte(handle))
	return remoteCookiePrefix + hex.EncodeToString(sum[:8])
}

func (s *Server) remoteAuthorize(w http.ResponseWriter, r *http.Request, d remoteDecision, _ remoteingress.Result) {
	svc := s.remoteSvc()
	if svc == nil {
		refuseRequest(w, r, http.StatusNotFound)
		return
	}
	cfg := s.remoteConfig()
	addr := remoteClientAddr(r, cfg)
	if !s.remoteAllow(w, r, mcplogin.EndpointRemoteAuthorize, addr, true) ||
		!s.remoteAllow(w, r, mcplogin.EndpointRemoteAuthorizeAll, "all", true) {
		return
	}
	q := r.URL.Query()
	res, aerr := svc.BeginAuthorization(runtime.RemoteAuthorizeInput{
		RegistrationID: q.Get("client_id"), RedirectURI: q.Get("redirect_uri"), State: mcplogin.StateToEcho(r.URL.RawQuery, q.Get("state")),
		CodeChallenge: q.Get("code_challenge"), Method: q.Get("code_challenge_method"),
		Resource: q.Get("resource"), ResponseType: q.Get("response_type"), RequesterAddr: addr,
		Repeated: mcplogin.RepeatedParamInQuery(r.URL.RawQuery, mcplogin.AuthorizeParams),
	})
	if aerr != nil {
		switch aerr.Kind {
		case runtime.AuthorizeNotFound:
			remotePage(w, http.StatusNotFound, remotePageData{Title: "Not found", Paras: []string{"This sign-in address is not known."}}, 0)
		case runtime.AuthorizeRedirect:
			params := map[string]string{"error": aerr.Code, "error_description": aerr.Description, "iss": d.origin}
			if aerr.State != "" {
				params["state"] = aerr.State
			}
			// Re-checked here, at the redirect: only a callback registered
			// for this client and still allowed, taken from storage.
			callback, ok := svc.RemoteCallback(q.Get("client_id"), q.Get("resource"), aerr.RedirectURI)
			if !ok {
				remotePage(w, http.StatusBadRequest, remotePageData{Title: "Sign-in request refused", Paras: []string{"The request could not be completed."}}, 0)
				return
			}
			target, err := mcplogin.BuildRedirect(callback, params)
			if err != nil {
				remotePage(w, http.StatusBadRequest, remotePageData{Title: "Sign-in request refused", Paras: []string{"The request could not be completed."}}, 0)
				return
			}
			oauthNoStore(w)
			http.Redirect(w, r, target, http.StatusFound)
		default:
			remotePage(w, http.StatusBadRequest, remotePageData{Title: "Sign-in request refused", Paras: []string{aerr.Description}}, 0)
		}
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: remoteCookieName(res.Handle), Value: res.CookieSecret, Path: "/",
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
		MaxAge: int(time.Until(res.ExpiresAt.Add(mcplogin.RemoteDecidedGrace)) / time.Second),
	})
	oauthNoStore(w)
	http.Redirect(w, r, d.origin+remoteWaitPath+"?request="+url.QueryEscape(res.Handle), http.StatusFound)
}

// --- the waiting page (FR-015) ----------------------------------------------------------

func (s *Server) remoteWait(w http.ResponseWriter, r *http.Request, _ remoteDecision, _ remoteingress.Result) {
	svc := s.remoteSvc()
	if svc == nil {
		refuseRequest(w, r, http.StatusNotFound)
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	handle := ""
	if err == nil && len(q) == 1 && len(q["request"]) == 1 {
		handle = q.Get("request")
	}
	if handle == "" || len(handle) > 128 {
		remotePage(w, http.StatusNotFound, remotePageData{Title: "Unknown sign-in request", Paras: []string{"This sign-in request is unknown or has ended. Start again from the application."}}, 0)
		return
	}
	// The page's periodic refresh is budgeted per request handle.
	if !s.remoteAllow(w, r, mcplogin.EndpointRemoteWait, handle, true) {
		return
	}
	cookie := ""
	if c, err := r.Cookie(remoteCookieName(handle)); err == nil {
		cookie = c.Value
	}
	v, err := svc.Wait(handle, cookie)
	if err != nil {
		if errors.Is(err, runtime.ErrRemoteDisabled) {
			refuseRequest(w, r, http.StatusNotFound)
			return
		}
		remotePage(w, http.StatusNotFound, remotePageData{Title: "Unknown sign-in request", Paras: []string{"This sign-in request is unknown or has ended. Start again from the application."}}, 0)
		return
	}
	if v.Redirect != "" {
		http.SetCookie(w, &http.Cookie{Name: remoteCookieName(handle), Value: "", Path: "/", Secure: true, HttpOnly: true,
			SameSite: http.SameSiteLaxMode, MaxAge: -1})
		oauthNoStore(w)
		http.Redirect(w, r, v.Redirect, http.StatusFound)
		return
	}
	switch v.Status {
	case mcplogin.StatusPending:
		if !v.Bound {
			// FR-015: without the binding cookie, status only.
			remotePage(w, http.StatusOK, remotePageData{Title: "Waiting for approval", Paras: []string{"This sign-in request is waiting for approval. This browser did not start it, so it cannot see its details or finish it."}}, remoteWaitRefresh)
			return
		}
		left := int(time.Until(v.ExpiresAt).Round(time.Minute) / time.Minute)
		if left < 1 {
			left = 1
		}
		name := v.DisplayName
		if name == "" {
			name = v.ClientID
		}
		remotePage(w, http.StatusOK, remotePageData{Title: "Waiting for approval", Wait: &remoteWaitDetails{
			Name: name, ReportedName: v.ReportedName, RedirectHost: v.RedirectHost, Code: v.UserCode, Minutes: left,
			Native: v.Native,
		}}, remoteWaitRefresh)
	case mcplogin.StatusApproved, mcplogin.StatusConsumed:
		remotePage(w, http.StatusOK, remotePageData{Title: "Approved", Paras: []string{"The sign-in request was approved. You can close this page."}}, 0)
	case mcplogin.StatusDenied:
		remotePage(w, http.StatusOK, remotePageData{Title: "Denied", Paras: []string{"The sign-in request was denied."}}, 0)
	case mcplogin.StatusExpired:
		remotePage(w, http.StatusOK, remotePageData{Title: "Expired", Paras: []string{"The sign-in request expired. Start again from the application."}}, 0)
	default:
		remotePage(w, http.StatusOK, remotePageData{Title: "Cancelled", Paras: []string{"The sign-in request was cancelled."}}, 0)
	}
}

// remotePageData is what a remote page shows. Every value is text: the
// template escapes it for its context, so nothing a client registered or
// sent can become markup.
type remotePageData struct {
	Title string
	Paras []string
	Wait  *remoteWaitDetails
}

// remoteWaitDetails is the bound browser's view of a pending request.
type remoteWaitDetails struct {
	Name, ReportedName, RedirectHost, Code string
	Minutes                                int
	// Native: a desktop client; the browser returns to a program on the
	// computer the client runs on.
	Native bool
}

var remotePageTemplate = template.Must(template.New("remote").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>{{.Title}}</title></head>` +
	`<body style="font-family:system-ui,sans-serif;max-width:34rem;margin:4rem auto;padding:0 1rem"><h1>{{.Title}}</h1>` +
	`{{range .Paras}}<p>{{.}}</p>{{end}}` +
	`{{with .Wait}}<p>Waiting for approval of <strong>{{.Name}}</strong>{{if .Native}}, a desktop app{{end}}{{if .ReportedName}} (reports itself as &ldquo;{{.ReportedName}}&rdquo;, unverified){{end}}, returning to <strong>{{.RedirectHost}}</strong>.</p>` +
	`{{if .Native}}<p>After approval this browser returns to a program on the computer it runs on (a loopback address), not to a website. Only continue if you started this sign-in from that desktop app.</p>{{end}}` +
	`<p>Ask the administrator to approve this code on the MCPProxy computer:</p>` +
	`<p style="font:700 2.2rem ui-monospace,monospace;letter-spacing:.15em">{{.Code}}</p>` +
	`<p>This page continues on its own once the request is approved. The code expires in about {{.Minutes}} minute(s).</p>{{end}}` +
	`<p style="color:#666;font-size:.85rem">MCPProxy remote sign-in</p></body></html>`))

// remotePage writes a static page through html/template: no script, no
// external assets, a strict CSP that also forbids framing, no-store and no
// referrer (FR-015).
func remotePage(w http.ResponseWriter, status int, data remotePageData, refresh int) {
	var buf bytes.Buffer
	if err := remotePageTemplate.Execute(&buf, data); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	oauthNoStore(w)
	h := w.Header()
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	if refresh > 0 {
		h.Set("Refresh", strconv.Itoa(refresh))
	}
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

// --- token (FR-024, FR-027) ----------------------------------------------------------------

// reserveFailure takes one slot of the shared failure budget; refund gives it
// back when the request succeeds.
func (st *remoteState) reserveFailure() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	st.failTokens += now.Sub(st.failUpdated).Minutes() * remoteFailureBudget
	if st.failTokens > remoteFailureBudget {
		st.failTokens = remoteFailureBudget
	}
	st.failUpdated = now
	if st.failTokens < 1 {
		return false
	}
	st.failTokens--
	return true
}

func (st *remoteState) refundFailure() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.failTokens++
	if st.failTokens > remoteFailureBudget {
		st.failTokens = remoteFailureBudget
	}
}

func (st *remoteState) enterUnauthToken() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.tokenInflight >= remoteTokenUnauthInflight {
		return false
	}
	st.tokenInflight++
	return true
}

func (st *remoteState) leaveUnauthToken() {
	st.mu.Lock()
	st.tokenInflight--
	st.mu.Unlock()
}

func (s *Server) remoteToken(w http.ResponseWriter, r *http.Request, _ remoteingress.Result) {
	svc := s.remoteSvc()
	if svc == nil {
		refuseRequest(w, r, http.StatusNotFound)
		return
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(strings.ToLower(ct), "application/x-www-form-urlencoded") {
		oauthJSONError(w, http.StatusBadRequest, "invalid_request", "the body must be application/x-www-form-urlencoded")
		return
	}
	r.Body = http.MaxBytesReader(bodyLimitWriter(w), r.Body, mcplogin.MaxBodyBytes)
	if err := r.ParseForm(); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			oauthJSONError(w, http.StatusRequestEntityTooLarge, "invalid_request", "the request is too large")
			return
		}
		oauthJSONError(w, http.StatusBadRequest, "invalid_request", "the body could not be read")
		return
	}
	f := r.PostForm
	if oauthRefuseRepeated(w, f) {
		return
	}
	in := runtime.RemoteTokenInput{Code: f.Get("code"), RedirectURI: f.Get("redirect_uri"), ClientID: f.Get("client_id"),
		CodeVerifier: f.Get("code_verifier"), RefreshToken: f.Get("refresh_token"), Resource: f.Get("resource")}
	grantType := f.Get("grant_type")
	st := s.remoteRuntimeState()

	// Admission before any storage access (FR-027): an authentic refresh
	// token is limited only by its grant's budget; everything else reserves a
	// slot of the shared failure budget (refunded on success) and counts
	// against a small in-flight cap.
	authentic := false
	if grantType == "refresh_token" {
		if gid, ok := svc.AuthenticRefresh(in.RefreshToken); ok {
			authentic = true
			if !s.remoteAllow(w, r, mcplogin.EndpointRemoteGrant, "grant:"+gid, false) {
				return
			}
		}
	}
	if !authentic {
		if !s.remoteAllow(w, r, mcplogin.EndpointRemoteToken, remoteClientAddr(r, s.remoteConfig()), false) {
			return
		}
		if !st.enterUnauthToken() {
			w.Header().Set("Retry-After", "1")
			oauthJSONError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many requests")
			return
		}
		defer st.leaveUnauthToken()
		if !st.reserveFailure() {
			w.Header().Set("Retry-After", "10")
			oauthJSONError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many failed requests")
			return
		}
	}
	var (
		res  runtime.TokenResult
		terr *runtime.TokenError
	)
	ctx := s.tagRemoteSignIn(r, "oauth-token")
	switch grantType {
	case "authorization_code":
		res, terr = svc.Exchange(ctx, in)
	case "refresh_token":
		res, terr = svc.Refresh(ctx, in)
	default:
		oauthJSONError(w, http.StatusBadRequest, "unsupported_grant_type", "only authorization_code and refresh_token are supported")
		return
	}
	if terr != nil {
		status := http.StatusBadRequest
		if terr.Code == runtime.TokenErrServer {
			status = http.StatusInternalServerError
		}
		oauthJSONError(w, status, terr.Code, terr.Description)
		return
	}
	if !authentic {
		st.refundFailure()
	}
	oauthWriteJSON(w, http.StatusOK, res)
}

// --- the remote MCP address (FR-021, FR-022, FR-028, FR-029) -------------------------------

// remoteMCPMethods is the JSON-RPC allow-list of the remote MCP surface: the
// handshake, ping and tools. Prompts, resources, completion, logging and
// anything added later are refused before the transport sees the message.
//
// server/discover is the first request of a 2026-07-28 (modern) client, such
// as ChatGPT's connector. The remote address, like every client-facing
// surface, is pinned to the legacy protocol era (Spec 058 FR-028), so it is
// never served: clientFacingEraGuard (modern version header) or mcp-go (any
// other) answers it with JSON-RPC method-not-found, and the client falls back
// to initialize. It is let through only so it gets that answer instead of an
// HTTP refusal, which modern clients take as "cannot connect". It discloses
// nothing initialize does not.
var remoteMCPMethods = map[string]bool{
	"initialize": true, "ping": true, "tools/list": true, "tools/call": true,
	"notifications/initialized": true, "notifications/cancelled": true, "notifications/progress": true,
	string(mcp.MethodServerDiscover): true,
}

// remoteMCPMessage is one JSON-RPC message of a remote MCP body, as the gate
// reads it.
type remoteMCPMessage struct {
	allowed bool            // a response, or a request/notification with an allowed method
	id      json.RawMessage // the id of a well-formed JSON-RPC 2.0 request (a string or a number), else nil
}

// remoteMCPParse reads every JSON-RPC message of body. ok is false for a body
// that is not one message or a non-empty batch of them, and for a message
// whose top-level members repeat or differ only in case (mcp-go refuses
// those too; the gate refuses them itself so the method it checked is the
// method that would be dispatched).
func remoteMCPParse(body []byte) (msgs []remoteMCPMessage, ok bool) {
	trimmed := bytes.TrimSpace(body)
	var raws []json.RawMessage
	if len(trimmed) > 0 && trimmed[0] == '[' {
		if err := json.Unmarshal(trimmed, &raws); err != nil || len(raws) == 0 {
			return nil, false
		}
	} else {
		raws = []json.RawMessage{trimmed}
	}
	for _, m := range raws {
		members, exact := exactTopLevelMembers(m)
		if !exact {
			return nil, false
		}
		raw, has := members["method"]
		if !has {
			_, hasResult := members["result"]
			_, hasErr := members["error"]
			if !hasResult && !hasErr {
				return nil, false
			}
			msgs = append(msgs, remoteMCPMessage{allowed: true})
			continue
		}
		var method string
		if err := json.Unmarshal(raw, &method); err != nil {
			return nil, false
		}
		msg := remoteMCPMessage{allowed: remoteMCPMethods[method]}
		if id, hasID := members["id"]; hasID && validRequestID(id) && jsonString(members["jsonrpc"]) == mcp.JSONRPC_VERSION {
			msg.id = id
		}
		msgs = append(msgs, msg)
	}
	return msgs, true
}

// remoteMCPBodyAllowed reports whether every JSON-RPC message of body uses an
// allowed method (responses to server requests carry no method).
func remoteMCPBodyAllowed(body []byte) bool {
	msgs, ok := remoteMCPParse(body)
	if !ok {
		return false
	}
	for _, m := range msgs {
		if !m.allowed {
			return false
		}
	}
	return true
}

// remoteMethodGate reads the body of a POST to the remote MCP address and
// refuses it unless every message uses an allowed method. It reports whether
// the request may go on; the body is restored for the transport.
//
// A refused single request with an id is answered the way a server without
// the method answers it: JSON-RPC method-not-found carrying that id, HTTP
// 200. The remote initialize advertises logging (and prompts, when enabled),
// so a client may try logging/setLevel or prompts/list; a standard answer
// lets it carry on with tools instead of failing the connection. Anything
// else refused (a notification, a batch, an ambiguous or malformed message)
// gets HTTP 403. Either way nothing is dispatched.
func remoteMethodGate(w http.ResponseWriter, r *http.Request) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, remoteMCPMaxBody))
	if err != nil {
		remoteJSONRPCError(w, http.StatusRequestEntityTooLarge, -32600, "the request body could not be read")
		return false
	}
	if !remoteMCPBodyAllowed(body) {
		if msgs, ok := remoteMCPParse(body); ok && len(msgs) == 1 && bytes.TrimSpace(body)[0] == '{' && msgs[0].id != nil {
			remoteMethodNotFound(w, msgs[0].id)
			return false
		}
		remoteJSONRPCError(w, http.StatusForbidden, -32601, "method not available on the remote address")
		return false
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	return true
}

// remoteMethodNotFound answers a refused request with JSON-RPC
// method-not-found for its id.
func remoteMethodNotFound(w http.ResponseWriter, id json.RawMessage) {
	oauthNoStore(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id,
		"error": map[string]any{"code": mcp.METHOD_NOT_FOUND, "message": "method not available on the remote address"}})
}

func remoteJSONRPCError(w http.ResponseWriter, status, code int, msg string) {
	oauthNoStore(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": nil,
		"error": map[string]any{"code": code, "message": msg}})
}

func (st *remoteState) takeStream(grantID string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.streamsTotal >= remoteStreamsTotal || st.streams[grantID] >= remoteStreamsPerGrant {
		return false
	}
	st.streams[grantID]++
	st.streamsTotal++
	return true
}

// remoteListen is one open listening stream (GET) of a remote sign-in.
type remoteListen struct {
	end     func()
	closing bool // evicted; its handler has not returned yet
}

// takeListen takes a listening-stream slot for grantID; end ends the stream
// (it must also unblock a write in progress). A grant at its own cap
// (remoteListensPerGrant), or with a stream while all remoteListensTotal are
// taken, evicts its own oldest stream; its end function is returned for the
// caller to run outside the lock. Another grant's stream is never evicted:
// a grant with no stream gets no slot while all are taken.
//
// An evicted stream moves from the live count to the closing count until its
// handler returns. A grant with remoteListensPerGrant streams closing, or all
// grants with remoteListensTotal closing, cannot evict more, so a client
// whose connection stops draining holds at most twice the per-grant cap and
// all remote streams at most twice the total.
func (st *remoteState) takeListen(grantID string, end func()) (l *remoteListen, ok bool, evicted []func()) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.listens == nil {
		st.listens = map[string][]*remoteListen{}
		st.listensClosing = map[string]int{}
	}
	list := st.listens[grantID]
	if len(list) >= remoteListensPerGrant || (st.listensTotal >= remoteListensTotal && len(list) > 0) {
		if st.listensClosing[grantID] >= remoteListensPerGrant || st.listensClosingTotal >= remoteListensTotal {
			return nil, false, nil
		}
		oldest := list[0]
		oldest.closing = true
		st.listensClosing[grantID]++
		st.listensClosingTotal++
		st.listensTotal--
		evicted = append(evicted, oldest.end)
		list = list[1:]
		st.listens[grantID] = list
	}
	if st.listensTotal >= remoteListensTotal {
		return nil, false, evicted
	}
	l = &remoteListen{end: end}
	st.listens[grantID] = append(list, l)
	st.listensTotal++
	return l, true, evicted
}

// releaseListen frees l's slot when its handler returns.
func (st *remoteState) releaseListen(grantID string, l *remoteListen) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if l.closing {
		st.listensClosingTotal--
		if st.listensClosing[grantID]--; st.listensClosing[grantID] <= 0 {
			delete(st.listensClosing, grantID)
		}
		return
	}
	st.listensTotal--
	list := st.listens[grantID]
	for i, x := range list {
		if x == l {
			list = append(list[:i:i], list[i+1:]...)
			break
		}
	}
	if len(list) == 0 {
		delete(st.listens, grantID)
	} else {
		st.listens[grantID] = list
	}
}

func (st *remoteState) releaseStream(grantID string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.streamsTotal--
	if st.streams[grantID]--; st.streams[grantID] <= 0 {
		delete(st.streams, grantID)
	}
}

func (s *Server) remoteMCP(w http.ResponseWriter, r *http.Request, d remoteDecision, res remoteingress.Result, clientID string) {
	svc := s.remoteSvc()
	handler := s.remoteMCPHandler
	if svc == nil || handler == nil {
		s.refuseRemote(w, r, res, remoteRefuseUnavailable, http.StatusNotFound)
		return
	}
	unauthorized := func() {
		s.recordRefusal(r, res, remoteRefuseUnauthorized, http.StatusUnauthorized, clientID, "")
		w.Header().Set("WWW-Authenticate", mcplogin.Challenge(d.origin, clientID))
		oauthNoStore(w)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"Sign in required. Authenticate with an OAuth access token for this address."}`)
	}
	token := oauthBearer(r.Header.Get("Authorization"))
	if !mcplogin.IsRemoteAccessToken(token) {
		unauthorized()
		return
	}
	run := s.oauthRunGen()
	epoch := svc.Epoch()
	scope := svc.ScopeSeq()
	ac, grant, err := svc.AuthenticateRemote(token, clientID, time.Now())
	if err != nil {
		var fb *runtime.ErrRemoteForbidden
		if errors.As(err, &fb) {
			s.recordRefusal(r, res, remoteRefuseForbidden, http.StatusForbidden, clientID, "")
			remoteJSONRPCError(w, http.StatusForbidden, -32001, "remote access refused: "+fb.Error())
			return
		}
		unauthorized()
		return
	}
	if !s.remoteMCPAllow(w, grant.GrantID) {
		return
	}
	gid, exp, accessHash, pin := grant.GrantID, grant.AccessExpiresAt, grant.AccessHash, ac.ProfilePin
	live := func() bool {
		return svc.Epoch() == epoch && svc.ScopeUnchangedSince(clientID, pin, scope) && svc.RemoteGrantLive(gid, accessHash, pin)
	}
	st := s.remoteRuntimeState()
	sid := r.Header.Get(mcpserver.HeaderKeySessionID)
	if sid != "" && !st.sessionOwnedBy(sid, gid) {
		// Not a session this login created (a local session, another
		// login's, an ended one): the same answer as an unknown session.
		remoteJSONRPCError(w, http.StatusNotFound, -32001, "session not found")
		return
	}
	if r.Method == http.MethodGet {
		// A listening stream: its own slots, and a sign-in's new stream ends
		// its oldest past the cap, so abandoned sessions' idle streams never
		// block it or its requests.
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		r = r.WithContext(ctx)
		rc := http.NewResponseController(w)
		// Cancelling alone cannot interrupt a write blocked on a client that
		// stopped reading; the deadlines do (as for a revoke). They are set
		// only while this handler still runs: once it has returned, the
		// connection may already carry another request.
		var endMu sync.Mutex
		finished := false
		defer func() {
			endMu.Lock()
			finished = true
			endMu.Unlock()
		}()
		end := func() {
			cancel()
			endMu.Lock()
			defer endMu.Unlock()
			if finished {
				return
			}
			now := time.Now()
			_ = rc.SetReadDeadline(now)
			_ = rc.SetWriteDeadline(now)
		}
		l, ok, evicted := st.takeListen(gid, end)
		for _, e := range evicted {
			e()
		}
		if !ok {
			w.Header().Set("Retry-After", "1")
			remoteJSONRPCError(w, http.StatusTooManyRequests, -32002, "too many open streams")
			return
		}
		defer st.releaseListen(gid, l)
	} else {
		if !st.takeStream(gid) {
			w.Header().Set("Retry-After", "1")
			remoteJSONRPCError(w, http.StatusTooManyRequests, -32002, "too many open requests for this sign-in")
			return
		}
		defer st.releaseStream(gid)
	}
	if r.Method == http.MethodPost && !remoteMethodGate(w, r) {
		return
	}
	// A revoke, pause or rebind since authentication (or during the upload)
	// refuses the request before anything is dispatched, whatever the
	// method (FR-025); the stream watcher covers what follows.
	if !live() {
		s.recordRefusal(r, res, remoteRefuseForbidden, http.StatusForbidden, clientID, "")
		remoteJSONRPCError(w, http.StatusForbidden, -32001, "remote access refused: the sign-in changed while the request was sent")
		return
	}
	svc.Touch(gid)
	sw := &remoteSIDWriter{ResponseWriter: w, onHeader: func(h http.Header, status int) {
		if status >= 300 {
			return
		}
		// Any session the transport minted (an initialize, with or without
		// a session header) belongs to this login and counts against its cap.
		if created := h.Get(mcpserver.HeaderKeySessionID); created != "" && created != sid {
			for _, old := range st.bindSession(created, gid, time.Now()) {
				s.endRemoteSession(old)
			}
		}
		if sid != "" && r.Method == http.MethodDelete {
			st.unbindSession(sid)
		}
	}}
	s.serveTrackedFunc(sw, r.WithContext(auth.WithAuthContext(r.Context(), ac)), handler, gid, exp, run, live)
}

// endRemoteSession ends an evicted remote session the way a client DELETE
// would, so the transport drops its state as well as the MCP server's.
func (s *Server) endRemoteSession(sessionID string) {
	if s.remoteStreamable == nil {
		if s.remoteMCPServer != nil {
			s.remoteMCPServer.UnregisterSession(context.Background(), sessionID)
		}
		return
	}
	endTransportSession(s.remoteStreamable, sessionID)
	s.idleSessions.terminated(sessionID, s.remoteStreamable)
}

// discardResponseWriter is the response writer of an internal request whose
// answer nobody reads.
type discardResponseWriter struct{ h http.Header }

func (d discardResponseWriter) Header() http.Header         { return d.h }
func (d discardResponseWriter) Write(b []byte) (int, error) { return len(b), nil }
func (d discardResponseWriter) WriteHeader(int)             {}

// serveTrackedFunc is serveTracked with its own liveness check: the request
// ends as soon as live reports false (re-checked every
// oauthStreamCheckInterval and on wake-ups) or the access token expires.
func (s *Server) serveTrackedFunc(w http.ResponseWriter, r *http.Request, next http.Handler, grantID string, expiresAt time.Time, run uint64, live func() bool) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	rc := http.NewResponseController(w)
	release, ok := s.trackOAuthRequestWith(grantID, expiresAt, 0, run, live, func() {
		cancel()
		now := time.Now()
		_ = rc.SetReadDeadline(now)
		_ = rc.SetWriteDeadline(now)
	})
	if !ok {
		oauthJSONError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "the server is shutting down")
		return
	}
	defer release()
	next.ServeHTTP(w, r.WithContext(ctx))
}

// remoteToolAllowed is the FR-022 allow-list of the remote tool surface:
// discovery and the three call variants, describe_tool, read_cache, the
// read-only skills built-ins, and the profile's direct tools on the direct
// surface. Every other built-in, including any added later, is neither
// listed nor callable.
func remoteToolAllowed(name string) bool {
	switch name {
	case "retrieve_tools", "describe_tool", "call_tool_read", "call_tool_write", "call_tool_destructive",
		"read_cache", "retrieve_skills", "load_skill", "read_skill_file":
		return true
	}
	_, _, direct := ParseDirectToolName(name)
	return direct
}

// filterRemoteToolSurface applies remoteToolAllowed to a remote caller's
// tools/list and, through mcp-go's per-call filter check, to tools/call.
func (p *MCPProxyServer) filterRemoteToolSurface(ctx context.Context, tools []mcp.Tool) []mcp.Tool {
	if !auth.AuthContextFromContext(ctx).IsRemote() {
		return tools
	}
	out := make([]mcp.Tool, 0, len(tools))
	for _, t := range tools {
		if remoteToolAllowed(t.Name) {
			out = append(out, t)
		}
	}
	return out
}
