package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/autoroute"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Spec 104 slice 2: serving the verdict. Each rung has its own MCP instance
// and transport. The endpoint decides at initialize, remembers the rung of the
// session id the transport mints, and sends every later request of that id to
// the same rung. Authorization stays with each request: the instances carry the
// filters of the fixed endpoints.

// autoBinding ties one session to its rung.
type autoBinding struct {
	rung     autoroute.Rung
	budget   int
	scopeKey string // "" when no verdict was recorded
	reason   autoroute.Reason
	revision string
	scope    autoroute.Scope
	decided  bool // its verdict was made for this session, not reused

	// terminated is set when the client ends the session: what is still
	// running finishes, but nobody is told.
	terminated atomic.Bool

	mu   sync.Mutex
	seen map[string]*seenLists // by credential
}

func newAutoBinding(rec autoroute.Record, scopeKey string) *autoBinding {
	return &autoBinding{
		rung: rec.Rung, budget: rec.BudgetTokens, scopeKey: scopeKey, reason: rec.Reason, revision: rec.Revision, scope: rec.Scope,
		seen: map[string]*seenLists{},
	}
}

// forSession is a new session's own binding to the verdict of b.
func (b *autoBinding) forSession() *autoBinding {
	return newAutoBinding(autoroute.Record{Rung: b.rung, BudgetTokens: b.budget, Reason: b.reason, Revision: b.revision, Scope: b.scope}, b.scopeKey)
}

// floorBinding is the floor without a recorded verdict; reason may be empty.
func (r *autoRouter) floorBinding(reason autoroute.Reason) *autoBinding {
	budget := r.p.currentConfig().EffectiveContextBudgetTokens()
	return newAutoBinding(autoroute.Record{Rung: autoroute.RetrieveCompact, BudgetTokens: budget, Reason: reason}, "")
}

type autoBindingKey struct{}

func autoBindingFrom(ctx context.Context) *autoBinding {
	b, _ := ctx.Value(autoBindingKey{}).(*autoBinding)
	return b
}

func (r *autoRouter) bind(id string, b *autoBinding) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bindings[id] = b
}

func (r *autoRouter) bound(id string) *autoBinding {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.bindings[id]
}

func (r *autoRouter) liveBindings() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.bindings)
}

// unbind forgets a session that ended.
func (r *autoRouter) unbind(id string) {
	r.mu.Lock()
	b := r.bindings[id]
	delete(r.bindings, id)
	r.mu.Unlock()
	if b != nil {
		r.tracker.Release(b.scopeKey)
	}
}

// newSurface builds the instance that serves a rung. Its list_changed
// capabilities are off in mcp-go, which would announce every change to every
// session; installAutoRoutingHooks advertises them and autoStream sends them.
func (r *autoRouter) newSurface(rung autoroute.Rung) *mcpserver.MCPServer {
	opts := slices.Clone(r.p.routingBaseOpts)
	opts = append(opts, r.toolFilterOptions(rung)...)
	opts = append(opts,
		mcpserver.WithToolCapabilities(false),
		mcpserver.WithPromptCapabilities(false),
	)
	opts = append(opts, r.p.completionOptions()...)
	srv := mcpserver.NewMCPServer("mcpproxy-go", mcpServerVersion(), opts...)
	watchClientRoots(srv, r.p.upstreamManager)
	if rung != autoroute.RetrieveCompact {
		r.p.titleDivergence.track(srv)
	}
	return srv
}

// autoSurfaces are the instances behind /mcp under auto, none otherwise.
func (p *MCPProxyServer) autoSurfaces() []*mcpserver.MCPServer {
	if p.autoRouting == nil {
		return nil
	}
	var out []*mcpserver.MCPServer
	for _, rung := range autoroute.Rungs {
		out = append(out, p.autoRouting.surfaces[rung])
	}
	return out
}

// autoRungOf names the rung srv serves, "" when it is not one of auto's.
func (p *MCPProxyServer) autoRungOf(srv *mcpserver.MCPServer) autoroute.Rung {
	if p.autoRouting == nil || srv == nil {
		return ""
	}
	for rung, s := range p.autoRouting.surfaces {
		if s == srv {
			return rung
		}
	}
	return ""
}

// directRender is one build of both direct surfaces.
type directRender map[autoroute.Rung]renderedSurface

type renderedSurface struct {
	tools []mcpserver.ServerTool
	fp    string
}

// renderDirect renders cat for the direct rungs, whatever serialization cat
// itself is in. A nil router renders nothing.
func (r *autoRouter) renderDirect(cat *directCatalog) directRender {
	if r == nil {
		return nil
	}
	out := directRender{}
	for rung, mode := range map[autoroute.Rung]string{
		autoroute.DirectFull:     config.DirectToolResponseModeFull,
		autoroute.DirectDeferred: config.DirectToolResponseModeDeferred,
	} {
		copied := cat.renderCopy(mode)
		tools, _ := r.p.renderDirectCatalog(copied)
		tools = append(r.p.withDirectBuiltins(tools), r.p.buildCodeExecutionTool()...)
		out[rung] = renderedSurface{tools: tools, fp: toolSetFingerprint(tools) + "/" + copied.routingFingerprint()}
	}
	return out
}

func (r *autoRouter) directUnchanged(render directRender) bool {
	for rung, s := range render {
		if r.directFP[rung] != s.fp {
			return false
		}
	}
	return true
}

func (r *autoRouter) publishDirect(render directRender) {
	for rung, s := range render {
		if r.directFP[rung] != s.fp {
			r.surfaces[rung].SetTools(s.tools...)
			r.directFP[rung] = s.fp
		}
	}
}

func (r *autoRouter) publishCompact(tools []mcpserver.ServerTool) {
	if r != nil {
		r.surfaces[autoroute.RetrieveCompact].SetTools(tools...)
	}
}

// refreshAutoDirectBuiltins re-renders the direct rungs from the published
// catalog, for a change of what is listed beside the upstream tools.
func (p *MCPProxyServer) refreshAutoDirectBuiltins() {
	if p.autoRouting == nil {
		return
	}
	p.directRefreshMu.Lock()
	if cat := p.loadDirectCatalog(); cat != nil {
		p.autoRouting.publishDirect(p.autoRouting.renderDirect(cat))
	}
	p.directRefreshMu.Unlock()
	p.autoRouting.wake()
}

// defaultMCPTransport serves /mcp: fixed, or the session's own rung under auto.
func (s *Server) defaultMCPTransport(fixed *mcpserver.StreamableHTTPServer) http.Handler {
	if s.mcpProxy == nil || s.mcpProxy.autoRouting == nil {
		return s.idleSessions.guard(fixed, s.withResourceSubscriptions(fixed), nil)
	}
	r := s.mcpProxy.autoRouting
	r.p.telemetryRegistry().ServeAutoRouting(r.telemetryState)
	lanes := map[autoroute.Rung]http.Handler{}
	for rung, srv := range r.surfaces {
		transport := mcpserver.NewStreamableHTTPServer(srv, clientFacingStreamableOptions(s.liveConfig)...)
		lanes[rung] = s.idleSessions.guard(transport, s.withResourceSubscriptions(transport), r.unbind)
	}
	return &autoEndpoint{router: r, lanes: lanes}
}

type autoEndpoint struct {
	router *autoRouter
	lanes  map[autoroute.Rung]http.Handler
}

func (e *autoEndpoint) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := r.Header.Get(mcpserver.HeaderKeySessionID)
	b := e.router.bound(id)
	var publish func() // set while the verdict of a new session is not recorded
	switch {
	case b != nil:
	case r.Method == http.MethodPost && isInitializeRequest(r):
		b, publish = e.router.propose(r.Context())
	case id != "" || r.Method == http.MethodGet || r.Method == http.MethodDelete:
		http.Error(w, "Session not found", http.StatusNotFound)
		return
	default:
		b = e.router.floorBinding("") // refused by the transport, with its own words
	}
	r = r.WithContext(context.WithValue(r.Context(), autoBindingKey{}, b))
	lane := e.lanes[b.rung]

	switch r.Method {
	case http.MethodGet:
		e.router.serveStream(w, r, b, lane)
	case http.MethodDelete:
		sw := &statusWriter{ResponseWriter: w}
		lane.ServeHTTP(sw, r)
		if sw.served() {
			b.terminated.Store(true)
			e.router.unbind(id)
		}
	default:
		sw := &statusWriter{ResponseWriter: &boundWriter{ResponseWriter: w, b: b}}
		sw.onHeader = func(h http.Header) {
			// Only an accepted initialize is answered with a new id. One sent on a live
			// session keeps that session's rung.
			if created := h.Get(mcpserver.HeaderKeySessionID); created != "" && created != id {
				if publish != nil {
					publish()
				} else {
					e.router.tracker.Hold(b.scopeKey)
				}
				e.router.bind(created, b.forSession())
				e.router.countSession(b)
			}
		}
		lane.ServeHTTP(sw, r)
	}
}

// isInitializeRequest looks at the method of a JSON-RPC body and leaves the
// body as it was.
func isInitializeRequest(r *http.Request) bool {
	if r.Body == nil {
		return false
	}
	orig := r.Body
	raw, err := io.ReadAll(io.LimitReader(orig, maxDiscoverProbeBytes+1))
	r.Body = replayBody(raw, err, orig)
	if err != nil {
		return false
	}
	members, ok := exactTopLevelMembers(raw)
	return ok && jsonString(members["method"]) == string(mcp.MethodInitialize)
}

var errSessionEnded = errors.New("the session has ended")

// boundWriter withholds an answer whose session the client ended meanwhile.
type boundWriter struct {
	http.ResponseWriter
	b       *autoBinding
	started bool
	refused bool
}

func (w *boundWriter) WriteHeader(status int) {
	if w.started || w.refused {
		return
	}
	if w.b.terminated.Load() {
		w.refused = true
		clear(w.Header())
		http.Error(w.ResponseWriter, "Session not found", http.StatusNotFound)
		return
	}
	w.started = true
	// The body can echo a client or an upstream server: never let a browser
	// guess its type.
	w.ResponseWriter.Header().Set("X-Content-Type-Options", "nosniff")
	if status != http.StatusAccepted && w.ResponseWriter.Header().Get("Content-Type") == "" {
		w.ResponseWriter.Header().Set("Content-Type", "application/json")
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *boundWriter) Write(p []byte) (int, error) {
	if !w.started && !w.refused {
		w.WriteHeader(http.StatusOK)
	}
	if w.refused || w.b.terminated.Load() {
		return 0, errSessionEnded
	}
	return w.ResponseWriter.Write(p)
}

func (w *boundWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok && !w.refused {
		f.Flush()
	}
}

func (w *boundWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// installAutoRoutingHooks completes what the rung instances answer.
func (p *MCPProxyServer) installAutoRoutingHooks() {
	p.hooks.AddAfterInitialize(func(ctx context.Context, _ any, _ *mcp.InitializeRequest, result *mcp.InitializeResult) {
		if result == nil || p.autoRungOf(mcpserver.ServerFromContext(ctx)) == "" {
			return
		}
		if result.Capabilities.Tools != nil {
			result.Capabilities.Tools.ListChanged = true
		}
		if cfg := p.currentConfig(); cfg == nil || !cfg.EnablePrompts {
			result.Capabilities.Prompts = nil
		} else if result.Capabilities.Prompts != nil {
			result.Capabilities.Prompts.ListChanged = true
		}
	})
	p.hooks.AddAfterListTools(func(ctx context.Context, _ any, _ *mcp.ListToolsRequest, result *mcp.ListToolsResult) {
		if b := autoBindingFrom(ctx); b != nil && result != nil {
			hash := hashJSON(result.Tools)
			p.autoRouting.listed(ctx, b, listTools, hash)
			if l, ok := ctx.Value(titleListingKey{}).(*titleListing); ok && l.diverged != nil {
				principal := resourcePrincipalKeyFor(ctx)
				l.ended = func() { p.autoRouting.answerWritten(b, principal, listTools, hash) }
			}
		}
	})
	p.hooks.AddAfterListPrompts(func(ctx context.Context, _ any, _ *mcp.ListPromptsRequest, result *mcp.ListPromptsResult) {
		if b := autoBindingFrom(ctx); b != nil && result != nil {
			p.autoRouting.listed(ctx, b, listPrompts, hashJSON(result.Prompts))
		}
	})
}

// autoInstructionsLine closes the instructions of a session served by auto.
func autoInstructionsLine(ctx context.Context, rung autoroute.Rung) string {
	b := autoBindingFrom(ctx)
	if b == nil {
		return ""
	}
	return fmt.Sprintf("mcpproxy chose the %s tool surface for this session (context budget: %d tokens).", rung, b.budget)
}
