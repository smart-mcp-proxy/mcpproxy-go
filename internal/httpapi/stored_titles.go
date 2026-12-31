package httpapi

import (
	"context"
	"encoding/json"
	"maps"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/security/scanner"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toollisting"
)

// Stored tool titles (Spec 137 FR-010a, FR-013b, FR-013d). A stored row is a
// past rendering of tool metadata, never an authority on a title: a scoped
// caller reads it without any. Administrators read history as written.

// activityWithoutTitles removes tool titles from a projected activity row.
// stored is the row it was projected from; it is not modified.
func activityWithoutTitles(stored *storage.ActivityRecord, record *contracts.ActivityRecord) {
	switch stored.Type {
	case storage.ActivityTypeInternalToolCall:
		record.Response = toollisting.StoredBuiltinBody(stored.ToolName, builtinOperation(stored.Arguments), record.Response)
	case storage.ActivityTypeToolQuarantineChange:
		record.Metadata = toollisting.MetadataWithoutTitles(record.Metadata)
	case storage.ActivityTypeSecurityScan:
		record.Metadata, record.ErrorMessage = scanner.ScanOutcomeForScopedReader(record.Metadata, record.ErrorMessage)
	}
}

func builtinOperation(arguments map[string]interface{}) string {
	op, _ := arguments["operation"].(string)
	return op
}

// withoutToolCallTitle removes the title from the annotation snapshot of a
// tool-call history record. The three tool-call routes and replay share it.
func withoutToolCallTitle(ctx context.Context, record *contracts.ToolCallRecord) {
	if record == nil || record.Annotations == nil || record.Annotations.Title == "" || !auth.IsScopedCaller(ctx) {
		return
	}
	a := *record.Annotations
	a.Title = ""
	record.Annotations = &a
}

// renderStoredTitlesForCaller is activityWithoutTitles for the live event that
// announces a row. payload is shared with other subscribers and not modified.
func renderStoredTitlesForCaller(ctx context.Context, eventType internalRuntime.EventType, payload map[string]interface{}) map[string]interface{} {
	if !auth.IsScopedCaller(ctx) {
		return payload
	}
	if eventType == internalRuntime.EventTypeSecurityScanSettled {
		text, _ := payload["error"].(string)
		out, projected := scanner.ScanOutcomeForScopedReader(payload, text)
		if projected != text {
			out = maps.Clone(out)
			out["error"] = projected
		}
		return out
	}
	var key string
	var value interface{}
	switch eventType {
	case internalRuntime.EventTypeActivityToolQuarantineChange:
		key = "metadata"
		text, _ := payload[key].(string)
		if text == "" {
			return payload
		}
		var metadata map[string]interface{}
		if json.Unmarshal([]byte(text), &metadata) == nil {
			if raw, err := json.Marshal(toollisting.MetadataWithoutTitles(metadata)); err == nil {
				value = string(raw)
			}
		}
	case internalRuntime.EventTypeActivityInternalToolCall:
		key = "response"
		response := payload[key]
		if response == nil {
			return payload
		}
		body, isText := response.(string)
		if !isText {
			raw, err := json.Marshal(response)
			if err == nil {
				body = string(raw)
			}
		}
		tool, _ := payload["internal_tool_name"].(string)
		arguments, _ := payload["arguments"].(map[string]interface{})
		projected := toollisting.StoredBuiltinBody(tool, builtinOperation(arguments), body)
		if projected == body && body != "" {
			return payload
		}
		value = projected
		if !isText {
			// Decoded again: the sensitive-data masker walks values, not raw
			// JSON.
			var decoded interface{}
			if json.Unmarshal([]byte(projected), &decoded) == nil {
				value = decoded
			}
		}
	default:
		return payload
	}
	out := make(map[string]interface{}, len(payload))
	for k, v := range payload {
		out[k] = v
	}
	if value == nil {
		delete(out, key)
	} else {
		out[key] = value
	}
	return out
}
