package server

import (
	"context"
	"encoding/json"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/hash"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toollisting"
)

// A front-door call to a sleeping server must wake it instead of
// being refused by the not-connected pre-dispatch gate. That gate used to
// answer "not connected" before Manager.CallTool's reconnect_on_use branch
// could run, so retained tools were listed but uncallable.
func TestIdleSleep_CallToolVariantWakesSleepingServer(t *testing.T) {
	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{
		{Name: "sleepy", Enabled: true, ReconnectOnUse: true},
	})
	proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
	up := startCountingUpstream(t, proxy, rt, "sleepy", readSpec("echo"))

	client, ok := proxy.upstreamManager.GetClient("sleepy")
	require.True(t, ok)
	liveCfg := *client.GetConfig()
	liveCfg.ReconnectOnUse = true
	client.SetConfig(&liveCfg)

	require.NoError(t, client.Disconnect())
	require.False(t, client.IsConnected())
	rt.Supervisor().StateView().UpdateServer("sleepy", func(s *stateview.ServerStatus) {
		s.Connected = false
		s.Sleeping = true
	})
	rt.Supervisor().SetSleepingMarkerForTest("sleepy", true)

	_, text := callToolReadResult(t, proxy, adminCtx(), "sleepy:echo")
	assert.NotContains(t, text, "is not connected", "a sleeping server must be woken, not refused")
	assert.Equal(t, int64(1), up.count.Load(), "the call must reach the upstream after the wake")
	assert.True(t, client.IsConnected(), "a successful wake leaves the client connected")
	assert.False(t, client.LastActivity().IsZero(), "the wake request stamps activity")
	// Clearing the retained marker and emitting server_woken is the supervisor
	// connect handler's job (pinned by
	// internal/runtime/supervisor/idle_sleep_observability_test.go). This
	// fixture runs no supervisor event loop, so asserting the event here would
	// test the fixture, not the wake; the manager-side effects above are what
	// this layer owns.
}

// A sleeping server is woken even when reconnect_on_use is off: waking is
// independent of that flag (spec 144 "Kept for v1"). The flag keeps its old
// meaning only for a server that is down for another reason.
func TestIdleSleep_CallToolVariantWakesWithoutReconnectOnUse(t *testing.T) {
	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{
		{Name: "sleepy", Enabled: true},
	})
	proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
	up := startCountingUpstream(t, proxy, rt, "sleepy", readSpec("echo"))

	client, ok := proxy.upstreamManager.GetClient("sleepy")
	require.True(t, ok)
	liveCfg := *client.GetConfig()
	liveCfg.ReconnectOnUse = false
	client.SetConfig(&liveCfg)

	require.NoError(t, client.Disconnect())
	rt.Supervisor().StateView().UpdateServer("sleepy", func(s *stateview.ServerStatus) {
		s.Connected = false
		s.Sleeping = true
	})
	rt.Supervisor().SetSleepingMarkerForTest("sleepy", true)

	_, text := callToolReadResult(t, proxy, adminCtx(), "sleepy:echo")
	assert.NotContains(t, text, "is not connected", "a sleeping server must be woken, not refused")
	assert.Equal(t, int64(1), up.count.Load(), "the call must reach the upstream after the wake")
	assert.True(t, client.IsConnected(), "a successful wake leaves the client connected")
}

// Wake eligibility is sleep-scoped and refuses every shape that is
// not an intentional sleep, so an erroring/OAuth-pending/disabled server keeps
// its fast not-connected answer instead of blocking for the wake budget.
func TestWakeOnUseEligible_Negatives(t *testing.T) {
	base := func() *config.ServerConfig {
		return &config.ServerConfig{Name: "s", Enabled: true, ReconnectOnUse: true}
	}
	cases := []struct {
		name        string
		cfg         *config.ServerConfig
		sleeping    bool
		loggedOut   bool
		needsSignIn bool
		want        bool
	}{
		{"sleeping eligible", base(), true, false, false, true},
		{"not sleeping", base(), false, false, false, false},
		{"disabled", func() *config.ServerConfig { c := base(); c.Enabled = false; return c }(), true, false, false, false},
		{"quarantined", func() *config.ServerConfig { c := base(); c.Quarantined = true; return c }(), true, false, false, false},
		{"reconnect off still wakes a sleeper", func() *config.ServerConfig { c := base(); c.ReconnectOnUse = false; return c }(), true, false, false, true},
		{"user logged out", base(), true, true, false, false},
		{"needs sign-in", base(), true, false, true, false},
		{"nil config", nil, true, false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, wakeOnUseEligible(tc.cfg, tc.sleeping, tc.loggedOut, tc.needsSignIn))
		})
	}
}

// Finding 4: canWakeOnUse must read the supervisor's retained snapshot, not
// the StateView, which lags it. The two are seeded in opposite directions.
func TestIdleSleep_CanWakeOnUseReadsAuthoritativeSnapshot(t *testing.T) {
	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{
		{Name: "sleepy", Enabled: true, ReconnectOnUse: true},
	})
	require.NoError(t, proxy.upstreamManager.AddServerConfig("sleepy", &config.ServerConfig{
		Name: "sleepy", Enabled: true, ReconnectOnUse: true, Protocol: "http", URL: "http://127.0.0.1:1",
	}))
	client, ok := proxy.upstreamManager.GetClient("sleepy")
	require.True(t, ok)

	// StateView says awake; the authoritative snapshot says sleeping.
	rt.Supervisor().StateView().UpdateServer("sleepy", func(s *stateview.ServerStatus) {
		s.Connected = false
		s.Sleeping = false
	})
	rt.Supervisor().SetSleepingMarkerForTest("sleepy", true)
	assert.True(t, proxy.canWakeOnUse(client, "sleepy"), "the snapshot's sleeping marker wins over a lagging StateView")

	// StateView says sleeping; the snapshot says awake.
	rt.Supervisor().StateView().UpdateServer("sleepy", func(s *stateview.ServerStatus) {
		s.Sleeping = true
	})
	rt.Supervisor().SetSleepingMarkerForTest("sleepy", false)
	assert.False(t, proxy.canWakeOnUse(client, "sleepy"), "a lagging StateView must not admit a wake")
}

// A waking call that is admitted must dispatch PINNED or refuse: a
// concurrent connection change between the wake and the dispatch is refused,
// never executed on the new generation.
func TestIdleSleep_WakeThenDispatchIsPinned(t *testing.T) {
	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{
		{Name: "sleepy", Enabled: true, ReconnectOnUse: true},
	})
	up := startCountingUpstream(t, proxy, rt, "sleepy", readSpec("echo"))
	client, ok := proxy.upstreamManager.GetClient("sleepy")
	require.True(t, ok)
	liveCfg := *client.GetConfig()
	liveCfg.ReconnectOnUse = true
	client.SetConfig(&liveCfg)

	reg, release := holdAdmissionSlot(t, proxy, "sleepy")
	require.NoError(t, client.Disconnect())
	rt.Supervisor().StateView().UpdateServer("sleepy", func(s *stateview.ServerStatus) {
		s.Connected = false
		s.Sleeping = true
	})
	rt.Supervisor().SetSleepingMarkerForTest("sleepy", true)

	done := make(chan string, 1)
	go func() {
		_, text := callToolReadResult(t, proxy, adminCtx(), "sleepy:echo")
		done <- text
	}()
	// The call wakes the server, then parks in the admission queue.
	require.Eventually(t, func() bool {
		return reg.Server("sleepy").Stats().Queued == 1
	}, 5*time.Second, 10*time.Millisecond, "the woken call must be parked in the admission queue")

	// Move the connection while the pinned call waits.
	rt.Supervisor().SetSleepingMarkerForTest("sleepy", false)
	require.NoError(t, client.Disconnect())
	require.NoError(t, proxy.upstreamManager.ConnectAll(context.Background()))
	require.Eventually(t, client.IsConnected, 10*time.Second, 50*time.Millisecond)
	release()

	var text string
	select {
	case text = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the queued call never returned")
	}
	assert.Contains(t, text, "discovery has not completed", "a pin that no longer matches must refuse, got %s", text)
	assert.Equal(t, int64(0), up.count.Load(), "the call must never reach the new upstream generation")
}

// An intentionally sleeping server is stopped, not
// removed. Its last-good tools must stay on the direct surface even though live
// discovery (which lists CONNECTED servers only) no longer returns them, so
// tools/list does not move and a tools/call can still reach the unpinned
// Manager.CallTool path that wakes the server through reconnect_on_use.

// idleSleepToolInfo is the retained definition the supervisor keeps in the
// StateView across sleep. Raw name, schema and annotations are exactly the
// fields the StateView -> ToolMetadata mapping carries over.
func idleSleepToolInfo() stateview.ToolInfo {
	return stateview.ToolInfo{
		Name:        "echo",
		Description: "Echo a message",
		InputSchema: map[string]interface{}{
			"type":       "object",
			"properties": map[string]interface{}{"text": map[string]interface{}{"type": "string"}},
		},
		Annotations: &config.ToolAnnotations{ReadOnlyHint: boolPtr(true)},
	}
}

// idleSleepLiveTool is what a CONNECTED sleepy server would contribute to live
// discovery. Its contract fields are identical to the StateView copy above so
// a sleep event must not change the rendered listing.
func idleSleepLiveTool() *config.ToolMetadata {
	info := idleSleepToolInfo()
	return &config.ToolMetadata{
		ServerName:  "sleepy",
		Name:        info.Name,
		Description: info.Description,
		ParamsJSON:  `{"properties":{"text":{"type":"string"}},"type":"object"}`,
		Hash:        hash.ComputeToolHashWithOutputSchema("sleepy", info.Name, info.Description, info.InputSchema, info.OutputSchemaJSON),
		Annotations: &config.ToolAnnotations{ReadOnlyHint: boolPtr(true)},
	}
}

// idleSleepProxy builds a proxy with a real runtime/StateView and a fake
// discovery that, like Manager.DiscoverToolsWithFailures, lists only connected
// servers. No server is sleeping until a test sets it.
func idleSleepProxy(t *testing.T) (*MCPProxyServer, *fakeDirectDiscovery) {
	t.Helper()
	p, _ := createTestProxyWithRuntime(t, []*config.ServerConfig{
		{Name: "sleepy", Enabled: true},
		{Name: "live", Enabled: true},
	})
	fake := &fakeDirectDiscovery{tools: []*config.ToolMetadata{
		{ServerName: "live", Name: "ping", Description: "Ping", ParamsJSON: `{"type":"object"}`, Hash: "h-ping"},
	}}
	p.directDiscovery = fake.discover
	return p, fake
}

func listedDirectNames(t *testing.T, p *MCPProxyServer) []string {
	t.Helper()
	names := make([]string, 0)
	for name := range p.directServer.ListTools() {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// While connected, sleepy__echo comes from live discovery; after sleep it must
// come from the StateView with the very same contract, so the listing is
// unchanged and the rebuild short-circuits (no SetTools, no list_changed).
func TestIdleSleep_SleepEventKeepsListingAndSkipsRebuild(t *testing.T) {
	p, fake := idleSleepProxy(t)
	view := p.mainServer.runtime.Supervisor().StateView()
	view.UpdateServer("sleepy", func(st *stateview.ServerStatus) {
		st.Name = "sleepy"
		st.Sleeping = false
		st.Connected = true
		st.Tools = []stateview.ToolInfo{idleSleepToolInfo()}
	})
	fake.tools = append(fake.tools, idleSleepLiveTool())

	p.RefreshDirectModeTools()
	before := listedDirectNames(t, p)
	require.Contains(t, before, "sleepy__echo", "precondition: the tool is listed while connected")
	generation := p.loadDirectCatalog().Generation()

	// Sleep event: the supervisor keeps the tools but marks the server asleep
	// and disconnected; live discovery therefore drops it.
	view.UpdateServer("sleepy", func(st *stateview.ServerStatus) {
		st.Sleeping = true
		st.Connected = false
	})
	fake.tools = fake.tools[:1]

	p.RefreshDirectModeTools()
	assert.Equal(t, before, listedDirectNames(t, p),
		"sleep alone must not change tools/list")
	assert.Equal(t, generation, p.loadDirectCatalog().Generation(),
		"an unchanged surface must skip SetTools, so no list_changed is emitted")
}

// The catalog must expose the sleeping server's tool even when live discovery
// returns nothing for it. Annotations survive so the existing callability
// filters keep their decisions.
func TestIdleSleep_DirectCatalogRetainsSleepingTool(t *testing.T) {
	p, _ := idleSleepProxy(t)
	p.mainServer.runtime.Supervisor().StateView().UpdateServer("sleepy", func(st *stateview.ServerStatus) {
		st.Name = "sleepy"
		st.Sleeping = true
		st.Connected = false
		st.Tools = []stateview.ToolInfo{idleSleepToolInfo()}
	})

	p.RefreshDirectModeTools()

	cat := p.loadDirectCatalog()
	require.NotNil(t, cat)
	entry, ok := cat.Lookup("sleepy__echo")
	require.True(t, ok, "the sleeping server's tool must stay in the direct catalog")
	assert.Equal(t, "sleepy", entry.ServerName)
	assert.Equal(t, "echo", entry.ToolName)
	assert.Equal(t, idleSleepLiveTool().ParamsJSON, entry.ParamsJSON)
	require.NotNil(t, entry.Annotations)
	assert.True(t, *entry.Annotations.ReadOnlyHint)

	_, ok = cat.Lookup("live__ping")
	assert.True(t, ok, "live results are untouched")

	registered := p.directServer.ListTools()
	_, ok = registered["sleepy__echo"]
	assert.True(t, ok, "the tool is registered, so tools/call can resolve it and wake the server")
	_, ok = registered["describe_tool"]
	assert.True(t, ok, "built-ins are untouched")
}

// Defensive: even if a sleeping server also appears in the live result, the
// tool must be admitted once, with the live definition winning. A duplicate
// would render two entries with one display name and confuse the catalog.
func TestIdleSleep_DirectCatalogDoesNotDuplicateLiveTool(t *testing.T) {
	p, fake := idleSleepProxy(t)
	p.mainServer.runtime.Supervisor().StateView().UpdateServer("sleepy", func(st *stateview.ServerStatus) {
		st.Name = "sleepy"
		st.Sleeping = true
		st.Connected = false
		st.Tools = []stateview.ToolInfo{idleSleepToolInfo()}
	})
	fake.tools = append(fake.tools, idleSleepLiveTool())

	p.RefreshDirectModeTools()

	cat := p.loadDirectCatalog()
	require.NotNil(t, cat)
	assert.Equal(t, 2, cat.Len(), "one live tool and one sleeping tool, not a duplicate")
	count := 0
	for _, name := range cat.DisplayNames() {
		if name == "sleepy__echo" {
			count++
		}
	}
	assert.Equal(t, 1, count, "sleepy__echo is admitted exactly once")

	entry, ok := cat.Lookup("sleepy__echo")
	require.True(t, ok)
	assert.Equal(t, "Echo a message", entry.Description, "the live result wins over the retained copy")
}

// Spec 137: the StateView -> ToolMetadata projection used for sleeping tools
// must preserve listing extras exactly as toolInfosFromMetadata does, and
// derive the digest the same way discovery does. A missing digest would make a
// sleeping tool look different from its live counterpart to index consumers.
func TestIdleSleep_SleepingToolKeepsListingExtrasAndDigest(t *testing.T) {
	extras := &toollisting.Extras{
		Title:        "Echo",
		Icons:        []toollisting.Icon{{Src: "https://example.test/icon.png"}},
		Meta:         json.RawMessage(`{"vendor/x":1}`),
		DeferLoading: true,
		TaskSupport:  "optional",
	}
	info := idleSleepToolInfo()
	info.Listing = extras

	p, fake := idleSleepProxy(t)
	p.mainServer.runtime.Supervisor().StateView().UpdateServer("sleepy", func(st *stateview.ServerStatus) {
		st.Name = "sleepy"
		st.Sleeping = true
		st.Connected = false
		st.Tools = []stateview.ToolInfo{info}
	})

	merged := p.mergeSleepingDirectTools(fake.tools)
	var found *config.ToolMetadata
	for _, tool := range merged {
		if tool.ServerName == "sleepy" && tool.Name == "echo" {
			found = tool
			break
		}
	}
	require.NotNil(t, found, "the sleeping tool must be projected onto the direct surface")
	assert.Same(t, extras, found.Listing, "title, icons, defer_loading and task_support must survive")
	wantDigest := toollisting.ListingDigest(extras)
	require.NotEmpty(t, wantDigest, "precondition: these extras have a digest")
	assert.Equal(t, wantDigest, found.ListingDigest)
}

// Default-off: a server with retained tools but Sleeping=false is still a
// normal discoverable server, so the StateView is not a back door for tools of
// disconnected/wakeable-but-not-sleeping servers.
func TestIdleSleep_NoSleepingStatusLeavesDirectCatalogUnchanged(t *testing.T) {
	p, _ := idleSleepProxy(t)
	p.mainServer.runtime.Supervisor().StateView().UpdateServer("sleepy", func(st *stateview.ServerStatus) {
		st.Name = "sleepy"
		st.Sleeping = false
		st.Connected = false
		st.Tools = []stateview.ToolInfo{idleSleepToolInfo()}
	})

	p.RefreshDirectModeTools()

	cat := p.loadDirectCatalog()
	require.NotNil(t, cat)
	assert.Equal(t, 1, cat.Len())
	_, ok := cat.Lookup("sleepy__echo")
	assert.False(t, ok, "only Sleeping=true servers are merged")
	_, ok = cat.Lookup("live__ping")
	assert.True(t, ok)
}

// TestIdleSleep_DirectTwoCallersJoinWake is Spec 144 FR-021 for the direct
// call-tool path: a second call arriving while the first caller's wake is in
// flight joins the one connect instead of being refused, and both dispatch on
// the single woken connection.
func TestIdleSleep_DirectTwoCallersJoinWake(t *testing.T) {
	proxy, rt := createTestProxyWithRuntime(t, []*config.ServerConfig{
		{Name: "sleepy", Enabled: true},
	})
	proxy.config.IntentDeclaration = &config.IntentDeclarationConfig{StrictServerValidation: false}
	up, handshakeEntered, release, _ := startJoinableUpstream(t, proxy, rt, "sleepy", readSpec("echo"))
	seedWakeContract(t, proxy, "sleepy", "echo", nil)
	sleepTestServer(t, proxy, rt, "sleepy")

	type answer struct {
		text string
		err  error
	}
	first := make(chan answer, 1)
	go func() { text, err := callToolRead(proxy, adminCtx(), "sleepy:echo"); first <- answer{text, err} }()
	select {
	case <-handshakeEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("the wake never reached the initialize handshake")
	}
	require.Eventually(t, func() bool {
		c, ok := proxy.upstreamManager.GetClient("sleepy")
		return ok && c.IsConnecting()
	}, 5*time.Second, 10*time.Millisecond, "fixture: the wake is inside the handshake")

	second := make(chan answer, 1)
	go func() { text, err := callToolRead(proxy, adminCtx(), "sleepy:echo"); second <- answer{text, err} }()

	// Join means wait: the second caller must not be refused while the wake is
	// in flight.
	select {
	case got := <-second:
		t.Fatalf("the second caller returned during the wake: text=%q err=%v", got.text, got.err)
	case <-time.After(500 * time.Millisecond):
	}

	close(release)
	take := func(ch chan answer, who string) answer {
		select {
		case got := <-ch:
			return got
		case <-time.After(15 * time.Second):
			t.Fatalf("%s never returned after the wake was released", who)
			return answer{}
		}
	}
	gotFirst, gotSecond := take(first, "the first caller"), take(second, "the second caller")
	require.NoError(t, gotFirst.err)
	require.NoError(t, gotSecond.err)
	assert.NotContains(t, gotSecond.text, "currently connecting")
	assert.NotContains(t, gotSecond.text, "is not connected")
	assert.Equal(t, int64(2), up.count.Load(), "both callers dispatch on the one woken connection")
}
