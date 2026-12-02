package httpapi

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/services"
)

// fakeServices answers like runtime.ServicesService for a fixed set of names.
type fakeServices struct{ names map[string]bool }

func (f *fakeServices) view(name string) *runtime.ServiceView {
	return &runtime.ServiceView{ServiceConfig: config.ServiceConfig{Name: name, Command: "x"}, Enabled: true}
}
func (f *fakeServices) List() []runtime.ServiceView { return []runtime.ServiceView{*f.view("a")} }
func (f *fakeServices) Get(name string) (*runtime.ServiceView, error) {
	if !f.names[name] {
		return nil, &runtime.ServiceNotFoundError{Name: name}
	}
	return f.view(name), nil
}
func (f *fakeServices) Create(_ context.Context, _ runtime.Actor, svc config.ServiceConfig) (*runtime.ServiceView, error) {
	if svc.Command == "" {
		return nil, &runtime.ValidationError{Field: "command", Message: "command is required"}
	}
	if f.names[svc.Name] {
		return nil, &runtime.ServiceExistsError{Name: svc.Name}
	}
	f.names[svc.Name] = true
	return f.view(svc.Name), nil
}
func (f *fakeServices) Update(_ context.Context, _ runtime.Actor, name string, svc config.ServiceConfig) (*runtime.ServiceView, error) {
	if svc.Name != name {
		return nil, &runtime.ValidationError{Field: "name", Message: "a service cannot be renamed"}
	}
	return f.Get(name)
}
func (f *fakeServices) Delete(_ context.Context, _ runtime.Actor, name string) error {
	_, err := f.Get(name)
	return err
}
func (f *fakeServices) Restart(name string) error {
	if !f.names[name] {
		return services.ErrNotFound
	}
	return services.ErrNotRunning
}
func (f *fakeServices) Logs(name string, _ int) ([]string, error) {
	if !f.names[name] {
		return nil, services.ErrNotFound
	}
	return []string{"line"}, nil
}

func TestServicesREST_StatusCodes(t *testing.T) {
	ctrl := &scopeController{cfg: profilesFixtureConfig(), servers: scopeFixtureServers(), withManagement: true}
	srv, token := scopedAgentServer(t, ctrl, []string{"alpha"})
	srv.SetServicesService(&fakeServices{names: map[string]bool{"a": true}})
	do := func(key, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-API-Key", key)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	for _, c := range []struct {
		method, path, body string
		want               int
	}{
		{http.MethodGet, "/api/v1/services", "", http.StatusOK},
		{http.MethodPost, "/api/v1/services", `{"name":"b","command":"x"}`, http.StatusCreated},
		{http.MethodPost, "/api/v1/services", `{"name":"a","command":"x"}`, http.StatusConflict},
		{http.MethodPost, "/api/v1/services", `{"name":"c"}`, http.StatusBadRequest},
		{http.MethodPost, "/api/v1/services", `{"name":`, http.StatusBadRequest},
		{http.MethodGet, "/api/v1/services/nope", "", http.StatusNotFound},
		{http.MethodPut, "/api/v1/services/a", `{"command":"y"}`, http.StatusOK},
		{http.MethodPut, "/api/v1/services/a", `{"name":"renamed","command":"y"}`, http.StatusBadRequest},
		{http.MethodDelete, "/api/v1/services/nope", "", http.StatusNotFound},
		{http.MethodPost, "/api/v1/services/a/restart", "", http.StatusConflict},
		{http.MethodGet, "/api/v1/services/a/logs?tail=5", "", http.StatusOK},
		{http.MethodGet, "/api/v1/services/nope/logs", "", http.StatusNotFound},
	} {
		rec := do(scopeAdminAPIKey, c.method, c.path, c.body)
		assert.Equal(t, c.want, rec.Code, "%s %s %s: %s", c.method, c.path, c.body, rec.Body.String())
	}

	// Services run commands on this machine: an agent token may neither read nor write them.
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		rec := do(token, method, "/api/v1/services", `{"name":"d","command":"x"}`)
		require.Equal(t, http.StatusForbidden, rec.Code, "%s by an agent token: %s", method, rec.Body.String())
	}
}
