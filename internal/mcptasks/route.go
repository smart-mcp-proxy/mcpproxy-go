package mcptasks

import "github.com/mark3labs/mcp-go/mcp"

// RouteKind is how one tools/call is carried.
type RouteKind string

const (
	// RouteSync: an ordinary synchronous call, as today.
	RouteSync RouteKind = "sync"
	// RouteProxyTask: a proxy task whose work is the synchronous upstream
	// call, run in the background.
	RouteProxyTask RouteKind = "proxy_task"
	// RouteUpstreamTask: a proxy task backed by an upstream task.
	RouteUpstreamTask RouteKind = "upstream_task"
	// RouteAwaitUpstreamTask: no task for the client; mcpproxy runs an
	// upstream task and waits for it inside the request.
	RouteAwaitUpstreamTask RouteKind = "await_upstream_task"
	// RouteRefuse: the call is refused before anything is sent.
	RouteRefuse RouteKind = "refuse"
)

// CreatesTask reports whether the client gets a task handle.
func (k RouteKind) CreatesTask() bool {
	return k == RouteProxyTask || k == RouteUpstreamTask
}

// UsesUpstreamTask reports whether the upstream is called as a task.
func (k RouteKind) UsesUpstreamTask() bool {
	return k == RouteUpstreamTask || k == RouteAwaitUpstreamTask
}

// RefusalKind says how a refusal is returned.
type RefusalKind string

const (
	RefusalNone RefusalKind = ""
	// RefusalProtocol: a JSON-RPC error with Route.Code.
	RefusalProtocol RefusalKind = "protocol"
	// RefusalTool: a tool result with isError and Route.Message.
	RefusalTool RefusalKind = "tool"
)

// RouteInput is everything the route of one tools/call depends on.
type RouteInput struct {
	// Enabled: tasks are enabled in the configuration (the live flag, read at
	// the final decision point).
	Enabled bool
	// Eligible: the tool may run as a task at all (Spec 138 D6); false for
	// every built-in other than the call_tool_* wrappers.
	Eligible bool
	// TransportIneligible: the upstream's resolved transport cannot bound a
	// result before buffering it (legacy SSE, Spec 138 D6).
	TransportIneligible bool
	// Tool is the stored execution.taskSupport of the resolved target tool
	// (for a call_tool_* wrapper, the tool it calls).
	Tool ToolSupport
	// Upstream is the upstream's effective task support for this call: its
	// declaration on the connection snapshot used for the send, with ToolCalls
	// false when mcpproxy has no isolated authorization context for that
	// upstream (Spec 138 D8). The caller computes it.
	Upstream Support
	// ForwardingAvailable: this build carries upstream tasks (Spec 138 PR-3).
	ForwardingAvailable bool
	// TaskRequested: the client sent params.task on a task-capable session
	// (Spec 138 FR-002). A params.task on any other session is not a request.
	TaskRequested bool
}

// Route is the decision for one tools/call.
type Route struct {
	Kind    RouteKind
	Refusal RefusalKind
	// Code is the JSON-RPC error code of a protocol refusal.
	Code int
	// Message explains a refusal.
	Message string
}

const (
	msgForbidden            = "this tool does not support task-augmented execution"
	msgDisabled             = "task-augmented execution is disabled"
	msgNotEligible          = "this tool cannot run as a task"
	msgRequiredNoForwarding = "task-augmented calls to task-only tools are not supported yet"
	msgTransport            = "this server's transport cannot carry task-augmented calls"
	msgRequiredTransport    = "the upstream server declares this tool task-only (execution.taskSupport: required) " +
		"but its transport cannot carry task-augmented calls"
	msgRequiredWithoutTasks = "the upstream server declares this tool task-only (execution.taskSupport: required) " +
		"but did not declare task support for tools/call"
)

// Decide is the whole route rule of Spec 138 (plan D-A), as one pure function.
func Decide(in RouteInput) Route {
	// An explicit opt-in that cannot become a task is refused, never run as
	// a plain call: a 2025-11-25 client that asked for a task must get a
	// CreateTaskResult or an error (Spec 138 D15, FR-007).
	if !in.Enabled {
		if in.TaskRequested {
			return Route{Kind: RouteRefuse, Refusal: RefusalProtocol, Code: mcp.METHOD_NOT_FOUND, Message: msgDisabled}
		}
		return Route{Kind: RouteSync}
	}
	if !in.Eligible {
		if in.TaskRequested {
			return Route{Kind: RouteRefuse, Refusal: RefusalProtocol, Code: mcp.METHOD_NOT_FOUND, Message: msgNotEligible}
		}
		return Route{Kind: RouteSync}
	}
	if in.TransportIneligible {
		switch {
		case in.TaskRequested:
			return Route{Kind: RouteRefuse, Refusal: RefusalProtocol, Code: mcp.METHOD_NOT_FOUND, Message: msgTransport}
		case in.Tool == ToolSupportRequired && in.ForwardingAvailable:
			return Route{Kind: RouteRefuse, Refusal: RefusalTool, Message: msgRequiredTransport}
		default:
			return Route{Kind: RouteSync}
		}
	}
	switch in.Tool {
	case ToolSupportForbidden:
		if in.TaskRequested {
			return Route{Kind: RouteRefuse, Refusal: RefusalProtocol, Code: mcp.METHOD_NOT_FOUND, Message: msgForbidden}
		}
		return Route{Kind: RouteSync}
	case ToolSupportRequired:
		// Never a proxy-run task: a plain call is what the tool disallows.
		switch {
		case !in.ForwardingAvailable && in.TaskRequested:
			// Before upstream tasks are carried, an opt-in cannot be honoured.
			return Route{Kind: RouteRefuse, Refusal: RefusalProtocol, Code: mcp.METHOD_NOT_FOUND, Message: msgRequiredNoForwarding}
		case !in.ForwardingAvailable:
			return Route{Kind: RouteSync}
		case !in.Upstream.ToolCalls && in.TaskRequested:
			// A client that asked for a task gets a JSON-RPC error, never a
			// tool result (Spec 138 D7, FR-012).
			return Route{Kind: RouteRefuse, Refusal: RefusalProtocol, Code: mcp.METHOD_NOT_FOUND, Message: msgRequiredWithoutTasks}
		case !in.Upstream.ToolCalls:
			return Route{Kind: RouteRefuse, Refusal: RefusalTool, Message: msgRequiredWithoutTasks}
		case in.TaskRequested:
			return Route{Kind: RouteUpstreamTask}
		default:
			return Route{Kind: RouteAwaitUpstreamTask}
		}
	}
	if !in.TaskRequested {
		return Route{Kind: RouteSync}
	}
	if in.Tool == ToolSupportOptional && in.ForwardingAvailable && in.Upstream.ToolCalls {
		return Route{Kind: RouteUpstreamTask}
	}
	return Route{Kind: RouteProxyTask}
}
