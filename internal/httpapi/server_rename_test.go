package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

type mockRenameServerController struct {
	baseController
	err      error
	from, to string
}

func (m *mockRenameServerController) GetCurrentConfig() *config.Config {
	return &config.Config{APIKey: "test-key"}
}

func (m *mockRenameServerController) RenameServer(_ context.Context, from, to string) (*internalRuntime.RenameServerResult, error) {
	m.from, m.to = from, to
	if m.err != nil {
		return nil, m.err
	}
	return &internalRuntime.RenameServerResult{From: from, To: to, Moved: map[string]int{"tool_approvals": 2}, Purged: map[string]int{}, Profiles: []string{"p1"}}, nil
}

func renameRequest(t *testing.T, ctrl ServerController, body string) *httptest.ResponseRecorder {
	t.Helper()
	srv := NewServer(ctrl, zap.NewNop().Sugar(), nil)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/servers/alpha/rename", strings.NewReader(body))
	req.Header.Set("X-API-Key", "test-key")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

func TestHandleRenameServer(t *testing.T) {
	t.Run("renames", func(t *testing.T) {
		ctrl := &mockRenameServerController{}
		w := renameRequest(t, ctrl, `{"new_name":"beta"}`)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "alpha", ctrl.from)
		assert.Equal(t, "beta", ctrl.to)
		var resp struct {
			Success bool             `json:"success"`
			Data    ServerRenameData `json:"data"`
		}
		require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
		assert.True(t, resp.Success)
		assert.Equal(t, "beta", resp.Data.To)
		assert.Equal(t, 2, resp.Data.Moved["tool_approvals"])
	})

	for _, tc := range []struct {
		name string
		body string
		err  error
		want int
	}{
		{"missing new_name", `{}`, nil, http.StatusBadRequest},
		{"bad json", `{`, nil, http.StatusBadRequest},
		{"not found", `{"new_name":"beta"}`, &internalRuntime.ServerNotFoundError{Name: "alpha"}, http.StatusNotFound},
		{"name taken", `{"new_name":"beta"}`, &internalRuntime.ServerExistsError{Name: "beta"}, http.StatusConflict},
		{"referenced", `{"new_name":"beta"}`, &internalRuntime.ServerRenameConflictError{Message: "profile lists beta"}, http.StatusConflict},
		{"records taken", `{"new_name":"beta"}`, fmt.Errorf("rename: %w", storage.ErrRenameTargetReferenced), http.StatusConflict},
		{"scan running", `{"new_name":"beta"}`, fmt.Errorf("rename: %w", storage.ErrRenameScanInProgress), http.StatusConflict},
		{"invalid name", `{"new_name":"a:b"}`, &internalRuntime.ValidationError{Field: "new_name", Message: "bad"}, http.StatusBadRequest},
		{"other", `{"new_name":"beta"}`, fmt.Errorf("disk full"), http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := renameRequest(t, &mockRenameServerController{err: tc.err}, tc.body)
			assert.Equal(t, tc.want, w.Code, w.Body.String())
		})
	}
}
