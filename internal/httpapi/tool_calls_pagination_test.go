package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
)

func TestGetToolCalls_RejectsInvalidPagination(t *testing.T) {
	logger := zap.NewNop().Sugar()

	for _, path := range []string{"/api/v1/tool-calls?", "/api/v1/servers/demo/tool-calls?"} {
		for _, query := range []string{"limit=abc", "limit=0", "limit=-1", "limit=101", "limit=1.5"} {
			t.Run(path+query, func(t *testing.T) {
				srv := NewServer(&MockServerController{}, logger, nil)
				req := httptest.NewRequest(http.MethodGet, path+query, nil)
				req.Header.Set("X-API-Key", mockControllerAPIKey)
				w := httptest.NewRecorder()
				srv.ServeHTTP(w, req)
				assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			})
		}
	}

	for _, query := range []string{"offset=abc", "offset=-1"} {
		t.Run("/api/v1/tool-calls?"+query, func(t *testing.T) {
			srv := NewServer(&MockServerController{}, logger, nil)
			req := httptest.NewRequest(http.MethodGet, "/api/v1/tool-calls?"+query, nil)
			req.Header.Set("X-API-Key", mockControllerAPIKey)
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)
			assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		})
	}
}

func TestGetToolCalls_AcceptsValidPagination(t *testing.T) {
	logger := zap.NewNop().Sugar()
	for _, target := range []string{
		"/api/v1/tool-calls",
		"/api/v1/tool-calls?limit=25&offset=10",
		"/api/v1/tool-calls?limit=1&offset=0",
		"/api/v1/servers/demo/tool-calls",
		"/api/v1/servers/demo/tool-calls?limit=100",
	} {
		srv := NewServer(&MockServerController{}, logger, nil)
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("X-API-Key", mockControllerAPIKey)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code, target+": "+w.Body.String())
	}
}
