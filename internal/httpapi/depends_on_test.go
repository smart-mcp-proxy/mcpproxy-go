package httpapi

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
)

// depends_on goes through create, and PATCH keeps it when omitted, replaces it
// when given and clears it on [].
func TestServerDependsOn(t *testing.T) {
	logger := zap.NewNop().Sugar()

	t.Run("create carries it", func(t *testing.T) {
		ctrl := &mockAddServerController{apiKey: "test-key"}
		w := fwdPost(t, NewServer(ctrl, logger, nil), "/api/v1/servers", http.MethodPost, map[string]any{
			"name": "up", "url": "https://example.com/mcp", "protocol": "streamable-http",
			"depends_on": []string{"searxng"},
		})
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.NotNil(t, ctrl.captured)
		assert.Equal(t, []string{"searxng"}, ctrl.captured.DependsOn)
	})

	mk := func() *mockPatchServerController {
		return &mockPatchServerController{apiKey: "test-key", existingServer: &config.ServerConfig{
			Name: "up", Protocol: "streamable-http", URL: "https://example.com/mcp", Enabled: true, DependsOn: []string{"searxng"},
		}}
	}
	for name, tc := range map[string]struct {
		body map[string]any
		want []string
	}{
		"omitted keeps":  {map[string]any{"args": []string{"x"}}, []string{"searxng"}},
		"given replaces": {map[string]any{"depends_on": []string{"browser"}}, []string{"browser"}},
		"empty clears":   {map[string]any{"depends_on": []string{}}, []string{}},
	} {
		t.Run("patch "+name, func(t *testing.T) {
			ctrl := mk()
			w := fwdPost(t, NewServer(ctrl, logger, nil), "/api/v1/servers/up", http.MethodPatch, tc.body)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.NotNil(t, ctrl.capturedUpdates.DependsOn, "a non-nil list is what UpdateServer applies")
			assert.Equal(t, tc.want, ctrl.capturedUpdates.DependsOn)
		})
	}
}
