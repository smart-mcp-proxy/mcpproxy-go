package runtime

import (
	"encoding/json"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/oauth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// ResourceReadActivity is one aggregated upstream resources/read (Spec 139
// FR-022), as the read handler saw it.
type ResourceReadActivity struct {
	ServerName   string
	URI          string // original upstream URI
	ProxiedURI   string // the address the client used
	SessionID    string
	RequestID    string
	Status       string // success | error | blocked
	ErrorMessage string
	Duration     ActivityDuration
	ContentBytes int64
	ContentCount int
	MimeTypes    []string
	Response     any // the result sent to the client, nil on failure
}

// resourceReadPayload is the event payload of one resource read.
func resourceReadPayload(a ResourceReadActivity, attr ActivityAttribution) map[string]any {
	payload := map[string]any{
		"server_name": a.ServerName,
		"uri":         a.URI,
		"proxied_uri": a.ProxiedURI,
		"session_id":  a.SessionID,
		"request_id":  a.RequestID,
		"status":      a.Status,
		// The upstream's error text can echo request material: scrub it like
		// every other upstream text that reaches a payload.
		"error_message": oauth.ScrubUpstreamText(a.ErrorMessage),
	}
	a.Duration.putPayload(payload)
	// Size facts exist only for a read that returned content; a failure
	// measured nothing, so they are absent rather than zero.
	if a.Response != nil {
		payload["content_bytes"] = a.ContentBytes
		payload["content_count"] = int64(a.ContentCount)
		// Decoded JSON values ([]any of strings), not []string: the SSE
		// masker walks only those, and MIME types are upstream text.
		mimes := make([]any, 0, len(a.MimeTypes))
		for _, m := range a.MimeTypes {
			mimes = append(mimes, m)
		}
		payload["mime_types"] = mimes
	}
	if a.Response != nil {
		payload["response"] = a.Response
	}
	if p := attr.payload(); p != nil {
		payload[attributionPayloadKey] = p
	}
	return payload
}

// EmitActivityResourceReadAttributed emits the activity event of one
// aggregated resource read, with the caller's attribution.
func (r *Runtime) EmitActivityResourceReadAttributed(a ResourceReadActivity, attr ActivityAttribution) {
	r.publishEvent(newEvent(EventTypeActivityResourceRead, resourceReadPayload(a, attr)))
}

// handleResourceRead persists one resource read as a resource_read row. Like
// handlePromptGet: the response is scanned by the sensitive-data detector
// before the storage cut, and the row carries the caller's attribution.
func (s *ActivityService) handleResourceRead(evt Event) {
	serverName := getStringPayload(evt.Payload, "server_name")
	sessionID := getStringPayload(evt.Payload, "session_id")

	var responseStr string
	if resp := evt.Payload["response"]; resp != nil {
		switch v := resp.(type) {
		case string:
			responseStr = v
		default:
			if b, err := json.Marshal(v); err == nil {
				responseStr = string(b)
			}
		}
	}

	meta := map[string]interface{}{
		"uri":         getStringPayload(evt.Payload, "uri"),
		"proxied_uri": getStringPayload(evt.Payload, "proxied_uri"),
	}
	if _, measured := evt.Payload["content_count"]; measured {
		meta["content_bytes"] = getInt64Payload(evt.Payload, "content_bytes")
		meta["content_count"] = getInt64Payload(evt.Payload, "content_count")
		meta["mime_types"] = stringSlicePayload(evt.Payload, "mime_types")
	}
	metadata := s.withClientInfo(meta, sessionID)

	detectionSource := responseStr
	responseStr, truncated := s.truncateForStorage(responseStr)

	record := &storage.ActivityRecord{
		Type:              storage.ActivityTypeResourceRead,
		Source:            storage.ActivitySourceMCP,
		ServerName:        serverName,
		Response:          responseStr,
		ResponseTruncated: truncated,
		Status:            getStringPayload(evt.Payload, "status"),
		ErrorMessage:      getStringPayload(evt.Payload, "error_message"),
		DurationMs:        getInt64Payload(evt.Payload, "duration_ms"),
		DurationUs:        getDurationUsPayload(evt.Payload),
		Timestamp:         evt.Timestamp,
		SessionID:         sessionID,
		WorkSessionID:     s.resolveWorkSession(sessionID),
		RequestID:         getStringPayload(evt.Payload, "request_id"),
		Metadata:          metadata,
	}
	applyAttribution(record, attributionFromPayload(evt.Payload))

	if err := s.storage.SaveActivity(record); err != nil {
		s.logger.Error("Failed to save resource read activity",
			zap.Error(err), zap.String("server_name", serverName))
		return
	}

	if s.detector != nil {
		s.workersWG.Add(1)
		go func() {
			defer s.workersWG.Done()
			s.runAsyncDetection(record, nil, detectionSource)
		}()
	}
}

// stringSlicePayload reads a []string payload value; a []any of strings (as a
// payload decoded from JSON carries) is accepted too.
func stringSlicePayload(payload map[string]any, key string) []string {
	switch v := payload[key].(type) {
	case []string:
		return append([]string(nil), v...)
	case []any:
		out := make([]string, 0, len(v))
		for _, e := range v {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
