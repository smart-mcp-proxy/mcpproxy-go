package server

import (
	"slices"
	"sync"
	"time"
)

// Spec 137 FR-017a: publishing a title change whose event was lost.
//
// A title change reaches the direct surfaces through servers.changed, and the
// event bus drops an event when a subscriber's queue is full. If the
// registered tools had already lost the title, nothing else would bring it
// back until an unrelated rebuild. The runtime therefore also reports each
// change here by a direct call. The server stays pending until a rebuild that
// started after the change has listed it, and a worker rebuilds while any
// server is pending. Normally the event's own rebuild gets there first and
// the worker finds nothing to do.
//
// One rebuild publishes every direct surface from one catalog while holding
// directRefreshMu, so one acknowledgement covers them all.

const (
	defaultTitleRepublishDelay = 500 * time.Millisecond
	// maxTitleRepublishDelay caps the backoff. A connected server that never
	// lists its tools stays pending, and each attempt lists every server.
	maxTitleRepublishDelay = 5 * time.Minute
)

// titleRepublish holds the servers with an unpublished title change. The zero
// value is ready to use.
//
// mu is a leaf lock: the runtime calls in while holding a server's approval
// lock, so nothing else is acquired under it.
type titleRepublish struct {
	mu      sync.Mutex
	seq     uint64
	pending map[string]uint64 // server -> seq of its latest change
	timer   *time.Timer
	due     time.Time     // when timer fires
	delay   time.Duration // the last delay used; 0 = none yet
	base    time.Duration // 0 = defaultTitleRepublishDelay
	closed  bool
}

// nextDelayLocked doubles the delay up to the cap.
func (r *titleRepublish) nextDelayLocked() time.Duration {
	switch {
	case r.delay > 0:
		r.delay = min(2*r.delay, maxTitleRepublishDelay)
	case r.base > 0:
		r.delay = r.base
	default:
		r.delay = defaultTitleRepublishDelay
	}
	return r.delay
}

// armLocked schedules fire after d unless it is already due by then.
func (r *titleRepublish) armLocked(d time.Duration, fire func()) {
	if r.closed {
		return
	}
	due := time.Now().Add(d)
	if r.timer != nil {
		if !r.due.After(due) {
			return
		}
		r.timer.Stop()
	}
	r.due = due
	r.timer = time.AfterFunc(d, fire)
}

// behind is the number of servers with an unpublished change.
func (r *titleRepublish) behind() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending)
}

// started returns the changes a rebuild that starts now will read.
func (r *titleRepublish) started() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.seq
}

// published acknowledges a rebuild that began at upto. failed means it listed
// no server at all; unlisted are the connected servers it could not list.
func (r *titleRepublish) published(upto uint64, failed bool, unlisted []string, fire func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.pending) == 0 {
		return
	}
	for server, seq := range r.pending {
		if !failed && seq <= upto && !slices.Contains(unlisted, server) {
			delete(r.pending, server)
		}
	}
	if len(r.pending) == 0 {
		r.delay = 0
		if r.timer != nil {
			r.timer.Stop()
			r.timer = nil
		}
		return
	}
	if r.timer == nil {
		r.armLocked(r.nextDelayLocked(), fire)
	}
}

// close stops the worker and prevents new runs.
func (r *titleRepublish) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
}

// RequestTitleRepublish notes that the titles agents see for server changed.
// It never blocks and takes no other lock.
func (p *MCPProxyServer) RequestTitleRepublish(server string) {
	r := &p.titleRepublish
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	if r.pending == nil {
		r.pending = map[string]uint64{}
	}
	r.pending[server] = r.seq
	// A new change does not wait out the backoff of an older one.
	r.delay = 0
	r.armLocked(r.nextDelayLocked(), p.republishTitles)
}

// republishTitles is the worker's run. It gives up its slot only once it holds
// the rebuild lock, so changes reported behind a slow rebuild share one run.
func (p *MCPProxyServer) republishTitles() {
	p.directRefreshMu.Lock()
	defer p.directRefreshMu.Unlock()
	r := &p.titleRepublish
	r.mu.Lock()
	r.timer = nil
	idle := r.closed || len(r.pending) == 0
	r.mu.Unlock()
	if !idle {
		p.refreshDirectModeToolsLocked()
	}
}
