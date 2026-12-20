package runtime

import (
	"context"
	"errors"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
)

// Issue #2315: the per-profile search index of an all-servers profile holds
// every server's tools, and a server added later joins it on its discovery
// pass without a profile change.
func TestProfileIndexes_AllServersFollowNewServers(t *testing.T) {
	cfg := &config.Config{
		Servers:  []*config.ServerConfig{{Name: "s1"}, {Name: "s2"}},
		Profiles: []config.ProfileConfig{{Name: "all", Servers: []string{"*"}}},
	}
	r, mgr := newProfileTestRuntime(t, cfg)
	require.NoError(t, mgr.BatchIndexTools([]*config.ToolMetadata{toolMeta("s1", "a"), toolMeta("s2", "b")}))
	r.reconcileProfileIndexes()
	assert.Equal(t, uint64(2), profileDocCount(t, mgr, "all"))

	cfg.Servers = append(cfg.Servers, &config.ServerConfig{Name: "s3"})
	require.NoError(t, mgr.BatchIndexTools([]*config.ToolMetadata{toolMeta("s3", "c")}))
	r.reindexAffectedProfiles("s3")
	assert.Equal(t, uint64(3), profileDocCount(t, mgr, "all"))
}

// A Spec 108 door (REST /profiles, CLI profile create, the MCP profiles tool)
// cannot write `requires`: a profile it puts on ["*"] gets the feature, and the
// change is widening.
func TestPatchDocFromConfig_AllServersAddsFeature(t *testing.T) {
	head := &policy.Document{Version: policy.Version, Profiles: map[string]policy.Profile{
		"ro": {Servers: []string{"github"}, MaxTier: "read", Unannotated: "deny"},
	}}
	desired := &config.Config{Profiles: []config.ProfileConfig{{Name: "ro", Servers: []string{"*"}, MaxTier: "read", Unannotated: "deny"}}}
	doc := patchDocFromConfig(head, desired, TokenRewrite{})
	assert.Equal(t, []string{policy.FeatureAllServers}, doc.Requires)
	errs, _ := policy.Validate(doc, nil)
	require.Empty(t, errs)
	cls := policy.Classify(head, doc, policy.GuardValue{}, policy.GuardValue{})
	assert.Equal(t, policy.LabelWidening, cls.Label)

	// Back to a list: narrowing (the feature stays listed).
	back := patchDocFromConfig(doc, &config.Config{Profiles: []config.ProfileConfig{{Name: "ro", Servers: []string{"github"}, MaxTier: "read", Unannotated: "deny"}}}, TokenRewrite{})
	assert.Equal(t, policy.LabelNarrowing, policy.Classify(doc, back, policy.GuardValue{}, policy.GuardValue{}).Label)

	// Mixed with names: refused by validation.
	mixed := patchDocFromConfig(head, &config.Config{Profiles: []config.ProfileConfig{{Name: "ro", Servers: []string{"*", "github"}}}}, TokenRewrite{})
	errs, _ = policy.Validate(mixed, nil)
	require.NotEmpty(t, errs)
	assert.Equal(t, policy.CodeAllServersMixed, errs[0].Code)
	assert.True(t, strings.Contains(errs[0].Message, "alone"))
}

// A config written before #2315 matched no server with "*": its first-start
// migration keeps that meaning (deny-all), so an upgrade never widens.
func TestPolicyMigration_LegacyStarNeverWidens(t *testing.T) {
	g := newPolicyRig(t, func(cfg *config.Config) {
		cfg.Profiles = []config.ProfileConfig{{Name: "star", Servers: []string{"*"}}, {Name: "ro", Servers: []string{"a"}}}
	})
	snap := g.rt.PolicySnapshot()
	require.True(t, snap.Active)
	assert.Empty(t, snap.Document.Profiles["star"].Servers)
	assert.NotContains(t, snap.Document.Requires, policy.FeatureAllServers)
	for _, p := range g.rt.Config().Profiles {
		if p.Name == "star" {
			assert.Empty(t, p.EffectiveServers(g.rt.Config()), "the migrated profile reaches nothing, as before")
		}
	}
}

// Through a Spec 108 door of this build, ["*"] is the all-servers scope: the
// policy gets the feature and the profile reaches every server, also one added
// after the write.
func TestPolicyLegacyDoors_AllServersProfile(t *testing.T) {
	g := newPolicyRig(t, nil)
	_, err := g.rt.ProfilesService().Create(context.Background(), funnelActor(), config.ProfileConfig{Name: "everywhere", Servers: []string{"*"}, MaxTier: "read", Unannotated: "deny"})
	require.NoError(t, err)
	snap := g.rt.PolicySnapshot()
	assert.Contains(t, snap.Document.Requires, policy.FeatureAllServers)
	assert.Equal(t, []string{"*"}, snap.Document.Profiles["everywhere"].Servers)
	cfg := g.rt.Config()
	for _, p := range cfg.Profiles {
		if p.Name == "everywhere" {
			assert.Equal(t, []string{"a", "b"}, p.EffectiveServers(cfg))
		}
	}
	// The migration preview of a migrated install shows the scope as it is.
	preview, _, err := g.rt.PolicyMigrationPreview()
	require.NoError(t, err)
	assert.Equal(t, []string{"*"}, preview.Profiles["everywhere"].Servers)
	assert.Contains(t, preview.Requires, policy.FeatureAllServers)
	// A restart keeps it (the file is valid with the feature).
	g.restart()
	assert.Equal(t, PolicyStateOK, g.rt.PolicyHealth().State)
	assert.Equal(t, []string{"*"}, g.rt.PolicySnapshot().Document.Profiles["everywhere"].Servers)
}

// The agent-facing `profiles` MCP tool is classified: widening a profile from
// a list to every server is stored as a proposal and changes nothing; going
// back to a list applies.
func TestPolicyLegacyDoors_AgentWideningToAllServersIsAProposal(t *testing.T) {
	g := newPolicyRig(t, nil)
	ctx := WithPolicyWriteClassified(context.Background())
	_, err := g.rt.ProfilesService().Update(ctx, funnelActor(), "ro", config.ProfileConfig{Name: "ro", Servers: []string{"*"}})
	var proposed *PolicyProposedError
	require.ErrorAs(t, err, &proposed)
	assert.Equal(t, []string{"a"}, g.rt.PolicySnapshot().Document.Profiles["ro"].Servers, "nothing changed")
}

// While a failed migration leaves the Spec 108 keys of mcp_config.json in
// force, a "*" entry keeps its pre-#2315 meaning (no server) at boot AND on a
// later reload of the config file: an unrelated hand edit must not turn it
// into the all-servers scope.
func TestPolicyMigrationFailed_LegacyStarStaysClosedOnReload(t *testing.T) {
	policyMigrationFault = func(step string) error {
		if step == "before_commit" {
			return errors.New("injected")
		}
		return nil
	}
	t.Cleanup(func() { policyMigrationFault = nil })
	g := newPolicyRig(t, func(cfg *config.Config) {
		cfg.Profiles = []config.ProfileConfig{{Name: "star", Servers: []string{"*"}}, {Name: "ro", Servers: []string{"a"}}}
	})
	require.False(t, g.rt.PolicySnapshot().Active)
	reach := func() []string {
		cfg := g.rt.Config()
		for _, p := range cfg.Profiles {
			if p.Name == "star" {
				return p.EffectiveServers(cfg)
			}
		}
		t.Fatal("profile star missing")
		return nil
	}
	assert.Empty(t, reach(), "boot: the legacy profile reaches nothing")

	// An unrelated hand edit of the config file, then a reload.
	cfg, err := config.LoadFromFile(g.cfgPath)
	require.NoError(t, err)
	require.Equal(t, []string{"*"}, cfg.Profiles[0].Servers, "the file still holds the legacy entry")
	cfg.Servers = append(cfg.Servers, &config.ServerConfig{Name: "c", Enabled: true})
	require.NoError(t, config.SaveConfig(cfg, g.cfgPath))
	require.NoError(t, g.rt.ReloadConfiguration())
	assert.Empty(t, reach(), "reload: the legacy profile still reaches nothing")
}

// A revision an older build stored may hold "*" in servers (a server name
// then, matching nothing) without the all_servers feature. After the upgrade
// it stays in force with that meaning: the policy is not refused as a whole
// and the profile does not become the all-servers scope.
func TestPolicyStoredPreFeatureStarHead_KeepsOldMeaning(t *testing.T) {
	g := newPolicyRig(t, nil)
	doc, err := cloneDocument(g.rt.PolicySnapshot().Document)
	require.NoError(t, err)
	doc.Profiles["mixed"] = policy.Profile{Servers: []string{"*", "a"}}
	doc.Profiles["star"] = policy.Profile{Servers: []string{"*"}}
	yaml, err := policy.CanonicalYAML(doc)
	require.NoError(t, err)
	canonical, err := policy.CanonicalJSON(doc)
	require.NoError(t, err)
	hash, err := policy.Hash(doc)
	require.NoError(t, err)
	_, err = g.rt.StorageManager().StagePolicyRevision(&storage.PolicyPending{Revision: storage.PolicyRevision{
		Hash: hash, Time: time.Now(), Source: PolicySourceREST, Canonical: canonical, YAML: yaml,
		FileHash: policyFileHash(yaml),
	}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(g.policyPath(), yaml, 0o600))
	g.restart()

	snap := g.rt.PolicySnapshot()
	require.True(t, snap.Active, "the stored head stays in force: %+v", g.rt.PolicyHealth())
	assert.False(t, snap.Refuse)
	cfg := g.rt.Config()
	for _, p := range cfg.Profiles {
		switch p.Name {
		case "mixed":
			assert.Equal(t, []string{"a"}, p.EffectiveServers(cfg))
		case "star":
			assert.Empty(t, p.EffectiveServers(cfg))
		case "ro":
			assert.Equal(t, []string{"a"}, p.EffectiveServers(cfg))
		}
	}
}
