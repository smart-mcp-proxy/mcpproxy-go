package server

import (
	"context"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// Spec 137 PR-2: tool titles on the MCP surfaces.
//
// The approval record is the only title authority (FR-008). The caches these
// surfaces read (StateView, the search index) carry no titles; the direct
// catalog is built from a live listing that does, so it is projected at build
// time and every direct tools/list response is checked again at response time
// (FR-017a). Every helper fails closed: no runtime, no record, a read error
// or an unapproved value yields no title.

// emittedToolTitles returns the titles agents may see for (server, raw
// tool), or "" for both when there is no runtime behind this proxy.
func (p *MCPProxyServer) emittedToolTitles(serverName, rawName string) (top, ann string) {
	if p.titleSource != nil {
		return p.titleSource(serverName, rawName)
	}
	if p.mainServer == nil || p.mainServer.runtime == nil {
		return "", ""
	}
	return p.mainServer.runtime.EmittedToolTitles(serverName, rawName)
}

// emittedToolTitlesLive keeps each rendered title only when it equals the
// emitted one (FR-017a).
func (p *MCPProxyServer) emittedToolTitlesLive(serverName, rawName, renderedTop, renderedAnn string) (top, ann string) {
	et, ea := p.emittedToolTitles(serverName, rawName)
	if renderedTop != "" && renderedTop == et {
		top = renderedTop
	}
	if renderedAnn != "" && renderedAnn == ea {
		ann = renderedAnn
	}
	return top, ann
}

// titleFreeToolAnnotations returns a copy of a without its title (nil-safe;
// the input is never mutated).
func titleFreeToolAnnotations(a *config.ToolAnnotations) *config.ToolAnnotations {
	if a == nil || a.Title == "" {
		return a
	}
	c := *a
	c.Title = ""
	return &c
}

// withAnnotationsTitle returns a copy of a whose title is title. A nil a
// stays nil when title is empty, so an absent annotation set is not turned
// into an empty one.
func withAnnotationsTitle(a *config.ToolAnnotations, title string) *config.ToolAnnotations {
	if a == nil {
		if title == "" {
			return nil
		}
		return &config.ToolAnnotations{Title: title}
	}
	c := *a
	c.Title = title
	return &c
}

// projectDirectToolTitles returns tools with each title replaced by its
// emitted value (FR-017): the direct catalog is built from a live listing,
// which may carry titles no review approved. The input slice and its
// elements are never mutated.
func (p *MCPProxyServer) projectDirectToolTitles(tools []*config.ToolMetadata) []*config.ToolMetadata {
	out := make([]*config.ToolMetadata, len(tools))
	for i, tool := range tools {
		if tool == nil {
			continue
		}
		var renderedTop, renderedAnn string
		if tool.Listing != nil {
			renderedTop = tool.Listing.Title
		}
		if tool.Annotations != nil {
			renderedAnn = tool.Annotations.Title
		}
		if renderedTop == "" && renderedAnn == "" {
			out[i] = tool
			continue
		}
		top, ann := p.emittedToolTitlesLive(tool.ServerName, config.RawToolName(tool), renderedTop, renderedAnn)
		c := *tool
		if tool.Annotations != nil {
			c.Annotations = withAnnotationsTitle(tool.Annotations, ann)
		}
		if tool.Listing != nil {
			l := *tool.Listing
			l.Title = top
			c.Listing = &l
		}
		out[i] = &c
	}
	return out
}

// filterDirectToolTitles is the response-time title check of the direct
// surfaces (FR-017a), registered just before the terminal stamp strip so it
// still reads the identity stamp. A rendered title is served only when it
// equals the tool's emitted title now; otherwise it is cleared on the copy
// returned (the registered tool is never mutated). A rebuild publishes newly
// approved titles; this filter only ever removes.
func (p *MCPProxyServer) filterDirectToolTitles(_ context.Context, tools []mcp.Tool) []mcp.Tool {
	var out []mcp.Tool
	for i, tool := range tools {
		if tool.Title == "" && tool.Annotations.Title == "" {
			continue
		}
		stamp, ok := readDirectToolStamp(tool)
		if !ok {
			continue // mcpproxy's own built-ins carry no upstream title
		}
		top, ann := p.emittedToolTitlesLive(stamp.owner, stamp.rawName, tool.Title, tool.Annotations.Title)
		if top == tool.Title && ann == tool.Annotations.Title {
			continue
		}
		if out == nil {
			out = make([]mcp.Tool, len(tools))
			copy(out, tools)
		}
		tool.Title = top
		tool.Annotations.Title = ann
		out[i] = tool
	}
	if out == nil {
		return tools
	}
	return out
}
