package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
)

// secretResolverController wraps MockServerController with a real
// secret.Resolver so GET /secrets/config exercises the real
// keyring-availability probe (FR-065) instead of the always-nil resolver the
// bare mock returns.
type secretResolverController struct {
	*MockServerController
	resolver *secret.Resolver
}

func (c *secretResolverController) GetSecretResolver() *secret.Resolver {
	return c.resolver
}

func newSecretResolverTestServer(t *testing.T) *Server {
	t.Helper()
	return newSecretResolverTestServerWithResolver(t, secret.NewTestWildcardResolver())
}

func newSecretResolverTestServerWithResolver(t *testing.T, resolver *secret.Resolver) *Server {
	t.Helper()
	logger := zaptest.NewLogger(t).Sugar()
	controller := &secretResolverController{
		MockServerController: &MockServerController{},
		resolver:             resolver,
	}
	return NewServer(controller, logger, nil)
}

type configurableKeyringProvider struct {
	readAvailable  bool
	readReason     string
	writeAvailable bool
	writeReason    string
}

func (p *configurableKeyringProvider) CanResolve(secretType string) bool {
	return secretType == "keyring"
}

func (p *configurableKeyringProvider) Resolve(context.Context, secret.Ref) (string, error) {
	return "", nil
}

func (p *configurableKeyringProvider) Store(context.Context, secret.Ref, string) error {
	return nil
}

func (p *configurableKeyringProvider) Delete(context.Context, secret.Ref) error {
	return nil
}

func (p *configurableKeyringProvider) List(context.Context) ([]secret.Ref, error) {
	return nil, nil
}

func (p *configurableKeyringProvider) IsAvailable() bool {
	return p.readAvailable
}

func (p *configurableKeyringProvider) IsAvailableWithReasonContext(context.Context) (bool, string) {
	return p.readAvailable, p.readReason
}

func (p *configurableKeyringProvider) WriteGate() (bool, string) {
	return p.writeAvailable, p.writeReason
}

func (p *configurableKeyringProvider) WriteGateContext(context.Context) (bool, string) {
	return p.writeAvailable, p.writeReason
}

// TestGetConfigSecrets_KeyringAvailability pins FR-065: GET /secrets/config
// reports keyring_available and, when false, a non-empty keyring_reason — a
// CI runner has no usable OS keyring, so this also runs deterministically
// under `go test`.
func TestGetConfigSecrets_KeyringAvailability(t *testing.T) {
	t.Setenv("CI", "true")
	server := newSecretResolverTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/secrets/config", nil)
	req.Header.Set("X-API-Key", mockControllerAPIKey)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var body struct {
		Data struct {
			KeyringAvailable bool   `json:"keyring_available"`
			KeyringReason    string `json:"keyring_reason"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.False(t, body.Data.KeyringAvailable, "expected keyring unavailable in CI")
	require.NotEmpty(t, body.Data.KeyringReason, "expected a non-empty reason")
}

// TestGetConfigSecrets_ReportsReadAndWriteGatesSeparately ensures the handler
// does not overwrite the read snapshot with the deterministic write gate or
// swap the two reasons. An idle-but-readable platform can report a failed
// read probe while still permitting an explicit write.
func TestGetConfigSecrets_ReportsReadAndWriteGatesSeparately(t *testing.T) {
	provider := &configurableKeyringProvider{
		readAvailable:  false,
		readReason:     "read probe unavailable",
		writeAvailable: true,
		writeReason:    "",
	}
	resolver := secret.NewTestWildcardResolver()
	resolver.RegisterProvider("keyring", provider)
	server := newSecretResolverTestServerWithResolver(t, resolver)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/secrets/config", nil)
	req.Header.Set("X-API-Key", mockControllerAPIKey)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var body struct {
		Data struct {
			KeyringAvailable     bool   `json:"keyring_available"`
			KeyringReason        string `json:"keyring_reason"`
			KeyringReadAvailable bool   `json:"keyring_read_available"`
			KeyringReadReason    string `json:"keyring_read_reason"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.True(t, body.Data.KeyringAvailable, "write gate should allow explicit writes")
	require.Empty(t, body.Data.KeyringReason)
	require.False(t, body.Data.KeyringReadAvailable)
	require.Equal(t, "read probe unavailable", body.Data.KeyringReadReason)
}

// TestGetConfigSecrets_ContextWriteGateCanRefuseDespiteRead proves the handler
// uses the context-aware Linux absence gate without overwriting read status.
func TestGetConfigSecrets_ContextWriteGateCanRefuseDespiteRead(t *testing.T) {
	provider := &configurableKeyringProvider{
		readAvailable:  true,
		readReason:     "",
		writeAvailable: false,
		writeReason:    "no OS keyring service is available on this session",
	}
	resolver := secret.NewTestWildcardResolver()
	resolver.RegisterProvider("keyring", provider)
	server := newSecretResolverTestServerWithResolver(t, resolver)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/secrets/config", nil)
	req.Header.Set("X-API-Key", mockControllerAPIKey)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var body struct {
		Data struct {
			KeyringAvailable     bool   `json:"keyring_available"`
			KeyringReason        string `json:"keyring_reason"`
			KeyringReadAvailable bool   `json:"keyring_read_available"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.True(t, body.Data.KeyringReadAvailable)
	require.False(t, body.Data.KeyringAvailable)
	require.Equal(t, "no OS keyring service is available on this session", body.Data.KeyringReason)
}
