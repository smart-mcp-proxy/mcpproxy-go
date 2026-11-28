package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// enable_prompts and enable_skills are plain bools that default to true: a
// config file that omits them has them on. A whole-document apply
// (POST /api/v1/config/apply) must read an omitted key the same way, not as
// false; an explicit value is kept.
func TestApplyConfig_OmittedDefaultTrueBoolsStayOn(t *testing.T) {
	for _, tc := range []struct {
		name        string
		doc         string
		wantPrompts bool
		wantSkills  bool
	}{
		{"omitted", `{"listen":"127.0.0.1:8080"}`, true, true},
		{"explicit false", `{"listen":"127.0.0.1:8080","enable_prompts":false,"enable_skills":false}`, false, false},
		{"explicit true", `{"listen":"127.0.0.1:8080","enable_prompts":true,"enable_skills":true}`, true, true},
		{"upper-case false", `{"listen":"127.0.0.1:8080","ENABLE_PROMPTS":false,"ENABLE_SKILLS":false}`, false, false},
		{"null", `{"listen":"127.0.0.1:8080","enable_prompts":null,"enable_skills":null}`, true, true},
		// Accepted before the helper existed; still accepted, same values.
		{"trailing data after the object", `{"listen":"127.0.0.1:8080","enable_skills":false} {"x":1}`, true, false},
		// The helper cannot decode this one, so both fields stay as the
		// handler's own decode set them (enable_prompts omitted there reads
		// false, as before this helper existed).
		{"duplicate key, first with a wrong type", `{"listen":"127.0.0.1:8080","enable_skills":"yes","enable_skills":false}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := config.DefaultConfig()
			ctrl := &mockPatchConfigController{apiKey: "test-key", live: live}
			srv := NewServer(ctrl, zap.NewNop().Sugar(), nil)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/config/apply", strings.NewReader(tc.doc))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-API-Key", "test-key")
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code, "body=%s", w.Body.String())
			require.NotNil(t, ctrl.captured)
			assert.Equal(t, tc.wantPrompts, ctrl.captured.EnablePrompts, "enable_prompts")
			assert.Equal(t, tc.wantSkills, ctrl.captured.EnableSkills, "enable_skills")
		})
	}
}
