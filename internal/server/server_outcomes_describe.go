package server

import (
	"context"
	"strings"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
)

// describeOutcomes answers describe_tool ids whose server is in the caller's
// reach but not usable now (Spec 128 FR-009). nil answers nothing.
type describeOutcomes struct {
	p        *MCPProxyServer
	confined string // the one server of /mcp/s/<server>, else empty
	view     directProfileView
	byServer map[string]describeOutcome
}

type describeOutcome struct {
	serverOutcome
	connected bool // the live client, read once per request
}

// describeOutcomesFor reads the outcomes of the servers ids name, once per
// request. The direct surface has none, except when confined to one server.
func (p *MCPProxyServer) describeOutcomesFor(ctx context.Context, surface describeSurface, ids []string) *describeOutcomes {
	d := &describeOutcomes{p: p, byServer: map[string]describeOutcome{}}
	if surface == describeSurfaceDirect {
		name, ok := describeConfinedServer(ctx)
		if !ok {
			return nil
		}
		d.confined, d.view = name, p.directProfileViewFor(ctx)
	} else {
		d.view = p.indexedProfileView(ctx)
	}
	named := map[string]bool{}
	for _, id := range ids {
		if server, _, ok := d.split(id); ok {
			named[server] = true
		}
	}
	authCtx := auth.AuthContextFromContext(ctx)
	// At most maxDescribeToolIDs servers, so the cap of the list never applies.
	entries, _ := p.serverOutcomes(func(name string) bool {
		return named[name] && p.serverInScope(authCtx, d.view.scope, name)
	})
	if len(entries) == 0 {
		return nil
	}
	for _, e := range entries {
		client, ok := p.upstreamManager.GetClient(e.Server)
		d.byServer[e.Server] = describeOutcome{e, ok && client != nil && client.IsConnected()}
	}
	return d
}

func (d *describeOutcomes) split(id string) (server, tool string, ok bool) {
	if d.confined == "" {
		return splitServerTool(id)
	}
	// The wrapper of /mcp/s/<server> has qualified the id with the exact name.
	tool, ok = strings.CutPrefix(id, d.confined+":")
	return d.confined, tool, ok && tool != ""
}

// answer returns the error entry for id, nil when its server is out of reach
// or ready. final means the entry is the answer; otherwise the server is
// connected and the entry replaces only a refusal, not a definition.
//
// Nothing here may depend on whether the tool is indexed or held: the caller
// must not learn that from the answer. For the same reason a name the snapshot
// does not know is denied where the policy could hide a tool of that name.
func (d *describeOutcomes) answer(id string) (entry map[string]interface{}, final bool) {
	if d == nil {
		return nil, false
	}
	server, tool, ok := d.split(id)
	if !ok {
		return nil, false
	}
	outcome, ok := d.byServer[server]
	if !ok {
		return nil, false
	}
	if d.p.toolPolicyExcluded(d.view, server, tool) || d.p.unknownToolMayBeExcluded(d.view, server, tool) {
		return describeToolIDError(id, describeErrNotFound, describeNotFoundRemediation), true
	}
	entry = describeToolIDError(id, describeErrServerUnavailable, outcome.Message)
	entry["status"] = outcome.Status
	return entry, !outcome.connected
}
