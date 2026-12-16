package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/cliclient"
)

// GH #2282: `--no-browser`, and HEADLESS in the CLI's own environment, ask
// for a login that opens no browser.
func TestLoginNoBrowser_FlagAndEnv(t *testing.T) {
	t.Setenv("HEADLESS", "")
	assert.False(t, loginNoBrowser(false), "neither: today's behaviour")
	assert.True(t, loginNoBrowser(true), "--no-browser")

	t.Setenv("HEADLESS", "true")
	assert.True(t, loginNoBrowser(false), "HEADLESS set on the CLI")
}

func TestAuthLogin_NoBrowserFlagRegistered(t *testing.T) {
	f := authLoginCmd.Flags().Lookup("no-browser")
	require.NotNil(t, f)
	assert.Equal(t, "false", f.DefValue)
}

// loginRecordingDaemon answers the endpoints `auth login` touches and records
// every login request body.
type loginRecordingDaemon struct {
	srv           *httptest.Server
	mu            sync.Mutex
	bodies        []string
	browserOpened bool
}

func newLoginRecordingDaemon(t *testing.T, servers []interface{}, browserOpened bool) *loginRecordingDaemon {
	t.Helper()
	d := &loginRecordingDaemon{browserOpened: browserOpened}
	d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/status":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "data": map[string]interface{}{}})
		case r.URL.Path == "/api/v1/servers":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "data": map[string]interface{}{"servers": servers}})
		case r.URL.Path == "/api/v1/diagnostics":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "data": map[string]interface{}{}})
		case strings.HasSuffix(r.URL.Path, "/login"):
			b, _ := io.ReadAll(r.Body)
			d.mu.Lock()
			d.bodies = append(d.bodies, string(b))
			d.mu.Unlock()
			resp := map[string]interface{}{
				"success": true, "server_name": "alpha",
				"auth_url":       "https://auth.example.invalid/authorize?state=s1",
				"browser_opened": d.browserOpened,
			}
			if !d.browserOpened {
				resp["browser_error"] = "no browser opened: the login asked for none"
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "data": resp})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(d.srv.Close)
	return d
}

func (d *loginRecordingDaemon) loginBodies() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.bodies...)
}

func loginBodyNoBrowser(t *testing.T, body string) bool {
	t.Helper()
	if body == "" {
		return false
	}
	var req struct {
		NoBrowser bool `json:"no_browser"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &req), body)
	return req.NoBrowser
}

// The daemon path carries the request to the daemon and prints the URL
// without claiming a browser opened or failed.
func TestAuthLoginDaemon_NoBrowserReachesDaemon(t *testing.T) {
	d := newLoginRecordingDaemon(t, []interface{}{map[string]interface{}{"name": "alpha"}}, false)
	client := cliclient.NewClient(d.srv.URL, zap.NewNop().Sugar())

	var err error
	out := captureStdoutOf(t, func() {
		_ = captureStderrText(func() { err = runAuthLoginClientMode(context.Background(), client, "alpha", true) })
	})
	require.NoError(t, err)
	bodies := d.loginBodies()
	require.Len(t, bodies, 1)
	assert.True(t, loginBodyNoBrowser(t, bodies[0]))
	assert.Contains(t, out, "https://auth.example.invalid/authorize?state=s1")
	assert.NotContains(t, out, "If the browser did not open")
	assert.NotContains(t, out, "Could not open a browser")
}

// Without the request the CLI sends what it sent before: no body at all, so
// any daemon, old or new, does today's login.
func TestAuthLoginDaemon_DefaultSendsNoBody(t *testing.T) {
	d := newLoginRecordingDaemon(t, []interface{}{map[string]interface{}{"name": "alpha"}}, true)
	client := cliclient.NewClient(d.srv.URL, zap.NewNop().Sugar())

	_ = captureStdoutOf(t, func() {
		_ = captureStderrText(func() {
			require.NoError(t, runAuthLoginClientMode(context.Background(), client, "alpha", false))
		})
	})
	bodies := d.loginBodies()
	require.Len(t, bodies, 1)
	assert.Empty(t, bodies[0])
}

// `--all` asks the same for every server it signs in, and says so up front
// instead of warning about browser tabs.
func TestAuthLoginAll_NoBrowserReachesDaemonForEachServer(t *testing.T) {
	prevForce := authForce
	authForce = true
	t.Cleanup(func() { authForce = prevForce })

	login := map[string]interface{}{"action": "login"}
	d := newLoginRecordingDaemon(t, []interface{}{
		map[string]interface{}{"name": "alpha", "health": login},
		map[string]interface{}{"name": "beta", "health": login},
	}, false)
	client := cliclient.NewClient(d.srv.URL, zap.NewNop().Sugar())

	var err error
	out := captureStdoutOf(t, func() { err = runAuthLoginAllClient(context.Background(), client, true) })
	require.NoError(t, err)
	bodies := d.loginBodies()
	require.Len(t, bodies, 2)
	for _, b := range bodies {
		assert.True(t, loginBodyNoBrowser(t, b))
	}
	assert.NotContains(t, out, "browser tabs")
	assert.Contains(t, out, "https://auth.example.invalid/authorize?state=s1")
}

// An older daemon ignores the request and opens a browser: the CLI says so
// and how to keep it closed, instead of pretending nothing opened.
func TestPrintDaemonOAuthLoginResult_NoBrowserIgnoredByOlderDaemon(t *testing.T) {
	var out bytes.Buffer
	printDaemonOAuthLoginResult(&out, "github", &cliclient.OAuthLoginResult{
		AuthURL: "https://auth.example.com/authorize?state=abc", BrowserOpened: true,
	}, true)
	got := out.String()
	assert.Contains(t, got, "opened a browser anyway")
	assert.Contains(t, got, "HEADLESS")
	assert.Contains(t, got, "https://auth.example.com/authorize?state=abc")
}

func TestPrintDaemonOAuthLoginResult_NoBrowser(t *testing.T) {
	var out bytes.Buffer
	printDaemonOAuthLoginResult(&out, "github", &cliclient.OAuthLoginResult{
		AuthURL: "https://auth.example.com/authorize?state=abc", BrowserError: "no browser opened: the login asked for none",
	}, true)
	got := out.String()
	assert.Contains(t, got, "Open this URL")
	assert.Contains(t, got, "https://auth.example.com/authorize?state=abc")
	assert.NotContains(t, got, "Could not open a browser")
	assert.NotContains(t, got, "If the browser did not open")
}
