package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Spec 149 T027: policy_file and policy_mirror survive a save and a load, and
// a hand edit of the mirrored keys is detected.

func TestPolicyMirror_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp_config.json")
	cfg := DefaultConfig()
	cfg.DataDir = dir
	cfg.PolicyFile = "policy.yaml"
	cfg.PolicyMirror = &PolicyMirror{Revision: 3, Hash: "pr1-abc", Note: PolicyMirrorNote}
	cfg.Profiles = []ProfileConfig{{Name: "narrow", Servers: []string{"github"}}}
	cfg.AnonymousProfile = "narrow"
	require.NoError(t, SaveConfig(cfg, path))

	loaded, err := LoadFromFile(path)
	require.NoError(t, err)
	assert.Equal(t, "policy.yaml", loaded.PolicyFile)
	require.NotNil(t, loaded.PolicyMirror)
	assert.Equal(t, uint64(3), loaded.PolicyMirror.Revision)
	assert.Equal(t, "pr1-abc", loaded.PolicyMirror.Hash)
	assert.Equal(t, filepath.Join(dir, "policy.yaml"), ResolvePolicyFilePath(loaded, path))

	assert.False(t, MirrorEdited(loaded, cfg.Profiles, "narrow"), "an untouched mirror is not an edit")
}

func TestPolicyMirror_HandEditDetected(t *testing.T) {
	want := []ProfileConfig{{Name: "narrow", Servers: []string{"github"}}}
	cfg := &Config{Profiles: []ProfileConfig{{Name: "narrow", Servers: []string{"github", "slack"}}}, AnonymousProfile: "narrow"}
	assert.True(t, MirrorEdited(cfg, want, "narrow"), "a widened mirror profile is an edit")
	cfg = &Config{Profiles: want, AnonymousProfile: ""}
	assert.True(t, MirrorEdited(cfg, want, "narrow"), "a cleared anonymous_profile is an edit")
	cfg = &Config{Profiles: []ProfileConfig{{Name: "narrow", Servers: []string{"github"}, Tools: nil}}, AnonymousProfile: "narrow"}
	assert.False(t, MirrorEdited(cfg, want, "narrow"))
}

func TestPolicyMirror_SetOrderIsNotAnEdit(t *testing.T) {
	profile := func(servers, switchable, allow, deny []string) []ProfileConfig {
		return []ProfileConfig{{Name: "p", Servers: servers, SwitchableTo: &switchable,
			Tools: &ProfileToolRules{Allow: allow, Deny: deny}}}
	}
	want := profile([]string{"a", "b"}, []string{"x", "y"}, []string{"a:1", "a:2"}, []string{"b:1", "b:2"})
	cfg := &Config{Profiles: profile([]string{"b", "a", "b"}, []string{"y", "x"}, []string{"a:2", "a:1"}, []string{"b:2", "b:1"})}
	assert.False(t, MirrorEdited(cfg, want, ""))
	assert.Equal(t, []string{"b", "a", "b"}, cfg.Profiles[0].Servers, "the compared config is not reordered")
	assert.Equal(t, []string{"a:2", "a:1"}, cfg.Profiles[0].Tools.Allow)
	assert.True(t, ProfilesChanged(cfg.Profiles, "", want, ""), "as written they differ")

	for name, edited := range map[string][]ProfileConfig{
		"server":        profile([]string{"a", "c"}, []string{"x", "y"}, []string{"a:1", "a:2"}, []string{"b:1", "b:2"}),
		"switchable_to": profile([]string{"a", "b"}, []string{"x"}, []string{"a:1", "a:2"}, []string{"b:1", "b:2"}),
		"allow":         profile([]string{"a", "b"}, []string{"x", "y"}, []string{"a:1", "a:2", "a:3"}, []string{"b:1", "b:2"}),
		"deny":          profile([]string{"a", "b"}, []string{"x", "y"}, []string{"a:1", "a:2"}, []string{"b:1"}),
		"allow to deny": profile([]string{"a", "b"}, []string{"x", "y"}, []string{"a:1"}, []string{"a:2", "b:1", "b:2"}),
	} {
		assert.True(t, MirrorEdited(&Config{Profiles: edited}, want, ""), name)
	}
}

// ["*"] is every server, ["*","*"] is none (ProfileConfig.AllServers).
func TestPolicyMirror_RepeatedStarIsAnEdit(t *testing.T) {
	want := []ProfileConfig{{Name: "p", Servers: []string{"*"}}}
	cfg := &Config{Profiles: []ProfileConfig{{Name: "p", Servers: []string{"*", "*"}}}}
	assert.True(t, MirrorEdited(cfg, want, ""))

	// Only servers gives "*" a meaning: elsewhere its repeats still collapse.
	twice, once := []string{"*", "*"}, []string{"*"}
	cfg = &Config{Profiles: []ProfileConfig{{Name: "p", SwitchableTo: &twice}}}
	assert.False(t, MirrorEdited(cfg, []ProfileConfig{{Name: "p", SwitchableTo: &once}}, ""))
}

func TestPolicyFile_ResolveAndValidate(t *testing.T) {
	abs := filepath.Join(t.TempDir(), "p.yaml") // absolute on every platform
	cfg := &Config{PolicyFile: abs}
	assert.Equal(t, abs, ResolvePolicyFilePath(cfg, "/x/mcp_config.json"))
	cfg = &Config{PolicyFile: "sub/p.yaml"}
	assert.Equal(t, filepath.Join("/x", "sub", "p.yaml"), ResolvePolicyFilePath(cfg, "/x/mcp_config.json"))
	cfg = &Config{}
	assert.Equal(t, filepath.Join("/x", "policy.yaml"), ResolvePolicyFilePath(cfg, "/x/mcp_config.json"))
	assert.NotEmpty(t, (&Config{PolicyFile: "dir/"}).policyFileErrors())
	assert.Empty(t, (&Config{PolicyFile: "policy.yaml"}).policyFileErrors())
	_ = os.Remove
}
