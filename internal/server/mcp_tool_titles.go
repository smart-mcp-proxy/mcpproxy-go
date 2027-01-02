package server

import (
	"cmp"
	"context"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cache"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toollisting"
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
// approved titles; this filter only ever removes. A list answered that way is
// recorded, so the client is told to list again (title_divergence.go).
func (p *MCPProxyServer) filterDirectToolTitles(ctx context.Context, tools []mcp.Tool) []mcp.Tool {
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
	p.recordTitleDivergence(ctx)
	return out
}

// recordedCachePage is the activity copy of a read_cache answer: the page plus
// what it is a page of, so a later scoped read of the row knows whether a
// "title" in it is a tool title or application data (FR-013b).
type recordedCachePage struct {
	*cache.ReadCacheResponse
	PageType string `json:"page_type"`
}

// listingPageInfo is the provenance of a retrieve_tools listing that is about
// to be cached.
func (p *MCPProxyServer) listingPageInfo(compact bool, servers []string) *cache.PageInfo {
	if compact {
		return &cache.PageInfo{Type: toollisting.PageRetrieveToolsCompact}
	}
	info := &cache.PageInfo{Type: toollisting.PageRetrieveToolsFull, Incarnations: make(map[string]int64, len(servers))}
	for _, server := range servers {
		if server != "" {
			info.Incarnations[server] = p.toolCallIncarnation(server)
		}
	}
	return info
}

// listingPageWithLiveTitles checks the titles of a cached listing page again
// (FR-013b): a cached title stays only while it equals the emitted one, the
// tool is visible to this caller and its server is the one that was listed.
// Titles are only ever removed. A compact page carries none by construction,
// so any title in it is removed.
func (p *MCPProxyServer) listingPageWithLiveTitles(ctx context.Context, records []interface{}, page *cache.PageInfo) []interface{} {
	out := make([]interface{}, len(records))
	for i, r := range records {
		out[i] = toollisting.WithoutTitles(r)
		entry, ok := r.(map[string]interface{})
		if !ok || page.Type != toollisting.PageRetrieveToolsFull {
			continue
		}
		title, _ := entry["title"].(string)
		annotations, _ := entry["annotations"].(map[string]interface{})
		ann, _ := annotations["title"].(string)
		if title == "" && ann == "" {
			continue
		}
		server, tool, ok := p.listedToolIdentity(entry, page)
		if !ok {
			continue
		}
		// The entry's title is the top-level one, else annotations.title.
		emittedTop, emittedAnn := p.emittedToolTitles(server, tool)
		if title != cmp.Or(emittedTop, emittedAnn) {
			title = ""
		}
		if ann != emittedAnn {
			ann = ""
		}
		if title == "" && ann == "" {
			continue
		}
		if visible, _ := p.toolVisibleToSession(ctx, server, tool); !visible {
			continue
		}
		kept := out[i].(map[string]interface{})
		if title != "" {
			kept["title"] = title
		}
		if ann != "" {
			kept["annotations"].(map[string]interface{})["title"] = ann
		}
	}
	return out
}

// listedToolIdentity splits the canonical "<server>:<raw tool>" name of a
// cached entry. The server is matched against the ones the listing recorded,
// with its prefix removed once, so a raw name that itself starts with the
// prefix stays whole. ok is false when the server has been replaced since.
func (p *MCPProxyServer) listedToolIdentity(entry map[string]interface{}, page *cache.PageInfo) (server, tool string, ok bool) {
	name, _ := entry["name"].(string)
	server, _ = entry["server"].(string)
	if server == "" {
		server, _, _ = strings.Cut(name, ":")
	}
	tool, found := strings.CutPrefix(name, server+":")
	listed, known := page.Incarnations[server]
	if !found || tool == "" || !known || listed != p.toolCallIncarnation(server) {
		return "", "", false
	}
	return server, tool, true
}
