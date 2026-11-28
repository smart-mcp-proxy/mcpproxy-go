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

// registerResourceHooks binds the per-caller list filters (Spec 139 FR-014).
// mcp-go has no resource filter option, but its after-list hooks receive the
// result before it is sent, and mcpproxy sets no pagination limit on its MCP
// servers, so filtering the result in place filters the whole list. The
// hooks are shared by every instance built with p.hooks; on an instance
// without aggregated resources the result is empty and nothing changes.
func (p *MCPProxyServer) registerResourceHooks() {
	if p.hooks == nil {
		return
	}
	p.hooks.AddAfterListResources(func(ctx context.Context, _ any, _ *mcp.ListResourcesRequest, result *mcp.ListResourcesResult) {
		if result != nil && len(result.Resources) > 0 {
			result.Resources = p.filterResourcesForCaller(ctx, result.Resources)
		}
	})
	p.hooks.AddAfterListResourceTemplates(func(ctx context.Context, _ any, _ *mcp.ListResourceTemplatesRequest, result *mcp.ListResourceTemplatesResult) {
		if result != nil && len(result.ResourceTemplates) > 0 {
			result.ResourceTemplates = p.filterResourceTemplatesForCaller(ctx, result.ResourceTemplates)
		}
	})
}

// resourceProfileScope is the profile scope of a resource request, resolved
// the way tool discovery resolves it: the legacy tiers (pin, URL, session)
// overlaid by the Spec 108 resolution (client bindings, anonymous profile),
// whose dangling or guarded results are deny-all scopes. A list skips the
// session tier (Spec 058 FR-012); a read keeps the full precedence.
func (p *MCPProxyServer) resourceProfileScope(ctx context.Context, list bool) *profile.ProfileScope {
	rctx := ctx
	if list {
		rctx = listOnlyProfileResolution(ctx)
	}
	_, scope, idx := p.resolveActiveProfileWithIndex(rctx)
	if res := p.ResolveProfileV3(rctx, idx); res.Scope != nil {
		scope = res.Scope
	}
	return scope
}

// resourceServerAllowed is "may this caller have server X's resources now":
// the live eligibility of the server (resourceServerLive) and the caller's
// reach (agent-token scope with the Spec 118 pin bound into AllowedServers,
// profile scope).
func (p *MCPProxyServer) resourceServerAllowed(ctx context.Context, list bool) func(string) bool {
	reach := promptServerAllowed(auth.AuthContextFromContext(ctx), p.resourceProfileScope(ctx, list))
	return func(server string) bool {
		return reach(server) && p.resourceServerLive(server)
	}
}

// resourceServerLive re-reads, from the live configuration, everything that
// makes a server eligible (FR-003, FR-015): the feature switch, the server
// being configured, enabled, not quarantined and not excluded with
// expose_resources:false, and the skills gate (resourceSkillGate). It runs on
// every list and every read, so a registration that a refresh has not yet
// replaced never outlives the decision.
func (p *MCPProxyServer) resourceServerLive(server string) bool {
	cfg := p.currentConfig()
	if cfg == nil || !cfg.AggregateUpstreamResources {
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
	_, ok := p.resourceSkillGate(server)
	return ok
}

// filterResourcesForCaller keeps the resources of servers the caller may
// reach. An entry whose address does not decode has no owner to authorize
// against and is dropped for every caller (fail closed).
func (p *MCPProxyServer) filterResourcesForCaller(ctx context.Context, in []mcp.Resource) []mcp.Resource {
	allowed := p.resourceServerAllowed(ctx, true)
	out := make([]mcp.Resource, 0, len(in))
	for _, r := range in {
		server, _, ok := resourceaddr.Decode(r.URI)
		if !ok || !allowed(server) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// filterResourceTemplatesForCaller is filterResourcesForCaller for templates;
// a template's owner is decoded from its prefix.
func (p *MCPProxyServer) filterResourceTemplatesForCaller(ctx context.Context, in []mcp.ResourceTemplate) []mcp.ResourceTemplate {
	allowed := p.resourceServerAllowed(ctx, true)
	out := make([]mcp.ResourceTemplate, 0, len(in))
	for _, t := range in {
		if t.URITemplate == nil || t.URITemplate.Template == nil {
			continue
		}
		server, _, ok := resourceaddr.Decode(t.URITemplate.Raw())
		if !ok || !allowed(server) {
			continue
		}
		out = append(out, t)
	}
	return out
}

// authorizeResourceServer is the read-time gate (FR-015): reach with the full
// profile precedence plus live eligibility.
func (p *MCPProxyServer) authorizeResourceServer(ctx context.Context, server string) error {
	if p.resourceServerAllowed(ctx, false)(server) {
		return nil
	}
	if p.logger != nil {
		p.logger.Debug("aggregated resource read denied: server not reachable or not eligible",
			zap.String("server", server))
	}
	return errResourceDenied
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
