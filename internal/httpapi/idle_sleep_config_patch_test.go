package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	runtime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// idleSleepConfigController captures the config PATCH /api/v1/config hands to
// ApplyConfig, so a test can assert what a save would persist.
type idleSleepConfigController struct {
	baseController
	apiKey  string
	path    string
	cfg     *config.Config
	applied *config.Config
}

func (m *idleSleepConfigController) GetCurrentConfig() *config.Config { return m.cfg }
func (m *idleSleepConfigController) GetConfig() (*config.Config, error) {
	return m.cfg, nil
}
func (m *idleSleepConfigController) GetConfigPath() string { return m.path }
func (m *idleSleepConfigController) ApplyConfig(cfg *config.Config, _ string) (*runtime.ConfigApplyResult, error) {
	m.applied = cfg
	return &runtime.ConfigApplyResult{Success: true}, nil
}

func patchWholeConfig(t *testing.T, ctrl *idleSleepConfigController, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	srv := NewServer(ctrl, zap.NewNop().Sugar(), nil)
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/config", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", ctrl.apiKey)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

// TestPatchConfig_IdleSleepTriState is the PATCH /api/v1/config writer: an
// unrelated edit keeps the values (and never materializes a default), null
// clears the global value, a value sets it, and per-server overrides survive.
func TestPatchConfig_IdleSleepTriState(t *testing.T) {
	newCtrl := func(t *testing.T) *idleSleepConfigController {
		t.Helper()
		cfg := &config.Config{
			APIKey:           "k",
			Listen:           "127.0.0.1:8080",
			IdleSleepTimeout: idlePtr(15 * time.Minute),
			Servers: []*config.ServerConfig{
				{Name: "with-override", Enabled: true, IdleSleepTimeout: idlePtr(5 * time.Minute)},
				{Name: "unset", Enabled: true},
			},
		}
		return &idleSleepConfigController{apiKey: "k", path: filepath.Join(t.TempDir(), "mcp_config.json"), cfg: cfg}
	}

	t.Run("unrelated edit keeps everything and writes no default", func(t *testing.T) {
		ctrl := newCtrl(t)
		w := patchWholeConfig(t, ctrl, map[string]any{"listen": "127.0.0.1:9999"})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		require.NotNil(t, ctrl.applied)
		require.NotNil(t, ctrl.applied.IdleSleepTimeout)
		assert.Equal(t, 15*time.Minute, ctrl.applied.IdleSleepTimeout.Duration())
		require.Len(t, ctrl.applied.Servers, 2)
		require.NotNil(t, ctrl.applied.Servers[0].IdleSleepTimeout)
		assert.Equal(t, 5*time.Minute, ctrl.applied.Servers[0].IdleSleepTimeout.Duration())
		assert.Nil(t, ctrl.applied.Servers[1].IdleSleepTimeout, "an unset server stays unset")
	})

	t.Run("null clears the global value", func(t *testing.T) {
		ctrl := newCtrl(t)
		w := patchWholeConfig(t, ctrl, map[string]any{"idle_sleep_timeout": nil})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		require.NotNil(t, ctrl.applied)
		assert.Nil(t, ctrl.applied.IdleSleepTimeout)
	})

	t.Run("value sets the global value", func(t *testing.T) {
		ctrl := newCtrl(t)
		w := patchWholeConfig(t, ctrl, map[string]any{"idle_sleep_timeout": "1h"})
		require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
		require.NotNil(t, ctrl.applied)
		require.NotNil(t, ctrl.applied.IdleSleepTimeout)
		assert.Equal(t, time.Hour, ctrl.applied.IdleSleepTimeout.Duration())
	})
}

// TestGetConfig_IdleSleepRawEffectiveSource is FR-036 on GET /api/v1/config:
// the raw document keeps the key (absent stays absent) and the envelope adds
// the resolved value and its layer.
func TestGetConfig_IdleSleepRawEffectiveSource(t *testing.T) {
	cases := []struct {
		name       string
		global     *config.IdleSleepDuration
		wantRaw    bool
		wantEff    string
		wantSource string
	}{
		{"unset", nil, false, "0s", "default"},
		{"set", idlePtr(15 * time.Minute), true, "15m0s", "global"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := &idleSleepConfigController{
				apiKey: "k",
				path:   filepath.Join(t.TempDir(), "mcp_config.json"),
				cfg:    &config.Config{APIKey: "k", IdleSleepTimeout: tc.global},
			}
			srv := NewServer(ctrl, zap.NewNop().Sugar(), nil)
			req := httptest.NewRequest(http.MethodGet, "/api/v1/config", nil)
			req.Header.Set("X-API-Key", "k")
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())

			var resp struct {
				Data struct {
					Config                    map[string]interface{} `json:"config"`
					IdleSleepTimeoutEffective string                 `json:"idle_sleep_timeout_effective"`
					IdleSleepTimeoutSource    string                 `json:"idle_sleep_timeout_source"`
				} `json:"data"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			_, hasRaw := resp.Data.Config["idle_sleep_timeout"]
			assert.Equal(t, tc.wantRaw, hasRaw, "raw key presence must mirror the config")
			assert.Equal(t, tc.wantEff, resp.Data.IdleSleepTimeoutEffective)
			assert.Equal(t, tc.wantSource, resp.Data.IdleSleepTimeoutSource)
		})
	}
}
