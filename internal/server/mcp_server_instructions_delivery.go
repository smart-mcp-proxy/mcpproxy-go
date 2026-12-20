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

// maxDeliveredInstructionsCopies bounds the copies recorded for one principal
// on one session: an upstream whose approved instructions change on every
// reconnect adds one per version. A full record starts over with the copies
// being recorded, which again costs only a resend.
const maxDeliveredInstructionsCopies = 256

// instructionsDelivery remembers which approved copy of each upstream's
// instructions a session has already received in a retrieve_tools result,
// so retrieve_tools sends each copy at most once per MCP session (Spec 146
// FR-020, decided Q2: to save tokens). A session id is not bound to a
// credential on the default endpoints, so deliveries are kept per (session,
// principal): another caller presenting the same id is never denied text it
// did not receive. A session-less caller (no Mcp-Session-Id) is never
// remembered and gets the text every time. Only what went out is recorded,
// so a copy dropped to fit the response limit is offered again. The zero
// value is ready to use.
type instructionsDelivery struct {
	mu       sync.Mutex
	sessions map[string]*deliveredInstructions
}

type deliveredInstructions struct {
	byPrincipal map[string]map[instructionsCopy]struct{}
	touched     time.Time
}

type instructionsCopy struct {
	server string
	hash   string
}

// unsent returns the entries of texts whose approved hash (hashes) principal
// has not received on sessionID yet, or nil when there are none.
func (d *instructionsDelivery) unsent(sessionID, principal string, texts, hashes map[string]string) map[string]string {
	if len(texts) == 0 {
		return nil
	}
	if sessionID == "" {
		return texts
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var sent map[instructionsCopy]struct{}
	if s := d.sessions[sessionID]; s != nil {
		sent = s.byPrincipal[principal]
	}
	var out map[string]string
	for server, text := range texts {
		if _, ok := sent[instructionsCopy{server: server, hash: hashes[server]}]; ok {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(texts))
		}
		out[server] = text
	}
	return out
}

// markSent records that principal received each server's copy in hashes on
// sessionID.
func (d *instructionsDelivery) markSent(sessionID, principal string, hashes map[string]string) {
	if sessionID == "" || len(hashes) == 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.sessions == nil {
		d.sessions = make(map[string]*deliveredInstructions)
	}
	s := d.sessions[sessionID]
	if s == nil {
		if len(d.sessions) >= maxInstructionsDeliverySessions {
			d.evictOldestLocked()
		}
		s = &deliveredInstructions{byPrincipal: make(map[string]map[instructionsCopy]struct{}, 1)}
		d.sessions[sessionID] = s
	}
	sent := s.byPrincipal[principal]
	if sent == nil {
		sent = make(map[instructionsCopy]struct{}, len(hashes))
		s.byPrincipal[principal] = sent
	} else if len(sent)+len(hashes) > maxDeliveredInstructionsCopies {
		clear(sent)
	}
	for server, hash := range hashes {
		sent[instructionsCopy{server: server, hash: hash}] = struct{}{}
	}
	s.touched = time.Now()
}

// forget drops sessionID for every principal: its next retrieve_tools
// carries the text again.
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

// unsentInstructions is instructionsDelivery.unsent for the caller of ctx.
func (p *MCPProxyServer) unsentInstructions(ctx context.Context, sessionID string, texts, hashes map[string]string) map[string]string {
	return p.instrDelivery.unsent(sessionID, resourcePrincipalKeyFor(ctx), texts, hashes)
}

// recordInstructionsDelivered records hashes as received by the caller of
// ctx. A request whose context is already done (the client gave up or the
// transport closed) records nothing, so a retry gets the text.
func (p *MCPProxyServer) recordInstructionsDelivered(ctx context.Context, sessionID string, hashes map[string]string) {
	if ctx.Err() != nil {
		return
	}
	p.instrDelivery.markSent(sessionID, resourcePrincipalKeyFor(ctx), hashes)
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
