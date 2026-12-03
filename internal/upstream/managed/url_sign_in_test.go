package managed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/secret"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/core"
)

func signInErrID(id, url string) error {
	return fmt.Errorf("CallTool failed for 'x': %w", mcp.URLElicitationRequiredError{Elicitations: []mcp.ElicitationParams{
		{Mode: mcp.ElicitationModeURL, ElicitationID: id, URL: url, Message: "Sign in to Example."},
	}})
}

func signInErr(url string) error { return signInErrID("e1", url) }

func TestFirstURLElicitation(t *testing.T) {
	el, ok := firstURLElicitation(signInErr("https://example.com/login"))
	require.True(t, ok)
	assert.Equal(t, "https://example.com/login", el.URL)

	form := fmt.Errorf("x: %w", mcp.URLElicitationRequiredError{Elicitations: []mcp.ElicitationParams{
		{Mode: mcp.ElicitationModeForm, ElicitationID: "e1", URL: "https://example.com/login"},
	}})
	for _, err := range []error{
		nil,
		errors.New("URL elicitation required"), // text only, no typed error
		form,                                    // not URL mode
		signInErr("file:///etc/passwd"),
		signInErr("javascript:alert(1)"),
		signInErr("/relative"),
		signInErr("https://github.com@evil.example/"), // reads as GitHub, opens evil.example
		signInErr("http://example.com/login"),         // plain http off the machine
		mcp.URLElicitationRequiredError{},             // no elicitations
	} {
		_, ok := firstURLElicitation(err)
		assert.False(t, ok, "%v", err)
	}
}

func TestDisplayMessage(t *testing.T) {
	assert.Equal(t, "Sign in. [31mThen retry. evil", displayMessage(" Sign in.\n\x1b[31mThen\x1b  retry.\t\u202eevil"))
	long := displayMessage(strings.Repeat("é", maxSignInMessage+10))
	assert.Equal(t, maxSignInMessage+1, len([]rune(long)))
	assert.True(t, strings.HasSuffix(long, "…"))
}

func pending(mc *Client) bool { u, _ := mc.PendingURLSignIn(); return u != "" }

// TestURLSignIn_ClearRules: a success clears only what it proves (the refused
// tool, or tools/list); a completion for any elicitation id the sign-in used
// ends it, even after the server minted a new one.
func TestURLSignIn_ClearRules(t *testing.T) {
	mc := newTestClientForOAuth(t)

	mc.recordURLSignIn(signInErr("https://example.com/a"), "files")
	url, msg := mc.PendingURLSignIn()
	assert.Equal(t, "https://example.com/a", url)
	assert.Equal(t, "Sign in to Example.", msg)

	mc.recordURLSignIn(errors.New("boom"), "files")
	assert.True(t, pending(mc), "another error leaves the sign-in pending")

	mc.recordURLSignIn(signInErr("https://example.com/a"), "mail")
	mc.signInSucceeded("echo")
	assert.True(t, pending(mc), "a tool that never asked for the sign-in proves nothing")
	mc.signInSucceeded("")
	assert.True(t, pending(mc), "a tools/list success says nothing about refused tools")
	mc.signInSucceeded("files")
	assert.True(t, pending(mc), "mail is still refused")
	mc.signInSucceeded("mail")
	assert.False(t, pending(mc), "every refused tool now works")

	mc.recordURLSignIn(signInErr("https://example.com/b"), "")
	mc.signInSucceeded("files")
	assert.True(t, pending(mc), "a tool call says nothing about a refused tools/list")
	mc.signInSucceeded("")
	assert.False(t, pending(mc), "a tools/list success lifts a refused tools/list")

	mc.recordURLSignIn(signInErrID("e1", "https://example.com/c"), "files")
	mc.recordURLSignIn(signInErrID("e2", "https://example.com/c"), "files")
	mc.elicitationCompleted("other")
	assert.True(t, pending(mc), "a completion for another elicitation leaves it pending")
	mc.elicitationCompleted("e1")
	assert.False(t, pending(mc), "the completion for the first id still counts after a new one")
}

// TestURLSignIn_OpensOnlyTheConfirmedURL: the URL opens only for a caller
// that echoes it; otherwise the error names it for the caller to show.
func TestURLSignIn_OpensOnlyTheConfirmedURL(t *testing.T) {
	mc := newTestClientForOAuth(t)
	cc, err := core.NewClientWithOptions("s", &config.ServerConfig{Name: "s", Command: "unused"}, zap.NewNop(), nil, &config.Config{}, nil, false, secret.NewTestWildcardResolver())
	require.NoError(t, err)
	mc.coreClient = cc
	var opened []string
	t.Cleanup(core.SetBrowserStartForTest(func(c *exec.Cmd) error { opened = c.Args; return nil }))

	_, ok, err := mc.StartURLSignIn("")
	assert.False(t, ok, "no sign-in pending: the login falls through to OAuth")
	assert.NoError(t, err)

	mc.recordURLSignIn(signInErr("https://example.com/login"), "files")
	for _, confirmed := range []string{"", "https://example.com/other"} {
		res, ok, err := mc.StartURLSignIn(confirmed)
		assert.True(t, ok)
		assert.Nil(t, res)
		require.ErrorIs(t, err, core.ErrSignInNotConfirmed)
		assert.Contains(t, err.Error(), "https://example.com/login")
	}
	assert.Empty(t, opened, "nothing opens without the confirmed URL")

	res, ok, err := mc.StartURLSignIn("https://example.com/login")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "https://example.com/login", res.AuthURL)
	if res.BrowserOpened {
		assert.Contains(t, opened, "https://example.com/login")
	} else { // HEADLESS set in the environment
		assert.Contains(t, res.BrowserError, "HEADLESS")
	}
	assert.False(t, mc.signInRecheck.Load(), "a refused tool call needs no relisting")
}

// signInListUpstream is a streamable-HTTP MCP server whose tools/list answers
// -32042 (a new elicitation id each time) until signedIn is set.
func signInListUpstream(t *testing.T, signedIn *atomic.Bool, lists *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := mcpserver.NewMCPServer("signin-list", "1", mcpserver.WithToolCapabilities(true))
	srv.AddTool(mcp.NewTool("files"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	inner := mcpserver.NewStreamableHTTPServer(srv)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if json.Unmarshal(body, &req) == nil && req.Method == "tools/list" {
				n := lists.Add(1)
				if !signedIn.Load() {
					refusal := mcp.URLElicitationRequiredError{Elicitations: []mcp.ElicitationParams{{
						Mode: mcp.ElicitationModeURL, ElicitationID: fmt.Sprintf("e%d", n),
						URL: "https://example.com/connect", Message: "Connect your Example account.",
					}}}.JSONRPCError()
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": refusal.Error})
					return
				}
			}
		}
		inner.ServeHTTP(w, r)
	}))
}

func connectSignInClient(t *testing.T, url string) *Client {
	t.Helper()
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	cfg := &config.ServerConfig{Name: "s", Protocol: "streamable-http", URL: url, Enabled: true}
	mc, err := NewClient("s", cfg, zap.NewNop(), nil, &config.Config{}, nil, secret.NewTestWildcardResolver())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	require.NoError(t, mc.Connect(ctx))
	t.Cleanup(func() { _ = mc.Disconnect() })
	return mc
}

// TestURLSignIn_RecheckThroughRealListTools: after the user opens a sign-in
// tools/list was refused for, tools/list (the real ListTools path) is sent
// again until the upstream lets it through, although every refusal carries a
// new elicitation id.
func TestURLSignIn_RecheckThroughRealListTools(t *testing.T) {
	prevEvery := signInRecheckEvery
	signInRecheckEvery = 50 * time.Millisecond
	t.Cleanup(func() { signInRecheckEvery = prevEvery })
	t.Cleanup(core.SetBrowserStartForTest(func(*exec.Cmd) error { return nil }))

	var signedIn atomic.Bool
	var lists atomic.Int32
	hs := signInListUpstream(t, &signedIn, &lists)
	defer closeHTTPFixture(hs)
	mc := connectSignInClient(t, hs.URL)
	var tools atomic.Int32
	mc.toolDiscoveryCallback = func(ctx context.Context, _ string) error {
		list, err := mc.ListTools(ctx)
		tools.Store(int32(len(list)))
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := mc.ListTools(ctx)
	require.Error(t, err)
	url, _ := mc.PendingURLSignIn()
	require.Equal(t, "https://example.com/connect", url)

	_, ok, err := mc.StartURLSignIn(url)
	require.NoError(t, err)
	require.True(t, ok)
	time.AfterFunc(400*time.Millisecond, func() { signedIn.Store(true) })

	require.Eventually(t, func() bool { return !pending(mc) && !mc.signInRecheck.Load() }, 5*time.Second, 20*time.Millisecond)
	assert.EqualValues(t, 1, tools.Load(), "the tools are listed once the user signed in")
	assert.GreaterOrEqual(t, lists.Load(), int32(4), "refused several times before the sign-in, then let through")
}

// TestURLSignIn_FromRealUpstream runs the signal over a real MCP connection:
// a tool refused with -32042 marks the server, and the server's
// notifications/elicitation/complete lifts it, whether it arrives on a
// request's response stream or on the standalone GET stream.
func TestURLSignIn_FromRealUpstream(t *testing.T) {
	srv := mcpserver.NewMCPServer("signin-up", "1", mcpserver.WithToolCapabilities(true))
	srv.AddTool(mcp.NewTool("files"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, mcp.URLElicitationRequiredError{Elicitations: []mcp.ElicitationParams{{
			Mode: mcp.ElicitationModeURL, ElicitationID: "e1", URL: "https://example.com/connect", Message: "Connect your Example account.",
		}}}
	})
	srv.AddTool(mcp.NewTool("done"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		_ = srv.SendNotificationToClient(ctx, string(mcp.MethodNotificationElicitationComplete), map[string]any{"elicitationId": "e1"})
		return nil, errors.New("still failing") // only the notification may lift the sign-in
	})
	hs := httptest.NewServer(mcpserver.NewStreamableHTTPServer(srv))
	defer closeHTTPFixture(hs)
	mc := connectSignInClient(t, hs.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	_, err := mc.CallTool(ctx, "files", nil)
	require.Error(t, err)
	url, msg := mc.PendingURLSignIn()
	assert.Equal(t, "https://example.com/connect", url)
	assert.Equal(t, "Connect your Example account.", msg)
	assert.True(t, mc.IsConnected(), "a sign-in request is not a connection failure")

	_, err = mc.CallTool(ctx, "done", nil)
	require.Error(t, err)
	require.Eventually(t, func() bool { return !pending(mc) }, 5*time.Second, 10*time.Millisecond)
	assert.False(t, strings.Contains(fmt.Sprint(mc.GetLastError()), "elicitation"))

	// The GET stream: a notification sent outside any request.
	_, err = mc.CallTool(ctx, "files", nil)
	require.Error(t, err)
	require.True(t, pending(mc))
	require.Eventually(t, func() bool {
		srv.SendNotificationToAllClients(string(mcp.MethodNotificationElicitationComplete), map[string]any{"elicitationId": "e1"})
		return !pending(mc)
	}, 5*time.Second, 100*time.Millisecond)
}
