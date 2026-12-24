package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/autoroute"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/configsvc"
)

// Spec 104 slice 3: who is shown which decision (FR-021).

func agentContext(pin string, perms []string, servers ...string) *auth.AuthContext {
	return &auth.AuthContext{
		Type: auth.AuthTypeAgent, TokenKind: auth.KindAgent, AgentName: "bot",
		AllowedServers: servers, Permissions: perms, ProfilePin: pin,
	}
}

func (f *autoFixture) statusFor(ac *auth.AuthContext) *autoroute.Status {
	return f.p.mainServer.AutoRouting(auth.WithAuthContext(context.Background(), ac))
}

// REST binds a pinned token's grant to the pin's reach before a handler runs
// (Spec 118); /mcp does not. Both have to name the same scope.
func TestAutoStatus_APinnedTokenFindsItsOwnRecordOverREST(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("mine", "look"), readTool("other", "look")}, func(c *config.Config) {
		c.Profiles = []config.ProfileConfig{{Name: "small", Servers: []string{"mine"}}}
	})
	token := agentContext("small", []string{auth.PermRead}, "*")
	f.decide(t, withDirectRequestKindBox(auth.WithAuthContext(context.Background(), token)))
	f.decide(t, adminRequest())

	got := f.statusFor(token.BoundToPinReach([]string{"mine"}))
	require.NotNil(t, got)
	assert.Equal(t, autoroute.StateDecided, got.State)
	require.NotNil(t, got.Decision)
	assert.Equal(t, autoroute.Scope{Category: autoroute.ScopeProfile, Profile: "small"}, got.Decision.Scope)
	assert.Nil(t, got.AdminView)
}

// The record of a broader authorization is withheld as soon as it is narrowed;
// administrators keep it.
func TestAutoStatus_NarrowingWithholdsTheEarlierRecord(t *testing.T) {
	perms := []string{auth.PermRead, auth.PermWrite}
	install := func(t *testing.T, f *autoFixture, profile config.ProfileConfig) {
		cfg := *f.rt.Config()
		cfg.Profiles = []config.ProfileConfig{profile}
		require.NoError(t, f.rt.ConfigService().Update(&cfg, configsvc.UpdateTypeModify, "test"))
		f.p.mainServer.warmProfileIndex()
	}
	for name, tc := range map[string]struct {
		after  *auth.AuthContext
		narrow func(*testing.T, *autoFixture)
	}{
		"token servers":     {after: agentContext("p", perms, "a")},
		"token permissions": {after: agentContext("p", perms[:1], "a", "b")},
		"profile servers": {narrow: func(t *testing.T, f *autoFixture) {
			install(t, f, config.ProfileConfig{Name: "p", Servers: []string{"a"}})
		}},
		"profile tool rules": {narrow: func(t *testing.T, f *autoFixture) {
			install(t, f, config.ProfileConfig{Name: "p", Servers: []string{"a", "b"}, MaxTier: "read"})
		}},
		"profile deleted": {narrow: func(t *testing.T, f *autoFixture) {
			install(t, f, config.ProfileConfig{Name: "q", Servers: []string{"a"}})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one"), readTool("b", "two")}, func(c *config.Config) {
				c.Profiles = []config.ProfileConfig{{Name: "p", Servers: []string{"a", "b"}}}
			})
			before := agentContext("p", perms, "a", "b")
			f.decide(t, withDirectRequestKindBox(auth.WithAuthContext(context.Background(), before)))
			require.Equal(t, autoroute.StateDecided, f.statusFor(before).State)

			after := before
			if tc.after != nil {
				after = tc.after
			}
			if tc.narrow != nil {
				tc.narrow(t, f)
			}
			got := f.statusFor(after)
			assert.Equal(t, autoroute.StateNoCurrentAuthorized, got.State)
			assert.Nil(t, got.Decision)
			assert.Len(t, f.statusFor(auth.AdminContext()).Latest, 1, "administrators keep it")
		})
	}
}

func TestAutoStatus_AnAgentLearnsNothingOfOthers(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, nil)
	token := agentContext("", []string{auth.PermRead}, "a")
	before := f.statusFor(token)
	f.decide(t, adminRequest())
	assert.Equal(t, before, f.statusFor(token))
	assert.Equal(t, autoroute.StateNoCurrentAuthorized, before.State)
}

func TestAutoStatus_SaysWhenTheEnvironmentSetsTheBudget(t *testing.T) {
	t.Cleanup(config.ResetProcessOverrides)
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, nil)
	assert.False(t, f.statusFor(auth.AdminContext()).OverriddenByEnvironment)

	t.Setenv("MCPPROXY_CONTEXT_BUDGET_TOKENS", "777")
	config.ApplyEnvOverrides(config.DefaultConfig())
	got := f.statusFor(auth.AdminContext())
	assert.True(t, got.OverriddenByEnvironment)
	assert.Equal(t, 777, got.BudgetTokens)
}

// The session listing names the binding of a live session, by the id the
// client holds, and forgets it with the session.
func TestAutoStatus_SessionBinding(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one")}, nil)
	url := f.serve(t)
	c := connectAuto(t, url, "")
	s := f.p.mainServer

	got := s.SessionRouting(c.sid)
	require.NotNil(t, got)
	latest := f.p.autoRouting.snapshot().Latest[0]
	assert.Equal(t, string(latest.Rung), got.Rung)
	assert.Equal(t, string(latest.Reason), got.Reason)
	assert.Equal(t, latest.Revision, got.Revision)
	assert.NotEmpty(t, got.Revision)
	assert.Nil(t, s.SessionRouting("unknown"))

	resp := c.open(context.Background(), http.MethodDelete, "")
	resp.Body.Close()
	assert.Nil(t, s.SessionRouting(c.sid))

	p, _ := createTestProxyWithRuntime(t, nil)
	assert.Nil(t, p.mainServer.SessionRouting(c.sid), "a fixed mode has no bindings")
}

// Over the real server: a session on a fixed endpoint decides nothing, and the
// listed rows carry the binding of the sessions that have one.
func TestAutoStatus_ThroughTheRealServer(t *testing.T) {
	gw := newFwdUpstream(t)
	env := startFwdEnv(t, []*config.ServerConfig{fwdServerCfg("gw", gw.URL)}, func(cfg *config.Config, _ string) {
		cfg.RoutingMode = config.RoutingModeAuto
		cfg.APIKey = "status-test-key"
	})
	get := func(path string) map[string]any { return restData(t, env.baseURL()+path, "status-test-key") }
	routing := func() map[string]any { return get("/api/v1/routing")["auto_routing"].(map[string]any) }

	fixed := connectAuto(t, env.baseURL()+"/mcp/all", "")
	assert.Equal(t, autoroute.StateNoSession, routing()["state"])

	var auto *autoClient
	require.Eventually(t, func() bool { // until the catalog settled
		auto = connectAuto(t, env.baseURL()+"/mcp", "")
		return shownRung(routing()) == string(autoroute.DirectFull)
	}, 20*time.Second, 200*time.Millisecond)
	assert.NotEqual(t, autoroute.StateNoSession, routing()["state"])
	summary := get("/api/v1/status")["auto_routing"].(map[string]any)
	assert.Equal(t, routing()["state"], summary["state"])
	assert.NotEmpty(t, summary["rung"])

	// A session gets its row with its first call, not with initialize.
	for _, c := range []*autoClient{fixed, auto} {
		for name := range c.tools() {
			if strings.HasPrefix(name, "gw__") {
				c.rpc("tools/call", fmt.Sprintf(`{"name":%q,"arguments":{}}`, name))
				break
			}
		}
	}
	require.Eventually(t, func() bool {
		rows := map[string]map[string]any{}
		for _, row := range get("/api/v1/sessions?limit=100")["sessions"].([]any) {
			r := row.(map[string]any)
			rows[r["id"].(string)] = r
		}
		a, okA := rows[auto.sid]
		x, okX := rows[fixed.sid]
		return okA && okX && a["auto_routing"] != nil && x["auto_routing"] == nil
	}, 10*time.Second, 100*time.Millisecond)
	assert.NotNil(t, get("/api/v1/sessions/" + auto.sid)["session"].(map[string]any)["auto_routing"])
}

func shownRung(routing map[string]any) string {
	d, _ := routing["decision"].(map[string]any)
	rung, _ := d["rung"].(string)
	return rung
}

// restData reads the data of a REST answer as an administrator.
func restData(t *testing.T, url, key string) map[string]any {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	require.NoError(t, err)
	req.Header.Set("X-API-Key", key)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode, url)
	var body struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
	return body.Data
}

// The capability decides whether the policy tool is listed, so losing it
// withholds the record measured with it.
func TestAutoStatus_ThePolicyCapabilityIsPartOfTheScope(t *testing.T) {
	f := newPolicyToolFixture(t, nil)
	r := newAutoRouter(f.proxy, time.Now)
	token := policyAgentCtx("work-readonly", "a1")
	key := func() string {
		c := r.callerOf(token)
		require.Equal(t, "work-readonly", c.label.Profile)
		return c.key
	}
	f.grant("work-full") // another profile's edit changes nothing here
	before := key()
	f.grant("work-full")
	require.Equal(t, before, key())
	f.grant("work-readonly")
	assert.NotEqual(t, before, key())
}

// A pin to an all-servers profile keeps its key when the fleet changes, but a
// removed server takes the record that measured it along.
func TestAutoStatus_ARemovedServerWithholdsItsMeasurement(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one"), readTool("b", "two")}, nil)
	install := func(servers []*config.ServerConfig) {
		cfg := *f.rt.Config()
		cfg.Servers = servers
		cfg.Profiles = []config.ProfileConfig{{Name: "everything", Servers: []string{config.ProfileAllServers}}}
		require.NoError(t, f.rt.ConfigService().Update(&cfg, configsvc.UpdateTypeModify, "test"))
		f.p.mainServer.warmProfileIndex()
	}
	servers := f.rt.Config().Servers
	install(servers)
	token := agentContext("everything", []string{auth.PermRead}, "*")
	f.decide(t, withDirectRequestKindBox(auth.WithAuthContext(context.Background(), token)))
	require.Equal(t, autoroute.StateDecided, f.statusFor(token.BoundToPinReach([]string{"a", "b"})).State)
	assert.Equal(t, autoroute.StateNoCurrentAuthorized, f.statusFor(token.BoundToPinReach([]string{"a"})).State, "narrowed over REST")

	install(servers[:1])
	assert.Equal(t, autoroute.StateNoCurrentAuthorized, f.statusFor(token).State, "removed from the configuration")

	// So does a fallback: that something was pending was about that server too.
	pending := &config.ServerConfig{Name: "late", Command: "true", Protocol: "stdio", Enabled: true}
	install(append(slices.Clone(servers[:1]), pending))
	rec := f.decide(t, withDirectRequestKindBox(auth.WithAuthContext(context.Background(), token)))
	require.Equal(t, autoroute.CatalogPending, rec.Reason)
	require.Equal(t, string(autoroute.CatalogPending), f.statusFor(token).State)
	install(servers[:1])
	assert.Equal(t, autoroute.StateNoCurrentAuthorized, f.statusFor(token).State)
}

// The Spec 108 projection drops a rule with an argument condition; the scope
// must not.
func TestAutoStatus_AConditionalRuleIsPartOfTheScope(t *testing.T) {
	f := newPolicyToolFixture(t, nil)
	r := newAutoRouter(f.proxy, time.Now)
	token := policyAgentCtx("work-readonly", "a1")
	deny := func(prefix string, requires ...string) {
		f.edit("work-readonly", func(p *policydoc.Profile) {
			rules := slices.DeleteFunc(slices.Clone(p.RuleList()), func(r policydoc.Rule) bool { return r.ID == "deny-path" })
			rules = append(rules, policydoc.Rule{
				ID: "deny-path", Effect: "deny", Tools: []string{"*:*"},
				Args: map[string]policydoc.Matcher{"/path": {Prefix: &prefix}},
			})
			p.Rules = &rules
		}, requires...)
	}
	deny("/etc", "args")
	before := r.callerOf(token).key
	require.Equal(t, before, r.callerOf(token).key)
	deny("/")
	assert.NotEqual(t, before, r.callerOf(token).key)
}

// A reload between the key and the listings must not store the wider
// measurement under the narrower key.
func TestAutoStatus_AMeasurementUsesOneProfileSnapshot(t *testing.T) {
	f := newAutoFixture(t, []*config.ToolMetadata{readTool("a", "one"), readTool("b", "two")}, func(c *config.Config) {
		c.Profiles = []config.ProfileConfig{{Name: "p", Servers: []string{"a"}}}
	})
	f.p.mainServer.warmProfileIndex()
	f.approve(t, readTool("a", "one"), readTool("b", "two"))
	widen := func() {
		cfg := *f.rt.Config()
		cfg.Profiles = []config.ProfileConfig{{Name: "p", Servers: []string{"a", "b"}}}
		require.NoError(t, f.rt.ConfigService().Update(&cfg, configsvc.UpdateTypeModify, "test"))
		f.p.mainServer.warmProfileIndex()
	}
	limit := f.p.autoRouting.maxResultSize
	f.p.autoRouting.maxResultSize = func() int { // called when a surface is listed
		widen()
		return limit()
	}
	token := agentContext("p", []string{auth.PermRead}, "*")
	rec := f.decide(t, withDirectRequestKindBox(auth.WithAuthContext(context.Background(), token)))
	for _, c := range rec.Candidates[:2] {
		require.NotNil(t, c.ListedTools)
		assert.Equalf(t, 1, *c.ListedTools, "%s", c.Rung)
	}
}
