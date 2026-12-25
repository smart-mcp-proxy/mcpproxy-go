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

// attempts=true selects one row per call attempt on the list and the export
// (the Web UI's Tool calls view and the CLI's --view calls).
func TestParseActivityFilters_Attempts(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/activity?attempts=true", nil)
	filter, err := parseActivityFilters(req)
	require.NoError(t, err)
	assert.True(t, filter.Attempts)

	req = httptest.NewRequest(http.MethodGet, "/api/v1/activity", nil)
	filter, err = parseActivityFilters(req)
	require.NoError(t, err)
	assert.False(t, filter.Attempts)

	req = httptest.NewRequest(http.MethodGet, "/api/v1/activity?attempts=false", nil)
	filter, err = parseActivityFilters(req)
	require.NoError(t, err)
	assert.False(t, filter.Attempts)
}

// A companion decision is not an attempt of its own: the summary counts its
// tool_call row and files the decision under "other", so "N blocked" counts
// refused attempts once and matches the rows the Tool calls view lists.
func TestActivitySummary_CompanionDecisionIsNotABlockedAttempt(t *testing.T) {
	now := time.Now().UTC()
	activities := []*storage.ActivityRecord{
		{ID: "refused", Type: storage.ActivityTypePolicyDecision, ServerName: "everything", ToolName: "echo",
			Status: storage.ActivityStatusBlocked, Timestamp: now.Add(-3 * time.Minute)},
		{ID: "call", Type: storage.ActivityTypeToolCall, ServerName: "everything", ToolName: "echo",
			Status: storage.ActivityStatusError, Timestamp: now.Add(-2 * time.Minute), RequestID: "r2"},
		{ID: "companion", Type: storage.ActivityTypePolicyDecision, ServerName: "everything", ToolName: "echo",
			Status: storage.ActivityStatusBlocked, Timestamp: now.Add(-2 * time.Minute), RequestID: "r2", Companion: true},
	}
	srv := NewServer(&summaryScopeController{activities: activities}, zap.NewNop().Sugar(), nil)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/activity/summary?period=24h", nil)
	req.Header.Set("X-API-Key", "test-key")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	var resp struct {
		Data contracts.ActivitySummaryResponse `json:"data"`
	}
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
	assert.Equal(t, 3, resp.Data.TotalCount)
	assert.Equal(t, 1, resp.Data.BlockedCount, "the companion is not a second blocked attempt")
	assert.Equal(t, 1, resp.Data.ErrorCount)
	assert.Equal(t, 1, resp.Data.OtherCount)
	assert.Equal(t, 2, resp.Data.CallCount, "two attempts: the refused one and the call that ran")
	require.Len(t, resp.Data.TopTools, 1)
	assert.Equal(t, 2, resp.Data.TopTools[0].Count, "the companion is not traffic of its own")
}

// The REST record says whether a blocking decision is a companion, so a door
// that filters client-side (the tenant activity door) applies the same rule.
func TestStorageToContractActivity_Companion(t *testing.T) {
	rec := &storage.ActivityRecord{Type: storage.ActivityTypePolicyDecision, Status: storage.ActivityStatusBlocked, Companion: true}
	assert.True(t, storageToContractActivity(rec).Companion)
	assert.True(t, storageToContractActivityForExport(rec, false).Companion, "the JSON export carries it too")
	rec.Companion = false
	assert.False(t, storageToContractActivity(rec).Companion)
}
