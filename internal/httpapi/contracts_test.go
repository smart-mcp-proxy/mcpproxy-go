package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/management"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/preflight"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/updatecheck"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
)

// MockServerController implements ServerController for testing
type MockServerController struct {
	attentionItems []contracts.AttentionItem
}

// mockManagementService provides a test implementation of management service methods
type mockManagementService struct{ management.Service }

func (m *mockManagementService) ListServers(ctx context.Context) ([]*contracts.Server, *contracts.ServerStats, error) {
	return []*contracts.Server{
			{
				ID:             "test-server",
				Name:           "test-server",
				Protocol:       "stdio",
				Command:        "echo",
				Args:           []string{"hello"},
				Enabled:        true,
				Quarantined:    false,
				Connected:      true,
				Status:         "Ready",
				ToolCount:      5,
				ReconnectCount: 0,
				Authenticated:  false,
			},
		}, &contracts.ServerStats{
			TotalServers:       1,
			ConnectedServers:   1,
			QuarantinedServers: 0,
			TotalTools:         5,
		}, nil
}

func (m *mockManagementService) EnableServer(ctx context.Context, name string, enabled bool) error {
	return nil
}

func (m *mockManagementService) RestartServer(ctx context.Context, name string) error {
	return nil
}

// RestartAll/EnableAll/DisableAll: without an explicit override here the call
// falls through to the embedded nil management.Service and panics. chi's
// Recoverer turns that into a bare 500 so TestMutatingServerRoutes_AdminAllowed
// (which only asserts != 401 and the gate message's absence) never caught it —
// but on windows/amd64 the recovered hardware fault corrupts the Go heap under
// Go 1.26 (golang/go#81238), crashing an unrelated package's tests later in
// the same run. Same nil-tolerance fix as handleAddFromRegistry's cfg==nil
// guard: make the mock never panic in the first place.
func (m *mockManagementService) RestartAll(ctx context.Context) (*management.BulkOperationResult, error) {
	return &management.BulkOperationResult{Total: 1, Successful: 1, Errors: map[string]string{}}, nil
}

func (m *mockManagementService) EnableAll(ctx context.Context) (*management.BulkOperationResult, error) {
	return &management.BulkOperationResult{Total: 1, Successful: 1, Errors: map[string]string{}}, nil
}

func (m *mockManagementService) DisableAll(ctx context.Context) (*management.BulkOperationResult, error) {
	return &management.BulkOperationResult{Total: 1, Successful: 1, Errors: map[string]string{}}, nil
}

func (m *mockManagementService) GetServerTools(ctx context.Context, name string) ([]map[string]interface{}, error) {
	return []map[string]interface{}{
		{
			"name":        "echo_tool",
			"server_name": name,
			"description": "A simple echo tool for testing",
			"usage":       10,
		},
	}, nil
}

func (m *mockManagementService) TriggerOAuthLogin(ctx context.Context, name string) error {
	return nil
}

func (m *mockManagementService) OpenURLSignIn(_ context.Context, _, signInURL string, _ core.LoginOptions) (*core.OAuthStartResult, error) {
	return &core.OAuthStartResult{AuthURL: signInURL}, nil
}

func (m *mockManagementService) TriggerOAuthLoginQuick(ctx context.Context, name string, _ core.LoginOptions) (*core.OAuthStartResult, error) {
	return &core.OAuthStartResult{
		AuthURL:       "https://example.com/oauth/authorize?client_id=test",
		BrowserOpened: true,
		CorrelationID: "test-correlation-id",
	}, nil
}

func (m *mockManagementService) TriggerOAuthLogout(ctx context.Context, name string) (*contracts.TokenRevocation, error) {
	return &contracts.TokenRevocation{Status: contracts.TokenRevocationRevoked, Endpoint: "as.example.com"}, nil
}

func (m *MockServerController) IsRunning() bool          { return true }
func (m *MockServerController) GetListenAddress() string { return ":8080" }
func (m *MockServerController) GetManagementService() management.Service {
	return &mockManagementService{}
}
func (m *MockServerController) GetUpstreamStats() map[string]interface{} {
	return map[string]interface{}{
		"servers": map[string]interface{}{
			"test-server": map[string]interface{}{
				"connected":   true,
				"tool_count":  5,
				"quarantined": false,
			},
		},
	}
}
func (m *MockServerController) StartServer(_ context.Context) error { return nil }
func (m *MockServerController) StopServer() error                   { return nil }
func (m *MockServerController) GetStatus() interface{} {
	return map[string]interface{}{
		"phase":   "Ready",
		"message": "All systems operational",
	}
}
func (m *MockServerController) StatusChannel() <-chan interface{} {
	ch := make(chan interface{})
	close(ch)
	return ch
}
func (m *MockServerController) EventsChannel() <-chan internalRuntime.Event {
	ch := make(chan internalRuntime.Event)
	close(ch)
	return ch
}
func (m *MockServerController) SubscribeEvents() chan internalRuntime.Event {
	return make(chan internalRuntime.Event, 16)
}
func (m *MockServerController) UnsubscribeEvents(chan internalRuntime.Event) {}
func (m *MockServerController) Attention() []contracts.AttentionItem {
	return m.attentionItems
}

func (m *MockServerController) GetAllServers() ([]map[string]interface{}, error) {
	return []map[string]interface{}{
		{
			"id":              "test-server",
			"name":            "test-server",
			"protocol":        "stdio",
			"command":         "echo",
			"args":            []interface{}{"hello"},
			"enabled":         true,
			"quarantined":     false,
			"connected":       true,
			"status":          "Ready",
			"tool_count":      5,
			"reconnect_count": 0,
			"created":         "2025-09-19T12:00:00Z",
			"updated":         "2025-09-19T12:00:00Z",
		},
	}, nil
}

func (m *MockServerController) EnableServer(_ string, _ bool) error { return nil }
func (m *MockServerController) RestartServer(_ string) error        { return nil }
func (m *MockServerController) ForceReconnectAllServers(_ string) error {
	return nil
}
func (m *MockServerController) QuarantineServer(_ string, _ bool) error {
	return nil
}
func (m *MockServerController) GetQuarantinedServers() ([]map[string]interface{}, error) {
	return []map[string]interface{}{}, nil
}
func (m *MockServerController) UnquarantineServer(_ string) error { return nil }
func (m *MockServerController) GetDockerRecoveryStatus() *storage.DockerRecoveryState {
	return &storage.DockerRecoveryState{
		DockerAvailable: true,
		RecoveryMode:    false,
		FailureCount:    0,
		AttemptsSinceUp: 0,
		LastError:       "",
	}
}
func (m *MockServerController) IsDockerAvailable() bool { return true }
func (m *MockServerController) GetRecentSessions(_ storage.SessionFilter) ([]*contracts.MCPSession, int, error) {
	return []*contracts.MCPSession{}, 0, nil
}
func (m *MockServerController) GetSessionByID(_ string) (*contracts.MCPSession, error) {
	return nil, nil
}
func (m *MockServerController) GetToolCallsBySession(_ string, _ int, _ int, _ storage.ToolCallScope) ([]*contracts.ToolCallRecord, int, error) {
	return []*contracts.ToolCallRecord{}, 0, nil
}

func (m *MockServerController) GetServerTools(serverName string) ([]map[string]interface{}, error) {
	return []map[string]interface{}{
		{
			"name":        "echo_tool",
			"server_name": serverName,
			"description": "A simple echo tool for testing",
			"usage":       10,
		},
	}, nil
}

func (m *MockServerController) SearchToolsScoped(_ string, _ int, _ func(string) bool) ([]map[string]interface{}, error) {
	return []map[string]interface{}{}, nil
}

func (m *MockServerController) SearchTools(_ string, _ int) ([]map[string]interface{}, error) {
	return []map[string]interface{}{
		{
			"tool": map[string]interface{}{
				"name":        "echo_tool",
				"server_name": "test-server",
				"description": "A simple echo tool for testing",
				"usage":       10,
			},
			"score": 0.95,
		},
	}, nil
}

func (m *MockServerController) GetServerLogs(_ string, _ int) ([]contracts.LogEntry, error) {
	return []contracts.LogEntry{
		{
			Timestamp: time.Date(2025, 9, 19, 12, 0, 0, 0, time.UTC),
			Level:     "INFO",
			Message:   "Server started",
			Server:    "test-server",
		},
		{
			Timestamp: time.Date(2025, 9, 19, 12, 0, 1, 0, time.UTC),
			Level:     "INFO",
			Message:   "Tool registered: echo_tool",
			Server:    "test-server",
		},
	}, nil
}

func (m *MockServerController) ReloadConfiguration() error       { return nil }
func (m *MockServerController) GetConfigPath() string            { return "/test/config.json" }
func (m *MockServerController) GetLogDir() string                { return "/test/logs" }
func (m *MockServerController) TriggerOAuthLogin(_ string) error { return nil }

// Secrets management methods
func (m *MockServerController) GetSecretResolver() *secret.Resolver { return nil }
func (m *MockServerController) NotifySecretsChanged(_ context.Context, _, _ string) error {
	return nil
}

// mockControllerAPIKey is the admin key every request through a
// MockServerController-backed server must present: since SEC-02 the auth
// middleware refuses a request it cannot authenticate instead of forwarding it.
const mockControllerAPIKey = "mock-controller-admin-key"

func (m *MockServerController) GetCurrentConfig() *config.Config {
	return &config.Config{APIKey: mockControllerAPIKey}
}

// Tool call history methods
func (m *MockServerController) GetToolCalls(_ int, _ int, _ storage.ToolCallScope) ([]*contracts.ToolCallRecord, int, error) {
	return []*contracts.ToolCallRecord{}, 0, nil
}
func (m *MockServerController) GetToolCallByID(_ string) (*contracts.ToolCallRecord, error) {
	return nil, nil
}
func (m *MockServerController) GetServerToolCalls(_ string, _ int) ([]*contracts.ToolCallRecord, error) {
	return []*contracts.ToolCallRecord{}, nil
}
func (m *MockServerController) ReplayToolCall(_ context.Context, _ string, _ map[string]interface{}) (*contracts.ToolCallRecord, error) {
	return &contracts.ToolCallRecord{
		ID:         "replayed-call-123",
		ServerName: "test-server",
		ToolName:   "echo_tool",
		Arguments:  map[string]interface{}{},
	}, nil
}

// Activity logging methods
func (m *MockServerController) ListActivities(_ storage.ActivityFilter) ([]*storage.ActivityRecord, int, error) {
	return []*storage.ActivityRecord{}, 0, nil
}
func (m *MockServerController) GetActivity(_ string) (*storage.ActivityRecord, error) {
	return nil, nil
}
func (m *MockServerController) AggregateToolUsage(_ time.Time) (map[string]storage.ToolUsageStat, error) {
	return map[string]storage.ToolUsageStat{}, nil
}
func (m *MockServerController) UsageSnapshot() *internalRuntime.UsageAggregate { return nil }
func (m *MockServerController) StreamActivities(_ context.Context, _ storage.ActivityFilter) <-chan *storage.ActivityRecord {
	ch := make(chan *storage.ActivityRecord)
	close(ch)
	return ch
}

// Configuration management methods
func (m *MockServerController) ValidateConfig(_ *config.Config) ([]config.ValidationError, error) {
	return []config.ValidationError{}, nil
}
func (m *MockServerController) ApplyConfig(_ *config.Config, _ string) (*internalRuntime.ConfigApplyResult, error) {
	return &internalRuntime.ConfigApplyResult{
		Success:            true,
		AppliedImmediately: true,
		RequiresRestart:    false,
		ChangedFields:      []string{},
	}, nil
}
func (m *MockServerController) GetConfig() (*config.Config, error) {
	return &config.Config{
		Listen:            "127.0.0.1:8080",
		TopK:              5,
		ToolsLimit:        15,
		ToolResponseLimit: 1000,
	}, nil
}

func (m *MockServerController) DefaultInstructions() string {
	return "test built-in default: use retrieve_tools to discover tools"
}

// Readiness method
func (m *MockServerController) IsReady() bool { return true }

// Token statistics
func (m *MockServerController) GetTokenSavings() (*contracts.ServerTokenMetrics, error) {
	return &contracts.ServerTokenMetrics{}, nil
}

// Tool execution
func (m *MockServerController) CallTool(_ context.Context, _ string, _ map[string]interface{}) (interface{}, error) {
	return map[string]interface{}{"result": "success"}, nil
}

// Registry browsing
func (m *MockServerController) ListRegistries() ([]interface{}, error) {
	return []interface{}{}, nil
}
func (m *MockServerController) SearchRegistryServers(_, _, _ string, _ int) ([]interface{}, *contracts.RegistryCacheInfo, error) {
	return []interface{}{}, nil, nil
}
func (m *MockServerController) RefreshRegistryCache(_ string) (int, error) {
	return 0, nil
}
func (m *MockServerController) AddServerFromRegistryRef(_ context.Context, _, _, _ string, _ map[string]string, _ *bool) (*config.ServerConfig, *contracts.RegistryAddError, error) {
	return nil, nil, nil
}
func (m *MockServerController) AddRegistrySourceRef(_, _, _, _ string) (*config.RegistryEntry, *contracts.RegistryAddError, error) {
	return nil, nil, nil
}
func (m *MockServerController) RemoveRegistrySourceRef(_ string) (*config.RegistryEntry, *contracts.RegistryAddError, error) {
	return nil, nil, nil
}
func (m *MockServerController) EditRegistrySourceRef(_, _, _, _ string) (*config.RegistryEntry, *contracts.RegistryAddError, error) {
	return nil, nil, nil
}

// Version and updates
func (m *MockServerController) GetVersionInfo() *updatecheck.VersionInfo {
	return nil
}

func (m *MockServerController) RefreshVersionInfo() *updatecheck.VersionInfo {
	return nil
}

func (m *MockServerController) UpdatePolicy() updatecheck.Policy {
	return updatecheck.Policy{Enabled: true, Channel: updatecheck.PolicyChannelStable}
}

// Tool discovery
func (m *MockServerController) DiscoverServerTools(_ context.Context, _ string) error {
	return nil
}

// Server management
func (m *MockServerController) AddServer(_ context.Context, _ *config.ServerConfig) error {
	return nil
}
func (m *MockServerController) RemoveServer(_ context.Context, _ string) error {
	return nil
}
func (m *MockServerController) UpdateServer(_ context.Context, _ string, _ *config.ServerConfig) error {
	return nil
}

// Skills over MCP (Spec 125, PR-1)
func (m *MockServerController) SkillsStatus(_ string) internalRuntime.SkillsServerStatus {
	return internalRuntime.SkillsServerStatus{}
}
func (m *MockServerController) ListSkillRecords(_ string) ([]*storage.SkillApprovalRecord, error) {
	return nil, nil
}
func (m *MockServerController) SkillFileText(_, _, _ string, _ bool) ([]byte, storage.SkillFile, error) {
	return nil, storage.SkillFile{}, internalRuntime.ErrSkillNotFound
}
func (m *MockServerController) ListAvailableSkills(_ string) ([]*internalRuntime.AvailableSkill, error) {
	return nil, nil
}
func (m *MockServerController) EmitActivitySkillAccess(internalRuntime.SkillAccessActivity) {}
func (m *MockServerController) AvailableSkillFile(_, _, _ string) ([]byte, storage.SkillFile, *internalRuntime.AvailableSkill, error) {
	return nil, storage.SkillFile{}, nil, internalRuntime.ErrSkillNotFound
}
func (m *MockServerController) SkillAvailable(_ string, _ *storage.SkillApprovalRecord) bool {
	return false
}
func (m *MockServerController) RefreshServerSkills(_ context.Context, _ string) error { return nil }
func (m *MockServerController) ApproveSkillsReviewedAt(_ context.Context, _ string, _ []string, _ map[string]string, _ string, _ int64) (int, error) {
	return 0, nil
}
func (m *MockServerController) SetSkillsBlockedAt(_ context.Context, _ string, _ []string, _ bool, _ string, _ int64) (int, error) {
	return 0, nil
}

// Tool-level quarantine (Spec 032)
func (m *MockServerController) ListToolApprovals(_ string) ([]*storage.ToolApprovalRecord, error) {
	return nil, nil
}
func (m *MockServerController) ApproveTools(_ string, _ []string, _ string) error { return nil }
func (m *MockServerController) ApproveAllTools(_ string, _ string) (int, error)   { return 0, nil }
func (m *MockServerController) ApproveToolsReviewed(_ string, _ []string, _ map[string]string, _ string) (int, error) {
	return 0, nil
}
func (m *MockServerController) ApproveAllToolsReviewed(_ string, _ map[string]string, _ string) (int, error) {
	return 0, nil
}
func (m *MockServerController) BlockTools(_ string, _ []string, _ string) (int, error) {
	return 0, nil
}
func (m *MockServerController) BlockAllTools(_ string, _ string) (int, error) { return 0, nil }
func (m *MockServerController) GetToolApproval(_, _ string) (*storage.ToolApprovalRecord, error) {
	return nil, nil
}
func (m *MockServerController) GetToolApprovalStatus(_, _ string) (string, error) { return "", nil }
func (m *MockServerController) RunPreflight(_ context.Context, _ preflight.Params) (preflight.Outcome, error) {
	return preflight.Outcome{}, nil
}
func (m *MockServerController) RecordPreflight(_ internalRuntime.PreflightActivity) error { return nil }
func (m *MockServerController) GetOnboardingState() (*storage.OnboardingState, error) {
	return &storage.OnboardingState{}, nil
}
func (m *MockServerController) SaveOnboardingState(_ *storage.OnboardingState) error { return nil }
func (m *MockServerController) UpdateOnboardingState(fn func(*storage.OnboardingState) error) error {
	st := &storage.OnboardingState{}
	return fn(st)
}
func (m *MockServerController) GetActivationFirstMCPClient() (bool, []string) { return false, nil }
func (m *MockServerController) RecordUpdateFailure(_ string) (bool, error)    { return false, nil }

// Test contract compliance for API responses
func TestAPIContractCompliance(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	controller := &MockServerController{}
	server := NewServer(controller, logger, nil)

	tests := []struct {
		name         string
		method       string
		path         string
		expectedType string
		goldenFile   string
	}{
		{
			name:         "GET /api/v1/servers",
			method:       "GET",
			path:         "/api/v1/servers",
			expectedType: "GetServersResponse",
			goldenFile:   "get_servers.json",
		},
		{
			name:         "GET /api/v1/servers/test-server/tools",
			method:       "GET",
			path:         "/api/v1/servers/test-server/tools",
			expectedType: "GetServerToolsResponse",
			goldenFile:   "get_server_tools.json",
		},
		{
			name:         "GET /api/v1/index/search",
			method:       "GET",
			path:         "/api/v1/index/search?q=echo",
			expectedType: "SearchToolsResponse",
			goldenFile:   "search_tools.json",
		},
		{
			name:         "GET /api/v1/servers/test-server/logs",
			method:       "GET",
			path:         "/api/v1/servers/test-server/logs?tail=10",
			expectedType: "GetServerLogsResponse",
			goldenFile:   "get_server_logs.json",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create request
			req := httptest.NewRequest(tt.method, tt.path, http.NoBody)
			req.Header.Set("X-API-Key", mockControllerAPIKey)
			w := httptest.NewRecorder()

			// Execute request
			server.ServeHTTP(w, req)

			// Check status code
			assert.Equal(t, http.StatusOK, w.Code, "Expected 200 OK")

			// Parse response
			var response contracts.APIResponse
			err := json.Unmarshal(w.Body.Bytes(), &response)
			require.NoError(t, err, "Response should be valid JSON")

			// Verify it's a success response
			assert.True(t, response.Success, "Response should indicate success")
			assert.Empty(t, response.Error, "Success response should not have error")
			assert.NotNil(t, response.Data, "Success response should have data")

			// Validate specific response type structure
			validateResponseType(t, response.Data, tt.expectedType)

			// Update golden file if needed (useful for initial creation)
			if updateGolden() {
				updateGoldenFile(t, tt.goldenFile, w.Body.Bytes())
			} else {
				// Compare with golden file
				compareWithGoldenFile(t, tt.goldenFile, w.Body.Bytes())
			}
		})
	}
}

func validateResponseType(t *testing.T, data interface{}, expectedType string) {
	dataMap, ok := data.(map[string]interface{})
	require.True(t, ok, "Response data should be a map")

	switch expectedType {
	case "GetServersResponse":
		assert.Contains(t, dataMap, "servers", "GetServersResponse should have servers field")
		assert.Contains(t, dataMap, "stats", "GetServersResponse should have stats field")

		servers, ok := dataMap["servers"].([]interface{})
		assert.True(t, ok, "servers should be an array")
		if len(servers) > 0 {
			server := servers[0].(map[string]interface{})
			assert.Contains(t, server, "id", "Server should have id field")
			assert.Contains(t, server, "name", "Server should have name field")
			assert.Contains(t, server, "enabled", "Server should have enabled field")
		}

	case "GetServerToolsResponse":
		assert.Contains(t, dataMap, "server_name", "GetServerToolsResponse should have server_name field")
		assert.Contains(t, dataMap, "tools", "GetServerToolsResponse should have tools field")
		assert.Contains(t, dataMap, "count", "GetServerToolsResponse should have count field")

	case "SearchToolsResponse":
		assert.Contains(t, dataMap, "query", "SearchToolsResponse should have query field")
		assert.Contains(t, dataMap, "results", "SearchToolsResponse should have results field")
		assert.Contains(t, dataMap, "total", "SearchToolsResponse should have total field")
		assert.Contains(t, dataMap, "took", "SearchToolsResponse should have took field")

	case "GetServerLogsResponse":
		assert.Contains(t, dataMap, "server_name", "GetServerLogsResponse should have server_name field")
		assert.Contains(t, dataMap, "logs", "GetServerLogsResponse should have logs field")
		assert.Contains(t, dataMap, "count", "GetServerLogsResponse should have count field")
	}
}

func updateGolden() bool {
	return os.Getenv("UPDATE_GOLDEN") == "true"
}

func updateGoldenFile(t *testing.T, filename string, data []byte) {
	goldenDir := "testdata/golden"
	err := os.MkdirAll(goldenDir, 0755)
	require.NoError(t, err)

	goldenPath := filepath.Join(goldenDir, filename)

	// Format JSON for readability
	var jsonData interface{}
	err = json.Unmarshal(data, &jsonData)
	require.NoError(t, err)

	formattedData, err := json.MarshalIndent(jsonData, "", "  ")
	require.NoError(t, err)

	err = os.WriteFile(goldenPath, formattedData, 0644)
	require.NoError(t, err)

	t.Logf("Updated golden file: %s", goldenPath)
}

func compareWithGoldenFile(t *testing.T, filename string, actual []byte) {
	goldenPath := filepath.Join("testdata", "golden", filename)

	if _, err := os.Stat(goldenPath); os.IsNotExist(err) {
		t.Logf("Golden file %s does not exist. Run with UPDATE_GOLDEN=true to create it.", goldenPath)
		return
	}

	expected, err := os.ReadFile(goldenPath)
	require.NoError(t, err)

	// Parse both to compare structure, ignoring formatting differences
	var expectedJSON, actualJSON interface{}
	err = json.Unmarshal(expected, &expectedJSON)
	require.NoError(t, err)

	err = json.Unmarshal(actual, &actualJSON)
	require.NoError(t, err)

	assert.Equal(t, expectedJSON, actualJSON, "Response should match golden file %s", filename)
}

// Test that all endpoints return properly typed responses
func TestEndpointResponseTypes(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	controller := &MockServerController{}
	server := NewServer(controller, logger, nil)

	// Test server action endpoints (ServerActionResponse)
	actionTests := []struct {
		method string
		path   string
		action string
	}{
		{"POST", "/api/v1/servers/test-server/enable", "enable"},
		{"POST", "/api/v1/servers/test-server/disable", "disable"},
		{"POST", "/api/v1/servers/test-server/restart", "restart"},
		{"POST", "/api/v1/servers/test-server/logout", "logout"},
	}

	for _, tt := range actionTests {
		t.Run(tt.path, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, http.NoBody)
			req.Header.Set("X-API-Key", mockControllerAPIKey)
			w := httptest.NewRecorder()

			server.ServeHTTP(w, req)

			assert.Equal(t, http.StatusOK, w.Code)

			var response contracts.APIResponse
			err := json.Unmarshal(w.Body.Bytes(), &response)
			require.NoError(t, err)

			assert.True(t, response.Success)

			// Validate ServerActionResponse structure
			data, ok := response.Data.(map[string]interface{})
			require.True(t, ok)

			assert.Contains(t, data, "server")
			assert.Contains(t, data, "action")
			assert.Contains(t, data, "success")
			assert.Equal(t, tt.action, data["action"])
			if tt.action == "logout" {
				// Issue #2281: the additive revocation field.
				assert.Equal(t, map[string]interface{}{"status": "revoked", "endpoint": "as.example.com"}, data["revocation"])
			} else {
				assert.NotContains(t, data, "revocation")
			}
		})
	}

	// Test login endpoint (Spec 020: returns OAuthStartResponse instead of ServerActionResponse)
	t.Run("/api/v1/servers/test-server/login", func(t *testing.T) {
		req := httptest.NewRequest("POST", "/api/v1/servers/test-server/login", http.NoBody)
		req.Header.Set("X-API-Key", mockControllerAPIKey)
		w := httptest.NewRecorder()

		server.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var response contracts.APIResponse
		err := json.Unmarshal(w.Body.Bytes(), &response)
		require.NoError(t, err)

		assert.True(t, response.Success)

		// Validate OAuthStartResponse structure (Spec 020)
		data, ok := response.Data.(map[string]interface{})
		require.True(t, ok)

		assert.Contains(t, data, "server_name")
		assert.Contains(t, data, "success")
		assert.Contains(t, data, "correlation_id")
		assert.Contains(t, data, "browser_opened")
		assert.Contains(t, data, "message")
		assert.Equal(t, "test-server", data["server_name"])
		assert.Equal(t, true, data["success"])
		assert.Equal(t, true, data["browser_opened"])
	})
}

// Test /api/v1/info endpoint returns version information
func TestInfoEndpointReturnsVersion(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	controller := &MockServerController{}
	server := NewServer(controller, logger, nil)

	req := httptest.NewRequest("GET", "/api/v1/info", http.NoBody)
	req.Header.Set("X-API-Key", mockControllerAPIKey)
	w := httptest.NewRecorder()

	server.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code, "Expected 200 OK")

	var response contracts.APIResponse
	err := json.Unmarshal(w.Body.Bytes(), &response)
	require.NoError(t, err, "Response should be valid JSON")

	// Verify it's a success response
	assert.True(t, response.Success, "Response should indicate success")

	// Validate InfoResponse structure
	data, ok := response.Data.(map[string]interface{})
	require.True(t, ok, "Response data should be a map")

	// Check required fields
	assert.Contains(t, data, "version", "InfoResponse should have version field")
	assert.Contains(t, data, "listen_addr", "InfoResponse should have listen_addr field")
	assert.Contains(t, data, "web_ui_url", "InfoResponse should have web_ui_url field")
	assert.Contains(t, data, "endpoints", "InfoResponse should have endpoints field")

	// Version should be a non-empty string
	version, ok := data["version"].(string)
	assert.True(t, ok, "version should be a string")
	assert.NotEmpty(t, version, "version should not be empty")

	// Verify endpoints structure
	endpoints, ok := data["endpoints"].(map[string]interface{})
	assert.True(t, ok, "endpoints should be a map")
	assert.Contains(t, endpoints, "http", "endpoints should have http field")
	assert.Contains(t, endpoints, "socket", "endpoints should have socket field")
}

// Test /api/v1/info endpoint includes update info when available
func TestInfoEndpointIncludesUpdateInfo(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()

	// Create a mock controller with update info
	controller := &MockControllerWithUpdateInfo{}
	server := NewServer(controller, logger, nil)

	req := httptest.NewRequest("GET", "/api/v1/info", http.NoBody)
	req.Header.Set("X-API-Key", mockControllerAPIKey)
	w := httptest.NewRecorder()

	server.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code, "Expected 200 OK")

	var response contracts.APIResponse
	err := json.Unmarshal(w.Body.Bytes(), &response)
	require.NoError(t, err, "Response should be valid JSON")

	assert.True(t, response.Success, "Response should indicate success")

	data, ok := response.Data.(map[string]interface{})
	require.True(t, ok, "Response data should be a map")

	// Check that update field is present when version info is available
	assert.Contains(t, data, "update", "InfoResponse should have update field when version info is available")

	updateInfo, ok := data["update"].(map[string]interface{})
	assert.True(t, ok, "update should be a map")

	// Verify update info structure. Spec 079 FR-021 contract: the six
	// pre-existing update fields MUST survive the additive
	// install_channel/update_command extension.
	for _, key := range []string{
		"available", "latest_version", "release_url", "checked_at", "is_prerelease", "check_error",
	} {
		assert.Contains(t, updateInfo, key, "update info must retain existing field %q (FR-021)", key)
	}

	// The two additive Spec 079 US2 fields.
	assert.Equal(t, "homebrew", updateInfo["install_channel"], "update info should carry the detected install channel")
	assert.Equal(t, "brew upgrade mcpproxy", updateInfo["update_command"], "update info should carry the channel update command when an update is available")

	// The top-level version must match the checker's current version: they
	// are identical for packaged builds, and for go-install builds the
	// checker promotes the build-info module version while the ldflags
	// default would read "development" (Spec 079 US2).
	assert.Equal(t, "v1.0.0", data["version"], "top-level version should prefer the checker's current version")
}

// MockControllerWithUpdateInfo extends MockServerController with update info
type MockControllerWithUpdateInfo struct {
	MockServerController
}

func (m *MockControllerWithUpdateInfo) GetVersionInfo() *updatecheck.VersionInfo {
	checkedAt := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	return &updatecheck.VersionInfo{
		CurrentVersion:  "v1.0.0",
		LatestVersion:   "v1.1.0",
		UpdateAvailable: true,
		ReleaseURL:      "https://github.com/user/mcpproxy-go/releases/tag/v1.1.0",
		CheckedAt:       &checkedAt,
		IsPrerelease:    true,
		CheckError:      "transient: rate limited",
		InstallChannel:  updatecheck.ChannelHomebrew,
		UpdateCommand:   updatecheck.UpdateCommand(updatecheck.ChannelHomebrew),
	}
}

func (m *MockControllerWithUpdateInfo) RefreshVersionInfo() *updatecheck.VersionInfo {
	return m.GetVersionInfo()
}

// Benchmark API response marshaling
func BenchmarkAPIResponseMarshaling(b *testing.B) {
	logger := zaptest.NewLogger(b).Sugar()
	controller := &MockServerController{}
	server := NewServer(controller, logger, nil)

	req := httptest.NewRequest("GET", "/api/v1/servers", http.NoBody)
	req.Header.Set("X-API-Key", mockControllerAPIKey)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w := httptest.NewRecorder()
		server.ServeHTTP(w, req)
	}
}
