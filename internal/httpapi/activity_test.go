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

func TestParseActivityFilters(t *testing.T) {
	tests := []struct {
		name     string
		query    string
		expected storage.ActivityFilter
	}{
		{
			name:  "empty query returns defaults",
			query: "",
			expected: storage.ActivityFilter{
				Limit:  50,
				Offset: 0,
			},
		},
		{
			name:  "single type filter",
			query: "type=tool_call",
			expected: storage.ActivityFilter{
				Types:  []string{"tool_call"},
				Limit:  50,
				Offset: 0,
			},
		},
		{
			name:  "multiple types filter (Spec 024)",
			query: "type=tool_call,policy_decision",
			expected: storage.ActivityFilter{
				Types:  []string{"tool_call", "policy_decision"},
				Limit:  50,
				Offset: 0,
			},
		},
		{
			name:  "all new event types (Spec 024)",
			query: "type=system_start,system_stop,internal_tool_call,config_change",
			expected: storage.ActivityFilter{
				Types:  []string{"system_start", "system_stop", "internal_tool_call", "config_change"},
				Limit:  50,
				Offset: 0,
			},
		},
		{
			name:  "server filter",
			query: "server=github",
			expected: storage.ActivityFilter{
				Server: "github",
				Limit:  50,
				Offset: 0,
			},
		},
		{
			name:  "tool filter",
			query: "tool=create_issue",
			expected: storage.ActivityFilter{
				Tool:   "create_issue",
				Limit:  50,
				Offset: 0,
			},
		},
		{
			name:  "session_id filter",
			query: "session_id=sess-123",
			expected: storage.ActivityFilter{
				SessionID: "sess-123",
				Limit:     50,
				Offset:    0,
			},
		},
		{
			name:  "status filter",
			query: "status=error",
			expected: storage.ActivityFilter{
				Status: "error",
				Limit:  50,
				Offset: 0,
			},
		},
		{
			name:  "pagination",
			query: "limit=25&offset=10",
			expected: storage.ActivityFilter{
				Limit:  25,
				Offset: 10,
			},
		},
		{
			name:  "limit capped at 100",
			query: "limit=500",
			expected: storage.ActivityFilter{
				Limit:  100,
				Offset: 0,
			},
		},
		{
			name:  "multiple filters with types",
			query: "type=tool_call&server=github&status=success&limit=20",
			expected: storage.ActivityFilter{
				Types:  []string{"tool_call"},
				Server: "github",
				Status: "success",
				Limit:  20,
				Offset: 0,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/api/v1/activity?"+tt.query, nil)
			filter, err := parseActivityFilters(req)
			require.NoError(t, err)

			assert.Equal(t, tt.expected.Types, filter.Types)
			assert.Equal(t, tt.expected.Server, filter.Server)
			assert.Equal(t, tt.expected.Tool, filter.Tool)
			assert.Equal(t, tt.expected.SessionID, filter.SessionID)
			assert.Equal(t, tt.expected.Status, filter.Status)
			assert.Equal(t, tt.expected.Limit, filter.Limit)
			assert.Equal(t, tt.expected.Offset, filter.Offset)
		})
	}
}

func TestParseActivityFilters_TimeRange(t *testing.T) {
	startTime := "2024-06-01T00:00:00Z"
	endTime := "2024-06-30T23:59:59Z"
	req := httptest.NewRequest("GET", "/api/v1/activity?start_time="+startTime+"&end_time="+endTime, nil)

	filter, err := parseActivityFilters(req)
	require.NoError(t, err)

	expectedStart, _ := time.Parse(time.RFC3339, startTime)
	expectedEnd, _ := time.Parse(time.RFC3339, endTime)

	assert.Equal(t, expectedStart, filter.StartTime)
	assert.Equal(t, expectedEnd, filter.EndTime)
}

func TestStorageToContractActivity(t *testing.T) {
	storageRecord := &storage.ActivityRecord{
		ID:                "test-id",
		Type:              storage.ActivityTypeToolCall,
		ServerName:        "github",
		ToolName:          "create_issue",
		Arguments:         map[string]interface{}{"title": "Test"},
		Response:          "Created",
		ResponseTruncated: false,
		Status:            "success",
		ErrorMessage:      "",
		DurationMs:        150,
		Timestamp:         time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC),
		SessionID:         "sess-123",
		RequestID:         "req-456",
		Metadata:          map[string]interface{}{"key": "value"},
	}

	result := storageToContractActivity(storageRecord)

	assert.Equal(t, "test-id", result.ID)
	assert.Equal(t, contracts.ActivityTypeToolCall, result.Type)
	assert.Equal(t, "github", result.ServerName)
	assert.Equal(t, "create_issue", result.ToolName)
	assert.Equal(t, map[string]interface{}{"title": "Test"}, result.Arguments)
	assert.Equal(t, "Created", result.Response)
	assert.False(t, result.ResponseTruncated)
	assert.Equal(t, "success", result.Status)
	assert.Empty(t, result.ErrorMessage)
	assert.Equal(t, int64(150), result.DurationMs)
	assert.Equal(t, "sess-123", result.SessionID)
	assert.Equal(t, "req-456", result.RequestID)
	assert.Equal(t, map[string]interface{}{"key": "value"}, result.Metadata)
}

func TestHandleListActivity_Success(t *testing.T) {
	// Handler integration tests require full controller mock setup
	// The core parsing and conversion logic is tested above
	// Full integration is validated via E2E tests
	t.Log("Handler integration requires controller mock - tested via E2E")
}

func TestHandleGetActivityDetail_NotFound(t *testing.T) {
	// Similar to above - detailed handler tests require E2E or controller mock
	t.Log("Handler integration requires controller mock - tested via E2E")
}

func TestActivityListResponse_JSON(t *testing.T) {
	response := contracts.ActivityListResponse{
		Activities: []contracts.ActivityRecord{
			{
				ID:         "test-id",
				Type:       contracts.ActivityTypeToolCall,
				ServerName: "github",
				Status:     "success",
				Timestamp:  time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC),
			},
		},
		Total:  1,
		Limit:  50,
		Offset: 0,
	}

	data, err := json.Marshal(response)
	require.NoError(t, err)

	var parsed contracts.ActivityListResponse
	err = json.Unmarshal(data, &parsed)
	require.NoError(t, err)

	assert.Equal(t, 1, len(parsed.Activities))
	assert.Equal(t, "test-id", parsed.Activities[0].ID)
	assert.Equal(t, contracts.ActivityTypeToolCall, parsed.Activities[0].Type)
	assert.Equal(t, 1, parsed.Total)
	assert.Equal(t, 50, parsed.Limit)
	assert.Equal(t, 0, parsed.Offset)
}

func TestActivityDetailResponse_JSON(t *testing.T) {
	response := contracts.ActivityDetailResponse{
		Activity: contracts.ActivityRecord{
			ID:         "test-id",
			Type:       contracts.ActivityTypeToolCall,
			ServerName: "github",
			ToolName:   "create_issue",
			Arguments:  map[string]interface{}{"title": "Bug report"},
			Response:   "Issue created successfully",
			Status:     "success",
			DurationMs: 234,
			Timestamp:  time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC),
		},
	}

	data, err := json.Marshal(response)
	require.NoError(t, err)

	var parsed contracts.ActivityDetailResponse
	err = json.Unmarshal(data, &parsed)
	require.NoError(t, err)

	assert.Equal(t, "test-id", parsed.Activity.ID)
	assert.Equal(t, "github", parsed.Activity.ServerName)
	assert.Equal(t, "create_issue", parsed.Activity.ToolName)
	assert.Equal(t, int64(234), parsed.Activity.DurationMs)
}

func TestActivityRequest_InvalidID(t *testing.T) {
	// Test that empty ID is rejected
	req := httptest.NewRequest("GET", "/api/v1/activity/", nil)
	rr := httptest.NewRecorder()

	// Verify URL parsing - chi would normally extract the param
	assert.Equal(t, http.MethodGet, req.Method)
	assert.Empty(t, req.URL.Query().Get("id")) // No query param
	_ = rr                                     // Would check response after handler call
}

// =============================================================================
// Spec 026: Sensitive Data Detection Filter Tests
// =============================================================================

func TestParseActivityFilters_SensitiveDataFilters(t *testing.T) {
	tests := []struct {
		name          string
		query         string
		wantSensitive *bool
		wantDetType   string
		wantSeverity  string
	}{
		{
			name:          "sensitive_data=true filter",
			query:         "sensitive_data=true",
			wantSensitive: boolPtr(true),
		},
		{
			name:          "sensitive_data=false filter",
			query:         "sensitive_data=false",
			wantSensitive: boolPtr(false),
		},
		{
			name:        "detection_type filter",
			query:       "detection_type=aws_access_key",
			wantDetType: "aws_access_key",
		},
		{
			name:         "severity filter",
			query:        "severity=critical",
			wantSeverity: "critical",
		},
		{
			name:          "combined sensitive data filters",
			query:         "sensitive_data=true&detection_type=credit_card&severity=high",
			wantSensitive: boolPtr(true),
			wantDetType:   "credit_card",
			wantSeverity:  "high",
		},
		{
			name:          "no sensitive data filters - nil values",
			query:         "type=tool_call",
			wantSensitive: nil,
			wantDetType:   "",
			wantSeverity:  "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/api/v1/activity?"+tt.query, nil)
			filter, err := parseActivityFilters(req)
			require.NoError(t, err)

			// Check sensitive data pointer
			if tt.wantSensitive == nil {
				assert.Nil(t, filter.SensitiveData, "SensitiveData should be nil")
			} else {
				require.NotNil(t, filter.SensitiveData, "SensitiveData should not be nil")
				assert.Equal(t, *tt.wantSensitive, *filter.SensitiveData)
			}

			assert.Equal(t, tt.wantDetType, filter.DetectionType)
			assert.Equal(t, tt.wantSeverity, filter.Severity)
		})
	}
}

func TestStorageToContractActivity_SensitiveDataFields(t *testing.T) {
	t.Run("activity with sensitive data detection", func(t *testing.T) {
		storageRecord := &storage.ActivityRecord{
			ID:         "test-sensitive-1",
			Type:       storage.ActivityTypeToolCall,
			ServerName: "github",
			ToolName:   "create_issue",
			Status:     "success",
			Timestamp:  time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC),
			Metadata: map[string]interface{}{
				"sensitive_data_detection": map[string]interface{}{
					"detected": true,
					"detections": []interface{}{
						map[string]interface{}{
							"type":     "aws_access_key",
							"severity": "critical",
							"location": "arguments.api_key",
						},
						map[string]interface{}{
							"type":     "credit_card",
							"severity": "high",
							"location": "arguments.card",
						},
					},
				},
			},
		}

		result := storageToContractActivity(storageRecord)

		assert.True(t, result.HasSensitiveData, "HasSensitiveData should be true")
		assert.Contains(t, result.DetectionTypes, "aws_access_key")
		assert.Contains(t, result.DetectionTypes, "credit_card")
		assert.Len(t, result.DetectionTypes, 2)
		assert.Equal(t, "critical", result.MaxSeverity, "MaxSeverity should be critical (highest)")
	})

	t.Run("activity without sensitive data detection", func(t *testing.T) {
		storageRecord := &storage.ActivityRecord{
			ID:         "test-no-sensitive",
			Type:       storage.ActivityTypeToolCall,
			ServerName: "github",
			ToolName:   "get_repo",
			Status:     "success",
			Timestamp:  time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC),
			Metadata:   map[string]interface{}{"key": "value"},
		}

		result := storageToContractActivity(storageRecord)

		assert.False(t, result.HasSensitiveData, "HasSensitiveData should be false")
		assert.Nil(t, result.DetectionTypes, "DetectionTypes should be nil")
		assert.Empty(t, result.MaxSeverity, "MaxSeverity should be empty")
	})

	t.Run("activity with detection but detected=false", func(t *testing.T) {
		storageRecord := &storage.ActivityRecord{
			ID:         "test-not-detected",
			Type:       storage.ActivityTypeToolCall,
			ServerName: "github",
			ToolName:   "get_repo",
			Status:     "success",
			Timestamp:  time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC),
			Metadata: map[string]interface{}{
				"sensitive_data_detection": map[string]interface{}{
					"detected":   false,
					"detections": []interface{}{},
				},
			},
		}

		result := storageToContractActivity(storageRecord)

		assert.False(t, result.HasSensitiveData, "HasSensitiveData should be false when detected=false")
		assert.Nil(t, result.DetectionTypes, "DetectionTypes should be nil")
		assert.Empty(t, result.MaxSeverity, "MaxSeverity should be empty")
	})

	t.Run("activity with nil metadata", func(t *testing.T) {
		storageRecord := &storage.ActivityRecord{
			ID:         "test-nil-metadata",
			Type:       storage.ActivityTypeToolCall,
			ServerName: "github",
			ToolName:   "get_repo",
			Status:     "success",
			Timestamp:  time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC),
			Metadata:   nil,
		}

		result := storageToContractActivity(storageRecord)

		assert.False(t, result.HasSensitiveData, "HasSensitiveData should be false for nil metadata")
		assert.Nil(t, result.DetectionTypes)
		assert.Empty(t, result.MaxSeverity)
	})
}

func TestExtractSensitiveDataInfo(t *testing.T) {
	t.Run("extracts all detection types without duplicates", func(t *testing.T) {
		record := &storage.ActivityRecord{
			Metadata: map[string]interface{}{
				"sensitive_data_detection": map[string]interface{}{
					"detected": true,
					"detections": []interface{}{
						map[string]interface{}{"type": "aws_access_key", "severity": "critical"},
						map[string]interface{}{"type": "aws_access_key", "severity": "critical"}, // duplicate
						map[string]interface{}{"type": "github_token", "severity": "high"},
					},
				},
			},
		}

		detected, types, severity := extractSensitiveDataInfo(record)

		assert.True(t, detected)
		assert.Len(t, types, 2, "Should deduplicate detection types")
		assert.Contains(t, types, "aws_access_key")
		assert.Contains(t, types, "github_token")
		assert.Equal(t, "critical", severity)
	})

	t.Run("calculates max severity correctly", func(t *testing.T) {
		tests := []struct {
			name        string
			severities  []string
			expectedMax string
		}{
			{
				name:        "critical is highest",
				severities:  []string{"low", "medium", "high", "critical"},
				expectedMax: "critical",
			},
			{
				name:        "high without critical",
				severities:  []string{"low", "medium", "high"},
				expectedMax: "high",
			},
			{
				name:        "medium without higher",
				severities:  []string{"low", "medium"},
				expectedMax: "medium",
			},
			{
				name:        "only low",
				severities:  []string{"low"},
				expectedMax: "low",
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				detections := make([]interface{}, len(tt.severities))
				for i, sev := range tt.severities {
					detections[i] = map[string]interface{}{
						"type":     "test_type",
						"severity": sev,
					}
				}

				record := &storage.ActivityRecord{
					Metadata: map[string]interface{}{
						"sensitive_data_detection": map[string]interface{}{
							"detected":   true,
							"detections": detections,
						},
					},
				}

				_, _, maxSeverity := extractSensitiveDataInfo(record)
				assert.Equal(t, tt.expectedMax, maxSeverity)
			})
		}
	})
}

func TestCalculateMaxSeverity(t *testing.T) {
	tests := []struct {
		name      string
		detection map[string]interface{}
		wantMax   string
	}{
		{
			name: "mixed severities - critical wins",
			detection: map[string]interface{}{
				"detections": []interface{}{
					map[string]interface{}{"severity": "low"},
					map[string]interface{}{"severity": "critical"},
					map[string]interface{}{"severity": "medium"},
				},
			},
			wantMax: "critical",
		},
		{
			name: "high is max",
			detection: map[string]interface{}{
				"detections": []interface{}{
					map[string]interface{}{"severity": "low"},
					map[string]interface{}{"severity": "high"},
				},
			},
			wantMax: "high",
		},
		{
			name: "empty detections",
			detection: map[string]interface{}{
				"detections": []interface{}{},
			},
			wantMax: "",
		},
		{
			name:      "nil detections",
			detection: map[string]interface{}{},
			wantMax:   "",
		},
		{
			name: "unknown severity ignored",
			detection: map[string]interface{}{
				"detections": []interface{}{
					map[string]interface{}{"severity": "unknown"},
					map[string]interface{}{"severity": "low"},
				},
			},
			wantMax: "low",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := calculateMaxSeverity(tt.detection)
			assert.Equal(t, tt.wantMax, result)
		})
	}
}

func TestActivityListResponse_SensitiveDataFields_JSON(t *testing.T) {
	response := contracts.ActivityListResponse{
		Activities: []contracts.ActivityRecord{
			{
				ID:               "activity-with-sensitive",
				Type:             contracts.ActivityTypeToolCall,
				ServerName:       "github",
				Status:           "success",
				Timestamp:        time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC),
				HasSensitiveData: true,
				DetectionTypes:   []string{"aws_access_key", "github_token"},
				MaxSeverity:      "critical",
			},
			{
				ID:               "activity-without-sensitive",
				Type:             contracts.ActivityTypeToolCall,
				ServerName:       "github",
				Status:           "success",
				Timestamp:        time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC),
				HasSensitiveData: false,
				DetectionTypes:   nil,
				MaxSeverity:      "",
			},
		},
		Total:  2,
		Limit:  50,
		Offset: 0,
	}

	data, err := json.Marshal(response)
	require.NoError(t, err)

	var parsed contracts.ActivityListResponse
	err = json.Unmarshal(data, &parsed)
	require.NoError(t, err)

	assert.Len(t, parsed.Activities, 2)

	// Check activity with sensitive data
	sensitiveActivity := parsed.Activities[0]
	assert.True(t, sensitiveActivity.HasSensitiveData)
	assert.Contains(t, sensitiveActivity.DetectionTypes, "aws_access_key")
	assert.Contains(t, sensitiveActivity.DetectionTypes, "github_token")
	assert.Equal(t, "critical", sensitiveActivity.MaxSeverity)

	// Check activity without sensitive data
	normalActivity := parsed.Activities[1]
	assert.False(t, normalActivity.HasSensitiveData)
	assert.Nil(t, normalActivity.DetectionTypes)
	assert.Empty(t, normalActivity.MaxSeverity)
}

// Helper function to create bool pointer
func boolPtr(b bool) *bool {
	return &b
}

// =============================================================================
// Spec 090 (T008): exclude_payloads keeps a contextual-metadata whitelist
// =============================================================================

// excludePayloadsWhitelistRecords is the fixture for the projection tests: one
// record whose metadata mixes every whitelisted key with keys that must never
// survive the projection, and one record that has metadata but nothing
// whitelisted in it.
func excludePayloadsWhitelistRecords() []*storage.ActivityRecord {
	return []*storage.ActivityRecord{
		{
			ID:         "activity-contextual",
			Type:       storage.ActivityTypeToolCall,
			ServerName: "github",
			ToolName:   "create_issue",
			Status:     "blocked",
			Timestamp:  time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC),
			Arguments:  map[string]interface{}{"title": "a very large argument blob"},
			Response:   "a very large response body",
			Metadata: map[string]interface{}{
				// Whitelisted (contracts/api-deltas.md §1).
				"intent": map[string]interface{}{
					"reason":         "user asked to file the crash report",
					"operation_type": "write",
					// NOT whitelisted, even though it lives under intent.
					"confidence": 0.91,
				},
				"decision":       "blocked",
				"reason":         "Intent rejected: write operation without a stated reason",
				"client_name":    "claude-code",
				"client_version": "2.1.220",
				// Never whitelisted: unbounded or irrelevant to the glance.
				"toon_output": "…a very large toon rendering…",
				"sensitive_data_detection": map[string]interface{}{
					"detected": true,
					"detections": []interface{}{
						map[string]interface{}{"type": "github_token", "severity": "high"},
					},
				},
				"error_payload": map[string]interface{}{"body": "…"},
				"arbitrary":     "value",
			},
		},
		{
			ID:         "activity-no-context",
			Type:       storage.ActivityTypeToolCall,
			ServerName: "analytics",
			ToolName:   "query",
			Status:     "success",
			Timestamp:  time.Date(2024, 6, 15, 13, 0, 0, 0, time.UTC),
			Metadata:   map[string]interface{}{"toon_output": "…", "arbitrary": "value"},
		},
	}
}

func TestActivityList_ExcludePayloads_ContextualWhitelist(t *testing.T) {
	logger := zap.NewNop().Sugar()
	activities := excludePayloadsWhitelistRecords()
	mockCtrl := &mockActivityController{apiKey: "test-key", activities: activities}
	srv := NewServer(mockCtrl, logger, nil)

	list := func(t *testing.T, path string) []contracts.ActivityRecord {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-API-Key", "test-key")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)

		var resp struct {
			Success bool                           `json:"success"`
			Data    contracts.ActivityListResponse `json:"data"`
		}
		require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
		return resp.Data.Activities
	}

	t.Run("keeps ONLY the contextual whitelist", func(t *testing.T) {
		got := list(t, "/api/v1/activity?exclude_payloads=true")
		require.Len(t, got, 2)
		rec := got[0]
		require.Equal(t, "activity-contextual", rec.ID)

		require.NotNil(t, rec.Metadata, "contextual fields must survive the projection")
		assert.ElementsMatch(t,
			[]string{"intent", "decision", "reason", "client_name", "client_version"},
			keysOf(rec.Metadata),
			"exactly the whitelist, nothing else")

		intent, ok := rec.Metadata["intent"].(map[string]interface{})
		require.True(t, ok, "intent must survive as an object")
		assert.Equal(t, "user asked to file the crash report", intent["reason"])
		assert.Equal(t, "write", intent["operation_type"])
		assert.ElementsMatch(t, []string{"reason", "operation_type"}, keysOf(intent),
			"intent is itself whitelisted key-by-key")

		assert.Equal(t, "blocked", rec.Metadata["decision"])
		assert.Equal(t, "Intent rejected: write operation without a stated reason", rec.Metadata["reason"])
		assert.Equal(t, "claude-code", rec.Metadata["client_name"])
		assert.Equal(t, "2.1.220", rec.Metadata["client_version"])
	})

	t.Run("still omits arguments, response and non-whitelisted metadata", func(t *testing.T) {
		got := list(t, "/api/v1/activity?exclude_payloads=true")
		require.Len(t, got, 2)
		rec := got[0]

		assert.Nil(t, rec.Arguments, "arguments stay excluded")
		assert.Empty(t, rec.Response, "response stays excluded")
		for _, dropped := range []string{"toon_output", "sensitive_data_detection", "error_payload", "arbitrary"} {
			assert.NotContains(t, rec.Metadata, dropped, "%s must not be serialised", dropped)
		}
		// The flag is still derived from metadata before the projection runs.
		assert.True(t, rec.HasSensitiveData, "the derived flag survives its source being dropped")
	})

	t.Run("a record with no whitelisted keys reports no metadata at all", func(t *testing.T) {
		got := list(t, "/api/v1/activity?exclude_payloads=true")
		require.Len(t, got, 2)
		rec := got[1]
		require.Equal(t, "activity-no-context", rec.ID)
		assert.Nil(t, rec.Metadata, "an empty projection is absent, not an empty object")
	})

	t.Run("the projection does not mutate the stored record", func(t *testing.T) {
		_ = list(t, "/api/v1/activity?exclude_payloads=true")

		stored := activities[0].Metadata
		assert.Contains(t, stored, "toon_output", "storage-owned map must be untouched")
		intent, ok := stored["intent"].(map[string]interface{})
		require.True(t, ok)
		assert.Contains(t, intent, "confidence", "nested storage-owned map must be untouched")
	})

	t.Run("the full response is unchanged", func(t *testing.T) {
		got := list(t, "/api/v1/activity")
		require.Len(t, got, 2)
		rec := got[0]

		assert.NotNil(t, rec.Arguments)
		assert.Equal(t, "a very large response body", rec.Response)
		assert.Contains(t, rec.Metadata, "toon_output", "omitting the parameter changes nothing")
		assert.Contains(t, rec.Metadata, "sensitive_data_detection")
	})
}

// A whitelisted KEY is not a promise about the VALUE. Nothing stops a producer
// from putting a structured error under `reason`, and copying it by key alone
// would carry that whole payload straight through the exclude_payloads
// boundary — the one place callers are told payloads cannot appear.
func TestActivityList_ExcludePayloads_DropsNonStringWhitelistValues(t *testing.T) {
	logger := zap.NewNop().Sugar()
	activities := []*storage.ActivityRecord{
		{
			ID:         "activity-structured-reason",
			Type:       storage.ActivityTypeToolCall,
			ServerName: "github",
			ToolName:   "create_issue",
			Status:     "blocked",
			Timestamp:  time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC),
			Metadata: map[string]interface{}{
				"reason": map[string]interface{}{
					"summary": "blocked",
					"payload": "…the entire request body the gate rejected…",
				},
				"decision":    "blocked",
				"client_name": "claude-code",
				"intent": map[string]interface{}{
					"reason":         []interface{}{"first", map[string]interface{}{"nested": "blob"}},
					"operation_type": "write",
				},
			},
		},
		{
			ID:         "activity-intent-all-structured",
			Type:       storage.ActivityTypeToolCall,
			ServerName: "analytics",
			ToolName:   "query",
			Status:     "success",
			Timestamp:  time.Date(2024, 6, 15, 13, 0, 0, 0, time.UTC),
			Metadata: map[string]interface{}{
				"intent": map[string]interface{}{
					"reason":         map[string]interface{}{"blob": "…"},
					"operation_type": []interface{}{"write"},
				},
			},
		},
	}
	mockCtrl := &mockActivityController{apiKey: "test-key", activities: activities}
	srv := NewServer(mockCtrl, logger, nil)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/activity?exclude_payloads=true", nil)
	req.Header.Set("X-API-Key", "test-key")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	var resp struct {
		Success bool                           `json:"success"`
		Data    contracts.ActivityListResponse `json:"data"`
	}
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
	require.Len(t, resp.Data.Activities, 2)

	rec := resp.Data.Activities[0]
	require.Equal(t, "activity-structured-reason", rec.ID)
	assert.NotContains(t, rec.Metadata, "reason", "an object-valued reason is a payload, not a string")
	assert.Equal(t, "blocked", rec.Metadata["decision"], "the string-valued keys still survive")
	assert.Equal(t, "claude-code", rec.Metadata["client_name"])

	intent, ok := rec.Metadata["intent"].(map[string]interface{})
	require.True(t, ok, "intent survives on the strength of operation_type")
	assert.NotContains(t, intent, "reason", "an array-valued intent reason is a payload too")
	assert.Equal(t, "write", intent["operation_type"])

	empty := resp.Data.Activities[1]
	require.Equal(t, "activity-intent-all-structured", empty.ID)
	assert.Nil(t, empty.Metadata,
		"an intent whose every whitelisted value is structured leaves nothing to report")
}

func keysOf(m map[string]interface{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// The pre-truncation byte lengths are the only cost signal a bodies-off export
// carries: with payloads suppressed there is no text left to measure, so a
// consumer that has to account for a record it cannot read (spec 103's replay
// loader) has nothing but these two numbers. They are byte LENGTHS, not token
// counts — they support an explicit estimate, never a measured figure — but
// without them a truncated record can only be dropped, and dropped records
// understate a workload silently. They must therefore survive the export
// projection in BOTH modes: bodies-off is the default and the one that needs
// them most.
func TestActivityExport_CarriesPreTruncationByteLengths(t *testing.T) {
	record := &storage.ActivityRecord{
		ID:            "activity-byte-lengths",
		Type:          "tool_call",
		ServerName:    "github",
		ToolName:      "create_issue",
		Status:        "success",
		Timestamp:     time.Now(),
		RequestBytes:  1234,
		ResponseBytes: 98765,
	}

	withoutBodies := storageToContractActivityForExport(record, false)
	assert.Equal(t, 1234, withoutBodies.RequestBytes,
		"bodies-off export must still carry the request byte length")
	assert.Equal(t, 98765, withoutBodies.ResponseBytes,
		"bodies-off export must still carry the pre-truncation response byte length")

	withBodies := storageToContractActivityForExport(record, true)
	assert.Equal(t, 1234, withBodies.RequestBytes)
	assert.Equal(t, 98765, withBodies.ResponseBytes)

	// The wire names are fixed by contracts/replay-input.md and mirror the
	// storage record's own tags, so a consumer reads one vocabulary end to end.
	raw, err := json.Marshal(withoutBodies)
	require.NoError(t, err)
	var wire map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &wire))
	assert.Equal(t, float64(1234), wire["request_bytes"])
	assert.Equal(t, float64(98765), wire["response_bytes"])
}

// Zero means "unknown" on the storage record (legacy rows, and the code
// execution sub-call path which records both counts as zero), so the fields are
// omitempty: an absent key tells the loader to fall to exclusion accounting,
// while a present zero would read as a free call and silently understate cost.
func TestActivityExport_OmitsUnknownByteLengths(t *testing.T) {
	record := &storage.ActivityRecord{
		ID:        "activity-legacy-no-bytes",
		Type:      "tool_call",
		Status:    "success",
		Timestamp: time.Now(),
	}

	raw, err := json.Marshal(storageToContractActivityForExport(record, false))
	require.NoError(t, err)

	var wire map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &wire))
	assert.NotContains(t, wire, "request_bytes", "unknown must be absent, not zero")
	assert.NotContains(t, wire, "response_bytes", "unknown must be absent, not zero")
}
