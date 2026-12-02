package server

import (
	"context"
	"encoding/json"
	"sort"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/resourceaddr"
)

// Spec 139 US6 / FR-031: plain resources on /mcp/s/<server>.
//
// The routed server's entries come from the same published generation as the
// aggregated surfaces, under their original URIs and patterns (FR-008).
// Ownership is the endpoint's: the instance stands in for one server and
// its handler is bound to that name, never to anything decoded from an
// address. Reads are dispatched by one template that matches every URI,
// registered on the instance once (when it is built with the feature on, or
// by the next rebuild after the feature is switched on); its handler finds
// the exact entry or the published template that offers the address and
// sends everything else to the SDK's own "not found" answer. So a lazily
// built or replaced instance never needs its registrations rewritten, and
// the read gates are the aggregated ones. The template itself is never
// listed: lists come from the generation (resourceViewFor). Spec 125's
// native interceptor stays in front and answers the skill reads it claims;
// a server with skill history (FR-017) is in no generation, so its endpoint
// stays native-only.

// singleServerResourceTemplate matches every URI (RFC 6570 reserved
// expansion).
const singleServerResourceTemplate = "{+uri}"

// ensureSingleServerResources registers the plain resource path on s while
// the feature is on. The caller holds singleServersMu.
func (p *MCPProxyServer) ensureSingleServerResources(s *singleServerSurface) {
	if s == nil || s.resources || !p.resourcesEnabled() {
		return
	}
	b, _ := json.Marshal(singleServerResourceTemplate)
	var ut mcp.URITemplate
	if err := ut.UnmarshalJSON(b); err != nil {
		return
	}
	s.server.SetResourceTemplates(mcpserver.ServerResourceTemplate{
		Template: mcp.ResourceTemplate{URITemplate: &ut, Name: "upstream resources"},
		Handler:  p.singleServerResourceHandler(s.name, s.retired),
	})
	s.resources = true
	p.resourceSingleInstances.Store(s.server, struct{}{})
}

// ensureSingleServerResourcesAll registers the plain resource path on every
// live single-server instance that lacks it (the feature switched on at
// runtime).
func (p *MCPProxyServer) ensureSingleServerResourcesAll() {
	p.singleServersMu.Lock()
	defer p.singleServersMu.Unlock()
	for _, s := range p.singleServers {
		p.ensureSingleServerResources(s)
	}
}

// singleServerResourceHandler serves a plain read on /mcp/s/<server>. The
// read is bound to the instance's retirement: once the endpoint is retired,
// every later check of the read refuses it.
func (p *MCPProxyServer) singleServerResourceHandler(server string, retired <-chan struct{}) mcpserver.ResourceTemplateHandlerFunc {
	return func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		uri := req.Params.URI
		ctx = context.WithValue(ctx, resourceRetiredKey{}, retired)
		if resourceInstanceRetired(ctx) {
			return nil, resourceNotFound(ctx, uri)
		}
		tmpl, ok := p.singleServerResourceRoute(server, uri)
		if !ok {
			return nil, resourceNotFound(ctx, uri)
		}
		return p.readAggregatedResource(ctx, server, uri, uri, tmpl, false)
	}
}

type resourceRetiredKey struct{}

// resourceInstanceRetired reports whether the /mcp/s/<server> instance the
// read in ctx was dispatched by has been retired.
func resourceInstanceRetired(ctx context.Context) bool {
	ch, _ := ctx.Value(resourceRetiredKey{}).(<-chan struct{})
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// singleServerResourceRoute finds how the published generation offers uri of
// server: exactly (tmpl "") or through one of its published templates (by
// upstream pattern, the first in pattern order). Skill addresses and
// withheld addresses are never offered; the read's gate checks the offer
// again against the generation current when each check runs.
func (p *MCPProxyServer) singleServerResourceRoute(server, uri string) (string, bool) {
	if uri == "" || resourceaddr.IsSkillAddress(uri) {
		return "", false
	}
	cur, ok := p.currentResourceStamp(server)
	if !ok {
		return "", false
	}
	// A generation listed from an older session asks for a rebuild, as the
	// aggregated read path does (FR-012), so a lost rebuild signal does not
	// leave this endpoint refusing for good.
	if p.resourceAgg.stale(server, cur) {
		p.RequestResourcesRefresh()
		return "", false
	}
	a := &p.resourceAgg
	a.mu.RLock()
	defer a.mu.RUnlock()
	if !a.currentLocked(server, cur) || a.withheldLocked(server, uri) {
		return "", false
	}
	if _, ok := a.exact[server][uri]; ok {
		return "", true
	}
	raws := make([]string, 0, len(a.templates[server]))
	for raw := range a.templates[server] {
		raws = append(raws, raw)
	}
	sort.Strings(raws)
	for _, raw := range raws {
		if t := a.templates[server][raw]; t != nil && t.Template != nil && t.Match(uri) != nil {
			return raw, true
		}
	}
	return "", false
}

// singleServerResourceView is the routed server's entries under original
// URIs, for a caller that may reach it now (reach and live eligibility as on
// the aggregated surfaces, list form).
func (p *MCPProxyServer) singleServerResourceView(ctx context.Context, server string) ([]mcp.Resource, []mcp.ResourceTemplate) {
	_, allowed := p.resourceServerAllowed(ctx, true)
	if !allowed(server) {
		return nil, nil
	}
	cur, ok := p.currentResourceStamp(server)
	if !ok {
		return nil, nil
	}
	a := &p.resourceAgg
	a.mu.RLock()
	defer a.mu.RUnlock()
	if !a.currentLocked(server, cur) {
		return nil, nil
	}
	var rs []mcp.Resource
	for uri := range a.exact[server] {
		if a.withheldLocked(server, uri) || resourceaddr.IsSkillAddress(uri) {
			continue
		}
		e, ok := a.entries[resourceaddr.Encode(server, uri)]
		if !ok {
			continue
		}
		e.URI = uri
		rs = append(rs, e)
	}
	var ts []mcp.ResourceTemplate
	for raw, t := range a.templates[server] {
		if t == nil || t.Template == nil || resourceaddr.IsSkillTemplate(raw) {
			continue
		}
		e, ok := a.rawTemplateEntries[server][raw]
		if !ok {
			continue
		}
		ts = append(ts, e)
	}
	return rs, ts
}
