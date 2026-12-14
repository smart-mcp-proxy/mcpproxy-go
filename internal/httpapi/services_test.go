package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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

func (f *fakeServices) InspectImage(_ context.Context, image string) (*services.ImageInfo, error) {
	if image == "missing" {
		return nil, errors.New("could not read missing")
	}
	return &services.ImageInfo{Ports: []string{"6333/tcp"}}, nil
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
		{http.MethodPost, "/api/v1/services/inspect-image", `{"image":"qdrant/qdrant"}`, http.StatusOK},
		{http.MethodPost, "/api/v1/services/inspect-image", `{"image":"--privileged"}`, http.StatusBadRequest},
		{http.MethodPost, "/api/v1/services/inspect-image", `{"image":"missing"}`, http.StatusUnprocessableEntity},
	} {
		rec := do(scopeAdminAPIKey, c.method, c.path, c.body)
		assert.Equal(t, c.want, rec.Code, "%s %s %s: %s", c.method, c.path, c.body, rec.Body.String())
	}

	// Services run commands on this machine: an agent token may neither read nor write them.
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		rec := do(token, method, "/api/v1/services", `{"name":"d","command":"x"}`)
		require.Equal(t, http.StatusForbidden, rec.Code, "%s by an agent token: %s", method, rec.Body.String())
	}
	rec := do(token, http.MethodPost, "/api/v1/services/inspect-image", `{"image":"qdrant/qdrant"}`)
	require.Equal(t, http.StatusForbidden, rec.Code, "inspect-image by an agent token: %s", rec.Body.String())
}

// secretServices holds one service whose env and args carry a credential.
type secretServices struct {
	fakeServices
	updated config.ServiceConfig
}

const serviceSecret = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"

func (f *secretServices) Get(name string) (*runtime.ServiceView, error) {
	return &runtime.ServiceView{ServiceConfig: config.ServiceConfig{
		Name: name, Command: "x",
		Args: []string{"--token", serviceSecret},
		Env:  map[string]string{"GITHUB_TOKEN": serviceSecret, "PLAIN": "1"},
	}}, nil
}
func (f *secretServices) List() []runtime.ServiceView {
	v, _ := f.Get("a")
	return []runtime.ServiceView{*v}
}
func (f *secretServices) Update(_ context.Context, _ runtime.Actor, name string, svc config.ServiceConfig) (*runtime.ServiceView, error) {
	f.updated = svc
	return f.Get(name)
}

func TestServicesREST_MasksCredentials(t *testing.T) {
	ctrl := &scopeController{cfg: profilesFixtureConfig(), servers: scopeFixtureServers(), withManagement: true}
	srv, _ := scopedAgentServer(t, ctrl, []string{"alpha"})
	fake := &secretServices{}
	srv.SetServicesService(fake)
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-API-Key", scopeAdminAPIKey)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	for _, path := range []string{"/api/v1/services", "/api/v1/services/a"} {
		rec := do(http.MethodGet, path, "")
		require.Equal(t, http.StatusOK, rec.Code)
		assert.NotContains(t, rec.Body.String(), serviceSecret, path)
		assert.Contains(t, rec.Body.String(), `"PLAIN":"1"`, path)
	}

	// The masked view sent back whole keeps the stored env value...
	var got struct {
		Data runtime.ServiceView `json:"data"`
	}
	require.NoError(t, json.Unmarshal(do(http.MethodGet, "/api/v1/services/a", "").Body.Bytes(), &got))
	got.Data.Args = []string{"--token", "new-value"}
	body, err := json.Marshal(got.Data.ServiceConfig)
	require.NoError(t, err)
	rec := do(http.MethodPut, "/api/v1/services/a", string(body))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, serviceSecret, fake.updated.Env["GITHUB_TOKEN"])
	assert.Equal(t, []string{"--token", "new-value"}, fake.updated.Args)

	// ...and a masked argument is refused rather than written.
	require.NoError(t, json.Unmarshal(do(http.MethodGet, "/api/v1/services/a", "").Body.Bytes(), &got))
	body, err = json.Marshal(got.Data.ServiceConfig)
	require.NoError(t, err)
	rec = do(http.MethodPut, "/api/v1/services/a", string(body))
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// Leaving args out (the Web UI's Enable toggle) keeps the stored ones.
	got.Data.Args = nil
	body, err = json.Marshal(got.Data.ServiceConfig)
	require.NoError(t, err)
	rec = do(http.MethodPut, "/api/v1/services/a", string(body))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"--token", serviceSecret}, fake.updated.Args)

	// Switched to an image, the command's args are not the container's command.
	rec = do(http.MethodPut, "/api/v1/services/a", `{"image":"docker.io/library/redis"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Empty(t, fake.updated.Args)

	// [] clears them.
	rec = do(http.MethodPut, "/api/v1/services/a", `{"command":"x","args":[]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Empty(t, fake.updated.Args)
	assert.NotNil(t, fake.updated.Args)

	// A masked env value under a new key has nothing to bind to: refused.
	renamed := got.Data.ServiceConfig
	renamed.Env = map[string]string{"GH_TOKEN": got.Data.Env["GITHUB_TOKEN"]}
	body, err = json.Marshal(renamed)
	require.NoError(t, err)
	rec = do(http.MethodPut, "/api/v1/services/a", string(body))
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	rec = do(http.MethodPost, "/api/v1/services", strings.Replace(string(body), `"name":"a"`, `"name":"b"`, 1))
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
}
