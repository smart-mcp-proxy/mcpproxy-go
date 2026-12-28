package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
)

func TestGetSessions_RejectsInvalidPagination(t *testing.T) {
	logger := zap.NewNop().Sugar()

	for _, query := range []string{
		"limit=abc",
		"limit=0",
		"limit=-1",
		"limit=101",
		"limit=1.5",
		"offset=abc",
		"offset=-1",
	} {
		t.Run(query, func(t *testing.T) {
			ctrl := &mockSessionController{apiKey: "test-key", sessions: testSessions()}
			srv := NewServer(ctrl, logger, nil)

			req := httptest.NewRequest(http.MethodGet, "/api/v1/sessions?"+query, nil)
			req.Header.Set("X-API-Key", "test-key")
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)

			assert.Equal(t, http.StatusBadRequest, w.Code)
			assert.Equal(t, 0, ctrl.callCount, "an invalid page must not fall back to the default")

			var errResp contracts.ErrorResponse
			require.NoError(t, json.NewDecoder(w.Body).Decode(&errResp))
			assert.NotEmpty(t, errResp.Error)
		})
	}
}

func TestGetSessions_AcceptsValidPagination(t *testing.T) {
	logger := zap.NewNop().Sugar()
	ctrl := &mockSessionController{apiKey: "test-key", sessions: testSessions()}
	srv := NewServer(ctrl, logger, nil)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/sessions?limit=25&offset=0", nil)
	req.Header.Set("X-API-Key", "test-key")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, 1, ctrl.callCount)
	assert.Equal(t, 25, ctrl.gotLimit)
	assert.Equal(t, 0, ctrl.gotFilter.Offset)
}
