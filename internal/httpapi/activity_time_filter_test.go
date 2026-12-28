package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

func activityTimeFilterServer() *Server {
	activities := []*storage.ActivityRecord{
		{
			ID:         "old",
			Type:       storage.ActivityTypeToolCall,
			ServerName: "github",
			ToolName:   "create_issue",
			Status:     "success",
			Timestamp:  time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			ID:         "new",
			Type:       storage.ActivityTypeToolCall,
			ServerName: "github",
			ToolName:   "create_issue",
			Status:     "success",
			Timestamp:  time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC),
		},
	}
	return NewServer(&mockActivityController{apiKey: "test-key", activities: activities}, zap.NewNop().Sugar(), nil)
}

func getActivity(t *testing.T, srv *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("X-API-Key", "test-key")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

// A malformed start_time used to be dropped, so the list came back as if no
// time window had been asked for. The caller then treated unfiltered rows as
// filtered.
func TestActivityList_InvalidStartTimeIsRejected(t *testing.T) {
	srv := activityTimeFilterServer()

	w := getActivity(t, srv, "/api/v1/activity?start_time=yesterday")
	require.Equal(t, http.StatusBadRequest, w.Code, "body: %s", w.Body.String())

	var resp contracts.APIResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
	assert.False(t, resp.Success)
	assert.Contains(t, resp.Error, "start_time")
}

func TestActivityList_InvalidEndTimeIsRejected(t *testing.T) {
	srv := activityTimeFilterServer()

	w := getActivity(t, srv, "/api/v1/activity?end_time=2024-06-01")
	require.Equal(t, http.StatusBadRequest, w.Code, "body: %s", w.Body.String())

	var resp contracts.APIResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
	assert.Contains(t, resp.Error, "end_time")
}

func TestActivityExport_InvalidStartTimeIsRejected(t *testing.T) {
	srv := activityTimeFilterServer()

	w := getActivity(t, srv, "/api/v1/activity/export?format=json&start_time=not-a-time")
	require.Equal(t, http.StatusBadRequest, w.Code, "body: %s", w.Body.String())
}

func TestActivityList_ValidStartTimeStillFilters(t *testing.T) {
	srv := activityTimeFilterServer()

	w := getActivity(t, srv, "/api/v1/activity?start_time=2024-03-01T00:00:00Z")
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())

	var resp struct {
		Success bool                           `json:"success"`
		Data    contracts.ActivityListResponse `json:"data"`
	}
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
	require.True(t, resp.Success)
	require.Len(t, resp.Data.Activities, 1)
	assert.Equal(t, "new", resp.Data.Activities[0].ID)
}
