package managed

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
)

type oneSecret string

func (s oneSecret) CanResolve(t string) bool { return t == "keyring" }
func (s oneSecret) IsAvailable() bool        { return true }
func (s oneSecret) Resolve(context.Context, secret.Ref) (string, error) {
	return string(s), nil
}
func (s oneSecret) Store(context.Context, secret.Ref, string) error { return nil }
func (s oneSecret) Delete(context.Context, secret.Ref) error        { return nil }
func (s oneSecret) List(context.Context) ([]secret.Ref, error)      { return nil, nil }

// Issue #2396: last_error feeds health detail, REST and SSE. An upstream that
// echoes a secret-backed header must not put its value there.
func TestLastError_OmitsSecretBackedHeaderValue(t *testing.T) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	const value = "opaque-blue-kettle-77"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, "refused for %s", r.Header.Get("X-Api-Token"))
	}))
	t.Cleanup(srv.Close)

	resolver := secret.NewResolver()
	resolver.RegisterProvider("keyring", oneSecret(value))
	cfg := &config.ServerConfig{Name: "echo", URL: srv.URL, Protocol: "http", Enabled: true,
		Headers: map[string]string{"X-Api-Token": "${keyring:opaque}"}}
	mc, err := NewClient("echo", cfg, zap.NewNop(), nil, &config.Config{}, nil, resolver)
	require.NoError(t, err)
	t.Cleanup(func() { _ = mc.Disconnect() })

	require.Error(t, mc.Connect(t.Context()))
	last := mc.GetLastError()
	require.Error(t, last)
	require.Contains(t, last.Error(), "refused for")
	require.NotContains(t, last.Error(), value)
	require.NotContains(t, fmt.Sprint(mc.GetConnectionStatus()), value)
}
