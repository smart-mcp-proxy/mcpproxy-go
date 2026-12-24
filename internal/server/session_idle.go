package server

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
)

// Spec 104 FR-004, "Per-session state": a live HTTP session ends 30 minutes
// after its last request completed, whatever the routing mode. mcp-go's own
// WithSessionIdleTTL does not fit: it counts from the start of a request, not
// knowing which are still running, and takes a write on an open stream for
// activity.

const (
	liveSessionIdleTTL = 30 * time.Minute
	idleSweepInterval  = time.Minute

	// maxExpiredSessionIDs bounds the ids remembered as expired. The transport
	// accepts any well-formed id, so one forgotten is served again, as an id
	// from before a restart is.
	maxExpiredSessionIDs = 1 << 16

	// maxTrackedSessionID is longer than any id a transport issues. A GET or a
	// DELETE is accepted with any id at all; a longer one is not tracked.
	maxTrackedSessionID = 128
)

// idleSessions tracks the live sessions of every HTTP transport by id: one id
// may be used on more than one endpoint.
type idleSessions struct {
	now func() time.Time

	mu           sync.Mutex
	live         map[string]*idleSession
	expired      map[string]struct{}
	expiredOrder []string // oldest first
}

type idleSession struct {
	running  int       // requests in flight, listening streams excluded
	lastDone time.Time // when the last of them completed
	accepted bool      // a transport validated it; a listening stream does not
	ends     map[*mcpserver.StreamableHTTPServer]func()
	streams  map[*idleStream]*mcpserver.StreamableHTTPServer
}

func newIdleSessions(now func() time.Time) *idleSessions {
	return &idleSessions{now: now, live: map[string]*idleSession{}, expired: map[string]struct{}{}}
}

// run ends idle sessions until ctx is done. An expired id is refused without
// waiting for it; the sweep is what closes the streams nobody writes to.
func (t *idleSessions) run(ctx context.Context) {
	if t == nil {
		return
	}
	ticker := time.NewTicker(idleSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			t.sweep()
		}
	}
}

func (t *idleSessions) sweep() {
	var ends []func()
	t.mu.Lock()
	for id, s := range t.live {
		if t.idleLocked(s) {
			ends = append(ends, t.expireLocked(id, s))
		}
	}
	t.mu.Unlock()
	for _, end := range ends {
		end()
	}
}

func (t *idleSessions) idleLocked(s *idleSession) bool {
	return s.running == 0 && t.now().Sub(s.lastDone) >= liveSessionIdleTTL
}

// expireLocked takes s out of the table, so no request can join it any more,
// and returns what closes it. That is called without the lock: a closed stream
// and the transport's hooks come back here.
func (t *idleSessions) expireLocked(id string, s *idleSession) func() {
	delete(t.live, id)
	t.rememberExpiredLocked(id)
	streams := slices.Collect(maps.Keys(s.streams))
	ends := slices.Collect(maps.Values(s.ends))
	return func() {
		for _, stream := range streams {
			stream.interrupt()
		}
		for _, end := range ends {
			end()
		}
	}
}

func (t *idleSessions) rememberExpiredLocked(id string) {
	t.expired[id] = struct{}{}
	t.expiredOrder = append(t.expiredOrder, id)
	if len(t.expiredOrder) > maxExpiredSessionIDs {
		delete(t.expired, t.expiredOrder[0])
		t.expiredOrder = t.expiredOrder[1:]
	}
}

// use returns the live session of id, adopting an id seen for the first time.
// nil means it expired.
func (t *idleSessions) use(id string, transport *mcpserver.StreamableHTTPServer, end func(), join func(*idleSession)) *idleSession {
	t.mu.Lock()
	if gone, end := t.goneLocked(id); gone {
		t.mu.Unlock()
		end()
		return nil
	}
	s := t.live[id]
	if s == nil {
		s = &idleSession{
			lastDone: t.now(),
			ends:     map[*mcpserver.StreamableHTTPServer]func(){},
			streams:  map[*idleStream]*mcpserver.StreamableHTTPServer{},
		}
		t.live[id] = s
	}
	s.ends[transport] = end
	join(s)
	t.mu.Unlock()
	return s
}

// leave undoes a join. A session no transport ever validated is dropped.
func (t *idleSessions) leave(id string, s *idleSession, served bool, undo func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	undo()
	s.accepted = s.accepted || served
	if !s.accepted && s.running == 0 && len(s.streams) == 0 && t.live[id] == s {
		delete(t.live, id)
	}
}

// terminated forgets a session its client ended on transport.
func (t *idleSessions) terminated(id string, transport *mcpserver.StreamableHTTPServer) {
	if t == nil {
		return
	}
	var streams []*idleStream
	t.mu.Lock()
	if s := t.live[id]; s != nil {
		for stream, on := range s.streams {
			if on == transport {
				streams = append(streams, stream)
			}
		}
		if delete(s.ends, transport); len(s.ends) == 0 {
			delete(t.live, id)
		}
	}
	t.mu.Unlock()
	for _, stream := range streams {
		stream.interrupt()
	}
}

// guard serves next, which leads to transport, and ends the sessions of
// transport that go idle. onExpire, when set, is told each id that expired.
// A nil tracker guards nothing.
func (t *idleSessions) guard(transport *mcpserver.StreamableHTTPServer, next http.Handler, onExpire func(id string)) http.Handler {
	if t == nil {
		return next
	}
	endOf := func(id string) func() {
		return func() {
			endTransportSession(transport, id)
			if onExpire != nil {
				onExpire(id)
			}
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(mcpserver.HeaderKeySessionID)
		if len(id) > maxTrackedSessionID {
			id = ""
		}
		notFound := func() { http.Error(w, "Session not found", http.StatusNotFound) }
		switch r.Method {
		case http.MethodPost:
			t.servePost(w, r, id, transport, next, endOf, notFound)
		case http.MethodGet:
			if id == "" {
				next.ServeHTTP(w, r)
				return
			}
			r, stream, finish := interruptible(w, r)
			defer finish()
			s := t.use(id, transport, endOf(id), func(s *idleSession) { s.streams[stream] = transport })
			if s == nil {
				notFound()
				return
			}
			defer t.leave(id, s, false, func() { delete(s.streams, stream) })
			next.ServeHTTP(w, r)
		case http.MethodDelete:
			if id != "" && t.isExpired(id) {
				notFound()
				return
			}
			sw := &statusWriter{ResponseWriter: w}
			next.ServeHTTP(sw, r)
			if sw.served() {
				t.terminated(id, transport)
			}
		default:
			next.ServeHTTP(w, r)
		}
	})
}

func (t *idleSessions) servePost(w http.ResponseWriter, r *http.Request, id string, transport *mcpserver.StreamableHTTPServer, next http.Handler, endOf func(string) func(), notFound func()) {
	sw := &statusWriter{ResponseWriter: w}
	start := func(s *idleSession) { s.running++ }
	track := func(id string) *idleSession { return t.use(id, transport, endOf(id), start) }
	done := func(id string, s *idleSession) {
		t.leave(id, s, sw.served(), func() { s.running--; s.lastDone = t.now() })
	}
	if id != "" {
		s := track(id)
		if s == nil {
			notFound()
			return
		}
		defer done(id, s)
	}
	// An initialize is answered with a new id; its window starts here.
	sw.onHeader = func(h http.Header) {
		if created := h.Get(mcpserver.HeaderKeySessionID); created != "" && created != id {
			if s := track(created); s != nil {
				sw.release = func() { done(created, s) }
			}
		}
	}
	defer func() {
		if sw.release != nil {
			sw.release()
		}
	}()
	next.ServeHTTP(sw, r)
}

func (t *idleSessions) isExpired(id string) bool {
	t.mu.Lock()
	gone, end := t.goneLocked(id)
	t.mu.Unlock()
	end()
	return gone
}

// goneLocked reports whether id expired, expiring it if its time is up. The
// caller runs the returned func without the lock.
func (t *idleSessions) goneLocked(id string) (bool, func()) {
	if s := t.live[id]; s != nil && t.idleLocked(s) {
		return true, t.expireLocked(id, s)
	}
	_, gone := t.expired[id]
	return gone, func() {}
}

// endTransportSession ends a session the way a client DELETE would, so the
// transport drops its state as well as the MCP server's.
func endTransportSession(transport *mcpserver.StreamableHTTPServer, id string) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodDelete, "/", http.NoBody)
	if err != nil {
		return
	}
	req.Header.Set(mcpserver.HeaderKeySessionID, id)
	transport.ServeHTTP(discardResponseWriter{h: http.Header{}}, req)
}

// statusWriter learns a response's status, and its headers just before they
// are sent.
type statusWriter struct {
	http.ResponseWriter
	status   int
	onHeader func(http.Header)
	release  func()
}

func (w *statusWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
		if w.onHeader != nil && w.served() {
			w.onHeader(w.Header())
		}
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		if w.status == 0 {
			w.WriteHeader(http.StatusOK)
		}
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) served() bool { return w.status < http.StatusBadRequest }

// idleStream is an open listening stream.
type idleStream struct {
	mu       sync.Mutex
	finished bool
	stop     func()
}

func (s *idleStream) interrupt() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.finished {
		s.stop()
	}
}

// interruptible makes r end when the stream is interrupted: its context is
// cancelled and, because that cannot stop a write blocked on a client that no
// longer reads, its connection's deadlines pass. After finish an interrupt
// does nothing: the connection may be serving another request.
func interruptible(w http.ResponseWriter, r *http.Request) (*http.Request, *idleStream, func()) {
	ctx, cancel := context.WithCancel(r.Context())
	rc := http.NewResponseController(w)
	s := &idleStream{stop: func() {
		cancel()
		now := time.Now()
		_ = rc.SetReadDeadline(now)
		_ = rc.SetWriteDeadline(now)
	}}
	return r.WithContext(ctx), s, func() {
		s.mu.Lock()
		s.finished = true
		s.mu.Unlock()
		cancel()
	}
}
