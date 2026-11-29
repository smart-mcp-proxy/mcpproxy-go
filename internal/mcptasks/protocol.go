package mcptasks

import "github.com/mark3labs/mcp-go/mcp"

// Identifiers and wire names of both task protocol eras.
const (
	// ExtensionID names the 2026-07-28 Tasks extension, in
	// capabilities.extensions and in per-request client capabilities.
	ExtensionID = "io.modelcontextprotocol/tasks"
	// RelatedTaskMetaKey is the _meta key that ties a message to a task.
	RelatedTaskMetaKey = "io.modelcontextprotocol/related-task"
	// ClientCapabilitiesMetaKey is the 2026-07-28 _meta key carrying the
	// client's per-request capabilities.
	ClientCapabilitiesMetaKey = "io.modelcontextprotocol/clientCapabilities"

	MethodGet    = "tasks/get"
	MethodResult = "tasks/result" // 2025-11-25 only
	MethodList   = "tasks/list"   // 2025-11-25 only
	MethodCancel = "tasks/cancel"
	MethodUpdate = "tasks/update" // 2026-07-28 only; not in mcp-go

	// NotificationStatusLegacy is the 2025-11-25 status notification.
	NotificationStatusLegacy = "notifications/tasks/status"
	// NotificationTasks is the 2026-07-28 status notification.
	NotificationTasks = "notifications/tasks"

	// CodeMissingRequiredClientCapability is the 2026-07-28 error for a
	// request the server can serve only with a capability the client did not
	// declare.
	CodeMissingRequiredClientCapability = -32021

	// ResultTypeTask is the 2026-07-28 resultType of a CreateTaskResult.
	ResultTypeTask = "task"
	// ResultTypeComplete is the 2026-07-28 resultType of every standard result.
	ResultTypeComplete = "complete"
)

// Era is a task protocol revision.
type Era int

const (
	// EraNone means no task protocol.
	EraNone Era = iota
	// EraCore2025 is the core tasks utility of protocol 2025-11-25.
	EraCore2025
	// EraExtension2026 is the io.modelcontextprotocol/tasks extension of
	// protocol 2026-07-28.
	EraExtension2026
)

// EraOf returns the task protocol era of a negotiated protocol version,
// whatever the peer advertised: 2026-07-28 and later are the extension era,
// 2025-11-25 is the core era, anything else (a version without tasks) is
// EraNone. Response classification uses this era; DetectSupport says what the
// peer supports on it.
func EraOf(protocolVersion string) Era {
	switch {
	case mcp.IsModernProtocol(protocolVersion):
		return EraExtension2026
	case protocolVersion == mcp.ProtocolVersion20251125:
		return EraCore2025
	default:
		return EraNone
	}
}

// String returns the protocol revision of the era, or "none".
func (e Era) String() string {
	switch e {
	case EraCore2025:
		return "2025-11-25"
	case EraExtension2026:
		return "2026-07-28"
	default:
		return "none"
	}
}

// Methods returns the task methods a receiver of the era serves.
func (e Era) Methods() []string {
	switch e {
	case EraCore2025:
		return []string{MethodGet, MethodResult, MethodList, MethodCancel}
	case EraExtension2026:
		return []string{MethodGet, MethodUpdate, MethodCancel}
	default:
		return nil
	}
}

// Status is a task's execution state; the same five values in both eras.
type Status string

const (
	StatusWorking       Status = "working"
	StatusInputRequired Status = "input_required"
	StatusCompleted     Status = "completed"
	StatusFailed        Status = "failed"
	StatusCancelled     Status = "cancelled"
)

// Valid reports whether s is one of the five statuses.
func (s Status) Valid() bool {
	switch s {
	case StatusWorking, StatusInputRequired, StatusCompleted, StatusFailed, StatusCancelled:
		return true
	}
	return false
}

// IsTerminal reports whether s is completed, failed or cancelled.
func (s Status) IsTerminal() bool {
	return s == StatusCompleted || s == StatusFailed || s == StatusCancelled
}
