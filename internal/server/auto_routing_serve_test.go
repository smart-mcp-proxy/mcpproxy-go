package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/autoroute"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Spec 104 slice 2: each session on /mcp is served the rung it was bound to.

// serve mounts the default endpoint the way startCustomHTTPServer does.
func (f *autoFixture) serve(t testing.TB) string {
	t.Helper()
	s := f.p.mainServer
	s.logger = zap.NewNop()
	s.idleSessions = newIdleSessions(func() time.Time { return f.clock })
	hs := httptest.NewServer(s.mcpAuthMiddleware(s.mcpLoggingHandler(clientFacingEraGuard(s.defaultMCPTransport(nil)))))
	t.Cleanup(func() { closeHTTPFixture(hs) })
	return hs.URL
}

// budget makes the next session land on rung.
func (f *autoFixture) budget(t testing.TB, rung autoroute.Rung) {
	t.Helper()
	f.setBudget(1 << 30)
	rec := f.decide(t, adminRequest())
	budget := 1 // below everything: the floor
	if rung != autoroute.RetrieveCompact {
		// With room for one outcome entry per configured server (#2569), which
		// is the administrator's reach and at least that of every other caller.
		budget = *rec.Candidates[slices.Index(autoroute.Rungs[:], rung)].Tokens + outcomeReserve(f.rt.Config())
	}
	f.setBudget(budget)
}

// outcomeReserve is what the direct surfaces leave free for an administrator:
// 40 tokens for each of at most 20 servers, while both switches are on.
func outcomeReserve(cfg *config.Config) int {
	if !cfg.AgentServerOutcomesEnabled() || !cfg.AdvertiseUpstreamServersEnabled() {
		return 0
	}
	return 40 * min(len(cfg.Servers), 20)
}

// setBudget also drops the hysteresis history when the budget is a new one.
func (f *autoFixture) setBudget(budget int) {
	f.rt.Config().ContextBudgetTokens = &budget
	f.p.autoRouting.observeConfig()
}

func (f *autoFixture) token(t testing.TB, name string, perms []string, servers ...string) string {
	t.Helper()
	key, err := auth.GetOrCreateHMACKey(f.rt.Config().DataDir)
	require.NoError(t, err)
	raw, err := auth.GenerateToken()
	require.NoError(t, err)
	require.NoError(t, f.p.storage.CreateAgentToken(auth.AgentToken{
		Name: name, AllowedServers: servers, Permissions: perms, CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour),
	}, raw, key))
	return raw
}

func (f *autoFixture) approve(t testing.TB, tools ...*config.ToolMetadata) {
	t.Helper()
	for _, tool := range tools {
		require.NoError(t, f.p.storage.SaveToolApproval(&storage.ToolApprovalRecord{
			ServerName: tool.ServerName, ToolName: tool.Name, Status: storage.ToolApprovalStatusApproved,
		}))
	}
}

// autoClient is one MCP client over plain HTTP.
type autoClient struct {
	t     testing.TB
	url   string
	token string
	sid   string
	init  mcp.InitializeResult
}

func connectAuto(t testing.TB, url, token string) *autoClient {
	t.Helper()
	c := &autoClient{t: t, url: url, token: token}
	c.initialize()
	return c
}

func (c *autoClient) initialize() {
	c.t.Helper()
	resp := c.open(context.Background(), http.MethodPost, idleInitialize)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(c.t, err)
	require.Equalf(c.t, http.StatusOK, resp.StatusCode, "%s", raw)
	c.sid = resp.Header.Get(mcpserver.HeaderKeySessionID)
	require.NotEmpty(c.t, c.sid)
	var msg struct{ Result mcp.InitializeResult }
	require.NoError(c.t, json.Unmarshal(unwrapJSONRPCBody(resp.Header.Get("Content-Type"), raw), &msg))
	c.init = msg.Result
}

func (c *autoClient) open(ctx context.Context, method, body string) *http.Response {
	c.t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, c.url, strings.NewReader(body))
	require.NoError(c.t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if c.sid != "" {
		req.Header.Set(mcpserver.HeaderKeySessionID, c.sid)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(c.t, err)
	return resp
}

func (c *autoClient) rpc(method, params string) (int, string) {
	c.t.Helper()
	resp := c.open(context.Background(), http.MethodPost, fmt.Sprintf(`{"jsonrpc":"2.0","id":7,"method":%q,"params":%s}`, method, params))
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(c.t, err)
	return resp.StatusCode, string(unwrapJSONRPCBody(resp.Header.Get("Content-Type"), raw))
}

func (c *autoClient) tools() map[string]string {
	c.t.Helper()
	status, body := c.rpc("tools/list", `{}`)
	require.Equalf(c.t, http.StatusOK, status, "%s", body)
	return toolsByName(c.t, body)
}

func toolsByName(t testing.TB, body string) map[string]string {
	t.Helper()
	var msg struct {
		Result struct{ Tools []json.RawMessage }
	}
	require.NoError(t, json.Unmarshal([]byte(body), &msg))
	out := map[string]string{}
	for _, raw := range msg.Result.Tools {
		var tool struct{ Name string }
		require.NoError(t, json.Unmarshal(raw, &tool))
		out[tool.Name] = string(raw)
	}
	return out
}

// listen opens the session's stream and returns the methods it receives. The
// channel closes when the stream ends.
func (c *autoClient) listen() <-chan string {
	c.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	c.t.Cleanup(cancel)
	resp := c.open(ctx, http.MethodGet, "")
	require.Equal(c.t, http.StatusOK, resp.StatusCode)
	got := make(chan string, 64)
	go func() {
		defer close(got)
		defer resp.Body.Close()
		lines := bufio.NewScanner(resp.Body)
		for lines.Scan() {
			var msg struct{ Method string }
			if data, ok := strings.CutPrefix(lines.Text(), "data: "); ok && json.Unmarshal([]byte(data), &msg) == nil {
				got <- msg.Method
			}
		}
	}()
	return got
}

func expectNotice(t testing.TB, got <-chan string, want string) {
	t.Helper()
	select {
	case method, open := <-got:
		require.True(t, open, "the stream ended")
		require.Equal(t, want, method)
	case <-time.After(10 * time.Second):
		t.Fatalf("no %s", want)
	}
}

func expectSilence(t testing.TB, got <-chan string) {
	t.Helper()
	select {
	case method, open := <-got:
		t.Fatalf("unexpected notification %q (stream open: %v)", method, open)
	case <-time.After(300 * time.Millisecond):
	}
}

func fixedTools(t testing.TB, ctx context.Context, srv *mcpserver.MCPServer) map[string]string {
	t.Helper()
	raw, err := json.Marshal(srv.HandleMessage(ctx, json.RawMessage(`{"jsonrpc":"2.0","id":7,"method":"tools/list","params":{}}`)))
	require.NoError(t, err)
	return toolsByName(t, string(raw))
}

const (
	toolsChanged   = string(mcp.MethodNotificationToolsListChanged)
	promptsChanged = string(mcp.MethodNotificationPromptsListChanged)
)

// SC-001, FR-005, FR-011: the first listing is the chosen fixed surface, plus
// code_execution on the direct rungs.
func TestAutoServing_FirstListingIsTheChosenRung(t *testing.T) {
	corpus := loadDeferredCorpus(t)
	for _, tc := range []struct {
		rung autoroute.Rung
		mode string
	}{
		{autoroute.DirectFull, config.DirectToolResponseModeFull},
		{autoroute.DirectDeferred, config.DirectToolResponseModeDeferred},
		{autoroute.RetrieveCompact, ""},
	} {
		t.Run(string(tc.rung), func(t *testing.T) {
			// The fixed endpoint is configured like the rung, and the fixture's
			// global setting is the other one: it must not matter to auto.
			fixed := newAutoFixture(t, corpus, func(c *config.Config) {
				c.EnableCodeExecution = true
				if tc.mode != "" {
					c.DirectToolResponseMode = tc.mode
				}
			})
			f := newAutoFixture(t, corpus, func(c *config.Config) {
				c.EnableCodeExecution = true
				if tc.rung == autoroute.DirectFull {
					c.DirectToolResponseMode = config.DirectToolResponseModeDeferred
				}
			})
			url := f.serve(t)
			f.budget(t, tc.rung)
			got := connectAuto(t, url, "").tools()

			srv := fixed.p.directServer
			if tc.rung == autoroute.RetrieveCompact {
				srv = fixed.p.callToolServer
			} else {
				require.Contains(t, got, "code_execution")
				assert.Equal(t, fixedTools(t, adminRequest(), fixed.p.callToolServer)["code_execution"], got["code_execution"])
				delete(got, "code_execution")
			}
			assert.Equal(t, fixedTools(t, adminRequest(), srv), got)
		})
	}
}

// SC-002: what was recorded is what was received.
func TestAutoServing_RecordedTokensAreTheReceivedOnes(t *testing.T) {
	f := newAutoFixture(t, loadDeferredCorpus(t), nil)
	url := f.serve(t)
	for i, rung := range autoroute.Rungs {
		f.budget(t, rung)
		c := connectAuto(t, url, "")
		_, body := c.rpc("tools/list", `{}`)
		var msg struct{ Result json.RawMessage }
		require.NoError(t, json.Unmarshal([]byte(body), &msg))
		n, err := f.rt.Tokenizer().CountTokens(string(msg.Result))
		require.NoError(t, err)
		rec := f.p.autoRouting.snapshot().Latest[0]
		require.Equal(t, rung, rec.Rung)
		assert.Equalf(t, *rec.Candidates[i].Tokens, n, "%s", rung)
	}
}

// FR-029, FR-009: nothing moves an open session off its rung.
// #2569: the room kept for the unavailable-server list moves a session to the
// smaller surface. It follows the live switches and the caller's own reach, and
// not which servers are down.
func TestAutoServing_ReservesRoomForUnavailableServers(t *testing.T) {
	var tools []*config.ToolMetadata
	for _, server := range []string{"a", "b", "c"} {
		for i := range 8 {
			tools = append(tools, readTool(server, fmt.Sprintf("tool_%d", i)))
		}
	}
	for _, tc := range []struct {
		name    string
		servers []string // the token's grant; nil is the administrator
		reserve int
	}{
		{"administrator reaches three", nil, 120},
		{"token reaches one", []string{"a"}, 40},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAutoFixture(t, tools, func(c *config.Config) { c.EnableCodeExecution = false })
			f.approve(t, tools...)
			url, token := f.serve(t), ""
			if tc.servers != nil {
				token = f.token(t, "scoped", []string{auth.PermRead}, tc.servers...)
			}
			// connect starts a session at budget and returns its surface.
			connect := func(budget int) (*autoClient, autoroute.Record) {
				f.setBudget(budget)
				c := connectAuto(t, url, token)
				latest := f.p.autoRouting.snapshot().Latest
				require.Len(t, latest, 1)
				return c, latest[0]
			}
			_, rec := connect(1 << 30)
			full := *rec.Candidates[0].Tokens
			require.Less(t, *rec.Candidates[1].Tokens, full-tc.reserve, "the deferred surface fits below the reserve")

			// Every step has its own budget, so no history carries over.
			no, yes := false, true
			_, rec = connect(full + tc.reserve - 1)
			assert.Equal(t, autoroute.DirectDeferred, rec.Rung, "one token short of the reserve")
			assert.Equal(t, full+tc.reserve-1, rec.BudgetTokens, "the configured budget is recorded")

			f.rt.Config().AgentServerOutcomes = &no
			_, rec = connect(full)
			assert.Equal(t, autoroute.DirectFull, rec.Rung, "outcomes off reserve nothing")

			f.rt.Config().AgentServerOutcomes, f.rt.Config().AdvertiseUpstreamServers = &yes, &no
			_, rec = connect(full + 1)
			assert.Equal(t, autoroute.DirectFull, rec.Rung, "withheld names reserve nothing")

			f.rt.Config().AdvertiseUpstreamServers = &yes
			c, rec := connect(full + tc.reserve)
			assert.Equal(t, autoroute.DirectFull, rec.Rung, "the reserve fits")

			breakServer(f.rt, "a", signInError)
			_, body := c.rpc("tools/list", `{}`)
			require.Contains(t, body, "app.mcpproxy/unavailable_servers", "the page the room is kept for")
			// A new session waits for the server for this long, then is decided.
			f.clock = f.clock.Add(autoroute.AdmissionWindow)
			_, rec = connect(full + tc.reserve - 1)
			assert.Equal(t, autoroute.DirectDeferred, rec.Rung, "an outage changes nothing")
			_, rec = connect(full + tc.reserve)
			assert.Equal(t, autoroute.DirectFull, rec.Rung, "an outage changes nothing")
		})
	}
}

func TestAutoServing_ARungIsForLife(t *testing.T) {
	one, two := readTool("a", "one"), readTool("b", "two")
	f := newAutoFixture(t, []*config.ToolMetadata{one, two}, nil)
	url := f.serve(t)
	f.budget(t, autoroute.DirectFull)
	full := connectAuto(t, url, "")
	f.budget(t, autoroute.RetrieveCompact)
	compact := connectAuto(t, url, "")
	notices := full.listen()
	expectSilence(t, notices)

	check := func(what string, tools ...string) {
		t.Helper()
		got := full.tools()
		for _, name := range []string{"a__one", "b__two"} {
			if slices.Contains(tools, name) {
				assert.Containsf(t, got, name, "%s", what)
				assert.Containsf(t, got[name], "What to look for", "%s: full schemas", what)
			} else {
				assert.NotContainsf(t, got, name, "%s", what)
			}
		}
		assert.Containsf(t, compact.tools(), "retrieve_tools", "%s", what)
		assert.NotContainsf(t, compact.tools(), "a__one", "%s", what)
	}
	check("before", "a__one", "b__two")

	small := 1
	f.rt.Config().ContextBudgetTokens = &small
	f.rt.Config().DirectToolResponseMode = config.DirectToolResponseModeDeferred
	f.p.autoRouting.observeConfig()
	f.p.RefreshDirectModeToolsOnSerializationChange()
	f.publish([]*config.ToolMetadata{one, two})
	check("budget and serialization", "a__one", "b__two")
	expectSilence(t, notices)

	f.publish([]*config.ToolMetadata{one})
	expectNotice(t, notices, toolsChanged)
	check("disconnect", "a__one")
	f.publish([]*config.ToolMetadata{one, two})
	expectNotice(t, notices, toolsChanged)
	check("reconnect", "a__one", "b__two")

	// "A repeated initialize keeps that session's binding."
	full.initialize()
	check("initialize again", "a__one", "b__two")
	assert.NotContains(t, connectAuto(t, url, "").tools(), "a__one", "a new session follows the budget")
}

func TestAutoServing_UnknownSessionsAreRefused(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, nil)
	url := f.serve(t)
	c := connectAuto(t, url, "")

	stale := &autoClient{t: t, url: url, sid: "mcp-session-6b3f5a36-90d8-4a4f-9f0a-2f8cbd6f6a11"}
	status, _ := stale.rpc("tools/list", `{}`)
	assert.Equal(t, http.StatusNotFound, status, "for example an id from before a restart")
	resp := stale.open(context.Background(), http.MethodGet, "")
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	stale.initialize()
	assert.Contains(t, stale.tools(), "a__one", "initialize recovers")

	anonymous := &autoClient{t: t, url: url}
	status, _ = anonymous.rpc("tools/list", `{}`)
	assert.Equal(t, http.StatusNotFound, status)

	resp = c.open(context.Background(), http.MethodDelete, "")
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	status, _ = c.rpc("tools/list", `{}`)
	assert.Equal(t, http.StatusNotFound, status)
}

// FR-017 and FR-008: a binding ends with its session, and a scope's history a
// day after its last session did.
func TestAutoServing_BindingsEndWithTheSession(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, nil)
	url := f.serve(t)
	c := connectAuto(t, url, "")
	require.Equal(t, 1, f.p.autoRouting.liveBindings())

	f.clock = f.clock.Add(liveSessionIdleTTL)
	f.p.mainServer.idleSessions.sweep()
	assert.Zero(t, f.p.autoRouting.liveBindings())
	status, _ := c.rpc("ping", `{}`)
	assert.Equal(t, http.StatusNotFound, status)

	f.clock = f.clock.Add(24*time.Hour - time.Minute)
	assert.Len(t, f.p.autoRouting.snapshot().Latest, 1)
	f.clock = f.clock.Add(time.Minute)
	assert.Empty(t, f.p.autoRouting.snapshot().Latest)
}

// "A call still running when its session is explicitly terminated completes
// upstream but its result is not delivered."
func TestAutoServing_DeleteWithholdsARunningCall(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, nil)
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	f.p.autoRouting.surfaces[autoroute.DirectFull].AddTool(mcp.NewTool("describe_tool"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		close(entered)
		<-release
		finished <- ctx.Err()
		return mcp.NewToolResultText("late result"), nil
	})
	url := f.serve(t)
	c := connectAuto(t, url, "")
	type answer struct {
		status int
		body   string
	}
	got := make(chan answer, 1)
	go func() {
		status, body := c.rpc("tools/call", `{"name":"describe_tool","arguments":{}}`)
		got <- answer{status, body}
	}()
	<-entered
	resp := c.open(context.Background(), http.MethodDelete, "")
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	close(release)
	a := <-got
	assert.Equal(t, http.StatusNotFound, a.status)
	assert.NotContains(t, a.body, "late result")
	assert.NoError(t, <-finished, "the call itself is left alone")
}

// FR-015: the floor is compact whatever tool_response_mode says; a call can
// still ask for full.
func TestAutoServing_TheFloorIsCompact(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, func(c *config.Config) {
		c.ToolResponseMode = config.ToolResponseModeFull
	})
	url := f.serve(t)
	f.budget(t, autoroute.RetrieveCompact)
	c := connectAuto(t, url, "")
	_, compact := c.rpc("tools/call", `{"name":"retrieve_tools","arguments":{"query":"reads one"}}`)
	assert.Contains(t, compact, `\"sig\"`)
	assert.NotContains(t, compact, "inputSchema")
	_, full := c.rpc("tools/call", `{"name":"retrieve_tools","arguments":{"query":"reads one","detail":"full"}}`)
	assert.Contains(t, full, "inputSchema")

	resp, err := json.Marshal(f.p.callToolServer.HandleMessage(adminRequest(),
		json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"retrieve_tools","arguments":{"query":"reads one"}}}`)))
	require.NoError(t, err)
	assert.Contains(t, string(resp), "inputSchema", "/mcp/call keeps the configured mode")
}

// FR-019.
func TestAutoServing_Instructions(t *testing.T) {
	last := func(s string) string { return s[strings.LastIndex(s, "\n")+1:] }
	connect := func(t *testing.T, rung autoroute.Rung, configure func(*config.Config)) (string, int) {
		f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, configure)
		url := f.serve(t)
		f.budget(t, rung)
		return connectAuto(t, url, "").init.Instructions, *f.rt.Config().ContextBudgetTokens
	}
	for _, rung := range autoroute.Rungs {
		t.Run(string(rung), func(t *testing.T) {
			got, budget := connect(t, rung, nil)
			assert.Contains(t, last(got), string(rung))
			assert.Contains(t, last(got), fmt.Sprint(budget))
			assert.Equal(t, rung == autoroute.DirectDeferred, strings.Contains(got, directDeferralLegend))
			if rung == autoroute.RetrieveCompact {
				assert.Contains(t, got, strings.TrimSpace(instrDiscovery))
			} else {
				assert.Contains(t, got, defaultDirectInstructions)
			}

			custom, _ := connect(t, rung, func(c *config.Config) { c.Instructions = "Be kind." })
			assert.True(t, strings.HasPrefix(custom, "Be kind."))
			assert.NotContains(t, custom, strings.TrimSpace(instrDiscovery))
			assert.NotContains(t, custom, defaultDirectInstructions)
			assert.Contains(t, last(custom), string(rung))
		})
	}
	for name, edit := range map[string]func(*config.Config){
		"disable_management": func(c *config.Config) { c.DisableManagement = true },
		"read_only_mode":     func(c *config.Config) { c.ReadOnlyMode = true },
	} {
		t.Run(name, func(t *testing.T) {
			got, _ := connect(t, autoroute.RetrieveCompact, edit)
			assert.NotContains(t, strings.SplitN(got, "YOUR ACCESS", 2)[0], "upstream_servers")
		})
	}
}

// FR-012, FR-029: only a change of one's own listing is announced.
func TestAutoServing_NotifiesOnlyWhoseListingChanged(t *testing.T) {
	mine, other := readTool("mine", "look"), readTool("other", "peek")
	f := newAutoFixture(t, []*config.ToolMetadata{mine, other}, nil)
	f.approve(t, mine, other)
	url := f.serve(t)
	narrow := connectAuto(t, url, f.token(t, "narrow", []string{auth.PermRead}, "mine"))
	require.Contains(t, narrow.tools(), "mine__look")
	require.NotContains(t, narrow.tools(), "other__peek")
	assert.True(t, narrow.init.Capabilities.Tools.ListChanged)
	admin := connectAuto(t, url, "")
	toNarrow, toAdmin := narrow.listen(), admin.listen()

	more := readTool("other", "more")
	f.publish([]*config.ToolMetadata{mine, other, more})
	expectNotice(t, toAdmin, toolsChanged)
	expectSilence(t, toNarrow)
	f.publish([]*config.ToolMetadata{mine, other, more})
	expectSilence(t, toAdmin)

	extra := readTool("mine", "extra")
	f.approve(t, extra)
	f.publish([]*config.ToolMetadata{mine, other, more, extra})
	expectNotice(t, toNarrow, toolsChanged)
	expectNotice(t, toAdmin, toolsChanged)
}

func TestAutoServing_NotifiesPromptChangesPerRecipient(t *testing.T) {
	mine, other := readTool("mine", "look"), readTool("other", "peek")
	f := newAutoFixture(t, []*config.ToolMetadata{mine, other}, func(c *config.Config) { c.EnablePrompts = true })
	f.approve(t, mine, other)
	url := f.serve(t)
	prompts := func(qualified ...string) {
		var ps []mcp.Prompt
		for _, name := range qualified {
			ps = append(ps, mcp.Prompt{Name: name})
		}
		f.p.setPrompts(buildAggregatedServerPrompts(nil, ps, nil, nil, nil))
	}
	prompts("mine:hello")
	narrow := connectAuto(t, url, f.token(t, "narrow", []string{auth.PermRead}, "mine"))
	assert.True(t, narrow.init.Capabilities.Prompts.ListChanged)
	admin := connectAuto(t, url, "")
	toNarrow, toAdmin := narrow.listen(), admin.listen()
	expectSilence(t, toNarrow)

	prompts("mine:hello", "other:secret")
	expectNotice(t, toAdmin, promptsChanged)
	expectSilence(t, toNarrow)
	prompts("mine:hello", "mine:bye", "other:secret")
	expectNotice(t, toNarrow, promptsChanged)
}

// FR-016e: the recipient is the credential that opened the stream, not the
// session it names.
func TestAutoServing_AStreamHearsForItsOwnCredential(t *testing.T) {
	mine, other := readTool("mine", "look"), readTool("other", "peek")
	f := newAutoFixture(t, []*config.ToolMetadata{mine, other}, func(c *config.Config) { c.EnablePrompts = true })
	f.approve(t, mine, other)
	url := f.serve(t)
	broad := connectAuto(t, url, f.token(t, "broad", []string{auth.PermRead}, "mine", "other"))
	require.Contains(t, broad.tools(), "other__peek")
	narrow := &autoClient{t: t, url: url, sid: broad.sid, token: f.token(t, "narrow", []string{auth.PermRead}, "mine")}
	stream := narrow.listen()
	expectSilence(t, stream)

	more := readTool("other", "more")
	f.approve(t, more)
	f.publish([]*config.ToolMetadata{mine, other, more})
	require.Contains(t, broad.tools(), "other__more")
	f.p.setPrompts(buildAggregatedServerPrompts(nil, []mcp.Prompt{{Name: "other:secret"}}, nil, nil, nil))
	expectSilence(t, stream)
	assert.NotContains(t, narrow.tools(), "other__more", "the rung is the session's, the reach is the request's")

	extra := readTool("mine", "extra")
	f.approve(t, extra)
	f.publish([]*config.ToolMetadata{mine, other, more, extra})
	expectNotice(t, stream, toolsChanged)
}

func TestAutoServing_ANarrowedCredentialLosesItsStream(t *testing.T) {
	mine, other := readTool("mine", "look"), readTool("other", "peek")
	f := newAutoFixture(t, []*config.ToolMetadata{mine, other}, func(c *config.Config) {
		c.Profiles = []config.ProfileConfig{{Name: "small", Servers: []string{"mine"}}}
	})
	f.approve(t, mine, other)
	url := f.serve(t)
	for name, edit := range map[string]func(string) error{
		"narrowed": func(name string) error {
			return f.p.storage.WritePolicyPins([]storage.PolicyPinWrite{{Kind: policydoc.SubjectKindToken, Name: name, Pin: "small"}})
		},
		"revoked": func(name string) error { return f.p.storage.RevokeAgentToken(name) },
	} {
		t.Run(name, func(t *testing.T) {
			f.publish([]*config.ToolMetadata{mine, other})
			c := connectAuto(t, url, f.token(t, name, []string{auth.PermRead}, "mine", "other"))
			require.Contains(t, c.tools(), "other__peek")
			stream := c.listen()
			expectSilence(t, stream)
			require.NoError(t, edit(name))
			f.publish([]*config.ToolMetadata{mine, other, readTool("other", name)})
			select {
			case method, open := <-stream:
				assert.Falsef(t, open, "got %q", method)
			case <-time.After(10 * time.Second):
				t.Fatal("the stream stayed open")
			}
			if name == "narrowed" {
				expectNotice(t, c.listen(), toolsChanged) // what it last listed is no longer true
			}
		})
	}
}

// FR-030: whichever rung a scoped session lands on, it sees, describes and
// calls exactly what the fixed endpoint lets it.
func TestAutoServing_ScopedParity(t *testing.T) {
	look, change, peek := readTool("mine", "look"), writeTool("mine", "change"), readTool("other", "peek")
	pending := readTool("mine", "pending")
	tools := []*config.ToolMetadata{look, change, peek, pending}
	for _, rung := range autoroute.Rungs {
		t.Run(string(rung), func(t *testing.T) {
			f := newAutoFixture(t, tools, func(c *config.Config) {
				c.EnableCodeExecution = false
				c.ToolResponseMode = config.ToolResponseModeCompact
				if rung == autoroute.DirectDeferred {
					c.DirectToolResponseMode = config.DirectToolResponseModeDeferred
				}
			})
			f.approve(t, look, change, peek)
			require.NoError(t, f.p.storage.SaveToolApproval(&storage.ToolApprovalRecord{
				ServerName: "mine", ToolName: "pending", Status: storage.ToolApprovalStatusPending,
			}))
			url := f.serve(t)
			s := f.p.mainServer
			fixedServer := f.p.directServer
			if rung == autoroute.RetrieveCompact {
				fixedServer = f.p.callToolServer
			}
			hs := httptest.NewServer(s.mcpAuthMiddleware(mcpserver.NewStreamableHTTPServer(fixedServer, clientFacingStreamableOptions(nil)...)))
			t.Cleanup(func() { closeHTTPFixture(hs) })
			f.budget(t, rung)
			admin := connectAuto(t, url, "")

			for name, token := range map[string]string{
				"admin":      "",
				"read":       f.token(t, "read", []string{auth.PermRead}, "mine"),
				"read-write": f.token(t, "read-write", []string{auth.PermRead, auth.PermWrite}, "mine"),
				"nothing":    f.token(t, "nothing", []string{auth.PermRead}, "absent"),
			} {
				// On the administrator's session, so the rung is the one under test.
				auto := &autoClient{t: t, url: url, sid: admin.sid, token: token}
				fixed := connectAuto(t, hs.URL, token)
				assert.Equalf(t, fixed.tools(), auto.tools(), "%s lists", name)
				calls := []string{
					`{"name":"describe_tool","arguments":{"tool_ids":["mine:look","mine:change","other:peek","mine:pending"]}}`,
					`{"name":"retrieve_tools","arguments":{"query":"reads"}}`,
					`{"name":"mine__nothing","arguments":{"q":"x"}}`,
				}
				for _, tool := range tools {
					calls = append(calls,
						fmt.Sprintf(`{"name":"%s__%s","arguments":{}}`, tool.ServerName, tool.Name),
						fmt.Sprintf(`{"name":"%s__%s","arguments":{"q":"x"}}`, tool.ServerName, tool.Name),
						fmt.Sprintf(`{"name":"call_tool_read","arguments":{"name":"%s:%s","args":{"q":"x"}}}`, tool.ServerName, tool.Name))
				}
				for _, call := range calls {
					_, want := fixed.rpc("tools/call", call)
					_, got := auto.rpc("tools/call", call)
					assert.Equalf(t, comparable(want, fixed.sid), comparable(got, auto.sid), "%s calls %s", name, call)
				}
			}
		})
	}
}

// comparable drops what differs between any two calls.
func comparable(body, sid string) string { return strings.ReplaceAll(body, sid, "SESSION") }

func TestAutoServing_CodeExecutionFollowsTheSwitch(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, func(c *config.Config) { c.EnableCodeExecution = true })
	url := f.serve(t)
	c := connectAuto(t, url, "")
	require.Contains(t, c.tools(), "code_execution")
	stream := c.listen()
	f.rt.Config().EnableCodeExecution = false
	f.p.RefreshCodeExecutionAvailability()
	assert.NotContains(t, c.tools(), "code_execution")
	expectNotice(t, stream, toolsChanged)
	assert.Contains(t, c.tools(), "a__one")
}

func TestAutoServing_ConcurrentSessionsShareNothing(t *testing.T) {
	look, change, peek := readTool("mine", "look"), writeTool("mine", "change"), readTool("other", "peek")
	f := newAutoFixture(t, []*config.ToolMetadata{look, change, peek}, nil)
	f.approve(t, look, change, peek)
	url := f.serve(t)
	want := map[string][]string{
		f.token(t, "read", []string{auth.PermRead}, "mine"):                  {"mine__look"},
		f.token(t, "write", []string{auth.PermRead, auth.PermWrite}, "mine"): {"mine__change", "mine__look"},
		f.token(t, "other", []string{auth.PermRead}, "other"):                {"other__peek"},
	}
	errs := make(chan string, 100)
	var workers int
	for token, names := range want {
		for range 4 {
			workers++
			go func() {
				c := connectAuto(t, url, token)
				for range 5 {
					var got []string
					for name := range c.tools() {
						if strings.Contains(name, "__") {
							got = append(got, name)
						}
					}
					slices.Sort(got)
					if !slices.Equal(got, names) {
						errs <- fmt.Sprintf("want %v, got %v", names, got)
						return
					}
				}
				errs <- ""
			}()
		}
	}
	for range workers {
		assert.Empty(t, <-errs)
	}
	for token, names := range want {
		require.NotEmpty(t, names, token[:4])
	}
}

// FR-014: without the era pin a client could be served with no session, hence
// no binding.
func TestAutoServing_OnlySessionErasAreServed(t *testing.T) {
	for _, v := range clientFacingProtocolVersions() {
		assert.False(t, mcp.IsModernProtocol(v), v)
	}
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, nil)
	c := &rawEraClient{t: &testing.T{}, url: f.serve(t), era: modernEra(), nextID: 1}
	req, err := c.buildRequest("tools/list", nil, 1)
	require.NoError(t, err)
	_, body, err := c.do(req)
	require.NoError(t, err)
	assert.NotContains(t, string(body), "a__one")
}

// The mounted endpoint and its alias, over a real upstream.
func TestAutoServing_ThroughTheRealServer(t *testing.T) {
	gw := newFwdUpstream(t)
	env := startFwdEnv(t, []*config.ServerConfig{fwdServerCfg("gw", gw.URL)}, func(cfg *config.Config, _ string) {
		cfg.RoutingMode = config.RoutingModeAuto
	})
	// The direct listing is rebuilt in the background once the upstream's tools
	// are known, so right after startup it may hold the built-ins only.
	fixed := connectAuto(t, env.baseURL()+"/mcp/all", "").tools()
	for deadline := time.Now().Add(20 * time.Second); fixed["gw__echo_headers"] == ""; {
		require.True(t, time.Now().Before(deadline), "/mcp/all never listed the upstream's tools")
		time.Sleep(200 * time.Millisecond)
		fixed = connectAuto(t, env.baseURL()+"/mcp/all", "").tools()
	}
	for _, path := range []string{"/mcp", "/v1/tool_code"} {
		require.Eventuallyf(t, func() bool {
			got := connectAuto(t, env.baseURL()+path, "").tools()
			delete(got, "code_execution")
			return assert.ObjectsAreEqual(fixed, got)
		}, 20*time.Second, 200*time.Millisecond, "%s", path)
	}
	assert.Contains(t, connectAuto(t, env.baseURL()+"/mcp/call", "").tools(), "retrieve_tools", "FR-013")
	assert.True(t, env.proxyServer.AutoRouting(context.Background()).Applied)
}

// SC-004: a session on an unchanged catalog reuses the token counts. The cached
// counts are falsified, so a verdict that counted again would show the true ones.
func TestAutoServing_AReconnectCountsNothing(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one"), readTool("b", "two")}, nil)
	url := f.serve(t)
	connectAuto(t, url, "")
	r := f.p.autoRouting
	want := r.snapshot().Latest[0].Candidates

	const off = 100_000
	r.countMu.Lock()
	require.NotEmpty(t, r.counts)
	for hash := range r.counts {
		r.counts[hash] += off
	}
	r.countMu.Unlock()

	budget := f.rt.Config().EffectiveContextBudgetTokens() + 1 // a new record, the same listings
	f.rt.Config().ContextBudgetTokens = &budget
	connectAuto(t, url, "")
	rec := r.snapshot().Latest[0]
	require.Equal(t, budget, rec.BudgetTokens)
	for i, c := range rec.Candidates {
		require.NotNil(t, c.Tokens)
		assert.Equalf(t, *want[i].Tokens+off, *c.Tokens, "%s was counted again", c.Rung)
	}
}

// BenchmarkAutoServing_Connect compares the p95 of a warm initialize under auto
// with the one under retrieve_tools, for the cached half of SC-004. It times
// the whole client round trip, which is a little more than SC-004 bounds, and
// logs the first verdict. Not a test, because the race detector and a shared
// runner stretch it by more than the bound. Run with -benchtime=200x and
// without -race.
func BenchmarkAutoServing_Connect(b *testing.B) {
	f := newAutoFixture(b, loadDeferredLargeCorpus(b), nil)
	auto := f.serve(b)
	hs := httptest.NewServer(f.p.mainServer.mcpAuthMiddleware(mcpserver.NewStreamableHTTPServer(f.p.callToolServer, clientFacingStreamableOptions(nil)...)))
	b.Cleanup(func() { closeHTTPFixture(hs) })
	start := time.Now()
	connectAuto(b, auto, "")
	b.Logf("first verdict %s", time.Since(start))
	for _, bc := range []struct{ name, url string }{{"retrieve_tools", hs.URL}, {"auto", auto}} {
		b.Run(bc.name, func(b *testing.B) {
			var took []time.Duration
			for range b.N {
				start := time.Now()
				connectAuto(b, bc.url, "")
				took = append(took, time.Since(start))
			}
			slices.Sort(took)
			b.ReportMetric(float64(took[len(took)*95/100].Microseconds())/1000, "p95-ms")
		})
	}
}

type brokenWriter struct{ http.ResponseWriter }

func (brokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// A notification that could not be written was not told: the credential's next
// stream has to hear of the change.
func TestAutoServing_AFailedNoticeIsNotForgotten(t *testing.T) {
	one := readTool("a", "one")
	f := newAutoFixture(t, []*config.ToolMetadata{one}, nil)
	url := f.serve(t)
	c := connectAuto(t, url, "")
	c.tools()
	b := f.p.autoRouting.bound(c.sid)
	require.Len(t, b.seen, 1)
	f.publish([]*config.ToolMetadata{one, readTool("a", "two")})
	for principal := range b.seen {
		s := &autoStream{
			r: f.p.autoRouting, b: b, principal: principal,
			listener: &resourceListener{ctx: adminRequest()},
			out:      &streamWriter{ResponseWriter: brokenWriter{httptest.NewRecorder()}, open: make(chan struct{})},
		}
		live, err := f.p.listenerContext(s.listener)
		require.NoError(t, err)
		s.reach = resourceReachKey(auth.AuthContextFromContext(live))
		require.False(t, s.look(context.Background()))
	}
	expectNotice(t, c.listen(), toolsChanged)
}

// The stream lists what the session's own tools/list would, set_profile
// selection included. Otherwise a client that refreshes on every notice never
// stops.
func TestAutoServing_ASelectedProfileDoesNotLoop(t *testing.T) {
	mine, other := readTool("mine", "look"), readTool("other", "peek")
	f := newAutoFixture(t, []*config.ToolMetadata{mine, other}, func(c *config.Config) {
		c.Servers = []*config.ServerConfig{{Name: "mine", Enabled: true}, {Name: "other", Enabled: true}}
		c.Profiles = []config.ProfileConfig{{Name: "small", Servers: []string{"mine"}}}
	})
	f.p.reachableMu.Lock() // both are connected
	f.p.reachable, f.p.reachableAt = []string{"mine", "other"}, time.Now().Add(time.Hour)
	f.p.reachableMu.Unlock()
	url := f.serve(t)
	f.budget(t, autoroute.RetrieveCompact)
	c := connectAuto(t, url, "")
	before := c.tools()
	stream := c.listen()
	expectSilence(t, stream)
	_, body := c.rpc("tools/call", `{"name":"set_profile","arguments":{"profile":"small"}}`)
	require.NotContains(t, body, `"isError":true`)
	require.NotEqual(t, before["retrieve_tools"], c.tools()["retrieve_tools"], "the selection shows in the listing")
	for range 5 {
		select {
		case <-stream:
			c.tools()
		case <-time.After(300 * time.Millisecond):
			return
		}
	}
	t.Fatal("every refresh is answered with another notification")
}

// FR-016e: the recipient is the stream, also when two share a credential.
func TestAutoServing_EveryStreamHears(t *testing.T) {
	one := readTool("a", "one")
	f := newAutoFixture(t, []*config.ToolMetadata{one}, nil)
	url := f.serve(t)
	c := connectAuto(t, url, "")
	c.tools()
	first, second := c.listen(), c.listen()
	expectSilence(t, first)
	expectSilence(t, second)
	f.publish([]*config.ToolMetadata{one, readTool("a", "two")})
	expectNotice(t, first, toolsChanged)
	expectNotice(t, second, toolsChanged)
	c.tools()
	expectSilence(t, first)
	expectSilence(t, second)
}

// Nobody initialized a session with the narrow token, so the session store
// does not know it.
func TestAutoServing_RevokingAStreamsTokenClosesIt(t *testing.T) {
	mine := readTool("mine", "look")
	f := newAutoFixture(t, []*config.ToolMetadata{mine}, nil)
	f.approve(t, mine)
	url := f.serve(t)
	admin := connectAuto(t, url, "")
	reader := &autoClient{t: t, url: url, sid: admin.sid, token: f.token(t, "reader", []string{auth.PermRead}, "mine")}
	stream := reader.listen()
	expectSilence(t, stream)
	require.NoError(t, f.p.storage.RevokeAgentToken("reader"))
	f.p.NotifyBindingChanged("reader")
	select {
	case method, open := <-stream:
		assert.Falsef(t, open, "got %q", method)
	case <-time.After(10 * time.Second):
		t.Fatal("the stream stayed open")
	}
}

// A token revoked between the request's authentication and the stream's setup
// is refused like any other revoked token.
func TestAutoServing_ARevokedTokenOpensNoStream(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, nil)
	f.serve(t)
	ctx := auth.WithAuthContext(context.Background(), &auth.AuthContext{
		Type: auth.AuthTypeAgent, AgentName: "gone", CredentialKind: auth.CredentialKindAgentToken,
	})
	w := httptest.NewRecorder()
	f.p.autoRouting.serveStream(w, httptest.NewRequest(http.MethodGet, "/mcp", nil).WithContext(ctx), f.p.autoRouting.floorBinding(""),
		http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("served") }))
	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestAutoServing_PromptsAreAdvertisedOnlyWhenOn(t *testing.T) {
	for _, on := range []bool{true, false} {
		f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, func(c *config.Config) { c.EnablePrompts = on })
		assert.Equal(t, on, connectAuto(t, f.serve(t), "").init.Capabilities.Prompts != nil)
	}
}

func TestAutoServing_CompletionsAreAdvertisedOnlyWithAggregatedPrompts(t *testing.T) {
	for _, on := range []bool{true, false} {
		f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, func(c *config.Config) {
			c.EnablePrompts = true
			c.AggregateUpstreamPrompts = on
		})
		assert.Equal(t, on, connectAuto(t, f.serve(t), "").init.Capabilities.Completions != nil)
	}
}

// Whatever makes the two listings differ, a client that lists on every notice
// comes to rest.
func TestAutoServing_LateNoticesAreBounded(t *testing.T) {
	var told toldList
	notices := 0
	for rev := range uint64(20) {
		if told.changed("now", "answered", rev+1) {
			notices++
		}
	}
	assert.Equal(t, maxLateNotices, notices)
	assert.False(t, told.changed("now", "now", 21))
	assert.True(t, told.changed("now", "stale", 22), "a right answer starts over")
	assert.True(t, told.changed("next", "stale", 22))
	assert.False(t, told.changed("next", "stale", 22))
}

// A client may only listen. What changed while its stream was down is still
// news to it.
func TestAutoServing_AListenerHearsWhatItMissed(t *testing.T) {
	one := readTool("a", "one")
	f := newAutoFixture(t, []*config.ToolMetadata{one}, nil)
	url := f.serve(t)
	c := connectAuto(t, url, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resp := c.open(ctx, http.MethodGet, "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	b := f.p.autoRouting.bound(c.sid)
	require.Eventually(t, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, s := range b.seen {
			return s.hash[listTools] != ""
		}
		return false
	}, 10*time.Second, 10*time.Millisecond)
	cancel()
	_ = resp.Body.Close()
	require.Eventually(t, func() bool {
		f.p.autoRouting.mu.Lock()
		defer f.p.autoRouting.mu.Unlock()
		return len(f.p.autoRouting.streams) == 0
	}, 10*time.Second, 10*time.Millisecond)

	f.publish([]*config.ToolMetadata{one, readTool("a", "two")})
	stream := c.listen()
	expectNotice(t, stream, toolsChanged)
	expectSilence(t, stream)
}

// A body the transport leaves unlabelled must not be sniffed as HTML: it can
// echo what the client or an upstream server sent.
func TestAutoServing_UnlabelledBodyIsNeverHTML(t *testing.T) {
	const body = "<html><script>alert(1)</script></html>"
	wrappers := map[string]func(http.ResponseWriter) http.ResponseWriter{
		"answer": func(w http.ResponseWriter) http.ResponseWriter {
			return &boundWriter{ResponseWriter: w, b: &autoBinding{}}
		},
		"stream": func(w http.ResponseWriter) http.ResponseWriter {
			return &streamWriter{ResponseWriter: w, open: make(chan struct{})}
		},
	}
	want := map[string]string{"answer": "application/json", "stream": "text/event-stream"}
	for name, wrap := range wrappers {
		for _, explicit := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s explicit=%v", name, explicit), func(t *testing.T) {
				hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					ww := wrap(w)
					if explicit {
						ww.WriteHeader(http.StatusOK)
					}
					_, _ = ww.Write([]byte(body))
				}))
				defer hs.Close()
				resp, err := http.Get(hs.URL)
				require.NoError(t, err)
				defer resp.Body.Close()
				assert.Equal(t, want[name], resp.Header.Get("Content-Type"))
				assert.Equal(t, "nosniff", resp.Header.Get("X-Content-Type-Options"))
			})
		}
		t.Run(name+" keeps the transport's label", func(t *testing.T) {
			rec := httptest.NewRecorder()
			http.Error(wrap(rec), "no", http.StatusNotFound)
			assert.Equal(t, "text/plain; charset=utf-8", rec.Header().Get("Content-Type"))
			rec = httptest.NewRecorder()
			wrap(rec).WriteHeader(http.StatusAccepted)
			assert.Empty(t, rec.Header().Get("Content-Type"), "an answer without a body gets no type")
		})
	}
}

// The transport refuses this initialize, so there was no session to decide for.
func TestAutoServing_ARefusedInitializeLeavesNoVerdict(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, nil)
	url := f.serve(t)
	resp, err := http.Post(url, "text/plain", strings.NewReader(idleInitialize))
	require.NoError(t, err)
	resp.Body.Close()
	require.NotEqual(t, http.StatusOK, resp.StatusCode)
	got := f.statusFor(auth.AdminContext())
	assert.Equal(t, autoroute.StateNoSession, got.State)
	assert.Empty(t, got.Recent)

	connectAuto(t, url, "")
	assert.Equal(t, autoroute.StateDecided, f.statusFor(auth.AdminContext()).State)
}
