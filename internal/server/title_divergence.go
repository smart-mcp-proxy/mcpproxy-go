package server

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// Spec 137 FR-017a: telling a client that its listing is stale.
//
// The response-time title check (filterDirectToolTitles) can answer a
// tools/list differently from the registered tools: the title was withheld
// for a moment while the registration still carries it. When the title comes
// back, a rebuild finds the registered listing unchanged and would notify
// nobody, so the client would keep the listing without the title. Every such
// answer is therefore recorded per surface; the next rebuild of that surface
// sends list_changed even if nothing else moved. An answer still being written
// when a notification goes out gets one more after its HTTP request ended,
// because the client may read the notification first.

const defaultTitleRebuildDelay = 500 * time.Millisecond

// titleDivergences holds the recorded divergences of every direct surface,
// keyed by the instance that serves it. The zero value is ready to use.
//
// mu is a leaf lock: nothing else is acquired and nothing is sent under it.
type titleDivergences struct {
	mu       sync.Mutex
	surfaces map[*mcpserver.MCPServer]*titleDivergence
	timer    *time.Timer
	delay    time.Duration // 0 = defaultTitleRebuildDelay
	closed   bool
}

type titleDivergence struct {
	pending  bool // a divergent answer no notification covers yet
	inflight int  // divergent answers whose request is still running
	followUp bool // a notification went out while one was running
}

// track starts recording for srv. Answers of other instances (the temporary
// servers auto routing measures with) are not recorded.
func (d *titleDivergences) track(srv *mcpserver.MCPServer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.surfaces == nil {
		d.surfaces = map[*mcpserver.MCPServer]*titleDivergence{}
	}
	if d.surfaces[srv] == nil {
		d.surfaces[srv] = &titleDivergence{}
	}
}

func (d *titleDivergences) forget(srv *mcpserver.MCPServer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.surfaces, srv)
}

// tracked lists the recorded surfaces.
func (d *titleDivergences) tracked() []*mcpserver.MCPServer {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Collect(maps.Keys(d.surfaces))
}

// claim reports whether srv's clients must be notified: its registration
// changed, or it gave a divergent answer since the last notification. It
// counts the notification as sent, so the caller sends it right after: an
// answer recorded from here on stays pending, and one still being written
// gets its own notification when it ends.
func (d *titleDivergences) claim(srv *mcpserver.MCPServer, changed bool) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.surfaces[srv]
	if s == nil {
		return changed
	}
	if !changed && !s.pending {
		return false
	}
	s.pending = false
	if s.inflight > 0 {
		s.followUp = true
	}
	return true
}

// close stops the pending rebuild and prevents new ones.
func (d *titleDivergences) close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
}

type titleListingKey struct{}

// titleListing is one HTTP request on an MCP route. Its fields are written by
// the request's own goroutine: the before-list hook, then the title filter.
type titleListing struct {
	list     bool                 // the request is a tools/list, not a call
	diverged *mcpserver.MCPServer // the surface that answered without a title
	ended    func()               // set for auto routing: the answer was written
}

// markTitleListing is called by the before-list hook. The filter chain also
// runs on tool calls, which are not recorded.
func markTitleListing(ctx context.Context) {
	if l, ok := ctx.Value(titleListingKey{}).(*titleListing); ok {
		l.list = true
	}
}

// recordTitleDivergence notes that the running tools/list answer drops a title
// the registration carries, and schedules the rebuild that will notify.
func (p *MCPProxyServer) recordTitleDivergence(ctx context.Context) {
	l, ok := ctx.Value(titleListingKey{}).(*titleListing)
	if !ok || !l.list || l.diverged != nil {
		return
	}
	srv := mcpserver.ServerFromContext(ctx)
	d := &p.titleDivergence
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.surfaces[srv]
	if s == nil {
		return
	}
	s.pending = true
	s.inflight++
	l.diverged = srv
	if b := autoBindingFrom(ctx); b != nil {
		principal := resourcePrincipalKeyFor(ctx)
		l.ended = func() { p.autoRouting.answerWritten(b, principal, listTools) }
	}
	if d.closed || d.timer != nil {
		return // one pending rebuild covers every divergence before it
	}
	delay := d.delay
	if delay <= 0 {
		delay = defaultTitleRebuildDelay
	}
	d.timer = time.AfterFunc(delay, p.rebuildForTitleDivergence)
}

// rebuildForTitleDivergence is the scheduled rebuild. It keeps its slot until
// it holds the rebuild lock, so divergences recorded behind a slow rebuild
// share it instead of queueing one each.
func (p *MCPProxyServer) rebuildForTitleDivergence() {
	p.directRefreshMu.Lock()
	defer p.directRefreshMu.Unlock()
	d := &p.titleDivergence
	d.mu.Lock()
	d.timer = nil
	closed := d.closed
	d.mu.Unlock()
	if !closed {
		p.refreshDirectModeToolsLocked()
	}
}

// titleListingMiddleware follows a request to its end at the transport,
// whether the answer was written, failed or was cancelled.
func (p *MCPProxyServer) titleListingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l := &titleListing{}
		defer p.finishTitleListing(l)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), titleListingKey{}, l)))
	})
}

func (p *MCPProxyServer) finishTitleListing(l *titleListing) {
	if l.diverged == nil {
		return
	}
	d := &p.titleDivergence
	d.mu.Lock()
	s := d.surfaces[l.diverged]
	send := false
	if s != nil {
		s.inflight--
		if s.inflight == 0 && s.followUp {
			s.followUp = false
			send = true
		}
	}
	d.mu.Unlock()
	switch {
	case l.ended != nil:
		l.ended()
	case send:
		p.announceToolsChanged(l.diverged)
	}
}

// announceToolsChanged tells srv's clients to list again. The auto-routing
// instances announce nothing themselves; their streams compare what each
// client was last answered.
func (p *MCPProxyServer) announceToolsChanged(srv *mcpserver.MCPServer) {
	if p.autoRungOf(srv) != "" {
		p.autoRouting.wake()
		return
	}
	srv.SendNotificationToAllClients(mcp.MethodNotificationToolsListChanged, nil)
}

// announceTitleDivergencesLocked notifies the surfaces a rebuild left
// unchanged but that answered without a title since their last notification.
// The caller holds directRefreshMu.
func (p *MCPProxyServer) announceTitleDivergencesLocked() {
	for _, srv := range p.titleDivergence.tracked() {
		if p.titleDivergence.claim(srv, false) {
			p.announceToolsChanged(srv)
		}
	}
}
