package server

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
)

// Spec 137 PR-2: titles on the MCP surfaces come from the approval record
// projection only (FR-008, FR-017, FR-017a).

func titleProxy(emitted map[string][2]string) *MCPProxyServer {
	return &MCPProxyServer{
		logger: zap.NewNop(),
		titleSource: func(server, raw string) (string, string) {
			v := emitted[server+":"+raw]
			return v[0], v[1]
		},
	}
}

func TestProjectDirectToolTitles_KeepsOnlyEmittedTitles(t *testing.T) {
	p := titleProxy(map[string][2]string{"gh:approved": {"Top", "Ann"}})
	in := []*config.ToolMetadata{
		{ServerName: "gh", Name: "gh:approved", RawName: "approved", Annotations: &config.ToolAnnotations{Title: "Ann"}, Listing: &config.ToolListingExtras{Title: "Top"}},
		{ServerName: "gh", Name: "gh:withheld", RawName: "withheld", Annotations: &config.ToolAnnotations{Title: "Unreviewed"}, Listing: &config.ToolListingExtras{Title: "Unreviewed"}},
		// A live title that differs from the approved one is not served,
		// and the approved one is not substituted (FR-017b).
		{ServerName: "gh", Name: "gh:approved", RawName: "approved", Annotations: &config.ToolAnnotations{Title: "Newer"}},
	}
	out := p.projectDirectToolTitles(in)
	require.Len(t, out, 3)
	assert.Equal(t, "Ann", out[0].Annotations.Title)
	assert.Equal(t, "Top", out[0].Listing.Title)
	assert.Empty(t, out[1].Annotations.Title)
	assert.Empty(t, out[1].Listing.Title)
	assert.Empty(t, out[2].Annotations.Title)
	assert.Equal(t, "Unreviewed", in[1].Annotations.Title, "the input listing is never mutated")
}

func TestFilterDirectToolTitles_ResponseTimeCheck(t *testing.T) {
	emitted := map[string][2]string{"gh:create": {"", "Create"}}
	p := titleProxy(emitted)
	entry := &directCatalogEntry{ServerName: "gh", ToolName: "create"}
	registered := stampDirectTool(mcp.Tool{Name: "gh__create", Annotations: mcp.ToolAnnotation{Title: "Create"}}, entry)

	got := p.filterDirectToolTitles(context.Background(), []mcp.Tool{registered})
	assert.Equal(t, "Create", got[0].Annotations.Title, "an emitted title is served")

	// The title is withdrawn after the catalog was built (a suppression, a
	// changed record): the next response serves none, rebuild or not.
	emitted["gh:create"] = [2]string{"", ""}
	got = p.filterDirectToolTitles(context.Background(), []mcp.Tool{registered})
	assert.Empty(t, got[0].Annotations.Title)
	assert.Equal(t, "Create", registered.Annotations.Title, "the registered tool is never mutated")
}

func TestFilterDirectToolTitles_NoRuntimeServesNoTitle(t *testing.T) {
	p := &MCPProxyServer{logger: zap.NewNop()}
	entry := &directCatalogEntry{ServerName: "gh", ToolName: "create"}
	registered := stampDirectTool(mcp.Tool{Name: "gh__create", Title: "T", Annotations: mcp.ToolAnnotation{Title: "A"}}, entry)
	got := p.filterDirectToolTitles(context.Background(), []mcp.Tool{registered})
	assert.Empty(t, got[0].Title)
	assert.Empty(t, got[0].Annotations.Title)
}

func TestBuildFullToolEntry_DirectOverrideRechecksTitle(t *testing.T) {
	p := titleProxy(map[string][2]string{"gh:create": {"", "Approved"}})
	meta := &config.ToolMetadata{ServerName: "gh", Name: "gh:create", Description: "d"}
	ro := true
	entry := p.buildFullToolEntry(&config.SearchResult{Tool: meta}, toolEntryOpts{annotationsOverride: &config.ToolAnnotations{Title: "Stale", ReadOnlyHint: &ro}})
	ann, ok := entry["annotations"].(*config.ToolAnnotations)
	require.True(t, ok)
	assert.Empty(t, ann.Title, "a stale catalog title is cleared, never replaced by a newer approved one")
	assert.Equal(t, "call_tool_read", entry["call_with"])

	entry = p.buildFullToolEntry(&config.SearchResult{Tool: meta}, toolEntryOpts{annotationsOverride: &config.ToolAnnotations{Title: "Approved", ReadOnlyHint: &ro}})
	assert.Equal(t, "Approved", entry["annotations"].(*config.ToolAnnotations).Title)
}

// The REST controller fallback keeps an empty annotations object only for a
// tool whose sole annotation was a (now projected) title; a tool that never
// had a title or a hint keeps omitting annotations, as before Spec 137.
func TestServerToolMaps_EmptyAnnotationsOnlyForTitledTools(t *testing.T) {
	s := newAdmissionTestServer(t, newFakeSecurityScanner(), &config.ServerConfig{Name: "srv", Enabled: true})
	s.runtime.Supervisor().StateView().UpdateServer("srv", func(st *stateview.ServerStatus) {
		st.Connected = true
		st.Tools = []stateview.ToolInfo{
			{Name: "plain", Annotations: &config.ToolAnnotations{}},
			{Name: "titled", Annotations: &config.ToolAnnotations{}, AnnotationsTitled: true},
		}
	})
	maps, err := s.serverToolMaps("srv", false)
	require.NoError(t, err)
	require.Len(t, maps, 2)
	_, plainHas := maps[0]["annotations"]
	assert.False(t, plainHas, "a tool with no title and no hints omits annotations")
	ann, titledHas := maps[1]["annotations"]
	require.True(t, titledHas)
	assert.Empty(t, ann)
}
