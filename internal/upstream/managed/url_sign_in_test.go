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
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

func signInErrID(id, url string) error {
	return fmt.Errorf("CallTool failed for 'x': %w", mcp.URLElicitationRequiredError{Elicitations: []mcp.ElicitationParams{
		{Mode: mcp.ElicitationModeURL, ElicitationID: id, URL: url, Message: "Sign in to Example."},
	}})
}

func signInErr(url string) error { return signInErrID("e1", url) }

func TestURLElicitations(t *testing.T) {
	two := fmt.Errorf("x: %w", mcp.URLElicitationRequiredError{Elicitations: []mcp.ElicitationParams{
		{Mode: mcp.ElicitationModeURL, ElicitationID: "a", URL: "https://example.com/a"},
		{Mode: mcp.ElicitationModeForm, ElicitationID: "f", URL: "https://example.com/form"},
		{Mode: mcp.ElicitationModeURL, ElicitationID: "u", URL: "https://github.com@evil.example/"},
		{Mode: mcp.ElicitationModeURL, ElicitationID: "b", URL: "https://example.com/b"},
	}})
	els := urlElicitations(two)
	require.Len(t, els, 2, "form mode and unsafe URLs are dropped, the rest kept in order")
	assert.Equal(t, "a", els[0].ElicitationID)
	assert.Equal(t, "b", els[1].ElicitationID)

	for _, err := range []error{
		nil,
		errors.New("URL elicitation required"), // text only, no typed error
		signInErr("file:///etc/passwd"),
		signInErr("javascript:alert(1)"),
		signInErr("/relative"),
		signInErr("http://example.com/login"), // plain http off the machine
		signInErr("https://g\u0456thub.com/"), // Cyrillic i
		mcp.URLElicitationRequiredError{},     // no elicitations
	} {
		assert.Empty(t, urlElicitations(err), "%v", err)
	}
}

func TestDisplayMessage(t *testing.T) {
	assert.Equal(t, "Sign in. [31mThen retry. evil", displayMessage(" Sign in.\n\x1b[31mThen\x1b  retry.\t\u202eevil"))
	long := displayMessage(strings.Repeat("é", maxSignInMessage+10))
	assert.Equal(t, maxSignInMessage+1, len([]rune(long)))
	assert.True(t, strings.HasSuffix(long, "…"))
}

func pending(mc *Client) bool { u, _ := mc.PendingURLSignIn(); return u != "" }

func listed(names ...string) []*config.ToolMetadata {
	out := make([]*config.ToolMetadata, 0, len(names))
	for _, n := range names {
		out = append(out, &config.ToolMetadata{Name: n})
	}
	return out
}

// TestURLSignIn_ClearRules: a success clears only what it proves (the refused
// tool, or tools/list); a tool the list no longer has stops holding it; a
// completion for any elicitation id the page used ends it.
func TestURLSignIn_ClearRules(t *testing.T) {
	mc := newTestClientForOAuth(t)

	mc.recordURLSignIn(signInErr("https://example.com/a"), "files")
	url, msg := mc.PendingURLSignIn()
	assert.Equal(t, "https://example.com/a", url)
	assert.Equal(t, "Sign in to Example.", msg)

	mc.recordURLSignIn(errors.New("boom"), "files")
	assert.True(t, pending(mc), "another error leaves the sign-in pending")

	mc.recordURLSignIn(signInErr("https://example.com/a"), "mail")
	mc.toolSucceeded("echo")
	assert.True(t, pending(mc), "a tool that never asked for the sign-in proves nothing")
	mc.listSucceeded(listed("files", "mail", "echo"))
	assert.True(t, pending(mc), "a tools/list success says nothing about refused tools it still lists")
	mc.toolSucceeded("files")
	assert.True(t, pending(mc), "mail is still refused")
	mc.toolSucceeded("mail")
	assert.False(t, pending(mc), "every refused tool now works")

	mc.recordURLSignIn(signInErr("https://example.com/a"), "files")
	mc.listSucceeded(listed("echo"))
	assert.False(t, pending(mc), "a refused tool the server no longer lists stops holding it")

	mc.recordURLSignIn(signInErr("https://example.com/b"), "")
	mc.toolSucceeded("files")
	assert.True(t, pending(mc), "a tool call says nothing about a refused tools/list")
	mc.listSucceeded(nil)
	assert.False(t, pending(mc), "a tools/list success lifts a refused tools/list")

	mc.recordURLSignIn(signInErrID("e1", "https://example.com/c"), "files")
	mc.recordURLSignIn(signInErrID("e2", "https://example.com/c"), "files")
	mc.elicitationCompleted("other")
	assert.True(t, pending(mc), "a completion for another elicitation leaves it pending")
	mc.elicitationCompleted("e1")
	assert.False(t, pending(mc), "the completion for the first id still counts after a new one")
}

// TestURLSignIn_EveryPageMustComplete: a refusal can name several pages; they
// are shown one at a time and the sign-in ends only when all are done.
func TestURLSignIn_EveryPageMustComplete(t *testing.T) {
	mc := newTestClientForOAuth(t)
	mc.recordURLSignIn(fmt.Errorf("x: %w", mcp.URLElicitationRequiredError{Elicitations: []mcp.ElicitationParams{
		{Mode: mcp.ElicitationModeURL, ElicitationID: "a", URL: "https://example.com/a", Message: "First"},
		{Mode: mcp.ElicitationModeURL, ElicitationID: "b", URL: "https://example.com/b", Message: "Second"},
	}}), "files")

	url, msg := mc.PendingURLSignIn()
	assert.Equal(t, "https://example.com/a", url)
	assert.Equal(t, "First", msg)
	mc.elicitationCompleted("b")
	url, _ = mc.PendingURLSignIn()
	assert.Equal(t, "https://example.com/a", url, "the first page is still to do")
	mc.elicitationCompleted("a")
	assert.False(t, pending(mc), "both pages done")

	mc.recordURLSignIn(fmt.Errorf("x: %w", mcp.URLElicitationRequiredError{Elicitations: []mcp.ElicitationParams{
		{Mode: mcp.ElicitationModeURL, ElicitationID: "a", URL: "https://example.com/a", Message: "First"},
		{Mode: mcp.ElicitationModeURL, ElicitationID: "b", URL: "https://example.com/b", Message: "Second"},
	}}), "files")
	mc.recordURLSignIn(signInErrID("b2", "https://example.com/b"), "files")
	url, msg = mc.PendingURLSignIn()
	assert.Equal(t, "https://example.com/b", url, "a refusal naming only b means a was finished, with no completion sent")
	assert.Equal(t, "Sign in to Example.", msg)
	mc.recordURLSignIn(signInErrID("a2", "https://example.com/a"), "files")
	url, _ = mc.PendingURLSignIn()
	assert.Equal(t, "https://example.com/a", url, "asked for again, a is back")
	mc.elicitationCompleted("a2")
	assert.False(t, pending(mc), "b was not named by the latest refusal either")
}

// TestURLSignIn_OnlyWhileConnectedAndOAuthFine: a stale sign-in never stands
// in for the server's own OAuth login or for a reconnect.
func TestURLSignIn_OnlyWhileConnectedAndOAuthFine(t *testing.T) {
	mc := newTestClientForOAuth(t)
	mc.recordURLSignIn(signInErr("https://example.com/a"), "files")
	require.True(t, pending(mc))

	mc.oauthCallRequired.Store(true)
	assert.False(t, pending(mc), "OAuth goes first")
	_, ok, err := mc.StartURLSignIn("https://example.com/a")
	assert.False(t, ok, "the login falls through to OAuth")
	assert.NoError(t, err)
	mc.oauthCallRequired.Store(false)

	mc.StateManager.TransitionTo(types.StateDisconnected)
	assert.False(t, pending(mc), "a disconnected server has no sign-in to offer")
}

// TestURLSignIn_ChangedCallback: the callback runs only when the page shown
// appears, changes or goes away.
func TestURLSignIn_ChangedCallback(t *testing.T) {
	mc := newTestClientForOAuth(t)
	var calls atomic.Int32
	mc.SetSignInChangedCallback(func() { calls.Add(1) })

	mc.recordURLSignIn(signInErrID("e1", "https://example.com/a"), "files")
	assert.EqualValues(t, 1, calls.Load(), "appeared")
	mc.recordURLSignIn(signInErrID("e2", "https://example.com/a"), "mail")
	mc.recordURLSignIn(errors.New("boom"), "files")
	mc.toolSucceeded("files")
	assert.EqualValues(t, 1, calls.Load(), "same page shown: no change")
	mc.recordURLSignIn(signInErrID("b", "https://example.com/b"), "files")
	mc.elicitationCompleted("e1")
	assert.EqualValues(t, 2, calls.Load(), "page a done, page b shown")
	mc.resetURLSignIn()
	assert.EqualValues(t, 3, calls.Load(), "went away")
	mc.resetURLSignIn()
	assert.EqualValues(t, 3, calls.Load(), "nothing to forget")
}

// TestURLSignIn_RefusedToolsDropAfterOpening: a tools/call cannot be probed, so
// after the user opened the page refused tools stop holding the sign-in; a
// refusal after the opening keeps it.
func TestURLSignIn_RefusedToolsDropAfterOpening(t *testing.T) {
	prev := dropToolsAfter
	dropToolsAfter = 50 * time.Millisecond
	t.Cleanup(func() { dropToolsAfter = prev })
	t.Cleanup(core.SetBrowserStartForTest(func(*exec.Cmd) error { return nil }))
	mc := newTestClientForOAuth(t)
	cc, err := core.NewClientWithOptions("s", &config.ServerConfig{Name: "s", Command: "unused"}, zap.NewNop(), nil, &config.Config{}, nil, false, secret.NewTestWildcardResolver())
	require.NoError(t, err)
	mc.coreClient = cc

	mc.recordURLSignIn(signInErr("https://example.com/a"), "files")
	_, _, err = mc.StartURLSignIn("https://example.com/a")
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !pending(mc) }, 2*time.Second, 10*time.Millisecond)

	mc.recordURLSignIn(signInErr("https://example.com/a"), "files")
	_, _, err = mc.StartURLSignIn("https://example.com/a")
	require.NoError(t, err)
	mc.recordURLSignIn(signInErr("https://example.com/a"), "files") // refused again after opening
	time.Sleep(4 * dropToolsAfter)
	assert.True(t, pending(mc), "a newer refusal is not dropped")

	mc.recordURLSignIn(signInErr("https://example.com/b"), "")
	mc.signInRecheck.Store(true) // no upstream to relist here
	_, _, err = mc.StartURLSignIn("https://example.com/b")
	require.NoError(t, err)
	time.Sleep(4 * dropToolsAfter)
	assert.True(t, pending(mc), "a refused tools/list is never dropped by time")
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
	var tools, discoveries atomic.Int32
	mc.toolDiscoveryCallback = func(ctx context.Context, _ string) error {
		discoveries.Add(1)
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
	require.Eventually(t, func() bool { return URLSignInInProgress(mc.GetConfig().Name) }, 2*time.Second, 10*time.Millisecond,
		"a started sign-in holds a quarantined server's inspection exemption")
	time.AfterFunc(400*time.Millisecond, func() { signedIn.Store(true) })

	require.Eventually(t, func() bool { return !pending(mc) && !mc.signInRecheck.Load() && tools.Load() == 1 }, 5*time.Second, 20*time.Millisecond)
	assert.False(t, URLSignInInProgress(mc.GetConfig().Name), "and lets it go once the tools come through")
	refusedUntil := lists.Load()
	assert.GreaterOrEqual(t, refusedUntil, int32(4), "refused several times before the sign-in, then let through")
	time.Sleep(200 * time.Millisecond)
	assert.EqualValues(t, 1, discoveries.Load(), "the tools are re-indexed once, after the recheck's own list went through")
	assert.Equal(t, refusedUntil, lists.Load(), "nothing lists again after that")
}

// TestURLSignIn_ResetBeforeReady: Connect forgets the old sign-in before the
// client turns Ready, so a refusal recorded on the way to Ready (the first
// tools/list) survives.
func TestURLSignIn_ResetBeforeReady(t *testing.T) {
	var signedIn atomic.Bool
	signedIn.Store(true)
	var lists atomic.Int32
	hs := signInListUpstream(t, &signedIn, &lists)
	defer closeHTTPFixture(hs)
	t.Setenv("MCPPROXY_DISABLE_OAUTH", "true")
	cfg := &config.ServerConfig{Name: "s", Protocol: "streamable-http", URL: hs.URL, Enabled: true}
	mc, err := NewClient("s", cfg, zap.NewNop(), nil, &config.Config{}, nil, secret.NewTestWildcardResolver())
	require.NoError(t, err)
	mc.recordURLSignIn(signInErr("https://example.com/old"), "files")
	mc.SetStateChangeCallback(func(_, newState types.ConnectionState, _ *types.ConnectionInfo) {
		if newState == types.StateReady {
			mc.recordURLSignIn(signInErr("https://example.com/new"), "")
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	require.NoError(t, mc.Connect(ctx))
	t.Cleanup(func() { _ = mc.Disconnect() })
	url, _ := mc.PendingURLSignIn()
	assert.Equal(t, "https://example.com/new", url, "the old sign-in is gone, the one recorded at Ready kept")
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

	// A disconnect forgets it: the next connection starts clean.
	_, err = mc.CallTool(ctx, "files", nil)
	require.Error(t, err)
	require.True(t, pending(mc))
	require.NoError(t, mc.Disconnect())
	mc.signInMu.Lock()
	assert.Nil(t, mc.signIn, "a disconnect forgets the sign-in")
	mc.signInMu.Unlock()
}
