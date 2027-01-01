package server

import (
	"context"
	"maps"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/autoroute"
)

const listOutcomesMetaPrefix = "app.mcpproxy/"

// attachListOutcomes puts the servers that are not usable now into the _meta
// of a tools/list result (Spec 128 FR-007). It changes no tool. Only the first
// page of a surface that lists upstream tools carries them.
func (p *MCPProxyServer) attachListOutcomes(ctx context.Context, request *mcp.ListToolsRequest, result *mcp.ListToolsResult) {
	if result == nil || (request != nil && request.Params.Cursor != "") {
		return
	}
	only, lists := p.listsUpstreamTools(ctx, mcpserver.ServerFromContext(ctx))
	if !lists {
		return
	}
	// The reach of the listing filter: a set_profile choice does not count.
	authCtx := auth.AuthContextFromContext(ctx)
	_, scope, _ := p.directProfileScope(listOnlyProfileResolution(ctx))
	restricted := isScopeRestrictedCaller(authCtx)
	entries, more := p.serverOutcomes(func(name string) bool {
		return (only == "" || name == only) && directScopeAllows(authCtx, scope, restricted, name)
	})
	if len(entries) == 0 {
		return
	}
	meta := mcp.Meta{}
	if result.Meta != nil {
		meta = *result.Meta
	}
	fields := make(map[string]any, len(meta.AdditionalFields)+2)
	maps.Copy(fields, meta.AdditionalFields)
	fields[listOutcomesMetaPrefix+unavailableServersKey] = entries
	if more > 0 {
		fields[listOutcomesMetaPrefix+unavailableServersMoreKey] = more
	}
	meta.AdditionalFields = fields
	result.Meta = &meta
}

// listsUpstreamTools reports whether srv lists upstream tools themselves. only
// names the one upstream a single-server surface stands for.
func (p *MCPProxyServer) listsUpstreamTools(ctx context.Context, srv *mcpserver.MCPServer) (only string, ok bool) {
	if srv == nil {
		return "", false
	}
	if srv == p.directServer {
		return "", true
	}
	if rung := p.autoRungOf(srv); rung != "" {
		return "", rung == autoroute.DirectFull || rung == autoroute.DirectDeferred
	}
	return p.singleServerNameFor(ctx, srv)
}
