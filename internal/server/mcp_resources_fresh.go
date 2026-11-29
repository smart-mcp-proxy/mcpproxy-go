package server

import (
	"context"
	"errors"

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
// current snapshot. A profile that is gone or no longer selectable refuses
// the read outright (errResourceProfileRevoked): ordinary profile precedence
// would skip an unadmitted URL profile and fall through to the session or
// bound profile, and FR-014 makes the request deny-all instead. A request
// without a URL profile only gets the current index.
func (p *MCPProxyServer) freshResourceContext(ctx context.Context) (context.Context, error) {
	urlScope := profile.ProfileScopeFromContext(ctx)
	if _, pinned := profileRequestIndexFromContext(ctx); urlScope == nil && !pinned {
		return ctx, nil
	}
	cfg := p.currentConfig()
	idx := p.profileIndexFor(cfg)
	if idx == nil {
		if urlScope != nil {
			return ctx, errResourceProfileRevoked
		}
		return ctx, nil
	}
	ctx = withProfileRequestIndex(ctx, idx)
	if urlScope == nil {
		return ctx, nil
	}
	name := urlScope.Name
	scoped := auth.IsScopedCaller(ctx)
	if !idx.selectable(ctx, name) {
		return ctx, errResourceProfileRevoked
	}
	candidate := idx.position(name)
	found := idx.profileAt(candidate)
	if found == nil {
		return ctx, errResourceProfileRevoked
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
	return profile.WithProfileScope(ctx, profile.NewProfileScope(found.Name, servers)), nil
}

// errResourceProfileRevoked refuses a resource read whose URL profile is gone
// or no longer selectable for the caller.
var errResourceProfileRevoked = errors.New("the profile of this address is no longer available")
