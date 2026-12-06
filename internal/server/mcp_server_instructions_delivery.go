package server

import (
	"context"
	"sync"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
)

// maxInstructionsDeliverySessions bounds instructionsDelivery. Forgetting a
// session costs one resend of its instructions, nothing else.
const maxInstructionsDeliverySessions = 4096

// instructionsDelivery remembers which approved copy of each upstream's
// instructions a session has already received in a retrieve_tools
// result, so retrieve_tools sends each copy at most once per
// MCP session (Spec 146 FR-020, decided Q2: to save tokens). A session-less
// caller (no Mcp-Session-Id) is never remembered and gets the text every
// time. Only what went out is recorded, so a copy dropped to fit the
// response limit is offered again. The zero value is ready to use.
type instructionsDelivery struct {
	mu       sync.Mutex
	sessions map[string]*deliveredInstructions
}

type deliveredInstructions struct {
	hashes  map[string]string // server -> approved hash sent
	touched time.Time
}

// unsent returns the entries of texts whose approved hash (hashes) sessionID
// has not received yet, or nil when there are none.
func (d *instructionsDelivery) unsent(sessionID string, texts, hashes map[string]string) map[string]string {
	if len(texts) == 0 {
		return nil
	}
	if sessionID == "" {
		return texts
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	sent := d.sessions[sessionID]
	var out map[string]string
	for server, text := range texts {
		if sent != nil && sent.hashes[server] == hashes[server] {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(texts))
		}
		out[server] = text
	}
	return out
}

// markSent records that sessionID received each server's copy in hashes.
func (d *instructionsDelivery) markSent(sessionID string, hashes map[string]string) {
	if sessionID == "" || len(hashes) == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.sessions == nil {
		d.sessions = make(map[string]*deliveredInstructions)
	}
	sent := d.sessions[sessionID]
	if sent == nil {
		if len(d.sessions) >= maxInstructionsDeliverySessions {
			d.evictOldestLocked()
		}
		sent = &deliveredInstructions{hashes: make(map[string]string, len(hashes))}
		d.sessions[sessionID] = sent
	}
	for server, hash := range hashes {
		sent.hashes[server] = hash
	}
	sent.touched = time.Now()
}

// forget drops sessionID: its next retrieve_tools carries the text again.
func (d *instructionsDelivery) forget(sessionID string) {
	d.mu.Lock()
	delete(d.sessions, sessionID)
	d.mu.Unlock()
}

func (d *instructionsDelivery) evictOldestLocked() {
	var oldest string
	var oldestAt time.Time
	for id, s := range d.sessions {
		if oldest == "" || s.touched.Before(oldestAt) {
			oldest, oldestAt = id, s.touched
		}
	}
	delete(d.sessions, oldest)
}

// registerInstructionsDeliveryHooks forgets a session's deliveries when the
// transport unregisters it. A client that keeps using the id afterwards is
// sent the instructions once more.
func (p *MCPProxyServer) registerInstructionsDeliveryHooks() {
	if p.hooks == nil {
		return
	}
	p.hooks.AddOnUnregisterSession(func(_ context.Context, sess mcpserver.ClientSession) {
		p.instrDelivery.forget(sess.SessionID())
	})
}
