package httpapi

import (
	"testing"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// The server-edition /api/v1/user/activity door projects a user's rows with
// no request context, so it cannot tell which of the user's credentials sent
// a row's X-Request-Id. That label belongs to the credential that chose it,
// so the projector never shows it (the core door shows it to its owner).
func TestActivityProjector_OmitsTransportRequestID(t *testing.T) {
	s := &Server{}
	got := s.ActivityProjector()(&storage.ActivityRecord{
		ID:                 "r1",
		Type:               storage.ActivityTypeToolCall,
		RequestID:          "attempt-1",
		TransportRequestID: "private-label-of-another-token",
	})
	if got.TransportRequestID != "" {
		t.Fatalf("transport_request_id = %q, want it omitted", got.TransportRequestID)
	}
	if got.RequestID != "attempt-1" {
		t.Fatalf("request_id = %q, want the attempt id kept", got.RequestID)
	}
}
