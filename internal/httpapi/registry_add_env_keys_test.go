package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap/zaptest"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
)

type envKeyRegistryController struct {
	*MockServerController
	called bool
}

func (c *envKeyRegistryController) AddServerFromRegistryRef(_ context.Context, _, _, _ string, _ map[string]string, _ *bool) (*config.ServerConfig, *contracts.RegistryAddError, error) {
	c.called = true
	return &config.ServerConfig{Name: "searxng", Protocol: "stdio", Enabled: true}, nil, nil
}

// Issue #2221 item 3: an env key with `=` (or a NUL, or no name at all)
// would be split at the first `=` by the process environment and could
// override a variable the recipe fixes. The add request is refused before
// the registry is consulted.
func TestAddFromRegistry_RefusesUnsettableEnvKeys(t *testing.T) {
	for name, body := range map[string]string{
		"equals sign": `{"env":{"SEARXNG_URL=blue-finch-7":"x"}}`,
		"nul":         `{"env":{"A\u0000B":"x"}}`,
		"empty":       `{"env":{"":"x"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			ctrl := &envKeyRegistryController{MockServerController: &MockServerController{}}
			srv := NewServer(ctrl, zaptest.NewLogger(t).Sugar(), nil)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/registries/reg1/servers/srv1/add", strings.NewReader(body))
			req.Header.Set("X-API-Key", mockControllerAPIKey)
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)

			assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			assert.False(t, ctrl.called, "the registry must not be consulted")
			assert.NotContains(t, w.Body.String(), "blue-finch-7", "what follows '=' is not echoed")
		})
	}

	ctrl := &envKeyRegistryController{MockServerController: &MockServerController{}}
	srv := NewServer(ctrl, zaptest.NewLogger(t).Sugar(), nil)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/registries/reg1/servers/srv1/add", strings.NewReader(`{"env":{"API_KEY":"a=b"}}`))
	req.Header.Set("X-API-Key", mockControllerAPIKey)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code, "a value containing '=' is fine; body=%s", w.Body.String())
	assert.True(t, ctrl.called)
}
