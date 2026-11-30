package mcptasks

import "github.com/mark3labs/mcp-go/mcp"

// Support is what an upstream declared about tasks on one connection.
type Support struct {
	Era Era
	// ToolCalls: tools/call may be task-augmented.
	ToolCalls bool
	// Cancel: tasks/cancel is served.
	Cancel bool
	// List: tasks/list is served (2025-11-25 only).
	List bool
}

// DetectSupport reads an upstream's task support from the capabilities and
// protocol version of its initialize (or server/discover) result. On
// 2025-11-25 it reads capabilities.tasks; on 2026-07-28 and later the
// extension entry, which must be an object and implies tool calls and
// cancellation. Other versions, which predate tasks, have none; each era
// ignores the other era's declaration.
func DetectSupport(caps *mcp.ServerCapabilities, protocolVersion string) Support {
	if caps == nil {
		return Support{}
	}
	switch {
	case mcp.IsModernProtocol(protocolVersion):
		// A typed nil map would serialise as null, not as an object.
		if settings, ok := caps.Extensions[ExtensionID].(map[string]any); ok && settings != nil {
			return Support{Era: EraExtension2026, ToolCalls: true, Cancel: true}
		}
		return Support{}
	case protocolVersion == mcp.ProtocolVersion20251125:
		tc := caps.Tasks
		if tc == nil {
			return Support{}
		}
		return Support{
			Era:       EraCore2025,
			ToolCalls: tc.Requests != nil && tc.Requests.Tools != nil && tc.Requests.Tools.Call != nil,
			Cancel:    tc.Cancel != nil,
			List:      tc.List != nil,
		}
	default:
		return Support{}
	}
}

// ToolSupport is a tool's execution.taskSupport as Spec 137 stores it.
type ToolSupport string

const (
	ToolSupportAbsent    ToolSupport = "absent"
	ToolSupportForbidden ToolSupport = "forbidden"
	ToolSupportOptional  ToolSupport = "optional"
	ToolSupportRequired  ToolSupport = "required"
	// ToolSupportUnknown is any value the protocol does not define.
	ToolSupportUnknown ToolSupport = "unknown"
)

// ParseToolSupport maps a declared or stored value: empty or "absent" is
// absent, the three protocol values are themselves, anything else is unknown.
func ParseToolSupport(s string) ToolSupport {
	switch ToolSupport(s) {
	case "", ToolSupportAbsent:
		return ToolSupportAbsent
	case ToolSupportForbidden, ToolSupportOptional, ToolSupportRequired:
		return ToolSupport(s)
	default:
		return ToolSupportUnknown
	}
}

// ToolSupportOf reads a tool listing's execution member.
func ToolSupportOf(exec *mcp.ToolExecution) ToolSupport {
	if exec == nil {
		return ToolSupportAbsent
	}
	return ParseToolSupport(string(exec.TaskSupport))
}
