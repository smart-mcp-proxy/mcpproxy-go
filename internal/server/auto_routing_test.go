package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/pkoukk/tiktoken-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/autoroute"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/configsvc"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/server/tokens"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/upstream/types"
)

// Spec 104 slice 1: the auto-routing verdict is measured on what the caller
// would really be listed, and recorded. Names avoid the substring "MCP"
// (release-qa-gate.yml skips on it).

type autoFixture struct {
	p     *MCPProxyServer
	rt    *runtime.Runtime
	clock time.Time
}

// newAutoFixture serves tools as connected, discovered and published servers.
func newAutoFixture(t testing.TB, tools []*config.ToolMetadata, configure func(*config.Config)) *autoFixture {
	t.Helper()
	var names []string
	for _, tool := range tools {
		if !slices.Contains(names, tool.ServerName) {
			names = append(names, tool.ServerName)
		}
	}
	servers := make([]*config.ServerConfig, 0, len(names))
	for _, name := range names {
		servers = append(servers, &config.ServerConfig{Name: name, Command: "true", Protocol: "stdio", Enabled: true})
	}
	p, rt := createTestProxyWithRuntimeCfg(t, servers, func(c *config.Config) {
		c.RoutingMode = config.RoutingModeAuto
		if configure != nil {
			configure(c)
		}
	})
	f := &autoFixture{p: p, rt: rt, clock: time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)}
	p.autoRouting = newAutoRouter(p, func() time.Time { return f.clock })
	p.mainServer.mcpProxy = p
	for _, sc := range servers {
		require.NoError(t, p.storage.SaveUpstreamServer(sc))
	}
	f.discover(tools, names...)
	f.publish(tools)
	require.NoError(t, p.index.BatchIndexTools(tools))
	return f
}

func (f *autoFixture) discover(tools []*config.ToolMetadata, servers ...string) {
	for _, name := range servers {
		var infos []stateview.ToolInfo
		for _, tool := range tools {
			if tool.ServerName == name {
				infos = append(infos, stateview.ToolInfo{Name: tool.Name, Annotations: tool.Annotations})
			}
		}
		f.rt.Supervisor().StateView().UpdateServer(name, func(s *stateview.ServerStatus) {
			s.Name, s.Enabled, s.Connected, s.ToolsDiscovered, s.Tools = name, true, true, true, infos
		})
	}
}

func (f *autoFixture) publish(tools []*config.ToolMetadata) {
	for _, tool := range tools {
		f.p.sigCache.Warm(tool.Hash, tool.ParamsJSON, tool.Description)
	}
	cat := directCatalogFor(f.p, tools)
	f.p.directServer.SetTools(f.p.withDirectBuiltins(f.p.renderDirectTools(cat))...)
	f.p.publishDirectCatalog(cat)
}

func (f *autoFixture) decide(t testing.TB, ctx context.Context) autoroute.Record {
	t.Helper()
	f.p.autoRouting.decide(ctx)
	latest := f.p.autoRouting.snapshot().Latest
	require.NotEmpty(t, latest)
	return latest[0]
}

func adminRequest() context.Context {
	return withDirectRequestKindBox(auth.WithAuthContext(context.Background(), auth.AdminContext()))
}

// servedTokens counts what a fixed surface lists to ctx, independently of the
// code under test: another tokenizer instance over the marshalled result.
func servedTokens(t *testing.T, ctx context.Context, srv *mcpserver.MCPServer) int {
	t.Helper()
	resp, err := json.Marshal(srv.HandleMessage(ctx, json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)))
	require.NoError(t, err)
	var envelope struct {
		Result json.RawMessage `json:"result"`
	}
	require.NoError(t, json.Unmarshal(resp, &envelope))
	require.NotEmpty(t, envelope.Result)
	enc, err := tiktoken.GetEncoding("cl100k_base")
	require.NoError(t, err)
	return len(enc.Encode(string(envelope.Result), nil, nil))
}

func readTool(server, name string) *config.ToolMetadata {
	yes := true
	return &config.ToolMetadata{
		ServerName: server, Name: name, Description: "Reads " + name, Hash: server + "/" + name,
		ParamsJSON:  `{"type":"object","properties":{"q":{"type":"string","description":"What to look for"}},"required":["q"]}`,
		Annotations: &config.ToolAnnotations{ReadOnlyHint: &yes},
	}
}

func writeTool(server, name string) *config.ToolMetadata {
	tool := readTool(server, name)
	no := false
	tool.Annotations = &config.ToolAnnotations{ReadOnlyHint: &no, DestructiveHint: &no}
	return tool
}

// SC-002: the recorded tokens are those of the listings the fixed endpoints
// serve to the same caller. code_execution is off because it is the one
// built-in auto adds to the direct rungs.
func TestAutoRouting_MeasuresTheServedListings(t *testing.T) {
	tools := loadDeferredCorpus(t)
	off := func(c *config.Config) { c.EnableCodeExecution = false }
	ctx := adminRequest()

	f := newAutoFixture(t, tools, off)
	rec := f.decide(t, ctx)
	require.Equal(t, autoroute.DirectFull, rec.Rung)
	assert.Equal(t, autoroute.Fitted, rec.Reason)
	assert.Equal(t, 12000, rec.BudgetTokens)
	assert.Equal(t, "cl100k_base", rec.Encoding)
	assert.Equal(t, autoroute.Scope{Category: autoroute.ScopeUnscoped}, rec.Scope)
	assert.NotEmpty(t, rec.Revision)
	assert.Equal(t, servedTokens(t, ctx, f.p.directServer), *rec.Candidates[0].Tokens)
	assert.Equal(t, servedTokens(t, ctx, f.p.callToolServer), *rec.Candidates[2].Tokens)
	assert.Equal(t, 45, *rec.Candidates[0].ListedTools)
	assert.Equal(t, 45, *rec.Candidates[0].DiscoverableTools)
	assert.Zero(t, *rec.Candidates[2].ListedTools)
	assert.Equal(t, 45, *rec.Candidates[2].DiscoverableTools)
	assert.Equal(t, *rec.Candidates[0].ListedServers, *rec.Candidates[2].DiscoverableServers)

	deferred := newAutoFixture(t, tools, func(c *config.Config) {
		off(c)
		c.DirectToolResponseMode = config.DirectToolResponseModeDeferred
	})
	assert.Equal(t, servedTokens(t, ctx, deferred.p.directServer), *rec.Candidates[1].Tokens)
	assert.Less(t, *rec.Candidates[1].Tokens, *rec.Candidates[0].Tokens)
	assert.Equal(t, rec.Candidates, deferred.decide(t, ctx).Candidates,
		"a fixed endpoint's serialization setting is not an input")
}

func TestAutoRouting_CodeExecutionIsPartOfEveryRung(t *testing.T) {
	tools := []*config.ToolMetadata{readTool("a", "one")}
	with := newAutoFixture(t, tools, func(c *config.Config) { c.EnableCodeExecution = true }).decide(t, adminRequest())
	without := newAutoFixture(t, tools, func(c *config.Config) { c.EnableCodeExecution = false }).decide(t, adminRequest())
	for i := range with.Candidates {
		assert.Greaterf(t, *with.Candidates[i].Tokens, *without.Candidates[i].Tokens, "%s", with.Candidates[i].Rung)
	}
}

func TestAutoRouting_LargeCatalogLandsOnRetrieve(t *testing.T) {
	f := newAutoFixture(t, loadDeferredLargeCorpus(t), nil)
	start := time.Now()
	rec := f.decide(t, adminRequest())
	fresh := time.Since(start)
	start = time.Now()
	f.decide(t, adminRequest())
	t.Logf("527 tools: full=%d deferred=%d retrieve=%d tokens; fresh verdict %s, repeated %s",
		*rec.Candidates[0].Tokens, *rec.Candidates[1].Tokens, *rec.Candidates[2].Tokens, fresh, time.Since(start))

	assert.Equal(t, autoroute.RetrieveCompact, rec.Rung)
	assert.Equal(t, autoroute.Fitted, rec.Reason)
	assert.Greater(t, *rec.Candidates[1].Tokens, 12000)
	assert.Len(t, f.p.autoRouting.snapshot().Recent, 1, "an unchanged catalog keeps its verdict")
}

// Measuring must not touch what the fixed endpoints publish.
func TestAutoRouting_LeavesThePublishedCatalogAlone(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, nil)
	cat := f.p.loadDirectCatalog()
	entry, ok := cat.Lookup("a__one")
	require.True(t, ok)
	before := *entry
	f.decide(t, adminRequest())
	assert.Same(t, cat, f.p.loadDirectCatalog())
	assert.Equal(t, before, *entry)
}

func TestAutoRouting_BudgetChangeAppliesToTheNextSession(t *testing.T) {
	f := newAutoFixture(t, loadDeferredCorpus(t), nil)
	require.Equal(t, autoroute.DirectFull, f.decide(t, adminRequest()).Rung)

	cfg := f.rt.Config()
	budget := 100
	cfg.ContextBudgetTokens = &budget
	rec := f.decide(t, adminRequest())
	assert.Equal(t, autoroute.RetrieveCompact, rec.Rung)
	assert.Equal(t, autoroute.BudgetBelowAll, rec.Reason)
	assert.Equal(t, 100, rec.BudgetTokens)
	assert.Nil(t, rec.PriorEligibility, "a budget change resets the history")
}

func TestAutoRouting_WithoutATokenizerServesTheFloor(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, nil)
	tok, ok := f.rt.Tokenizer().(*tokens.DefaultTokenizer)
	require.True(t, ok)
	tok.SetEnabled(false)

	rec := f.decide(t, adminRequest())
	assert.Equal(t, autoroute.RetrieveCompact, rec.Rung)
	assert.Equal(t, autoroute.TokenizerUnavailable, rec.Reason)
	assert.Nil(t, rec.Candidates[0].Tokens, "an unknown count is never zero")

	tok.SetEnabled(true)
	assert.Equal(t, autoroute.DirectFull, f.decide(t, adminRequest()).Rung)
}

func TestAutoRouting_FailureNeverEscapes(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, nil)
	f.p.autoRouting.maxResultSize = func() int { panic("boom") }
	var rec autoroute.Record
	require.NotPanics(t, func() { rec = f.decide(t, adminRequest()) })
	assert.Equal(t, autoroute.MeasurementError, rec.Reason)
	assert.Equal(t, autoroute.RetrieveCompact, rec.Rung)
}

// US4: a scoped caller is measured on its own catalog.
func TestAutoRouting_MeasuresTheCallersCatalog(t *testing.T) {
	tools := append(loadDeferredLargeCorpus(t), readTool("mine", "look"), writeTool("mine", "change"))
	f := newAutoFixture(t, tools, func(c *config.Config) {
		c.Profiles = []config.ProfileConfig{{Name: "small", Servers: []string{"mine"}}}
	})
	for _, name := range []string{"look", "change"} {
		require.NoError(t, f.p.storage.SaveToolApproval(&storage.ToolApprovalRecord{
			ServerName: "mine", ToolName: name, Status: storage.ToolApprovalStatusApproved,
		}))
	}
	token := func(perms []string, pin string, servers ...string) context.Context {
		return withDirectRequestKindBox(auth.WithAuthContext(context.Background(), &auth.AuthContext{
			Type: auth.AuthTypeAgent, TokenKind: auth.KindAgent, AgentName: "bot",
			AllowedServers: servers, Permissions: perms, ProfilePin: pin,
		}))
	}

	require.Equal(t, autoroute.RetrieveCompact, f.decide(t, adminRequest()).Rung)

	rw := f.decide(t, token([]string{auth.PermRead, auth.PermWrite}, "", "mine"))
	assert.Equal(t, autoroute.DirectFull, rw.Rung)
	assert.Equal(t, autoroute.Scope{Category: autoroute.ScopeToken}, rw.Scope)
	assert.Equal(t, 2, *rw.Candidates[0].ListedTools)
	assert.Equal(t, 1, *rw.Candidates[0].ListedServers)

	ro := f.decide(t, token([]string{auth.PermRead}, "", "mine"))
	assert.Equal(t, 1, *ro.Candidates[0].ListedTools, "the direct listing hides over-tier tools")
	assert.Equal(t, 2, *ro.Candidates[2].DiscoverableTools, "retrieve discovery ignores tiers")

	pinned := f.decide(t, token([]string{auth.PermRead, auth.PermWrite}, "small", "*"))
	assert.Equal(t, autoroute.DirectFull, pinned.Rung)
	assert.Equal(t, autoroute.Scope{Category: autoroute.ScopeProfile, Profile: "small"}, pinned.Scope)
	assert.Equal(t, 2, *pinned.Candidates[0].ListedTools)

	assert.Len(t, f.p.autoRouting.snapshot().Latest, 4, "each authorization keeps its own verdict")
}

// FR-008 and the settlement edge case, per scope.
func TestAutoRouting_WaitsForServersInScope(t *testing.T) {
	ready, late := readTool("ready", "one"), readTool("late", "two")
	f := newAutoFixture(t, []*config.ToolMetadata{ready, late}, nil)
	f.rt.Supervisor().StateView().UpdateServer("late", func(s *stateview.ServerStatus) {
		s.Connected, s.ToolsDiscovered, s.Tools = false, false, nil
	})
	f.publish([]*config.ToolMetadata{ready})
	scoped := withDirectRequestKindBox(auth.WithAuthContext(context.Background(), &auth.AuthContext{
		Type: auth.AuthTypeAgent, TokenKind: auth.KindAgent, AllowedServers: []string{"ready"}, Permissions: []string{auth.PermRead},
	}))

	rec := f.decide(t, adminRequest())
	assert.Equal(t, autoroute.CatalogPending, rec.Reason)
	assert.Equal(t, autoroute.RetrieveCompact, rec.Rung)
	assert.Equal(t, autoroute.Fitted, f.decide(t, scoped).Reason, "a server out of scope holds nobody up")

	f.discover([]*config.ToolMetadata{late}, "late")
	assert.Equal(t, autoroute.CatalogPending, f.decide(t, adminRequest()).Reason, "discovered but not yet published")
	f.publish([]*config.ToolMetadata{ready, late})
	rec = f.decide(t, adminRequest())
	assert.Equal(t, autoroute.DirectFull, rec.Rung)
	assert.Equal(t, 2, *rec.Candidates[0].ListedTools)
}

func TestAutoRouting_StopsWaiting(t *testing.T) {
	down := func(f *autoFixture, stopped bool) {
		f.rt.Supervisor().StateView().UpdateServer("late", func(s *stateview.ServerStatus) {
			s.Connected, s.ToolsDiscovered, s.Tools, s.RetryStopped = false, false, nil, stopped
		})
	}
	tools := []*config.ToolMetadata{readTool("ready", "one"), readTool("late", "two")}

	t.Run("after the admission window", func(t *testing.T) {
		f := newAutoFixture(t, tools, nil)
		down(f, false)
		require.Equal(t, autoroute.CatalogPending, f.decide(t, adminRequest()).Reason)
		f.clock = f.clock.Add(autoroute.AdmissionWindow)
		assert.Equal(t, autoroute.Fitted, f.decide(t, adminRequest()).Reason)

		// A new connection configuration opens a new window.
		edited := *f.rt.Config().Servers[1]
		edited.Args = []string{"--other"}
		f.rt.Config().Servers[1] = &edited
		f.p.autoRouting.observeConfig()
		assert.Equal(t, autoroute.CatalogPending, f.decide(t, adminRequest()).Reason)
	})
	t.Run("when retries stopped", func(t *testing.T) {
		f := newAutoFixture(t, tools, nil)
		down(f, true)
		assert.Equal(t, autoroute.Fitted, f.decide(t, adminRequest()).Reason)
	})
	t.Run("for a disabled or quarantined server", func(t *testing.T) {
		for _, edit := range []func(*config.ServerConfig){
			func(s *config.ServerConfig) { s.Enabled = false },
			func(s *config.ServerConfig) { s.Quarantined = true },
		} {
			f := newAutoFixture(t, tools, nil)
			down(f, false)
			edit(f.rt.Config().Servers[1])
			assert.Equal(t, autoroute.Fitted, f.decide(t, adminRequest()).Reason)
		}
	})
}

// Only an initialize on the marked (/mcp) handler decides, and the listing it
// serves is the unchanged retrieve_tools one.
func TestAutoRouting_InitializeOnTheDefaultEndpointDecides(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, nil)
	s := f.p.mainServer
	assert.Same(t, f.p.callToolServer, f.p.GetMCPServerForMode(config.RoutingModeAuto))

	serve := func(marked bool) string {
		var h = s.mcpAuthMiddleware(mcpserver.NewStreamableHTTPServer(f.p.GetMCPServerForMode(config.RoutingModeAuto),
			mcpserver.WithDisableLocalhostProtection(true)))
		if marked {
			h = autoRoutedEndpoint(h)
		}
		srv := httptest.NewServer(h)
		t.Cleanup(func() { closeHTTPFixture(srv) })
		return srv.URL
	}
	legacy := legacyEra()

	newRawEraClient(t, serve(false), legacy)
	assert.Empty(t, f.p.autoRouting.snapshot().Latest)

	newRawEraClient(t, serve(true), legacy)
	snap := f.p.autoRouting.snapshot()
	require.Len(t, snap.Latest, 1)
	assert.Equal(t, autoroute.DirectFull, snap.Latest[0].Rung)

	got := s.AutoRouting()
	require.NotNil(t, got)
	assert.False(t, got.Applied)
	assert.Equal(t, "decided", got.State)
}

func TestAutoRouting_IsAbsentInFixedModes(t *testing.T) {
	p, _ := createTestProxyWithRuntime(t, nil)
	assert.Nil(t, p.autoRouting)
	assert.Nil(t, p.mainServer.AutoRouting())
}

func TestAutoRouting_CountCacheIsBounded(t *testing.T) {
	f := newAutoFixture(t, nil, nil)
	for i := range maxCountedPayloads + 10 {
		_, _, err := f.p.autoRouting.count(f.rt.Tokenizer(), []byte(fmt.Sprintf("payload %d", i)))
		require.NoError(t, err)
	}
	assert.LessOrEqual(t, len(f.p.autoRouting.counts), maxCountedPayloads)
}

// A budget changed and restored with nobody connecting in between still resets
// the history: the event listener feeds it, not only the next initialize.
func TestAutoRouting_FollowsConfigEvents(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, nil)
	s := f.p.mainServer
	s.logger = zap.NewNop()
	f.decide(t, adminRequest())

	for _, budget := range []int{500, 12000} {
		f.rt.Config().ContextBudgetTokens = &budget
		ch := make(chan runtime.Event, 1)
		ch <- runtime.Event{Type: runtime.EventTypeConfigSaved}
		close(ch)
		s.listenForRoutingModeRefresh(ch)
	}
	f.decide(t, adminRequest())
	assert.Len(t, f.p.autoRouting.snapshot().Recent, 2)
}

// A profile over all servers is one scope, however many servers there are:
// adding one is a catalog change, which the hysteresis band absorbs.
func TestAutoRouting_AllServersProfileKeepsItsScope(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, nil)
	// Not through the constructor: migrating a legacy config drops "*".
	install := func(extra ...*config.ServerConfig) {
		cfg := *f.rt.Config()
		cfg.Servers = append(slices.Clone(cfg.Servers), extra...)
		cfg.Profiles = []config.ProfileConfig{
			{Name: "everything", Servers: []string{config.ProfileAllServers}},
			{Name: "listed", Servers: []string{"a"}},
		}
		require.NoError(t, f.rt.ConfigService().Update(&cfg, configsvc.UpdateTypeModify, "test"))
		f.p.mainServer.warmProfileIndex()
	}
	caller := func(pin string) autoCaller {
		return f.p.autoRouting.callerOf(auth.WithAuthContext(context.Background(), &auth.AuthContext{
			Type: auth.AuthTypeAgent, TokenKind: auth.KindAgent, AllowedServers: []string{"*"},
			Permissions: []string{auth.PermRead}, ProfilePin: pin,
		}))
	}
	install()
	everything, listed := caller("everything"), caller("listed")
	require.True(t, everything.resolution.Scope.Allows("a"))
	require.NotEqual(t, everything.key, listed.key)

	install(&config.ServerConfig{Name: "b", Command: "true", Protocol: "stdio", Enabled: true})
	require.True(t, caller("everything").resolution.Scope.Allows("b"))
	assert.Equal(t, everything.key, caller("everything").key)
	assert.Equal(t, listed.key, caller("listed").key)
}

// The retrieve rung counts what a search returns: the approved tools of a
// server that is offline, and no tool that waits for approval.
func TestAutoRouting_DiscoverableIsWhatSearchFinds(t *testing.T) {
	held := readTool("up", "held")
	tools := []*config.ToolMetadata{readTool("up", "one"), readTool("off", "two")}
	f := newAutoFixture(t, tools, nil)
	f.discover(append(tools, held), "up")
	f.rt.Supervisor().StateView().UpdateServer("off", func(s *stateview.ServerStatus) {
		s.Connected, s.ToolsDiscovered, s.Tools, s.RetryStopped = false, false, nil, true
	})
	rec := f.decide(t, adminRequest())
	require.NotNil(t, rec.Candidates[2].DiscoverableTools)
	assert.Equal(t, 2, *rec.Candidates[2].DiscoverableTools)
	assert.Equal(t, 2, *rec.Candidates[2].DiscoverableServers)
}

func TestAutoRouting_WaitsForAServiceTheServerNeeds(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("ready", "one"), readTool("late", "two")}, nil)
	f.rt.Supervisor().StateView().UpdateServer("late", func(s *stateview.ServerStatus) {
		s.Connected, s.ToolsDiscovered, s.Tools = false, false, nil
	})
	wait := &types.ServiceWait{Service: "db"}
	f.p.upstreamManager.SetServiceGate(func([]string) *types.ServiceWait { return wait })
	needy := *f.rt.Config().Servers[1]
	needy.DependsOn = []string{"db"}
	f.rt.Config().Servers[1] = &needy

	require.Equal(t, autoroute.CatalogPending, f.decide(t, adminRequest()).Reason)
	f.clock = f.clock.Add(time.Minute)
	assert.Equal(t, autoroute.CatalogPending, f.decide(t, adminRequest()).Reason, "it has not tried to connect yet")

	wait = &types.ServiceWait{Service: "db", Problem: true}
	assert.Equal(t, autoroute.CatalogPending, f.decide(t, adminRequest()).Reason, "a slow image pull is a problem, and still ends")

	wait = &types.ServiceWait{Service: "db", Problem: true, NeedsConfigChange: true}
	assert.Equal(t, autoroute.Fitted, f.decide(t, adminRequest()).Reason, "a disabled service will not start by waiting")

	wait = nil
	assert.Equal(t, autoroute.CatalogPending, f.decide(t, adminRequest()).Reason, "its own window starts now")
	f.clock = f.clock.Add(autoroute.AdmissionWindow)
	assert.Equal(t, autoroute.Fitted, f.decide(t, adminRequest()).Reason)
}
