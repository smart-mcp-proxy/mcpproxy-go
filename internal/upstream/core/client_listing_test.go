package core

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toollisting"
)

// goldenTool is a fixed tool definition with no listing extras. Its identity
// hash is pinned below: Spec 137 FR-006 keeps ToolMetadata.Hash unchanged
// (managed-session recovery and the direct routing fingerprint depend on it),
// so neither the upgrade nor any extra may move it.
func goldenTool() mcp.Tool {
	ro := true
	return mcp.Tool{
		Name:        "create_issue",
		Description: "Creates an issue",
		InputSchema: mcp.ToolInputSchema{
			Type:       "object",
			Properties: map[string]any{"title": map[string]any{"type": "string"}},
			Required:   []string{"title"},
		},
		Annotations: mcp.ToolAnnotation{Title: "Create issue", ReadOnlyHint: &ro},
	}
}

// goldenToolHash is ComputeToolHashWithOutputSchema for goldenTool on server
// "github", recorded before Spec 137 changed discovery.
const goldenToolHash = "63bcc43a8de1b1508cd2d164a259d10789b8add69303e1b61985065501315c1f"

func TestToolsFromWire_IdentityHashGolden(t *testing.T) {
	plain := toolsFromWire("github", []mcp.Tool{goldenTool()}, zap.NewNop())
	require.Len(t, plain, 1)
	assert.Equal(t, goldenToolHash, plain[0].Hash, "the identity hash of a tool with no extras must not change")
	assert.Nil(t, plain[0].Listing, "a tool without extras stores no listing")
	assert.Empty(t, plain[0].ListingDigest)

	withExtras := goldenTool()
	withExtras.Title = "Create a GitHub issue"
	withExtras.Icons = []mcp.Icon{{Src: "https://example.com/i.png", MIMEType: "image/png"}}
	withExtras.Meta = &mcp.Meta{AdditionalFields: map[string]any{"vendor/x": 1.0}}
	withExtras.DeferLoading = true
	withExtras.Execution = &mcp.ToolExecution{TaskSupport: mcp.TaskSupportOptional}
	got := toolsFromWire("github", []mcp.Tool{withExtras}, zap.NewNop())
	require.Len(t, got, 1)
	assert.Equal(t, goldenToolHash, got[0].Hash, "listing extras must never move the identity hash")
}

func TestToolsFromWire_CapturesEveryField(t *testing.T) {
	tool := goldenTool()
	tool.Title = "  Create a GitHub issue  "
	tool.Icons = []mcp.Icon{
		{Src: "https://example.com/i.png", MIMEType: "image/png", Sizes: []string{"48x48"}, Theme: mcp.IconThemeLight},
		{Src: "javascript:alert(1)"},
	}
	tool.Meta = &mcp.Meta{ProgressToken: "p", AdditionalFields: map[string]any{"vendor/x": 1.0, "progressToken": "p"}}
	tool.DeferLoading = true
	tool.Execution = &mcp.ToolExecution{TaskSupport: "sometimes"}

	got := toolsFromWire("github", []mcp.Tool{tool}, zap.NewNop())[0]
	l := got.Listing
	require.NotNil(t, l)
	assert.Equal(t, "Create a GitHub issue", l.Title)
	require.Len(t, l.Icons, 1)
	assert.Equal(t, toollisting.Icon{Src: "https://example.com/i.png", MIMEType: "image/png", Sizes: []string{"48x48"}, Theme: "light"}, l.Icons[0])
	require.NotNil(t, l.IconsDropped)
	assert.Equal(t, 1, l.IconsDropped.Count)
	assert.Equal(t, toollisting.IconDrop{Index: 1, Reason: toollisting.ReasonScheme}, l.IconsDropped.Items[0])
	assert.JSONEq(t, `{"vendor/x":1}`, string(l.Meta))
	assert.True(t, l.DeferLoading)
	assert.Equal(t, toollisting.TaskSupportUnknown, l.TaskSupport)
	assert.Equal(t, toollisting.ListingDigest(l), got.ListingDigest)
	assert.NotEmpty(t, got.ListingDigest)
	assert.Equal(t, "Create issue", got.Annotations.Title, "a valid annotations.title is kept")
}

func TestToolsFromWire_AnnotationsTitleValidated(t *testing.T) {
	cases := []struct {
		name, raw, want, reason string
	}{
		{"trimmed", "  Create issue ", "Create issue", ""},
		{"equal to name is absent", "create_issue", "", ""},
		{"bidi cleared", "Create \u202Eeussi", "", toollisting.ReasonBidiControl},
		{"newline cleared", "Create\nissue", "", toollisting.ReasonControlChar},
		{"too long cleared", strings.Repeat("a", 257), "", toollisting.ReasonTooLong},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tool := goldenTool()
			tool.Annotations.Title = tc.raw
			got := toolsFromWire("github", []mcp.Tool{tool}, zap.NewNop())[0]
			require.NotNil(t, got.Annotations)
			assert.Equal(t, tc.want, got.Annotations.Title)
			require.NotNil(t, got.Annotations.ReadOnlyHint, "hints are untouched")
			if tc.reason == "" {
				if got.Listing != nil {
					assert.Nil(t, got.Listing.AnnotationsTitleInvalid)
				}
				return
			}
			require.NotNil(t, got.Listing)
			require.NotNil(t, got.Listing.AnnotationsTitleInvalid)
			assert.Equal(t, tc.reason, got.Listing.AnnotationsTitleInvalid.Reason)
			assert.Empty(t, got.ListingDigest, "title diagnostics are not in the digest")
			b, _ := json.Marshal(got)
			assert.NotContains(t, string(b), tc.raw, "the raw invalid value is kept nowhere")
		})
	}
}

func TestToolsFromWire_InvalidTopLevelTitle(t *testing.T) {
	tool := goldenTool()
	tool.Title = "Evil\u2066title"
	got := toolsFromWire("github", []mcp.Tool{tool}, zap.NewNop())[0]
	require.NotNil(t, got.Listing)
	assert.Empty(t, got.Listing.Title)
	require.NotNil(t, got.Listing.TitleInvalid)
	assert.Equal(t, toollisting.ReasonBidiControl, got.Listing.TitleInvalid.Reason)
	assert.Equal(t, `Evil\u{2066}title`, got.Listing.TitleInvalid.Preview)
}

func TestToolsFromWire_ServerBudget(t *testing.T) {
	// 130 tools each with exactly 16 KiB of canonical _meta: the 2 MiB server
	// budget keeps the first 128 (an exact fit) and drops icons and _meta from
	// the first tool that does not fit and every later one, without touching
	// titles or flags.
	big := strings.Repeat("x", toollisting.MaxMetaBytes-len(`{"k":""}`))
	var wire []mcp.Tool
	for i := 0; i < 130; i++ {
		tool := mcp.Tool{Name: "t" + strings.Repeat("a", i%3) + string(rune('A'+i%26)) + strings.Repeat("z", i/26), InputSchema: mcp.ToolInputSchema{Type: "object"}}
		tool.Meta = &mcp.Meta{AdditionalFields: map[string]any{"k": big}}
		tool.Title = "Title"
		tool.DeferLoading = true
		wire = append(wire, tool)
	}
	got := toolsFromWire("srv", wire, zap.NewNop())
	require.Len(t, got, 130)
	kept := 0
	for i, tm := range got {
		require.NotNil(t, tm.Listing, i)
		assert.Equal(t, "Title", tm.Listing.Title)
		assert.True(t, tm.Listing.DeferLoading)
		if tm.Listing.Meta != nil {
			require.Equal(t, i, kept, "kept tools are a prefix")
			kept++
			continue
		}
		assert.Equal(t, toollisting.ReasonServerBudget, tm.Listing.MetaDropped)
		assert.Equal(t, toollisting.ListingDigest(tm.Listing), tm.ListingDigest, "the digest is taken after the budget")
	}
	assert.Equal(t, toollisting.MaxServerExtrasBytes/toollisting.MaxMetaBytes, kept)
}

func TestToolsFromWire_DebugLogsCarryNoTitleText(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	tool := goldenTool()
	tool.Annotations.Title = "secret-annotation-title"
	tool.Title = "bad\ttitle-marker"
	tool.Icons = []mcp.Icon{{Src: "javascript:icon-marker"}}
	toolsFromWire("github", []mcp.Tool{tool}, zap.New(core))
	for _, e := range logs.All() {
		line := e.Message
		for _, f := range e.Context {
			line += " " + f.Key + "=" + f.String
			if f.Interface != nil {
				b, _ := json.Marshal(f.Interface)
				line += string(b)
			}
		}
		for _, marker := range []string{"secret-annotation-title", "title-marker", "icon-marker"} {
			assert.NotContains(t, line, marker, "debug logs carry reasons and counts only")
		}
	}
}

// Compile-time guard (plan Risks): reading every wire field here makes an
// upstream rename in mcp-go break the build instead of silently dropping it.
var _ = func(tool mcp.Tool) (string, []mcp.Icon, *mcp.Meta, bool, *mcp.ToolExecution, string) {
	var ts mcp.TaskSupport
	if tool.Execution != nil {
		ts = tool.Execution.TaskSupport
	}
	var ic mcp.Icon
	_ = []any{ic.Src, ic.MIMEType, ic.Sizes, ic.Theme, tool.Meta.AdditionalFields}
	return tool.Title, tool.Icons, tool.Meta, tool.DeferLoading, tool.Execution, string(ts)
}
