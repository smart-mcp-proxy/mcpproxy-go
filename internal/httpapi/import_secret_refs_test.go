package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
)

type secretRefsController struct {
	mockImportController
	resolver *secret.Resolver
	addErr   error
	added    []*config.ServerConfig
}

func (c *secretRefsController) GetSecretResolver() *secret.Resolver { return c.resolver }

func (c *secretRefsController) AddServer(_ context.Context, s *config.ServerConfig) error {
	if c.addErr != nil {
		return c.addErr
	}
	c.added = append(c.added, s)
	return nil
}

func newSecretRefsServer(addErr error) (*Server, *secretRefsController, memoryKeyring) {
	keyring := memoryKeyring{}
	resolver := secret.NewTestWildcardResolver()
	resolver.RegisterProvider(secret.SecretTypeKeyring, keyring)
	ctrl := &secretRefsController{
		mockImportController: mockImportController{apiKey: "test-key"},
		resolver:             resolver,
		addErr:               addErr,
	}
	return NewServer(ctrl, zap.NewNop().Sugar(), nil), ctrl, keyring
}

func postImportJSON(t *testing.T, srv *Server, query string, body ImportRequest) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/servers/import/json"+query, bytes.NewReader(raw))
	req.Header.Set("X-API-Key", "test-key")
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	return rr
}

// A pasted value whose field stays in Secret mode goes to the keyring, and the
// server config holds only its reference.
func TestImportServersJSON_SecretRefsStoreParsedValues(t *testing.T) {
	srv, ctrl, keyring := newSecretRefsServer(nil)
	req := ImportRequest{
		Content: `{"mcpServers": {"remote": {
			"url": "https://example.com/mcp",
			"headers": {"Authorization": "Bearer pasted-token", "X-Client": "demo"},
			"env": {"API_KEY": "pasted-key", "OTHER_TOKEN": "${env:OTHER_TOKEN}", "EMPTY_TOKEN": ""}
		}}}`,
		EnvSecretRefs: map[string]string{
			"API_KEY": "remote-env-api-key", "OTHER_TOKEN": "other", "EMPTY_TOKEN": "empty", "NOT_THERE": "none",
		},
		HeaderSecretRefs: map[string]string{"Authorization": "remote-header-authorization"},
	}

	rr := postImportJSON(t, srv, "?preview=true", req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Empty(t, keyring, "a preview stores nothing")

	rr = postImportJSON(t, srv, "", req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.NotContains(t, rr.Body.String(), "pasted-")
	assert.Equal(t, memoryKeyring{
		"remote-env-api-key":          "pasted-key",
		"remote-header-authorization": "Bearer pasted-token",
	}, keyring)
	require.Len(t, ctrl.added, 1)
	assert.Equal(t, map[string]string{
		"API_KEY": "${keyring:remote-env-api-key}", "OTHER_TOKEN": "${env:OTHER_TOKEN}", "EMPTY_TOKEN": "",
	}, ctrl.added[0].Env)
	assert.Equal(t, map[string]string{
		"Authorization": "${keyring:remote-header-authorization}", "X-Client": "demo",
	}, ctrl.added[0].Headers)
}

func TestImportServersJSON_SecretRefsRolledBackWhenAddFails(t *testing.T) {
	srv, _, keyring := newSecretRefsServer(errors.New("server already exists"))
	rr := postImportJSON(t, srv, "", ImportRequest{
		Content:            "API_KEY=pasted-key uvx demo-mcp",
		AllowPasteFallback: true,
		EnvSecretRefs:      map[string]string{"API_KEY": "demo-mcp-env-api-key"},
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Contains(t, rr.Body.String(), "already_exists")
	assert.Empty(t, keyring)
}

func TestImportServersJSON_SecretRefsNeedOneServer(t *testing.T) {
	srv, ctrl, keyring := newSecretRefsServer(nil)
	rr := postImportJSON(t, srv, "", ImportRequest{
		Content: `{"mcpServers": {
			"a": {"command": "uvx", "env": {"API_KEY": "one"}},
			"b": {"command": "uvx", "env": {"API_KEY": "two"}}
		}}`,
		EnvSecretRefs: map[string]string{"API_KEY": "shared"},
	})
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "exactly one server")
	assert.Empty(t, keyring)
	assert.Empty(t, ctrl.added)
}

// Writing keyring entries through an import has the same gate as POST /secrets.
func TestImportServersJSON_SecretRefsRefusedForAgentToken(t *testing.T) {
	srv, ctrl, keyring := newSecretRefsServer(nil)
	raw, err := json.Marshal(ImportRequest{
		Content:            "API_KEY=pasted-key uvx demo-mcp",
		AllowPasteFallback: true,
		EnvSecretRefs:      map[string]string{"API_KEY": "someone-elses-entry"},
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/servers/import/json", bytes.NewReader(raw))
	req = req.WithContext(auth.WithAuthContext(req.Context(), &auth.AuthContext{Type: auth.AuthTypeAgent}))
	rr := httptest.NewRecorder()
	srv.handleImportServersJSON(rr, req)
	assert.Equal(t, http.StatusForbidden, rr.Code)
	assert.Empty(t, keyring)
	assert.Empty(t, ctrl.added)
}
