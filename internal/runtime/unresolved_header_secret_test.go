package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/health"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Only the bounded reason code may be disclosed, never this provider detail.
const keyringErrorDetail = "private-keyring-detail-8ce2"

// fakeKeyring is an in-memory keyring provider; a missing name is an error,
// like the OS keychain's "secret not found".
type fakeKeyring struct {
	mu     sync.Mutex
	values map[string]string
}

func (k *fakeKeyring) CanResolve(t string) bool { return t == "keyring" }
func (k *fakeKeyring) IsAvailable() bool        { return true }
func (k *fakeKeyring) Resolve(_ context.Context, ref secret.Ref) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	v, ok := k.values[ref.Name]
	if !ok {
		return "", fmt.Errorf("%s: %w", keyringErrorDetail, secret.ErrKeyringReadMissing)
	}
	return v, nil
}
func (k *fakeKeyring) Store(_ context.Context, ref secret.Ref, v string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.values[ref.Name] = v
	return nil
}
func (k *fakeKeyring) Delete(context.Context, secret.Ref) error   { return nil }
func (k *fakeKeyring) List(context.Context) ([]secret.Ref, error) { return nil, nil }

// headerRecorder is a streamable-HTTP MCP upstream that records every request
// it receives and the headers that came with it.
type headerRecorder struct {
	next http.Handler
	mu   sync.Mutex
	seen []http.Header
}

func (h *headerRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.seen = append(h.seen, r.Header.Clone())
	h.mu.Unlock()
	h.next.ServeHTTP(w, r)
}

func (h *headerRecorder) requests() []http.Header {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]http.Header(nil), h.seen...)
}

func newHeaderRecordingUpstream(t *testing.T) (*headerRecorder, string) {
	t.Helper()
	srv := mcpserver.NewMCPServer("f9", "0.0.1", mcpserver.WithToolCapabilities(true))
	srv.AddTool(mcp.NewTool("echo", mcp.WithDescription("Echoes.")), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	rec := &headerRecorder{next: mcpserver.NewStreamableHTTPServer(srv)}
	ts := httptest.NewServer(rec)
	t.Cleanup(ts.Close)
	return rec, ts.URL
}

// Release QA F9: an unavailable ${keyring:...} in a configured upstream HTTP
// header was sent to the upstream verbatim, and health stayed green. A header,
// URL or OAuth field whose secret reference cannot be resolved must stop that
// server before any HTTP request, with an actionable missing-secret error;
// valid substitutions on the same server and unrelated servers are unaffected.
// After the secret is added, a restart of that server connects it with the
// resolved value. No secret value may reach the logs.
func TestUnresolvedHeaderSecret_RefusedBeforeAnyRequestThenRecoversOnRestart(t *testing.T) {
	t.Run("upstream restart", func(t *testing.T) {
		testUnresolvedHeaderSecret(t, func(rt *Runtime) error { return rt.RestartServer("f9-secret") })
	})
	// Storing the secret through REST / the Web UI restarts the servers that
	// reference it; a header reference was not found by that scan (F9).
	t.Run("secret stored through the API", func(t *testing.T) {
		testUnresolvedHeaderSecret(t, func(rt *Runtime) error {
			return rt.NotifySecretsChanged(context.Background(), "store", "f9-missing")
		})
	})
}

func TestSupervisorAutomaticSecretRecovery(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("automatic keyring probes require Linux Secret Service")
	}
	testUnresolvedHeaderSecret(t, func(*Runtime) error { return nil })
}

func testUnresolvedHeaderSecret(t *testing.T, restart func(*Runtime) error) {
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	const presentValue = "f9-present-value-6b1e"
	const addedValue = "f9-added-later-value-93ac"

	secretUp, secretURL := newHeaderRecordingUpstream(t)
	otherUp, otherURL := newHeaderRecordingUpstream(t)

	secretCfg := &config.ServerConfig{
		Name: "f9-secret", URL: secretURL, Protocol: "streamable-http", Enabled: true,
		Headers: map[string]string{
			"Authorization": "Bearer ${keyring:f9-missing}",
			"X-Present":     "${keyring:f9-present}",
		},
	}
	otherCfg := &config.ServerConfig{Name: "f9-other", URL: otherURL, Protocol: "streamable-http", Enabled: true}

	core, logs := observer.New(zapcore.DebugLevel)
	quarantineOff := false // admission is not under test here
	rt, err := New(&config.Config{DataDir: t.TempDir(), Listen: "127.0.0.1:0", QuarantineEnabled: &quarantineOff,
		Servers: []*config.ServerConfig{secretCfg, otherCfg}}, "", zap.New(core))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })

	keyring := &fakeKeyring{values: map[string]string{"f9-present": presentValue}}
	rt.secretResolver.Load().RegisterProvider("keyring", keyring)
	for _, c := range []*config.ServerConfig{secretCfg, otherCfg} {
		require.NoError(t, rt.storageManager.SaveUpstreamServer(c))
	}

	rt.StartBackgroundInitialization()

	// The unrelated server connects as usual.
	require.Eventually(t, func() bool {
		c, ok := rt.UpstreamManager().GetClient("f9-other")
		return ok && c.IsConnected()
	}, 15*time.Second, 50*time.Millisecond, "an unrelated server must connect")
	assert.NotEmpty(t, otherUp.requests())

	// The server with the missing secret reports it, and sent nothing.
	serverStatus := func() map[string]interface{} {
		servers, err := rt.GetAllServers()
		if err != nil {
			return nil
		}
		for _, s := range servers {
			if s["name"] == secretCfg.Name {
				return s
			}
		}
		return nil
	}
	var status map[string]interface{}
	require.Eventually(t, func() bool {
		status = serverStatus()
		le, _ := status["last_error"].(string)
		return strings.Contains(le, "f9-missing")
	}, 15*time.Second, 50*time.Millisecond, "the missing secret must be reported on the server")
	c, ok := rt.UpstreamManager().GetClient("f9-secret")
	require.True(t, ok)
	assert.False(t, c.IsConnected())
	assert.Empty(t, secretUp.requests(), "no HTTP request may be sent with an unresolved secret reference")

	lastErr, _ := status["last_error"].(string)
	assert.Contains(t, lastErr, "${keyring:f9-missing}", "the error names the reference")
	assert.Contains(t, lastErr, "Headers[Authorization]", "the error names the field")
	assert.Contains(t, lastErr, "mcpproxy secrets set f9-missing", "the error says how to fix it")
	assert.Contains(t, lastErr, "keyring_missing")
	assertRedacted := func(surface, text string) {
		t.Helper()
		for _, private := range []string{presentValue, addedValue, keyringErrorDetail, secret.ErrKeyringReadMissing.Error()} {
			assert.NotContains(t, text, private, "private keyring data in %s", surface)
		}
	}
	assertRedacted("last_error", lastErr)
	// A failed initial connection need not create an upstream event. Inspect
	// all persisted activity, including nested metadata, on both sides of recovery.
	checkActivity := func() {
		t.Helper()
		rows, total, err := rt.ListActivities(storage.ActivityFilter{Limit: 100})
		require.NoError(t, err)
		require.Len(t, rows, total)
		data, err := json.Marshal(rows)
		require.NoError(t, err)
		assertRedacted("activity log", string(data))
	}
	checkActivity()
	h, ok := status["health"].(*contracts.HealthStatus)
	require.True(t, ok, "no health on the server status: %#v", status["health"])
	assert.Equal(t, "unhealthy", h.Level, "health is not green")
	assert.Equal(t, health.StatusNeedsSecret, h.Status)
	assert.Equal(t, "Missing secret", h.Summary)
	assert.Equal(t, "f9-missing", h.Detail)
	assert.Equal(t, "set_secret", h.Action)

	// The secret becomes available after startup.
	unrelated, ok := rt.UpstreamManager().GetClient("f9-other")
	require.True(t, ok)
	require.NoError(t, keyring.Store(context.Background(), secret.Ref{Type: "keyring", Name: "f9-missing"}, addedValue))
	require.NoError(t, restart(rt))
	require.Eventually(t, func() bool {
		c, ok := rt.UpstreamManager().GetClient("f9-secret")
		return ok && c.IsConnected()
	}, 45*time.Second, 50*time.Millisecond, "after the secret is added, the server reconnects")

	stillUnrelated, ok := rt.UpstreamManager().GetClient("f9-other")
	require.True(t, ok)
	require.Same(t, unrelated, stillUnrelated)
	require.True(t, stillUnrelated.IsConnected())
	out, err := rt.UpstreamManager().CallTool(context.Background(), "f9-secret:echo", map[string]interface{}{})
	require.NoError(t, err)
	require.Contains(t, fmt.Sprint(out), "ok")
	require.Eventually(t, func() bool {
		s := serverStatus()
		h, ok := s["health"].(*contracts.HealthStatus)
		return ok && h != nil && h.Status == health.StatusReady && s["last_error"] == ""
	}, 5*time.Second, 50*time.Millisecond, "recovery must clear last_error and leave needs_secret")
	checkActivity()

	reqs := secretUp.requests()
	require.NotEmpty(t, reqs)
	for _, h := range reqs {
		assert.Equal(t, "Bearer "+addedValue, h.Get("Authorization"), "the resolved header is sent")
		assert.Equal(t, presentValue, h.Get("X-Present"), "a valid substitution is preserved")
		assert.NotContains(t, h.Get("Authorization"), "${keyring:", "never the raw reference")
	}

	assert.NotEmpty(t, logs.FilterField(zap.String("reason", "keyring_missing")).All(), "keep the safe diagnostic code")
	for _, e := range logs.All() {
		assertRedacted("logs", e.Message+" "+fmt.Sprint(e.ContextMap()))
	}
}

// Review r1: a secret change restarts the servers that reference it, and a
// restart enables a disabled server, so a disabled server is skipped.
func TestNotifySecretsChanged_LeavesDisabledServersDisabled(t *testing.T) {
	quarantineOff := false
	disabled := &config.ServerConfig{Name: "off", URL: "http://127.0.0.1:1/mcp", Protocol: "streamable-http", Enabled: false,
		Headers: map[string]string{"Authorization": "Bearer ${keyring:tok}"}}
	rt, err := New(&config.Config{DataDir: t.TempDir(), Listen: "127.0.0.1:0", QuarantineEnabled: &quarantineOff,
		Servers: []*config.ServerConfig{disabled}}, "", zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = rt.Close() })
	require.NoError(t, rt.storageManager.SaveUpstreamServer(disabled))

	require.NoError(t, rt.NotifySecretsChanged(context.Background(), "store", "tok"))
	// Restarts run in the background: the server must stay disabled.
	assert.Never(t, func() bool { return rt.Config().Servers[0].Enabled }, time.Second, 20*time.Millisecond,
		"storing a secret must not enable a disabled server")
}

func TestServerReferencesSecret_Fields(t *testing.T) {
	ref := "${keyring:tok}"
	for name, cfg := range map[string]*config.ServerConfig{
		"header": {Headers: map[string]string{"A": "Bearer " + ref}},
		"url":    {URL: "https://x/" + ref},
		"oauth":  {OAuth: &config.OAuthConfig{ClientSecret: ref}},
		"extra":  {OAuth: &config.OAuthConfig{ExtraParams: map[string]string{"k": ref}}},
		"env":    {Env: map[string]string{"T": ref}},
		"args":   {Args: []string{"--t=" + ref}},
	} {
		assert.True(t, serverReferencesSecret(cfg, ref), name)
	}
	assert.False(t, serverReferencesSecret(&config.ServerConfig{Headers: map[string]string{"A": "${keyring:other}"}}, ref))
	assert.False(t, serverReferencesSecret(nil, ref))
}
