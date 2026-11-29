package server

import (
	"context"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// freshResourceContext re-derives the request's profile URL scope from the
// live configuration (Spec 139 FR-014/015). The /mcp/p/<slug> middleware pins
// the scope and the profile index admission decided with to the request, so
// every later profile read on that request uses the same snapshot. A resource
// read checks reach again at its send boundary and once its answer is back,
// which can be long after admission: those checks must see an administrator's
// edit made meanwhile. The slug the caller asked for is kept; its membership
// and, for a confined caller, its selectability are decided again against the
// current snapshot. A profile that is gone or no longer selectable gives a
// deny-all scope (fail closed). A request without a URL profile only gets
// the current index.
func (p *MCPProxyServer) freshResourceContext(ctx context.Context) context.Context {
	urlScope := profile.ProfileScopeFromContext(ctx)
	if _, pinned := profileRequestIndexFromContext(ctx); urlScope == nil && !pinned {
		return ctx
	}
	cfg := p.currentConfig()
	idx := p.profileIndexFor(cfg)
	if idx == nil {
		return ctx
	}
	ctx = withProfileRequestIndex(ctx, idx)
	if urlScope == nil {
		return ctx
	}
	name := urlScope.Name
	denyAll := profile.WithProfileScope(ctx, profile.NewProfileScope(name, nil))
	scoped := auth.IsScopedCaller(ctx)
	confined := scoped || (anonymousProfileCaller(ctx) && cfg != nil && cfg.AnonymousProfile != "")
	if confined && !idx.selectable(ctx, name) {
		return denyAll
	}
	candidate := idx.position(name)
	found := idx.profileAt(candidate)
	if found == nil {
		return denyAll
	}
	var servers []string
	if scoped {
		var allowed []string
		if ac := auth.AuthContextFromContext(ctx); ac != nil {
			allowed = ac.AllowedServers
		}
		servers = idx.effectiveServersForCandidate(candidate, allowed)
	} else {
		servers = found.EffectiveServers(cfg)
	}
	return profile.WithProfileScope(ctx, profile.NewProfileScope(found.Name, servers))
}
