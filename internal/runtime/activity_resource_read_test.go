package runtime

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 139 FR-022: a resource read is stored as one resource_read row with
// the original and proxied URI, size facts and attribution.
func TestHandleResourceRead_PersistsActivityRecord(t *testing.T) {
	store, cleanup := setupTestStorage(t)
	defer cleanup()

	svc := NewActivityService(store, zap.NewNop())
	payload := resourceReadPayload(ResourceReadActivity{
		ServerName:   "docs",
		URI:          "file:///guide.md",
		ProxiedURI:   "mcpproxy://upstream/docs/file:///guide.md",
		SessionID:    "sess-r1",
		RequestID:    "req-r1",
		Status:       "success",
		Duration:     MeasuredDuration(7 * time.Millisecond),
		ContentBytes: 11,
		ContentCount: 1,
		MimeTypes:    []string{"text/markdown"},
		Response:     map[string]any{"contents": []any{map[string]any{"text": "hello world"}}},
	}, ActivityAttribution{Profile: "work"})
	_, decoded := payload["mime_types"].([]any)
	assert.True(t, decoded, "the event carries decoded JSON values the SSE masker walks: %T", payload["mime_types"])
	svc.handleEvent(Event{Type: EventTypeActivityResourceRead, Timestamp: time.Now().UTC(), Payload: payload})

	records, _, err := store.ListActivities(storage.DefaultActivityFilter())
	require.NoError(t, err)
	require.Len(t, records, 1)
	rec := records[0]
	assert.Equal(t, storage.ActivityTypeResourceRead, rec.Type)
	assert.Equal(t, "docs", rec.ServerName)
	assert.Equal(t, "", rec.ToolName)
	assert.Equal(t, "success", rec.Status)
	assert.Equal(t, "req-r1", rec.RequestID)
	assert.Equal(t, int64(7), rec.DurationMs)
	assert.Contains(t, rec.Response, "hello world")
	assert.Equal(t, "file:///guide.md", rec.Metadata["uri"])
	assert.Equal(t, "mcpproxy://upstream/docs/file:///guide.md", rec.Metadata["proxied_uri"])
	assert.EqualValues(t, 11, rec.Metadata["content_bytes"])
	assert.EqualValues(t, 1, rec.Metadata["content_count"])
	assert.Equal(t, []any{"text/markdown"}, rec.Metadata["mime_types"])
	assert.Equal(t, "work", rec.Profile)
}

// Spec 139 R6: a resource read is not a work-session attempt.
func TestAttemptRoleOf_ResourceReadNotCounted(t *testing.T) {
	role := storage.AttemptRoleOf(&storage.ActivityRecord{Type: storage.ActivityTypeResourceRead, Status: "error"})
	assert.Equal(t, storage.AttemptRole{}, role)
}

// Spec 139: a failed read measured nothing, so its row has no size facts.
func TestHandleResourceRead_FailureHasNoSizeFacts(t *testing.T) {
	store, cleanup := setupTestStorage(t)
	defer cleanup()
	svc := NewActivityService(store, zap.NewNop())
	payload := resourceReadPayload(ResourceReadActivity{ServerName: "docs", URI: "x:1", Status: "error", ErrorMessage: "boom"}, ActivityAttribution{})
	svc.handleEvent(Event{Type: EventTypeActivityResourceRead, Timestamp: time.Now().UTC(), Payload: payload})
	records, _, err := store.ListActivities(storage.DefaultActivityFilter())
	require.NoError(t, err)
	require.Len(t, records, 1)
	assert.NotContains(t, records[0].Metadata, "content_count")
	assert.NotContains(t, records[0].Metadata, "content_bytes")
}
