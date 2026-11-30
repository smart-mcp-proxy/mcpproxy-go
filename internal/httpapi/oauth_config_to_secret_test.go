package httpapi

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
)

// memoryKeyring stands in for the OS keyring.
type memoryKeyring map[string]string

func (k memoryKeyring) CanResolve(t string) bool { return t == secret.SecretTypeKeyring }
func (k memoryKeyring) Resolve(_ context.Context, ref secret.Ref) (string, error) {
	return k[ref.Name], nil
}
func (k memoryKeyring) Store(_ context.Context, ref secret.Ref, v string) error {
	k[ref.Name] = v
	return nil
}
func (k memoryKeyring) Delete(_ context.Context, ref secret.Ref) error {
	delete(k, ref.Name)
	return nil
}
func (k memoryKeyring) List(context.Context) ([]secret.Ref, error) { return nil, nil }
func (k memoryKeyring) IsAvailable() bool                          { return true }

type keyringPatchController struct {
	*mockPatchServerController
	resolver *secret.Resolver
}

func (c *keyringPatchController) GetSecretResolver() *secret.Resolver { return c.resolver }

// POST config-to-secret with scope "oauth" stores the client secret in the
// keyring and sends the whole live oauth block back with only the secret
// replaced by its reference (an oauth block in an update replaces the stored
// one, so a partial block would drop the other settings).
func TestHandleConvertConfigToSecret_OAuthClientSecret(t *testing.T) {
	keyring := memoryKeyring{}
	resolver := secret.NewTestWildcardResolver()
	resolver.RegisterProvider(secret.SecretTypeKeyring, keyring)
	existing := &config.ServerConfig{
		Name: "synapbus", URL: "https://mcp.example.com/mcp", Protocol: "http", Enabled: true,
		OAuth: &config.OAuthConfig{ClientID: "client", ClientSecret: "s3cret", Scopes: []string{"read"}},
	}
	ctrl := &keyringPatchController{
		mockPatchServerController: &mockPatchServerController{apiKey: "test-key", existingServer: existing},
		resolver:                  resolver,
	}
	srv := NewServer(ctrl, zap.NewNop().Sugar(), nil)

	body := `{"scope": "oauth", "key": "client_secret", "secret_name": "synapbus-oauth-client-secret"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/servers/synapbus/config-to-secret", bytes.NewReader([]byte(body)))
	req.Header.Set("X-API-Key", "test-key")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `${keyring:synapbus-oauth-client-secret}`)
	assert.NotContains(t, w.Body.String(), "s3cret")
	assert.Equal(t, "s3cret", keyring["synapbus-oauth-client-secret"])
	require.NotNil(t, ctrl.capturedUpdates)
	require.NotNil(t, ctrl.capturedUpdates.OAuth)
	assert.Equal(t, config.OAuthConfig{
		ClientID: "client", ClientSecret: "${keyring:synapbus-oauth-client-secret}", Scopes: []string{"read"},
	}, *ctrl.capturedUpdates.OAuth)
	assert.Equal(t, "s3cret", existing.OAuth.ClientSecret, "the live entry is not written through")
}

func TestHandleConvertConfigToSecret_OAuthValidation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		oauth      *config.OAuthConfig
		body       string
		wantStatus int
		wantInBody string
	}{
		{"other oauth key", &config.OAuthConfig{ClientSecret: "s"}, `{"scope": "oauth", "key": "client_id", "secret_name": "n"}`, 400, "client_secret"},
		{"no oauth block", nil, `{"scope": "oauth", "key": "client_secret", "secret_name": "n"}`, 404, "client_secret"},
		{"no secret", &config.OAuthConfig{ClientID: "c"}, `{"scope": "oauth", "key": "client_secret", "secret_name": "n"}`, 400, "no value to store"},
		{"already a reference", &config.OAuthConfig{ClientSecret: "${keyring:x}"}, `{"scope": "oauth", "key": "client_secret", "secret_name": "n"}`, 400, "already a reference"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := &mockPatchServerController{apiKey: "test-key", existingServer: &config.ServerConfig{
				Name: "synapbus", URL: "https://mcp.example.com/mcp", Protocol: "http", Enabled: true, OAuth: tc.oauth,
			}}
			srv := NewServer(ctrl, zap.NewNop().Sugar(), nil)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/servers/synapbus/config-to-secret", bytes.NewReader([]byte(tc.body)))
			req.Header.Set("X-API-Key", "test-key")
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)
			require.Equal(t, tc.wantStatus, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), tc.wantInBody)
			assert.Nil(t, ctrl.capturedUpdates)
		})
	}
}
