package server

import (
	"context"
	"errors"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/resourceaddr"
)

// registerResourceHooks binds the resource list answers (Spec 139 FR-010,
// FR-014, FR-025). mcp-go has no resource filter option, but its after-list
// hooks receive the result before it is sent, and mcpproxy sets no
// pagination limit on its MCP servers, so the result is the whole list: it
// is replaced by the caller's view of the published generation
// (resourceViewFor), never what the SDK registry held. The list also
// registers the caller as a listener with the view it was given. The hooks
// are shared by every instance built with p.hooks; an instance that carries
// none of this feature's resources answers what it did before.
func (p *MCPProxyServer) registerResourceHooks() {
	if p.hooks == nil {
		return
	}
	p.hooks.AddAfterListResources(func(ctx context.Context, _ any, _ *mcp.ListResourcesRequest, result *mcp.ListResourcesResult) {
		if result == nil {
			return
		}
		rs, _ := p.answerResourceList(ctx, true)
		if len(rs) > 0 || len(result.Resources) > 0 {
			result.Resources = append([]mcp.Resource{}, rs...)
		}
	})
	p.hooks.AddAfterListResourceTemplates(func(ctx context.Context, _ any, _ *mcp.ListResourceTemplatesRequest, result *mcp.ListResourceTemplatesResult) {
		if result == nil {
			return
		}
		_, ts := p.answerResourceList(ctx, false)
		if len(ts) > 0 || len(result.ResourceTemplates) > 0 {
			result.ResourceTemplates = append([]mcp.ResourceTemplate{}, ts...)
		}
	})
	p.hooks.AddAfterInitialize(func(ctx context.Context, _ any, _ *mcp.InitializeRequest, result *mcp.InitializeResult) {
		p.announceResourcesListChanged(ctx, result)
		sess, principal := mcpserver.ClientSessionFromContext(ctx), resourcePrincipalKeyFor(ctx)
		p.claimResourceSession(sess, principal)
		p.endResourceSubs(func(k resourceSubKey) bool { return k.listener.sess == sess && k.listener.principal != principal })
	})
	p.hooks.AddBeforeAny(func(ctx context.Context, _ any, _ mcp.MCPMethod, _ any) {
		recordResourceDispatch(ctx)
	})
	p.hooks.AddOnRegisterSession(func(_ context.Context, sess mcpserver.ClientSession) {
		p.markResourceSessionLive(sess)
	})
	p.hooks.AddOnUnregisterSession(func(_ context.Context, sess mcpserver.ClientSession) {
		p.unregisterResourceSession(sess)
		p.endResourceSubs(func(k resourceSubKey) bool { return k.listener.sess == sess })
	})
}

// testHookResourceListBeforeRegister runs between a list's view and its
// listener registration, with the publication lock held shared (tests). Nil
// outside tests.
var testHookResourceListBeforeRegister func()

// answerResourceList computes the caller's view for a list on the instance
// serving ctx and registers the caller as a listener with it
// (listedResources says which half this list returns). Both happen under the
// shared publication lock, so no generation is published in between: the
// answer and the registered baseline are the same generation, and a rebuild
// that follows tells this listener about everything after it.
func (p *MCPProxyServer) answerResourceList(ctx context.Context, listedResources bool) ([]mcp.Resource, []mcp.ResourceTemplate) {
	srv := mcpserver.ServerFromContext(ctx)
	agg := &p.resourceAgg
	agg.publishMu.RLock()
	defer agg.publishMu.RUnlock()
	seq := agg.currentSeq()
	// The URL profile is re-resolved against the live configuration, as a
	// listener's view is: a list that passed the route's middleware before a
	// profile edit must not answer, or record as its baseline, the view of
	// the profile before the edit. A profile that is gone answers empty.
	var rs []mcp.Resource
	var ts []mcp.ResourceTemplate
	if fctx, err := p.freshResourceContext(ctx); err == nil {
		rs, ts = p.resourceViewFor(fctx, srv)
	}
	if testHookResourceListBeforeRegister != nil {
		testHookResourceListBeforeRegister()
	}
	switch {
	case p.resourcesEnabled() && p.resourceBearing(srv):
		fpR, fpT := p.viewFingerprints(srv, rs, ts)
		p.registerResourceListener(ctx, srv, seq, fpR, fpT, listedResources, true)
	case srv != nil:
		// Switched off. On an instance that exposed the feature before (it
		// keeps the capability) the caller is a listener with the empty
		// answer it was just given, so switching back on announces the list;
		// on any other instance (off from start) nothing is created.
		fpR, fpT := p.viewFingerprints(srv, rs, ts)
		p.registerResourceListener(ctx, srv, seq, fpR, fpT, listedResources, p.resourceEverExposed(srv))
	}
	return rs, ts
}

// resourceProfileScope is the profile scope of a resource request, resolved
// the way tool discovery resolves it: the legacy tiers (pin, URL, session)
// overlaid by the Spec 108 resolution (client bindings, anonymous profile),
// whose dangling or guarded results are deny-all scopes. A list skips the
// session tier (Spec 058 FR-012); a read keeps the full precedence and
// installs the resolution as the request's activity attribution
// (resolveForDispatch), so the resource_read row and any policy decision
// name the profile the read was decided under. The returned context carries
// that attribution.
func (p *MCPProxyServer) resourceProfileScope(ctx context.Context, list bool) (context.Context, *profile.ProfileScope) {
	if list {
		rctx := listOnlyProfileResolution(ctx)
		_, scope, idx := p.resolveActiveProfileWithIndex(rctx)
		if res := p.ResolveProfileV3(rctx, idx); res.Scope != nil {
			scope = res.Scope
		}
		return ctx, scope
	}
	_, scope, idx := p.resolveActiveProfileWithIndex(ctx)
	ctx, res := p.resolveForDispatch(ctx, idx)
	if res.Scope != nil {
		scope = res.Scope
	}
	return ctx, scope
}

// resourceServerAllowed is "may this caller have server X's resources now":
// the caller's reach (agent-token scope with the Spec 118 pin bound into
// AllowedServers, profile scope) and the live eligibility of the server
// (resourceServerLive).
func (p *MCPProxyServer) resourceServerAllowed(ctx context.Context, list bool) (context.Context, func(string) bool) {
	ctx, scope := p.resourceProfileScope(ctx, list)
	reach := promptServerAllowed(auth.AuthContextFromContext(ctx), scope)
	return ctx, func(server string) bool {
		return reach(server) && p.resourceServerLive(server)
	}
}

// resourceServerLive re-reads everything that makes a server eligible
// (FR-003, FR-015, FR-017): from the live configuration the feature switch
// and the server being configured, enabled, not quarantined and not excluded
// with expose_resources:false; from the upstream manager the server being
// connected, announcing resources and not announcing the skills extension
// (ServerOffersResources). It runs on every list, every read and again at
// the read's send boundary, so a registration that a refresh has not yet
// replaced never outlives the decision. A disconnected server is not
// eligible: its announced capabilities are unknown.
func (p *MCPProxyServer) resourceServerLive(server string) bool {
	cfg := p.currentConfig()
	if cfg == nil || !cfg.AggregateUpstreamResources || p.upstreamManager == nil {
		return false
	}
	var sc *config.ServerConfig
	for _, s := range cfg.Servers {
		if s != nil && s.Name == server {
			sc = s
			break
		}
	}
	if sc == nil || !sc.Enabled || sc.Quarantined || (sc.ExposeResources != nil && !*sc.ExposeResources) {
		return false
	}
	return p.upstreamManager.ServerOffersResources(server) && !p.resourceServerServedSkills(server)
}

// filterResourcesForCaller keeps the resources of servers the caller may
// reach that the published generation still offers (a withheld address is
// never listed, even when a clean duplicate of it was registered), each as
// the generation's own entry. An entry
// whose address does not decode has no owner to authorize against and is
// dropped for every caller (fail closed).
func (p *MCPProxyServer) filterResourcesForCaller(ctx context.Context, in []mcp.Resource) []mcp.Resource {
	_, allowed := p.resourceServerAllowed(ctx, true)
	decided := map[string]bool{} // one reach decision per server per request
	out := make([]mcp.Resource, 0, len(in))
	for _, r := range in {
		server, uri, ok := resourceaddr.Decode(r.URI)
		if !ok {
			continue
		}
		allow, seen := decided[server]
		if !seen {
			allow = allowed(server)
			decided[server] = allow
		}
		if !allow {
			continue
		}
		cur, ok := p.currentResourceStamp(server)
		if !ok {
			continue
		}
		e, ok := p.resourceAgg.listedResource(r.URI, server, uri, cur)
		if !ok || resourceaddr.IsSkillAddress(uri) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// filterResourceTemplatesForCaller is filterResourcesForCaller for templates;
// a template's owner is decoded from its prefix.
func (p *MCPProxyServer) filterResourceTemplatesForCaller(ctx context.Context, in []mcp.ResourceTemplate) []mcp.ResourceTemplate {
	_, allowed := p.resourceServerAllowed(ctx, true)
	decided := map[string]bool{}
	out := make([]mcp.ResourceTemplate, 0, len(in))
	for _, t := range in {
		if t.URITemplate == nil || t.URITemplate.Template == nil {
			continue
		}
		raw := t.URITemplate.Raw()
		server, _, ok := resourceaddr.Decode(raw)
		if !ok {
			continue
		}
		// The template itself must be one the published generation offers,
		// for a server still on the session it was listed from, read from
		// one generation: a list result the SDK took before a refresh cannot
		// hand out a template the refresh removed.
		e, owner, published := p.resourceAgg.listedTemplate(raw, p.currentResourceStamp)
		if !published || owner != server {
			continue
		}
		allow, seen := decided[server]
		if !seen {
			allow = allowed(server)
			decided[server] = allow
		}
		if !allow {
			continue
		}
		out = append(out, e)
	}
	return out
}

// authorizeResourceServer is the read-time gate (FR-015): reach with the full
// profile precedence plus live eligibility. The returned context carries the
// profile resolution the read is decided under, for its activity rows.
func (p *MCPProxyServer) authorizeResourceServer(ctx context.Context, server string) (context.Context, error) {
	ctx, allowed := p.resourceServerAllowed(ctx, false)
	if allowed(server) {
		return ctx, nil
	}
	if p.logger != nil {
		p.logger.Debug("aggregated resource read denied: server not reachable or not eligible",
			zap.String("server", server))
	}
	return ctx, errResourceDenied
}

var errResourceDenied = errors.New("resource server not reachable by caller")

// resourceNotFoundError is the JSON-RPC error the SDK itself returns for an
// address no resource or template matches: the same code for the request's
// protocol era and the same message, so a refused read cannot be told apart
// from an address that does not exist.
type resourceNotFoundError struct {
	code int
	msg  string
}

func (e *resourceNotFoundError) Error() string { return e.msg }

func (e *resourceNotFoundError) JSONRPCError() mcp.JSONRPCError {
	return mcp.JSONRPCError{
		JSONRPC: mcp.JSONRPC_VERSION,
		Error:   mcp.NewJSONRPCErrorDetails(e.code, e.msg, nil),
	}
}

// resourceNotFound returns the handler error for a refused read of uri.
func resourceNotFound(ctx context.Context, uri string) error {
	code := mcp.RESOURCE_NOT_FOUND
	if mcp.IsModernProtocol(mcpserver.RequestProtocolVersion(ctx)) {
		code = mcp.INVALID_PARAMS
	}
	msg := fmt.Sprintf("handler not found for resource URI '%s': %v", uri, mcpserver.ErrResourceNotFound)
	return mcpserver.NewHandlerError(&resourceNotFoundError{code: code, msg: msg})
}
