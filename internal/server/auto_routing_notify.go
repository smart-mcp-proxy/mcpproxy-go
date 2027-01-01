package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/autoroute"
)

// Spec 104 FR-012, FR-016e: tools and prompts list_changed on /mcp under auto.
// The recipient is the open stream: every event that could change a listing
// wakes all of them, and each re-validates the credential that opened it,
// lists what that credential would be given on the session's rung, and writes a
// notification to its own connection only when that differs from what the
// stream was last told and from what the credential last listed. mcp-go's session queue is not used:
// it cannot tell two streams of one session apart.

type listKind int

const (
	listTools listKind = iota
	listPrompts
	listKinds
)

var listChangedMethod = [listKinds]string{
	listTools:   mcp.MethodNotificationToolsListChanged,
	listPrompts: mcp.MethodNotificationPromptsListChanged,
}

// seenLists is what one credential was last answered, as hashes.
type seenLists struct {
	hash [listKinds]string
	rev  [listKinds]uint64
}

// listed records what a list request on b was answered.
func (r *autoRouter) listed(ctx context.Context, b *autoBinding, kind listKind, hash string) {
	principal := resourcePrincipalKeyFor(ctx)
	b.mu.Lock()
	s := b.seenBy(principal)
	s.hash[kind] = hash
	s.rev[kind]++
	b.mu.Unlock()
	// The answer may already be out of date: a change announced while it was
	// computed would otherwise be forgotten.
	r.wakeBinding(b)
}

// answerWritten records an answer again once its request ended. It is the one
// the client read last: a notice, or the answer to a newer list request, may
// have overtaken it. The streams compare it with the listing once more.
func (r *autoRouter) answerWritten(b *autoBinding, principal string, kind listKind, hash string) {
	b.mu.Lock()
	s := b.seenBy(principal)
	s.hash[kind] = hash
	s.rev[kind]++
	b.mu.Unlock()
	r.wakeBinding(b)
}

// seenBy returns the record of a credential. The caller holds b.mu.
func (b *autoBinding) seenBy(principal string) *seenLists {
	s := b.seen[principal]
	if s == nil {
		s = &seenLists{}
		b.seen[principal] = s
	}
	return s
}

// autoStream is one open listening stream.
type autoStream struct {
	r         *autoRouter
	b         *autoBinding
	listener  *resourceListener // carries the credential, for listenerContext
	sid       string
	principal string
	reach     string
	out       *streamWriter
	interrupt func()
	poke      chan struct{}

	// What this stream was told, used by its goroutine only.
	told [listKinds]toldList
}

// toldList is the listing a stream's client is known to know about.
type toldList struct {
	hash string
	rev  uint64 // the list answer it was compared with
	late int    // notices in a row for the same listing
}

// maxLateNotices bounds the notices that only say "your last list answer is
// not this listing". One is needed when a change overtook the answer; more in
// a row would mean the two are computed differently, and a client that lists
// on every notice would never stop.
const maxLateNotices = 3

func (r *autoRouter) wake() { r.wakeBinding(nil) }

// wakeBinding makes the streams of b look at their listings again; nil is all.
func (r *autoRouter) wakeBinding(b *autoBinding) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for s := range r.streams {
		if b == nil || s.b == b {
			select {
			case s.poke <- struct{}{}:
			default: // one look covers every change before it
			}
		}
	}
}

// serveStream serves a listening stream through lane, adding the list changes.
func (r *autoRouter) serveStream(w http.ResponseWriter, req *http.Request, b *autoBinding, lane http.Handler) {
	req, stream, finish := interruptible(w, req)
	defer finish()
	ctx := req.Context()
	s := &autoStream{
		r: r, b: b,
		listener:  &resourceListener{ctx: context.WithoutCancel(ctx)},
		sid:       req.Header.Get(mcpserver.HeaderKeySessionID),
		principal: resourcePrincipalKeyFor(ctx),
		out:       &streamWriter{ResponseWriter: w, open: make(chan struct{})},
		interrupt: stream.interrupt,
		poke:      make(chan struct{}, 1),
	}
	if h, ok := apiKeyHashFromContext(ctx); ok {
		s.listener.apiKeyHash = h
	}
	// A credential that cannot be checked again later (a web session of the
	// server edition) gets the rest of the stream but no list changes.
	live, err := r.p.listenerContext(s.listener)
	if ac := auth.AuthContextFromContext(ctx); err != nil && !ac.IsSessionPrincipal() {
		http.Error(w, "Unauthorized", http.StatusUnauthorized) // ended since it was checked
		return
	}
	if err == nil {
		s.reach = resourceReachKey(auth.AuthContextFromContext(live))
		s.poke <- struct{}{}
		r.mu.Lock()
		r.streams[s] = struct{}{}
		r.mu.Unlock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.run(ctx)
		}()
		defer func() {
			r.mu.Lock()
			delete(r.streams, s)
			r.mu.Unlock()
			finish()
			s.out.close()
			<-done
		}()
	}
	lane.ServeHTTP(s.out, req)
}

func (s *autoStream) run(ctx context.Context) {
	select {
	case <-s.out.open:
	case <-ctx.Done():
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.poke:
			if !s.look(ctx) {
				s.interrupt()
				return
			}
		}
	}
}

// look announces what changed. false means the stream has to end.
func (s *autoStream) look(stream context.Context) (ok bool) {
	defer func() {
		if rec := recover(); rec != nil {
			s.r.p.logger.Error("auto routing: listing for a stream panicked", zap.Any("panic", rec))
			ok = true
		}
	}()
	for kind := range listKinds {
		if stream.Err() != nil {
			return true
		}
		// Read before listing: an answer recorded later wakes the stream again.
		s.b.mu.Lock()
		seen := *s.b.seenBy(s.principal)
		s.b.mu.Unlock()
		hash, err := s.listing(kind)
		if err != nil {
			s.r.p.logger.Warn("auto routing could not list for a stream", zap.Error(err))
			continue
		}
		// Checked after the listing, so nothing computed for a credential that
		// ended meanwhile is announced.
		live, err := s.r.p.listenerContext(s.listener)
		if err != nil || resourceReachKey(auth.AuthContextFromContext(live)) != s.reach {
			return false
		}
		if seen.rev[kind] == 0 {
			// It only listens so far: what it starts from counts as answered,
			// for the stream it opens after this one.
			s.b.mu.Lock()
			if first := s.b.seenBy(s.principal); first.rev[kind] == 0 {
				first.hash[kind], first.rev[kind] = hash, 1
			}
			s.b.mu.Unlock()
		}
		if s.told[kind].changed(hash, seen.hash[kind], seen.rev[kind]) && s.out.notify(listChangedMethod[kind]) != nil {
			return false // the next stream compares with the last list answer
		}
	}
	return true
}

// changed compares the current listing with what the stream was told and what
// its credential was last answered ("" when it never listed), and takes it as
// told.
func (t *toldList) changed(now, answered string, rev uint64) bool {
	before := *t
	t.hash, t.rev = now, rev
	switch {
	case before.hash != "" && before.hash != now:
		t.late = 0
		return true
	case rev == before.rev:
		return false // nothing was answered since
	case answered == now:
		t.late = 0
		return false
	}
	t.late++
	return t.late <= maxLateNotices
}

// listing hashes what the stream's credential would be listed now.
func (s *autoStream) listing(kind listKind) (string, error) {
	p := s.r.p
	ctx, err := p.listenerContext(s.listener)
	if err != nil {
		return "", nil // look finds the same and ends the stream
	}
	if ctx, err = p.freshResourceContext(ctx); err != nil {
		return "", err
	}
	// The session's own set_profile selection shows in the listing.
	ctx = s.r.surfaces[s.b.rung].WithContext(ctx, listingSession(s.sid))
	ctx = withDirectRequestKindBox(context.WithValue(ctx, noResolutionRecordKey{}, struct{}{}))
	setDirectRequestKind(ctx, directRequestKindList)
	if kind == listTools {
		result, err := s.r.list(ctx, s.b.rung)
		if err != nil {
			return "", err
		}
		return hashJSON(result.Tools), nil
	}
	return s.r.promptsHash(ctx, s.b.rung)
}

func (r *autoRouter) promptsHash(ctx context.Context, rung autoroute.Rung) (string, error) {
	registered := r.surfaces[rung].ListPrompts()
	if len(registered) == 0 {
		return hashJSON([]mcp.Prompt{}), nil
	}
	srv := mcpserver.NewMCPServer("mcpproxy-go", mcpServerVersion(),
		mcpserver.WithPromptCapabilities(false), mcpserver.WithPromptFilter(r.p.filterAggregatedPromptsForAuth))
	for _, sp := range registered {
		srv.AddPrompts(*sp)
	}
	result, err := ask(ctx, srv, "prompts/list")
	if err != nil {
		return "", err
	}
	switch result := result.(type) {
	case *mcp.ListPromptsResult:
		return hashJSON(result.Prompts), nil
	case mcp.ListPromptsResult:
		return hashJSON(result.Prompts), nil
	default:
		return "", fmt.Errorf("unexpected prompts/list result %T", result)
	}
}

// streamWriter lets the list changes share a stream with the transport, which
// writes each event with one Write.
type streamWriter struct {
	http.ResponseWriter
	mu     sync.Mutex
	open   chan struct{} // closed once the stream's headers are sent
	opened bool
	closed bool
	wrote  bool // headers sent
}

func (w *streamWriter) WriteHeader(status int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.writeHeader(status)
}

func (w *streamWriter) writeHeader(status int) {
	w.wrote = true
	// As in boundWriter: never let a browser guess the type of the body.
	w.ResponseWriter.Header().Set("X-Content-Type-Options", "nosniff")
	if status != http.StatusAccepted && w.ResponseWriter.Header().Get("Content-Type") == "" {
		w.ResponseWriter.Header().Set("Content-Type", "text/event-stream")
	}
	w.ResponseWriter.WriteHeader(status)
	if status == http.StatusOK && !w.opened {
		w.opened = true
		close(w.open)
	}
}

func (w *streamWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.wrote {
		w.writeHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *streamWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *streamWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *streamWriter) notify(method string) error {
	raw, err := json.Marshal(mcp.JSONRPCNotification{JSONRPC: mcp.JSONRPC_VERSION, Notification: mcp.Notification{Method: method}})
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errSessionEnded
	}
	if _, err := fmt.Fprintf(w.ResponseWriter, "event: message\ndata: %s\n\n", raw); err != nil {
		return err
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

// close ends the writing before the handler returns the connection.
func (w *streamWriter) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
}

// listingSession stands for a session while a stream lists for it. It receives
// nothing.
type listingSession string

func (listingSession) Initialize()                                         {}
func (listingSession) Initialized() bool                                   { return true }
func (listingSession) NotificationChannel() chan<- mcp.JSONRPCNotification { return nil }
func (s listingSession) SessionID() string                                 { return string(s) }
