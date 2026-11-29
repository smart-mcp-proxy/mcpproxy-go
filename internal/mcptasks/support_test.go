package mcptasks

import (
	"encoding/json"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func capsFromJSON(t *testing.T, raw string) *mcp.ServerCapabilities {
	t.Helper()
	var caps mcp.ServerCapabilities
	require.NoError(t, json.Unmarshal([]byte(raw), &caps))
	return &caps
}

func TestDetectSupport(t *testing.T) {
	cases := []struct {
		name    string
		caps    string
		version string
		want    Support
	}{
		{"2025 full", `{"tasks":{"list":{},"cancel":{},"requests":{"tools":{"call":{}}}}}`, mcp.ProtocolVersion20251125,
			Support{Era: EraCore2025, ToolCalls: true, Cancel: true, List: true}},
		{"2025 tool calls only", `{"tasks":{"requests":{"tools":{"call":{}}}}}`, mcp.ProtocolVersion20251125,
			Support{Era: EraCore2025, ToolCalls: true}},
		{"2025 tasks without tools/call", `{"tasks":{"list":{},"cancel":{}}}`, mcp.ProtocolVersion20251125,
			Support{Era: EraCore2025, Cancel: true, List: true}},
		{"2025 tasks with empty tools", `{"tasks":{"requests":{"tools":{}}}}`, mcp.ProtocolVersion20251125,
			Support{Era: EraCore2025}},
		{"2025 no tasks", `{"tools":{}}`, mcp.ProtocolVersion20251125, Support{}},
		{"older version ignores tasks", `{"tasks":{"requests":{"tools":{"call":{}}}}}`, mcp.ProtocolVersion20250618, Support{}},
		{"empty version ignores tasks", `{"tasks":{"requests":{"tools":{"call":{}}}}}`, "", Support{}},
		{"2026 extension", `{"extensions":{"io.modelcontextprotocol/tasks":{}}}`, mcp.ProtocolVersion20260728,
			Support{Era: EraExtension2026, ToolCalls: true, Cancel: true}},
		{"2026 extension with settings", `{"extensions":{"io.modelcontextprotocol/tasks":{"revision":"x"}}}`, mcp.ProtocolVersion20260728,
			Support{Era: EraExtension2026, ToolCalls: true, Cancel: true}},
		{"2026 extension not an object", `{"extensions":{"io.modelcontextprotocol/tasks":true}}`, mcp.ProtocolVersion20260728, Support{}},
		{"2026 null extension", `{"extensions":{"io.modelcontextprotocol/tasks":null}}`, mcp.ProtocolVersion20260728, Support{}},
		{"2026 ignores legacy tasks capability", `{"tasks":{"requests":{"tools":{"call":{}}}}}`, mcp.ProtocolVersion20260728, Support{}},
		{"2025 ignores the extension map", `{"extensions":{"io.modelcontextprotocol/tasks":{}}}`, mcp.ProtocolVersion20251125, Support{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, DetectSupport(capsFromJSON(t, c.caps), c.version))
		})
	}
	assert.Equal(t, Support{}, DetectSupport(nil, mcp.ProtocolVersion20251125))
}

func TestParseToolSupport(t *testing.T) {
	assert.Equal(t, ToolSupportAbsent, ParseToolSupport(""))
	assert.Equal(t, ToolSupportForbidden, ParseToolSupport("forbidden"))
	assert.Equal(t, ToolSupportOptional, ParseToolSupport("optional"))
	assert.Equal(t, ToolSupportRequired, ParseToolSupport("required"))
	assert.Equal(t, ToolSupportUnknown, ParseToolSupport("Required"))
	assert.Equal(t, ToolSupportUnknown, ParseToolSupport("sometimes"))
	// The stored spellings of Spec 137 parse to themselves.
	assert.Equal(t, ToolSupportAbsent, ParseToolSupport("absent"))
	assert.Equal(t, ToolSupportUnknown, ParseToolSupport("unknown"))

	assert.Equal(t, ToolSupportAbsent, ToolSupportOf(nil))
	assert.Equal(t, ToolSupportAbsent, ToolSupportOf(&mcp.ToolExecution{}))
	assert.Equal(t, ToolSupportRequired, ToolSupportOf(&mcp.ToolExecution{TaskSupport: mcp.TaskSupportRequired}))
}

func TestDetectSupportTypedNilExtension(t *testing.T) {
	var settings map[string]any // typed nil: serialises as null
	caps := &mcp.ServerCapabilities{Extensions: map[string]any{ExtensionID: settings}}
	assert.Equal(t, Support{}, DetectSupport(caps, "2026-07-28"))
}

// Each era reads only its own declaration, also when both are present.
func TestDetectSupportBothDeclarations(t *testing.T) {
	caps := capsFromJSON(t, `{"tasks":{"list":{},"cancel":{},"requests":{"tools":{"call":{}}}},
		"extensions":{"io.modelcontextprotocol/tasks":{}}}`)
	assert.Equal(t, Support{Era: EraCore2025, ToolCalls: true, Cancel: true, List: true}, DetectSupport(caps, "2025-11-25"))
	assert.Equal(t, Support{Era: EraExtension2026, ToolCalls: true, Cancel: true}, DetectSupport(caps, "2026-07-28"))
	assert.Equal(t, Support{}, DetectSupport(caps, "2025-06-18"))
}
