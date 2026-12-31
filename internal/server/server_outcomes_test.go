package server

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/health"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/truncate"
)

func TestOutcomesFrom_OrderOverlayAndCap(t *testing.T) {
	discovered := func(name string) bool { return name != "undiscovered" }
	statuses := []runtime.ServerStatus{
		{Name: "off", Status: health.StatusDisabled, Action: health.ActionEnable},
		{Name: "starting", Status: health.StatusConnecting},
		{Name: "undiscovered", Status: health.StatusReady},
		{Name: "fine", Status: health.StatusReady},
		{Name: "signin-b", Status: health.StatusSignInRequired, Action: health.ActionLogin},
		{Name: "signin-a", Status: health.StatusSignInRequired, Action: health.ActionLogin},
		{Name: "down", Status: health.StatusError, Action: health.ActionRestart},
	}
	entries, more := outcomesFrom(statuses, discovered)
	var got []string
	for _, e := range entries {
		got = append(got, e.Server+"="+e.Status)
		assert.Equal(t, health.AgentMessages[e.Status], e.Message)
		assert.NotEmpty(t, e.Message)
	}
	assert.Equal(t, []string{
		"signin-a=sign_in_required", "signin-b=sign_in_required", "down=error", "off=disabled",
		"starting=connecting", "undiscovered=connecting",
	}, got)
	assert.Zero(t, more)

	statuses = nil
	for i := range 23 {
		statuses = append(statuses, runtime.ServerStatus{Name: fmt.Sprintf("s%02d", i), Status: health.StatusDisabled, Action: health.ActionEnable})
	}
	entries, more = outcomesFrom(statuses, discovered)
	assert.Len(t, entries, 20)
	assert.Equal(t, 3, more)
	assert.Equal(t, "s19", entries[19].Server)
}

// breakServer makes a server of the profile fixture unavailable. The error
// text stands for something only the upstream or the operator may know.
func breakServer(rt *runtime.Runtime, name, lastError string) {
	rt.Supervisor().StateView().UpdateServer(name, func(s *stateview.ServerStatus) {
		s.Name, s.Enabled, s.Connected, s.State, s.LastError = name, true, false, "error", lastError
	})
}

const signInError = "OAuth authentication required UPSTREAM-SAID-THIS"

func searchText(t *testing.T, ctx context.Context, proxy *MCPProxyServer, mode string, args map[string]interface{}) string {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = args
	result, err := proxy.handleRetrieveToolsWithMode(ctx, req, mode)
	require.NoError(t, err)
	require.False(t, result.IsError)
	return resultText(t, result)
}

type outcomeResponse struct {
	Servers *[]serverOutcome `json:"unavailable_servers"`
	More    int              `json:"unavailable_servers_more"`
	Usage   string           `json:"usage_instructions"`
	Tools   []map[string]any `json:"tools"`
}

func search(t *testing.T, ctx context.Context, proxy *MCPProxyServer, args map[string]interface{}) outcomeResponse {
	t.Helper()
	text := searchText(t, ctx, proxy, "", args)
	assert.NotContains(t, text, "UPSTREAM-SAID-THIS")
	var out outcomeResponse
	require.NoError(t, json.Unmarshal([]byte(text), &out))
	return out
}

func outcomeNames(r outcomeResponse) []string {
	names := []string{}
	if r.Servers != nil {
		for _, s := range *r.Servers {
			names = append(names, s.Server)
		}
	}
	return names
}

func q(query string, more ...string) map[string]interface{} {
	args := map[string]interface{}{"query": query, "limit": float64(10)}
	for i := 0; i+1 < len(more); i += 2 {
		args[more[i]] = more[i+1]
	}
	return args
}

func TestRetrieveTools_ReportsTheUnavailableServer(t *testing.T) {
	proxy, rt := newProfilesV3Fixture(t)
	indexEnforcementMatrixFixtureTools(t, proxy)

	got := search(t, adminCtx(), proxy, q("list_issues"))
	assert.Nil(t, got.Servers, "every server is ready: no key")

	breakServer(rt, "notion", signInError)
	got = search(t, adminCtx(), proxy, q("list_issues"))
	require.NotNil(t, got.Servers)
	assert.Equal(t, []serverOutcome{{
		Server: "notion", Status: "sign_in_required", Message: "Ask the user to sign in to this server in MCPProxy.",
	}}, *got.Servers)
	assert.NotEmpty(t, got.Tools)
	assert.False(t, strings.HasPrefix(got.Usage, zeroResultOutcomeNote), "tools were found")

	got = search(t, adminCtx(), proxy, q("zzzqqqxxx"))
	assert.Empty(t, got.Tools)
	assert.Equal(t, []string{"notion"}, outcomeNames(got))
	assert.True(t, strings.HasPrefix(got.Usage, zeroResultOutcomeNote+"TOOL SELECTION GUIDE"), got.Usage)

	t.Run("server selector", func(t *testing.T) {
		assert.Nil(t, search(t, adminCtx(), proxy, q("list_issues", "server", "github")).Servers, "the selected server is ready")
		assert.Equal(t, []string{"notion"}, outcomeNames(search(t, adminCtx(), proxy, q("zzzqqqxxx", "server", "notion"))))
		assert.Nil(t, search(t, adminCtx(), proxy, q("list_issues", "server", "nope")).Servers, "an unknown server")
	})
	t.Run("every surface that offers the tool", func(t *testing.T) {
		for _, mode := range []string{"", config.RoutingModeRetrieveTools, config.RoutingModeCodeExecution} {
			assert.True(t, strings.HasPrefix(searchText(t, adminCtx(), proxy, mode, q("list_issues")), `{"unavailable_servers":[{"server":"notion"`), mode)
		}
	})
}

func TestRetrieveTools_OutcomesGolden(t *testing.T) {
	proxy, rt := newProfilesV3Fixture(t)
	indexEnforcementMatrixFixtureTools(t, proxy)
	breakServer(rt, "notion", signInError)
	compareGolden(t, filepath.Join("testdata", "retrieve_unavailable_servers.golden.json"),
		searchText(t, urlProfileCtx(proxy, "work-readonly"), proxy, "", q("list_issues")))
}

func TestRetrieveTools_OutcomeSwitches(t *testing.T) {
	off := false
	for name, set := range map[string]func(*config.Config){
		"agent_server_outcomes":      func(c *config.Config) { c.AgentServerOutcomes = &off },
		"advertise_upstream_servers": func(c *config.Config) { c.AdvertiseUpstreamServers = &off },
	} {
		t.Run(name, func(t *testing.T) {
			proxy, rt := newProfilesV3FixtureWithConfig(t, set)
			indexEnforcementMatrixFixtureTools(t, proxy)
			ready := searchText(t, adminCtx(), proxy, "", q("zzzqqqxxx"))
			breakServer(rt, "notion", signInError)
			assert.Equal(t, ready, searchText(t, adminCtx(), proxy, "", q("zzzqqqxxx")))
		})
	}
}

// Spec 128 US2, SC-002: a caller's answer has the same bytes whether the
// servers outside its reach are ready or not.
func TestRetrieveTools_OutcomesStayInReach(t *testing.T) {
	read := []string{auth.PermRead}
	proxy, rt := newProfilesV3Fixture(t)
	indexEnforcementMatrixFixtureTools(t, proxy)
	all := []string{"filesystem", "github", "notion"}

	client := func(mode, url string) context.Context {
		ctx := auth.WithAuthContext(context.Background(), auth.ClientAuthContext(auth.ClientIdentity{
			ClientID: "cursor", ProfilePin: "work-readonly", ProfileMode: mode,
			AllowedServers: []string{"*"}, Permissions: read,
		}))
		if url != "" {
			ctx = profile.WithProfileScope(ctx, proxy.profileScopeForSlug(url))
		}
		return ctx
	}
	sessionAtURL := func(id, selected, url string) context.Context {
		return profile.WithProfileScope(sessionProfileCtx(t, proxy, id, selected), proxy.profileScopeForSlug(url))
	}
	callers := []struct {
		name  string
		ctx   context.Context
		reach []string
	}{
		{"administrator", adminCtx(), all},
		{"anonymous", context.Background(), all},
		{"agent token", agentCtx([]string{"github"}, read, ""), []string{"github"}},
		{"agent token without servers", agentCtx(nil, read, ""), nil},
		{"pinned token", agentCtx([]string{"*"}, read, "work-readonly"), []string{"github", "notion"}},
		{"pin and grant intersect", agentCtx([]string{"notion", "filesystem"}, read, "work-readonly"), []string{"notion"}},
		{"stale pin", agentCtx([]string{"*"}, read, "deleted-profile"), nil},
		{"profile URL", urlProfileCtx(proxy, "legacy"), []string{"github"}},
		{"client bound to a profile", client(auth.ProfileModeLocked, ""), []string{"github", "notion"}},
		{"client on another profile's URL", client(auth.ProfileModeSwitchable, "work-full"), all},
		{"wide session profile on a narrow URL", sessionAtURL("sess-wide", "work-full", "legacy"), []string{"github"}},
		{"narrow session profile on a wide URL", sessionAtURL("sess-narrow", "legacy", "work-full"), all},
		{"session profile", sessionProfileCtx(t, proxy, "sess-outcomes", "work-readonly"), []string{"github", "notion"}},
	}
	type key struct {
		caller, server, query string
	}
	queries := func(visit func(caller int, args map[string]interface{}, k key)) {
		for i, c := range callers {
			for _, query := range []string{"list_issues", "zzzqqqxxx"} {
				visit(i, q(query), key{c.name, "", query})
				for _, server := range all {
					visit(i, q(query, "server", server), key{c.name, server, query})
				}
			}
		}
	}
	before := map[key]string{}
	queries(func(i int, args map[string]interface{}, k key) {
		before[k] = searchText(t, callers[i].ctx, proxy, "", args)
		assert.NotContains(t, before[k], unavailableServersKey, "%v: every server is ready", k)
	})

	for _, broken := range all {
		st, _ := rt.Supervisor().StateView().GetServer(broken)
		saved := *st
		breakServer(rt, broken, signInError)
		queries(func(i int, args map[string]interface{}, k key) {
			got := searchText(t, callers[i].ctx, proxy, "", args)
			inReach := false
			for _, r := range callers[i].reach {
				inReach = inReach || r == broken
			}
			if inReach && (k.server == "" || k.server == broken) {
				assert.Contains(t, got, `{"unavailable_servers":[{"server":"`+broken+`","status":"sign_in_required"`, "%v", k)
			} else {
				assert.Equal(t, before[k], got, "%v must not learn that %s is unavailable", k, broken)
			}
		})
		rt.Supervisor().StateView().UpdateServer(broken, func(s *stateview.ServerStatus) { *s = saved })
	}
}

func fakeOutcomes(n int) []serverOutcome {
	out := []serverOutcome{}
	for i := range n {
		out = append(out, serverOutcome{Server: fmt.Sprintf("server-%02d", i), Status: "error", Message: health.AgentMessages["error"]})
	}
	return out
}

// Whatever the limit, the delivered text holds the array, the count and the
// note complete, or none of the entries fit at all.
func TestFitOutcomes_DeliveredTextKeepsTheHead(t *testing.T) {
	for _, tools := range []int{0, 1, 2, 30} {
		for _, n := range []int{1, 7, 20} {
			for limit := 300; limit <= 6000; limit += 50 {
				note := ""
				if tools == 0 {
					note = zeroResultOutcomeNote
				}
				var list []map[string]interface{}
				for i := range tools {
					list = append(list, map[string]interface{}{"name": fmt.Sprintf("tool%d", i), "description": strings.Repeat("d", 300), "score": i})
				}
				response := withOutcomes(map[string]interface{}{
					"tools": list, "query": "x", "total": tools, "usage_instructions": note + strings.Repeat("guide ", 90),
				}, fakeOutcomes(n), 2)
				tr := truncate.NewTruncator(limit)
				deliver := func(text string, tr *truncate.Truncator) string {
					out, _ := maybeTruncateAndCacheTextPinned(text, "retrieve_tools", nil, tools, "tools", tr, nil, nil)
					return out
				}
				text, protect, err := fitOutcomes(response, note, tr, deliver)
				require.NoError(t, err)
				got := deliver(string(text), tr.Protecting(protect))
				at := fmt.Sprintf("tools=%d entries=%d limit=%d", tools, n, limit)
				require.LessOrEqual(t, len(got), limit, at)
				if !tr.ShouldTruncate(string(text)) {
					continue
				}
				if protect == 0 {
					require.Less(t, limit, 700, "%s: nothing fits", at)
					continue
				}
				dec := json.NewDecoder(strings.NewReader(got[len(`{"unavailable_servers":`):]))
				var entries []serverOutcome
				require.NoError(t, dec.Decode(&entries), at)
				want := fmt.Sprintf(`],"unavailable_servers_more":%d,"usage_instructions":`, 2+n-len(entries))
				if note != "" {
					want += `"` + note
				}
				if limit < 700 && len(entries) == 0 {
					want = strings.TrimSuffix(want, note) // the count beats the note
				}
				require.Contains(t, got, want, at)
				if limit >= 1000 {
					require.NotEmpty(t, entries, at)
				}
			}
		}
	}
}

// A proxy may be built without a truncator: the text is then delivered whole.
func TestFitOutcomes_WithoutTruncator(t *testing.T) {
	response := withOutcomes(map[string]interface{}{"tools": []string{}}, fakeOutcomes(1), 0)
	want, _, err := marshalWithOutcomes(response, "")
	require.NoError(t, err)
	text, protect, err := fitOutcomes(response, "", nil, func(string, *truncate.Truncator) string {
		t.Fatal("nothing to cut")
		return ""
	})
	require.NoError(t, err)
	assert.Equal(t, string(want), string(text))
	assert.Zero(t, protect)
}

// Under a limit too small for the zero-result sentence the count still arrives.
func TestFitOutcomes_CountBeatsTheNote(t *testing.T) {
	response := withOutcomes(map[string]interface{}{
		"tools": []string{}, "usage_instructions": zeroResultOutcomeNote + strings.Repeat("guide ", 90),
	}, fakeOutcomes(3), 0)
	tr := truncate.NewTruncator(400)
	deliver := func(text string, tr *truncate.Truncator) string {
		out, _ := maybeTruncateAndCacheTextPinned(text, "retrieve_tools", nil, 0, "tools", tr, nil, nil)
		return out
	}
	text, protect, err := fitOutcomes(response, zeroResultOutcomeNote, tr, deliver)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(deliver(string(text), tr.Protecting(protect)), `{"unavailable_servers":[],"unavailable_servers_more":3,`))
}

func TestRetrieveTools_OutcomesUnderTheLimitStoreOnce(t *testing.T) {
	proxy, rt := newProfilesV3FixtureWithConfig(t, func(c *config.Config) {
		limit := 1500
		c.Profiles[1].ToolResponseLimit = &limit
	})
	indexEnforcementMatrixFixtureTools(t, proxy)
	breakServer(rt, "notion", signInError)
	ctx := urlProfileCtx(proxy, "work-full")

	entries := func() int { return proxy.cacheManager.GetStats().TotalEntries }
	start := entries()
	got := searchText(t, ctx, proxy, "", q("list_issues create_issue delete_repo"))
	assert.LessOrEqual(t, len(got), 1500)
	assert.True(t, strings.HasPrefix(got, `{"unavailable_servers":[{"server":"notion"`), got)
	assert.Contains(t, got, "read_cache")
	assert.Equal(t, start+1, entries(), "one cache entry")
}
