package server

import (
	"bytes"
	"encoding/json"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toollisting"
)

// applyListingExtras sets the upstream's other listing fields on a
// direct-surface tool (Spec 137 FR-017), for both serializations. The title is
// the emitted one: the catalog is built from projected titles. execution is
// never forwarded while mcpproxy does not support tasks (FR-029).
func applyListingExtras(tool *mcp.Tool, e *config.ToolListingExtras) {
	if e == nil {
		return
	}
	tool.Title = e.Title
	tool.DeferLoading = e.DeferLoading
	tool.Meta = forwardedToolMeta(e.Meta)
	for _, ic := range e.Icons {
		tool.Icons = append(tool.Icons, mcp.Icon{
			Src: ic.Src, MIMEType: ic.MIMEType, Sizes: append([]string(nil), ic.Sizes...), Theme: mcp.IconTheme(ic.Theme),
		})
	}
}

// forwardedToolMeta is the stored upstream _meta without the keys mcpproxy
// writes itself (FR-024), or nil when nothing is left. Numbers keep the
// upstream's digits.
func forwardedToolMeta(raw json.RawMessage) *mcp.Meta {
	if len(raw) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var fields map[string]any
	if err := dec.Decode(&fields); err != nil {
		return nil
	}
	for _, key := range toollisting.OwnedMetaKeys {
		delete(fields, key)
	}
	if len(fields) == 0 {
		return nil
	}
	return &mcp.Meta{AdditionalFields: fields}
}

// renderedTopTitle is the top-level title a catalog entry was rendered with.
func renderedTopTitle(tool *config.ToolMetadata) string {
	if tool.Listing == nil {
		return ""
	}
	return tool.Listing.Title
}
