package stdiobridge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/socket"
)

// Kind is the transport kind of a candidate (FR-003).
type Kind int

const (
	// KindIPC is the core's Unix socket or Windows named pipe.
	KindIPC Kind = iota + 1
	// KindDiscoveredTCP is the config's loopback listen address
	// (--tcp-fallback only); it never carries a credential.
	KindDiscoveredTCP
	// KindExplicit is --url or an http(s) MCPPROXY_TRAY_ENDPOINT.
	KindExplicit
)

func (k Kind) String() string {
	switch k {
	case KindIPC:
		return "ipc"
	case KindDiscoveredTCP:
		return "tcp"
	case KindExplicit:
		return "explicit"
	}
	return "unknown"
}

// Candidate is one place a core may answer.
type Candidate struct {
	Kind Kind
	// URL is the full MCP URL. For IPC it is http://localhost<path>; the
	// host is never dialed.
	URL string
	// IPC is the unix:// or npipe:// endpoint of an IPC candidate.
	IPC string
}

const (
	maxHeaderBytes   = 64 << 10
	maxSessionID     = 1 << 10
	maxInstanceID    = 128
	maxRefusalBody   = 64 << 10
	refusalBodyLimit = 5 * time.Second
	attemptTimeout   = 2 * time.Second
	readyBodyLimit   = 4 << 10
	headerInstance   = "X-MCPProxy-Instance"
	headerSession    = "Mcp-Session-Id"
	headerProtocol   = "MCP-Protocol-Version"
	headerAPIKey     = "X-API-Key"
)

var (
	errPeerRejected    = errors.New("IPC peer is not the current user")
	errCoreTooOld      = errors.New("the core did not send its instance id")
	errInstanceChanged = errors.New("the core instance changed")
	errFenced          = errors.New("exchange fenced")
	errNotLoopback     = errors.New("refusing to send a credential over plain http to a non-loopback address")
)

// exchange is one HTTP request/response the bridge makes. Its sticky
// possiblyWritten marker is set before the first byte of the request reaches
// the OS (FR-009): until then a failure proves non-delivery.
type exchange struct {
	mu      sync.Mutex
	written bool
	conn    net.Conn
	fenced  bool
	// gate, when set, is checked right before the first byte: false fences
	// the exchange (its generation ended, or the frame is no longer live).
	// When lock is set the gate runs with it held and the first byte is
	// committed before it is released, so a retirement or generation change
	// (made under the same lock) either fences the exchange or comes after
	// the commitment.
	gate func() bool
	lock sync.Locker
	// cancel, when set (under the bridge lock), aborts the exchange: the
	// cutover uses it for a written request that has no answer yet.
	cancel context.CancelFunc
}

func (e *exchange) possiblyWritten() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.written
}

// fenceIfUnwritten makes every later write of the exchange fail without a
// byte. It returns false when a byte may already have been written.
func (e *exchange) fenceIfUnwritten() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.written {
		return false
	}
	e.fenced = true
	return true
}

func (e *exchange) isFenced() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.fenced
}

type exchangeKey struct{}

func withExchange(ctx context.Context, ex *exchange) context.Context {
	return context.WithValue(ctx, exchangeKey{}, ex)
}

// trackedConn binds a connection to one exchange: net/http may retry some
// requests on a new connection by itself; a second connection of the same
// exchange fails before its first byte.
type trackedConn struct {
	net.Conn
	ex *exchange
}

func (c *trackedConn) Write(p []byte) (int, error) {
	if ex := c.ex; ex != nil {
		if err := ex.commit(c); err != nil {
			return 0, err
		}
	}
	return c.Conn.Write(p)
}

// commit runs the gate (under its lock, which comes before ex.mu: the
// bridge takes ex.mu while holding its own lock when it fences) and marks
// the exchange written on c, all before the lock is released.
func (ex *exchange) commit(c net.Conn) error {
	if ex.gate != nil && !ex.possiblyWritten() {
		if ex.lock != nil {
			ex.lock.Lock()
			defer ex.lock.Unlock()
		}
		if !ex.gate() {
			ex.fenceIfUnwritten()
		}
	}
	ex.mu.Lock()
	defer ex.mu.Unlock()
	if ex.fenced || (ex.conn != nil && ex.conn != c) {
		return errFenced
	}
	ex.conn = c
	ex.written = true
	return nil
}

// target is a candidate with its HTTP client.
type target struct {
	cand       Candidate
	client     *http.Client
	credential string // sent on this target ("" for discovered TCP)
	mcpURL     *url.URL
	// sessionInstance returns the instance id the session recorded ("" if
	// none); used by the same-connection /ready check.
	sessionInstance func() string
}

// transportOptions are the hooks a target needs from the bridge.
type transportOptions struct {
	credential      string
	userAgent       string
	peerCheck       func(net.Conn) error
	sessionInstance func() string
	dialTimeout     time.Duration
	// onTooOld is called when a same-connection /ready proves a core without
	// the instance guard (FR-003: the candidate is skipped with a stderr line).
	onTooOld func()
}

func newTarget(c Candidate, o transportOptions) (*target, error) {
	u, err := url.Parse(c.URL)
	if err != nil {
		return nil, err
	}
	t := &target{cand: c, mcpURL: u, sessionInstance: o.sessionInstance}
	if c.Kind != KindDiscoveredTCP {
		t.credential = o.credential
	}
	tr := &http.Transport{
		DisableKeepAlives:      true, // one connection per exchange (FR-009)
		DisableCompression:     true, // no automatic Accept-Encoding header (FR-005: only checked headers are sent)
		MaxResponseHeaderBytes: maxHeaderBytes,
		TLSNextProto:           map[string]func(string, *tls.Conn) http.RoundTripper{}, // HTTP/1.1 only
		Proxy:                  nil,
	}
	switch c.Kind {
	case KindIPC:
		dial, _, err := socket.CreateDialer(c.IPC)
		if err != nil || dial == nil {
			return nil, fmt.Errorf("invalid IPC endpoint")
		}
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			dctx, cancel := context.WithTimeout(ctx, o.dialTimeout)
			defer cancel()
			conn, err := dial(dctx, "", "")
			if err != nil {
				return nil, err
			}
			if err := o.peerCheck(conn); err != nil {
				_ = conn.Close()
				return nil, errPeerRejected
			}
			// A scoped credential (or a session guarded by an instance id)
			// is written only to a connection whose peer proved, on that
			// same connection, to be a core that runs the instance guard
			// (FR-003).
			if o.credential != "" || o.sessionInstance() != "" {
				deadline, _ := dctx.Deadline()
				if err := readyOnConn(conn, o.userAgent, o.sessionInstance(), deadline); err != nil {
					_ = conn.Close()
					if errors.Is(err, errCoreTooOld) && o.onTooOld != nil {
						o.onTooOld()
					}
					return nil, err
				}
			}
			return &trackedConn{Conn: conn, ex: exchangeFrom(ctx)}, nil
		}
	default:
		credentialed := t.credential != "" && u.Scheme == "http"
		dialTCP := func(ctx context.Context, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			hosts := []string{host}
			if strings.EqualFold(host, "localhost") {
				hosts = []string{"127.0.0.1", "::1"} // FR-005b: no name resolution
			}
			var lastErr error
			d := net.Dialer{Timeout: o.dialTimeout}
			for _, h := range hosts {
				conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(h, port))
				if err != nil {
					lastErr = err
					continue
				}
				if credentialed || c.Kind == KindDiscoveredTCP {
					if ra, ok := conn.RemoteAddr().(*net.TCPAddr); !ok || !ra.IP.IsLoopback() {
						_ = conn.Close()
						return nil, errNotLoopback
					}
				}
				return conn, nil
			}
			return nil, lastErr
		}
		tr.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
			conn, err := dialTCP(ctx, addr)
			if err != nil {
				return nil, err
			}
			return &trackedConn{Conn: conn, ex: exchangeFrom(ctx)}, nil
		}
		tr.DialTLSContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
			raw, err := dialTCP(ctx, addr)
			if err != nil {
				return nil, err
			}
			host, _, _ := net.SplitHostPort(addr)
			tc := tls.Client(raw, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}})
			hctx, cancel := context.WithTimeout(ctx, o.dialTimeout)
			defer cancel()
			if err := tc.HandshakeContext(hctx); err != nil {
				_ = raw.Close()
				return nil, err
			}
			return &trackedConn{Conn: tc, ex: exchangeFrom(ctx)}, nil
		}
	}
	t.client = &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse // FR-005b: never follow a redirect
		},
	}
	return t, nil
}

func exchangeFrom(ctx context.Context) *exchange {
	ex, _ := ctx.Value(exchangeKey{}).(*exchange)
	return ex
}

// readyOnConn sends a credential-free GET /ready on conn and requires a 200
// carrying the instance id (equal to want when want is set), with a body of
// at most 4 KiB read within 2 s (FR-003).
func readyOnConn(conn net.Conn, userAgent, want string, deadline time.Time) error {
	if limit := time.Now().Add(attemptTimeout); deadline.IsZero() || deadline.After(limit) {
		deadline = limit
	}
	_ = conn.SetDeadline(deadline)
	defer func() { _ = conn.SetDeadline(time.Time{}) }()
	req := "GET /ready HTTP/1.1\r\nHost: localhost\r\nUser-Agent: " + userAgent + "\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		return err
	}
	// The connection budget is the header bound plus the body bound; each
	// bound is then checked on its own.
	const budget = maxHeaderBytes + readyBodyLimit
	lr := &limitedConnReader{r: conn, n: budget}
	br := bufio.NewReaderSize(lr, 4096)
	var resp *http.Response
	for {
		r, err := http.ReadResponse(br, nil)
		if err != nil {
			return err
		}
		// An informational answer (e.g. 103 Early Hints) precedes the
		// final one; its bytes count against the header bound, which also
		// bounds how many there can be.
		// Only HTTP/1.1, interim answers too: for HTTP/1.0 http.ReadResponse
		// drops Transfer-Encoding without reporting it.
		if r.ProtoMajor != 1 || r.ProtoMinor != 1 {
			return fmt.Errorf("malformed /ready answer")
		}
		if r.StatusCode >= 100 && r.StatusCode < 200 && r.StatusCode != http.StatusSwitchingProtocols {
			// An informational answer carries no framing headers, and its
			// session headers obey the same limits (FR-014).
			if r.Header.Get("Content-Length") != "" || len(r.TransferEncoding) > 0 || r.Header.Get("Transfer-Encoding") != "" ||
				!sessionHeadersBounded(r.Header) {
				return fmt.Errorf("malformed /ready answer")
			}
			continue
		}
		resp = r
		break
	}
	// The answer must have unambiguous framing before a credential follows
	// on this connection: http.ReadResponse silently drops Content-Length
	// when Transfer-Encoding is chunked, so a chunked answer is refused (the
	// core's /ready is never chunked).
	// Only HTTP/1.1: for HTTP/1.0 http.ReadResponse drops Transfer-Encoding
	// without reporting it.
	// The header bound is separate from the body bound (FR-014).
	headerBytes := (budget - lr.n) - br.Buffered()
	if got, one := singleInstance(resp.Header); want != "" && one && got != "" && got != want &&
		sessionHeadersBounded(resp.Header) && headerBytes <= maxHeaderBytes {
		// Another instance answers, whatever the status, framing or body:
		// nothing follows on this connection, and the generation must end.
		// Checked before the framing and the body, so neither can mask it.
		return errInstanceChanged
	}
	if len(resp.TransferEncoding) > 0 || resp.ProtoMajor != 1 || resp.ProtoMinor != 1 {
		return fmt.Errorf("malformed /ready answer")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, readyBodyLimit+1))
	if err != nil || len(body) > readyBodyLimit {
		// Not closed: Close would drain the rest of an oversized body.
		return fmt.Errorf("malformed /ready answer")
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusOK && resp.Header.Get(headerInstance) == "" {
		// An older core: nothing follows on this connection, so the upgrade
		// diagnostic wins over the framing checks below.
		return errCoreTooOld
	}
	if headerBytes > maxHeaderBytes || br.Buffered() != 0 || resp.Close {
		return fmt.Errorf("malformed /ready answer")
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("core not ready (HTTP %d)", resp.StatusCode)
	}
	if !sessionHeadersBounded(resp.Header) {
		return fmt.Errorf("malformed /ready answer")
	}
	id := resp.Header.Get(headerInstance)
	switch {
	case id == "" || len(id) > maxInstanceID:
		return errCoreTooOld
	case want != "" && id != want:
		return errInstanceChanged
	}
	return nil
}

// limitedConnReader bounds the bytes the /ready check may read.
type limitedConnReader struct {
	r io.Reader
	n int
}

func (l *limitedConnReader) Read(p []byte) (int, error) {
	if l.n <= 0 {
		return 0, fmt.Errorf("/ready answer too large")
	}
	if len(p) > l.n {
		p = p[:l.n]
	}
	n, err := l.r.Read(p)
	l.n -= n
	return n, err
}

// sessionHeaders are the headers of an established session.
type sessionHeaders struct {
	id       string
	version  string
	instance string
}

// newRequest builds a bridge request. The credential goes only in X-API-Key
// (FR-005); GetBody is cleared so net/http never resends a body by itself.
func (t *target) newRequest(ctx context.Context, method string, body []byte, sh sessionHeaders, userAgent string) (*http.Request, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(withInterimCheck(ctx), method, t.mcpURL.String(), rd)
	if err != nil {
		return nil, err
	}
	req.GetBody = nil
	switch method {
	case http.MethodPost:
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json")
	case http.MethodGet:
		req.Header.Set("Accept", "text/event-stream")
	}
	req.Header.Set("User-Agent", userAgent)
	if t.credential != "" {
		req.Header.Set(headerAPIKey, t.credential)
	}
	if sh.id != "" {
		req.Header.Set(headerSession, sh.id)
	}
	if sh.version != "" {
		req.Header.Set(headerProtocol, sh.version)
	}
	if sh.instance != "" {
		req.Header.Set(headerInstance, sh.instance)
	}
	return req, nil
}

// ready probes GET /ready (no credential) for IPC and discovered TCP
// candidates (FR-007): 200 = ready.
func (t *target) ready(ctx context.Context, userAgent string) bool {
	u := *t.mcpURL
	u.Path = "/ready"
	u.RawPath = ""
	u.RawQuery = ""
	req, err := http.NewRequestWithContext(withInterimCheck(ctx), http.MethodGet, u.String(), nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := t.client.Do(req)
	if err != nil {
		return false
	}
	// A 200 is enough (FR-007): the body is not waited for; the connection
	// is not reused, so closing does not drain it.
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK && sessionHeadersBounded(resp.Header)
}

// withInterimCheck applies FR-014's session and instance header limits to
// informational (1xx) answers as well: one over them fails the exchange.
// Hooks already in ctx still run (httptrace composes them).
func withInterimCheck(ctx context.Context) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		Got1xxResponse: func(_ int, h textproto.MIMEHeader) error {
			if !sessionHeadersBounded(http.Header(h)) {
				return errors.New("malformed informational answer")
			}
			return nil
		},
	})
}

// singleInstance returns the instance id when the answer carries exactly
// one X-MCPProxy-Instance value.
func singleInstance(h http.Header) (string, bool) {
	vs := h.Values(headerInstance)
	if len(vs) != 1 {
		return "", false
	}
	return vs[0], true
}

// sessionHeadersBounded reports whether the session and instance headers
// each have at most one value within FR-014's bounds (every value is
// checked, not only the first).
func sessionHeadersBounded(h http.Header) bool {
	for _, c := range []struct {
		name  string
		limit int
	}{{headerSession, maxSessionID}, {headerInstance, maxInstanceID}} {
		vs := h.Values(c.name)
		if len(vs) > 1 {
			return false
		}
		for _, v := range vs {
			if len(v) > c.limit {
				return false
			}
		}
	}
	return true
}

// readRefusalBody reads a non-2xx body through a 64 KiB bound within 5 s of
// the headers (FR-014); a stalled body is cut at the deadline. complete is
// false when the body was cut (deadline or bound): its text may still be
// shown, but it is never taken as a JSON-RPC answer.
func readRefusalBody(resp *http.Response) ([]byte, bool) {
	if resp.StatusCode == http.StatusSwitchingProtocols {
		// A 101 has no HTTP body: what follows is another protocol and is
		// never relayed as a refusal.
		_ = resp.Body.Close()
		return nil, false
	}
	var eof bool
	var mu sync.Mutex
	var buf []byte
	var finishedAt time.Time // when the read ended, not when it is collected
	deadline := time.Now().Add(refusalBodyLimit)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			mu.Lock()
			finishedAt = time.Now()
			mu.Unlock()
		}()
		chunk := make([]byte, 4096)
		for {
			mu.Lock()
			room := maxRefusalBody - len(buf)
			mu.Unlock()
			if room <= 0 {
				return
			}
			// Never read past the bound (FR-014).
			n, err := resp.Body.Read(chunk[:min(len(chunk), room)])
			mu.Lock()
			buf = append(buf, chunk[:n]...)
			if errors.Is(err, io.EOF) {
				eof = true
			}
			mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	cut := false
	select {
	case <-done:
	case <-timer.C:
		// A read that finished meanwhile is judged by when it finished.
		select {
		case <-done:
		default:
			cut = true
		}
	}
	if !cut {
		mu.Lock()
		late := finishedAt.After(deadline)
		mu.Unlock()
		if late {
			// Both were ready: the deadline wins, the status alone classifies.
			_ = resp.Body.Close()
			mu.Lock()
			defer mu.Unlock()
			return append([]byte(nil), buf...), false
		}
	} else {
		// Cut at the deadline: the part read so far is the text, the
		// status alone classifies the answer. The reader is not waited for.
		// Bytes the reader appends from now on are not used.
		mu.Lock()
		text := append([]byte(nil), buf...)
		mu.Unlock()
		// Close may wait for the blocked Read; the caller cancels the
		// request's context, which ends it.
		go func() { _ = resp.Body.Close() }()
		return text, false
	}
	_ = resp.Body.Close()
	mu.Lock()
	defer mu.Unlock()
	// A body that fills the bound exactly is complete when its declared
	// length says so; a chunked one of exactly 64 KiB is not known to be
	// complete (the bound is never read past) and is classified by status.
	complete := eof || (resp.ContentLength >= 0 && int64(len(buf)) == resp.ContentLength)
	return append([]byte(nil), buf...), complete
}
