package server

import (
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
)

// Issue #2231: a Slack-style search tool annotated readOnlyHint=true with the
// MCP default destructiveHint=true is a read tool. The surfaces below all
// consume contracts.DeriveCallWith / contracts.AnnotationTier; each is pinned
// here so a later change to one of them cannot quietly re-diverge.

func slackSearchTools() []stateview.ToolInfo {
	return []stateview.ToolInfo{
		{Name: "conversations_search_messages", Description: "Search messages",
			Annotations: &config.ToolAnnotations{ReadOnlyHint: boolPtr(true), DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(true)}},
		{Name: "conversations_history", Description: "Channel history",
			Annotations: &config.ToolAnnotations{ReadOnlyHint: boolPtr(true)}},
		{Name: "channels_archive", Description: "Archive a channel",
			Annotations: &config.ToolAnnotations{ReadOnlyHint: boolPtr(false), DestructiveHint: boolPtr(true)}},
	}
}

// A read-only agent token, with strict server validation ON, reaches both
// read-only tools through call_tool_read; the readOnly=false destructive tool
// stays refused.
func TestIssue2231_ReadOnlyTokenStrictValidation_ReachesReadOnlyTools(t *testing.T) {
	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "slack", Enabled: true}})
	proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: true}
	calls := startCountingTargetTierUpstream(t, proxy, rt, "slack", slackSearchTools())

	call := func(name string) *mcp.CallToolResult {
		req := mcp.CallToolRequest{}
		req.Params.Name = contracts.ToolVariantRead
		req.Params.Arguments = map[string]interface{}{"name": name}
		result, err := proxy.handleCallToolVariant(readOnlyAgentCtx("slack"), req, contracts.ToolVariantRead)
		require.NoError(t, err)
		require.NotNil(t, result)
		return result
	}
	text := func(r *mcp.CallToolResult) string { return r.Content[0].(mcp.TextContent).Text }

	for _, name := range []string{"slack:conversations_search_messages", "slack:conversations_history"} {
		r := call(name)
		require.False(t, r.IsError, "%s must be admitted for a read-only token: %s", name, text(r))
	}
	r := call("slack:channels_archive")
	require.True(t, r.IsError, "a readOnly=false destructive tool must stay refused")
	assert.Equal(t, []string{"conversations_search_messages", "conversations_history"}, calls.dispatched())
}

// Direct mode derives the required token permission from the same mapping.
func TestIssue2231_DirectDispatchPermission(t *testing.T) {
	want := map[string]string{
		"conversations_search_messages": contracts.OperationTypeRead,
		"conversations_history":         contracts.OperationTypeRead,
		"channels_archive":              contracts.OperationTypeDestructive,
	}
	for _, tool := range slackSearchTools() {
		assert.Equal(t, want[tool.Name], requiredPermissionForDirectTool(tool.Annotations), tool.Name)
	}
}

// A profile capped at max_tier=read admits the read-only tools and still
// excludes the readOnly=false destructive one.
func TestIssue2231_ProfileMaxTierRead(t *testing.T) {
	policy := profile.Compile(&config.ProfileConfig{Name: "reader", Servers: []string{"slack"}, MaxTier: "read"})
	want := map[string]bool{
		"conversations_search_messages": true,
		"conversations_history":         true,
		"channels_archive":              false,
	}
	for _, tool := range slackSearchTools() {
		admitted, _, _ := policy.Decide("slack", tool.Name, profile.IntrinsicTier(tool.Annotations, true))
		assert.Equal(t, want[tool.Name], admitted, tool.Name)
	}
}

// Full discovery keeps the wire annotations as the upstream sent them (audit)
// while routing the tool read.
func TestIssue2231_FullEntryKeepsWireAnnotations(t *testing.T) {
	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{{Name: "slack", Enabled: true}})
	rt.Supervisor().StateView().UpdateServer("slack", func(s *stateview.ServerStatus) {
		s.Enabled, s.Connected, s.ToolsDiscovered = true, true, true
		s.Tools = slackSearchTools()[:1]
	})
	result := &config.SearchResult{Tool: &config.ToolMetadata{
		Name: "slack:conversations_search_messages", ServerName: "slack",
		Description: "Search messages", ParamsJSON: `{"type":"object","properties":{}}`, Hash: "h",
	}}
	full := proxy.buildToolEntry(result, config.ToolResponseModeFull, toolEntryOpts{})
	assert.Equal(t, contracts.ToolVariantRead, full["call_with"])
	ann, ok := full["annotations"].(*config.ToolAnnotations)
	require.True(t, ok, "full entry carries annotations, got %T", full["annotations"])
	require.NotNil(t, ann.DestructiveHint)
	assert.True(t, *ann.DestructiveHint, "the upstream's destructiveHint is reported unchanged")
	require.NotNil(t, ann.ReadOnlyHint)
	assert.True(t, *ann.ReadOnlyHint)
}

// session_risk: a read-only tool is neither destructive nor write-capable,
// whether destructiveHint is true (the MCP default) or unset.
func TestIssue2231_SessionRiskReadOnlyIsNotDestructive(t *testing.T) {
	for _, ann := range []*config.ToolAnnotations{
		{ReadOnlyHint: boolPtr(true), DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(false)},
		{ReadOnlyHint: boolPtr(true), OpenWorldHint: boolPtr(false)},
	} {
		snapshot := &stateview.ServerStatusSnapshot{Servers: map[string]*stateview.ServerStatus{
			"slack": {Name: "slack", Connected: true, Tools: []stateview.ToolInfo{{Name: "search", Annotations: ann}}},
		}}
		risk := analyzeSessionRisk(snapshot)
		assert.False(t, risk.HasDestructive, "read-only tool counted destructive: %+v", ann)
		assert.False(t, risk.HasWrite)
		assert.Equal(t, "low", risk.Level)
	}
	// readOnly unset + destructive unset keeps the permissive MCP defaults.
	snapshot := &stateview.ServerStatusSnapshot{Servers: map[string]*stateview.ServerStatus{
		"x": {Name: "x", Connected: true, Tools: []stateview.ToolInfo{{Name: "t", Annotations: &config.ToolAnnotations{OpenWorldHint: boolPtr(false)}}}},
	}}
	assert.True(t, analyzeSessionRisk(snapshot).HasDestructive)
}
