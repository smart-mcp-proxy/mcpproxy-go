package server

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// Spec 149 T079 (server half, FR-018): the binding guard reads the rules.
// P is bound to the credential, Q is anonymous_profile; both reach server a.
func TestBindingGuard_RuleAware(t *testing.T) {
	tools := []bindingGuardTool{
		{server: "a", tool: "push", tier: profile.TierWrite},
		{server: "a", tool: "read", tier: profile.TierRead},
	}
	cases := []struct {
		name string
		doc  string
		want bool
	}{
		{
			name: "migrated unconditional configuration keeps its guard state",
			doc: `version: mcpproxy.policy/v1
profiles:
  bound: {servers: [a], max_tier: write, rules: [{id: no-push, effect: deny, tools: ["a:push"]}]}
  anon: {servers: [a], max_tier: write, rules: [{id: no-push, effect: deny, tools: ["a:push"]}]}
bindings:
  - {subject: {anonymous: true}, profile: anon}
`,
			want: false,
		},
		{
			name: "(i) the bound profile's conditional deny is missing on the anonymous side",
			doc: `version: mcpproxy.policy/v1
requires: [args]
profiles:
  bound:
    servers: [a]
    max_tier: write
    rules: [{id: no-force, effect: deny, tools: ["a:push"], args: {force: {equals: true}}}]
  anon: {servers: [a], max_tier: write}
bindings:
  - {subject: {anonymous: true}, profile: anon}
`,
			want: true,
		},
		{
			name: "the same conditional deny on both sides",
			doc: `version: mcpproxy.policy/v1
requires: [args]
profiles:
  bound:
    servers: [a]
    max_tier: write
    rules: [{id: no-force, effect: deny, tools: ["a:push"], args: {force: {equals: true}}}]
  anon:
    servers: [a]
    max_tier: write
    rules: [{id: no-force, effect: deny, tools: ["a:push"], args: {force: {equals: true}}}]
bindings:
  - {subject: {anonymous: true}, profile: anon}
`,
			want: false,
		},
		{
			name: "(ii) a conditional allow only on the anonymous side for a tool neither admits",
			doc: `version: mcpproxy.policy/v1
requires: [args]
profiles:
  bound: {servers: [a], max_tier: read}
  anon:
    servers: [a]
    max_tier: read
    rules: [{id: lift, effect: allow, tools: ["a:push"], args: {branch: {equals: "main"}}}]
bindings:
  - {subject: {anonymous: true}, profile: anon}
`,
			want: true,
		},
		{
			name: "(iii) a rule reading subject is never the same rule",
			doc: `version: mcpproxy.policy/v1
requires: [cel]
profiles:
  bound:
    servers: [a]
    max_tier: write
    rules: [{id: who, effect: require, tools: ["a:push"], when: "subject.kind == 'token'"}]
  anon:
    servers: [a]
    max_tier: write
    rules: [{id: who, effect: require, tools: ["a:push"], when: "subject.kind == 'token'"}]
bindings:
  - {subject: {anonymous: true}, profile: anon}
`,
			want: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			doc, issues := policydoc.Parse([]byte(c.doc))
			require.Empty(t, issues)
			compiled, err := policydoc.Compile(doc, 1, "")
			require.NoError(t, err)
			cfg := config.DefaultConfig()
			cfg.Servers = []*config.ServerConfig{{Name: "a", Enabled: true}}
			proj := policydoc.Project(doc)
			cfg.Profiles = proj.Profiles
			cfg.AnonymousProfile = proj.AnonymousProfile
			idx := newProfileIndex(cfg)
			binding := &auth.AgentToken{Kind: auth.KindClient, ProfileMode: auth.ProfileModeLocked, ProfilePin: "bound"}
			require.Equal(t, c.want, bindingBypassable(idx, cfg, binding, tools, compiled))
			// Without the rules (no document) the Spec 108 comparison alone
			// is unchanged for the unconditional case.
			if !c.want {
				require.False(t, bindingBypassable(idx, cfg, binding, tools, nil))
			}
		})
	}
}

// A Spec 108 write checked against the document in force (a renamed bound
// profile the compiled document does not hold yet) is decided by the Spec
// 108 comparison alone, not refused as deny-all.
func TestBindingGuard_RuleAware_RenamedProfileNotInDocument(t *testing.T) {
	doc, issues := policydoc.Parse([]byte(`version: mcpproxy.policy/v1
profiles:
  bound: {servers: [a], max_tier: write}
  anon: {servers: [a], max_tier: write}
bindings:
  - {subject: {anonymous: true}, profile: anon}
`))
	require.Empty(t, issues)
	compiled, err := policydoc.Compile(doc, 1, "")
	require.NoError(t, err)
	cfg := config.DefaultConfig()
	cfg.Servers = []*config.ServerConfig{{Name: "a", Enabled: true}}
	cfg.Profiles = []config.ProfileConfig{{Name: "bound-new", Servers: []string{"a"}, MaxTier: "write"}, {Name: "anon", Servers: []string{"a"}, MaxTier: "write"}}
	cfg.AnonymousProfile = "anon"
	idx := newProfileIndex(cfg)
	binding := &auth.AgentToken{Kind: auth.KindClient, ProfileMode: auth.ProfileModeLocked, ProfilePin: "bound-new"}
	tools := []bindingGuardTool{{server: "a", tool: "push", tier: profile.TierWrite}}
	require.False(t, bindingBypassable(idx, cfg, binding, tools, compiled))
}

// Review round 2: a profile missing from the compiled document is compiled
// from the state's configuration, so the other profiles' conditional rules
// still count. A new anonymous profile without the bound profile's
// argument requirement is a bypass.
func TestBindingGuard_RuleAware_NewAnonymousProfileAgainstConditionalBound(t *testing.T) {
	doc, issues := policydoc.Parse([]byte(`version: mcpproxy.policy/v1
requires: [args]
profiles:
  bound:
    servers: [a]
    max_tier: write
    rules:
      - {id: only-acme, effect: require, tools: ["a:push"], args: {repo: {glob: "acme/*"}}}
`))
	require.Empty(t, issues)
	compiled, err := policydoc.Compile(doc, 1, "")
	require.NoError(t, err)
	cfg := config.DefaultConfig()
	cfg.Servers = []*config.ServerConfig{{Name: "a", Enabled: true}}
	cfg.Profiles = []config.ProfileConfig{{Name: "bound", Servers: []string{"a"}, MaxTier: "write"}, {Name: "anon-new", Servers: []string{"a"}, MaxTier: "write"}}
	cfg.AnonymousProfile = "anon-new"
	idx := newProfileIndex(cfg)
	binding := &auth.AgentToken{Kind: auth.KindClient, ProfileMode: auth.ProfileModeLocked, ProfilePin: "bound"}
	tools := []bindingGuardTool{{server: "a", tool: "push", tier: profile.TierWrite}}
	require.True(t, bindingBypassable(idx, cfg, binding, tools, compiled))
}
