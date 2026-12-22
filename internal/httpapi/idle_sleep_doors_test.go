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

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
)

func idlePtr(d time.Duration) *config.IdleSleepDuration {
	v := config.IdleSleepDuration(d)
	return &v
}

// REST PATCH is tri-state (Spec 144 FR-037): absent keeps, null clears, a
// value sets. A PATCH carrying only idle_sleep_timeout must count as an update
// even when it clears.
func TestHandlePatchServer_IdleSleepTimeoutTriState(t *testing.T) {
	logger := zap.NewNop().Sugar()

	t.Run("value sets", func(t *testing.T) {
		ctrl := &mockPatchServerController{
			apiKey:         "test-key",
			existingServer: &config.ServerConfig{Name: "s", Enabled: true},
		}
		srv := NewServer(ctrl, logger, nil)
		w := serveJSON(t, srv, http.MethodPatch, "/api/v1/servers/s", map[string]any{"idle_sleep_timeout": "5m"})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		require.NotNil(t, ctrl.capturedUpdates)
		require.NotNil(t, ctrl.capturedUpdates.IdleSleepTimeout)
		assert.Equal(t, 5*time.Minute, ctrl.capturedUpdates.IdleSleepTimeout.Duration())
	})

	t.Run("numeric 0 is explicit off", func(t *testing.T) {
		ctrl := &mockPatchServerController{
			apiKey:         "test-key",
			existingServer: &config.ServerConfig{Name: "s", Enabled: true, IdleSleepTimeout: idlePtr(2 * time.Minute)},
		}
		srv := NewServer(ctrl, logger, nil)
		w := serveJSON(t, srv, http.MethodPatch, "/api/v1/servers/s", map[string]any{"idle_sleep_timeout": 0})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		require.NotNil(t, ctrl.capturedUpdates)
		require.NotNil(t, ctrl.capturedUpdates.IdleSleepTimeout, "0 is a value, not a clear")
		assert.False(t, ctrl.capturedUpdates.IdleSleepRemoved())
		assert.Equal(t, time.Duration(0), ctrl.capturedUpdates.IdleSleepTimeout.Duration())
	})

	t.Run("null clears and is not 'No fields to update'", func(t *testing.T) {
		ctrl := &mockPatchServerController{
			apiKey:         "test-key",
			existingServer: &config.ServerConfig{Name: "s", Enabled: true, IdleSleepTimeout: idlePtr(15 * time.Minute)},
		}
		srv := NewServer(ctrl, logger, nil)
		w := serveJSON(t, srv, http.MethodPatch, "/api/v1/servers/s", map[string]any{"idle_sleep_timeout": nil})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		assert.NotContains(t, w.Body.String(), "No fields to update")
		require.NotNil(t, ctrl.capturedUpdates)
		assert.True(t, ctrl.capturedUpdates.IdleSleepRemoved(), "null must carry the clear bit")
		assert.Nil(t, ctrl.capturedUpdates.IdleSleepTimeout)
	})

	t.Run("absent keeps", func(t *testing.T) {
		ctrl := &mockPatchServerController{
			apiKey:         "test-key",
			existingServer: &config.ServerConfig{Name: "s", Enabled: true, IdleSleepTimeout: idlePtr(15 * time.Minute)},
		}
		srv := NewServer(ctrl, logger, nil)
		w := serveJSON(t, srv, http.MethodPatch, "/api/v1/servers/s", map[string]any{"args": []string{"x"}})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		require.NotNil(t, ctrl.capturedUpdates)
		assert.False(t, ctrl.capturedUpdates.IdleSleepRemoved())
		require.NotNil(t, ctrl.capturedUpdates.IdleSleepTimeout)
		assert.Equal(t, 15*time.Minute, ctrl.capturedUpdates.IdleSleepTimeout.Duration())
	})
}

// The numeric-0 spelling belongs to idle_sleep_timeout alone: every other
// duration field in the same request keeps strict string decoding.
func TestHandlePatchServer_OtherDurationRejectsNumericZero(t *testing.T) {
	ctrl := &mockPatchServerController{
		apiKey:         "test-key",
		existingServer: &config.ServerConfig{Name: "s", Enabled: true},
	}
	srv := NewServer(ctrl, zap.NewNop().Sugar(), nil)
	w := serveJSON(t, srv, http.MethodPatch, "/api/v1/servers/s", map[string]any{"queue_timeout": 0})
	require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), "Invalid request body")
	assert.Nil(t, ctrl.capturedUpdates, "a rejected body reaches no controller")
}

// REST POST never invents the key (Spec 144 FR-034): absent and null both
// create a server with no idle-sleep override, a value is carried through.
func TestHandleAddServer_IdleSleepTimeout(t *testing.T) {
	logger := zap.NewNop().Sugar()
	cases := []struct {
		name string
		body map[string]any
		want *config.IdleSleepDuration
	}{
		{"absent", map[string]any{"name": "s", "command": "uvx"}, nil},
		{"null", map[string]any{"name": "s", "command": "uvx", "idle_sleep_timeout": nil}, nil},
		{"value", map[string]any{"name": "s", "command": "uvx", "idle_sleep_timeout": "15m"}, idlePtr(15 * time.Minute)},
		{"explicit zero", map[string]any{"name": "s", "command": "uvx", "idle_sleep_timeout": "0s"}, idlePtr(0)},
		{"numeric zero", map[string]any{"name": "s", "command": "uvx", "idle_sleep_timeout": 0}, idlePtr(0)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := &mockAddServerController{apiKey: "test-key"}
			srv := NewServer(ctrl, logger, nil)
			w := serveJSON(t, srv, http.MethodPost, "/api/v1/servers", tc.body)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			require.NotNil(t, ctrl.captured)
			if tc.want == nil {
				assert.Nil(t, ctrl.captured.IdleSleepTimeout)
				return
			}
			require.NotNil(t, ctrl.captured.IdleSleepTimeout)
			assert.Equal(t, tc.want.Duration(), ctrl.captured.IdleSleepTimeout.Duration())
		})
	}
}

// idleSleepServersController serves one GET /api/v1/servers with a config that
// carries both a global and a per-server idle-sleep value.
type idleSleepServersController struct {
	baseController
	apiKey string
	cfg    *config.Config
	rows   []map[string]interface{}
	states map[string]contracts.IdleSleepState
}

func (m *idleSleepServersController) GetCurrentConfig() *config.Config { return m.cfg }
func (m *idleSleepServersController) IdleSleepStates() map[string]contracts.IdleSleepState {
	return m.states
}
func (m *idleSleepServersController) GetAllServers() ([]map[string]interface{}, error) {
	if m.rows != nil {
		return m.rows, nil
	}
	return []map[string]interface{}{
		{"name": "with-override", "protocol": "stdio", "enabled": true},
		{"name": "inherits", "protocol": "stdio", "enabled": true},
	}, nil
}

// TestGetServers_IdleSleepRawEffectiveSource is FR-036: the raw per-server
// value is shown only when set, next to the effective value and its source.
func TestGetServers_IdleSleepRawEffectiveSource(t *testing.T) {
	ctrl := &idleSleepServersController{
		apiKey: "test-key",
		cfg: &config.Config{
			APIKey:           "test-key",
			IdleSleepTimeout: idlePtr(time.Hour),
			Servers: []*config.ServerConfig{
				{Name: "with-override", IdleSleepTimeout: idlePtr(5 * time.Minute)},
				{Name: "inherits"},
			},
		},
	}
	srv := NewServer(ctrl, zap.NewNop().Sugar(), nil)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/servers", nil)
	req.Header.Set("X-API-Key", "test-key")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	var resp struct {
		Data struct {
			Servers []map[string]interface{} `json:"servers"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Data.Servers, 2)

	byName := map[string]map[string]interface{}{}
	for _, s := range resp.Data.Servers {
		byName[s["name"].(string)] = s
	}

	override := byName["with-override"]
	assert.Equal(t, "5m0s", override["idle_sleep_timeout"], "raw value is shown")
	assert.Equal(t, "5m0s", override["idle_sleep_timeout_effective"])
	assert.Equal(t, "server", override["idle_sleep_timeout_source"])

	inherits := byName["inherits"]
	assert.NotContains(t, inherits, "idle_sleep_timeout", "absent stays absent")
	assert.Equal(t, "1h0m0s", inherits["idle_sleep_timeout_effective"])
	assert.Equal(t, "global", inherits["idle_sleep_timeout_source"])
}

// The idle-sleep bound is enforced on the per-server door too (FR-033): the
// same {0} ∪ [1m, 24h] rule and message the global PATCH returns.
func TestHandlePatchServer_IdleSleepTimeoutBounds(t *testing.T) {
	logger := zap.NewNop().Sugar()
	for _, tc := range []struct {
		name    string
		value   any
		wantErr bool
	}{
		{"30s rejected", "30s", true},
		{"25h rejected", "25h", true},
		{"negative rejected", "-1m", true},
		{"zero accepted", 0, false},
		{"zero string accepted", "0s", false},
		{"one minute accepted", "1m", false},
		{"24h accepted", "24h", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := &mockPatchServerController{
				apiKey:         "test-key",
				existingServer: &config.ServerConfig{Name: "s", Enabled: true},
			}
			srv := NewServer(ctrl, logger, nil)
			w := serveJSON(t, srv, http.MethodPatch, "/api/v1/servers/s", map[string]any{"idle_sleep_timeout": tc.value})
			if tc.wantErr {
				require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
				assert.Contains(t, w.Body.String(), "must be 0s (disabled) or between 1m0s and 24h0m0s")
				assert.Nil(t, ctrl.capturedUpdates, "a rejected value reaches no controller")
				return
			}
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			require.NotNil(t, ctrl.capturedUpdates)
			require.NotNil(t, ctrl.capturedUpdates.IdleSleepTimeout)
		})
	}
}

// The create door applies the same bound.
func TestHandleAddServer_IdleSleepTimeoutBounds(t *testing.T) {
	ctrl := &mockAddServerController{apiKey: "test-key"}
	srv := NewServer(ctrl, zap.NewNop().Sugar(), nil)
	w := serveJSON(t, srv, http.MethodPost, "/api/v1/servers",
		map[string]any{"name": "s", "command": "uvx", "idle_sleep_timeout": "30s"})
	require.Equal(t, http.StatusBadRequest, w.Code, "body=%s", w.Body.String())
	assert.Contains(t, w.Body.String(), "must be 0s (disabled) or between 1m0s and 24h0m0s")
	assert.Nil(t, ctrl.captured, "a rejected value reaches no controller")
}

// TestGetServers_IdleSleepObject is Spec 144 FR-026: the structured `sleep`
// object is built from the effective configuration (enabled/timeout) and the
// lifecycle state (sleeping/since), independently, and a sleeping server is
// never reported connected. The flat FR-036 fields stay alongside it.
func TestGetServers_IdleSleepObject(t *testing.T) {
	lastActivity := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	since := time.Date(2026, 5, 1, 11, 0, 0, 0, time.UTC)

	ctrl := &idleSleepServersController{
		apiKey: "test-key",
		cfg: &config.Config{
			APIKey:           "test-key",
			IdleSleepTimeout: idlePtr(15 * time.Minute),
			Servers: []*config.ServerConfig{
				{Name: "off", IdleSleepTimeout: idlePtr(0)},
				{Name: "off-asleep", IdleSleepTimeout: idlePtr(0)},
				{Name: "on-awake"},
				{Name: "on-sleepy"},
			},
		},
		rows: []map[string]interface{}{
			{"name": "off", "protocol": "stdio", "enabled": true, "connected": true},
			{"name": "off-asleep", "protocol": "stdio", "enabled": true, "connected": true, "sleeping": true},
			{"name": "on-awake", "protocol": "stdio", "enabled": true, "connected": true},
			{"name": "on-sleepy", "protocol": "stdio", "enabled": true, "connected": true, "sleeping": true},
		},
		states: map[string]contracts.IdleSleepState{
			"on-awake":  {LastActivityAt: lastActivity},
			"on-sleepy": {LastActivityAt: lastActivity, SleepingSince: since},
		},
	}
	srv := NewServer(ctrl, zap.NewNop().Sugar(), nil)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/servers", nil)
	req.Header.Set("X-API-Key", "test-key")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

	var resp struct {
		Data struct {
			Servers []map[string]interface{} `json:"servers"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	byName := map[string]map[string]interface{}{}
	for _, s := range resp.Data.Servers {
		byName[s["name"].(string)] = s
	}
	sleepOf := func(name string) map[string]interface{} {
		t.Helper()
		row, ok := byName[name]
		require.True(t, ok, "missing row %q", name)
		sleep, ok := row["sleep"].(map[string]interface{})
		require.True(t, ok, "%q carries no sleep object: %#v", name, row)
		return sleep
	}

	// Sleep off: only the two state keys, no timeout and no timestamps.
	off := sleepOf("off")
	assert.Equal(t, false, off["enabled"])
	assert.Equal(t, false, off["sleeping"])
	assert.NotContains(t, off, "timeout")
	assert.NotContains(t, off, "since")
	assert.NotContains(t, off, "last_activity_at")
	assert.Equal(t, true, byName["off"]["connected"], "an awake server keeps its connected value")

	// Asleep when the timeout became 0s: the timer is off, the lifecycle
	// marker stays until the next start, and connected is false.
	offAsleep := sleepOf("off-asleep")
	assert.Equal(t, false, offAsleep["enabled"])
	assert.Equal(t, true, offAsleep["sleeping"])
	assert.NotContains(t, offAsleep, "timeout")
	assert.Equal(t, false, byName["off-asleep"]["connected"])

	// Sleep on, awake: timer details and last activity, no `since`.
	onAwake := sleepOf("on-awake")
	assert.Equal(t, true, onAwake["enabled"])
	assert.Equal(t, "15m0s", onAwake["timeout"])
	assert.Equal(t, false, onAwake["sleeping"])
	assert.Equal(t, lastActivity.Format(time.RFC3339), onAwake["last_activity_at"])
	assert.NotContains(t, onAwake, "since")
	assert.Equal(t, true, byName["on-awake"]["connected"])

	// Sleep on, sleeping: both timestamps, connected forced false.
	onSleepy := sleepOf("on-sleepy")
	assert.Equal(t, true, onSleepy["enabled"])
	assert.Equal(t, "15m0s", onSleepy["timeout"])
	assert.Equal(t, true, onSleepy["sleeping"])
	assert.Equal(t, since.Format(time.RFC3339), onSleepy["since"])
	assert.Equal(t, lastActivity.Format(time.RFC3339), onSleepy["last_activity_at"])
	assert.Equal(t, false, byName["on-sleepy"]["connected"])

	// FR-036 flat fields are untouched by the structured object.
	assert.Equal(t, "0s", byName["off"]["idle_sleep_timeout_effective"])
	assert.Equal(t, "15m0s", byName["on-sleepy"]["idle_sleep_timeout_effective"])
}
