package config

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/tailscale/hujson"
)

// DefaultPolicyFileName is the policy document's file name when policy_file
// is not set (Spec 149 FR-025).
const DefaultPolicyFileName = "policy.yaml"

// PolicyMirrorNote is the note the generated mirror carries.
const PolicyMirrorNote = "profiles and anonymous_profile below are generated from policy_file; edit that file"

// PolicyMirror is the generated-mirror marker of Spec 149 research R6. It says
// only that the mirror is generated: the config file may be shared by several
// machines, so nothing counted per database is written (Spec 152 FR-003).
type PolicyMirror struct {
	// Revision and Hash were written up to v0.78. They are still read, are no
	// reason to write the file, and go with the next save.
	Revision uint64 `json:"revision,omitempty" mapstructure:"revision"`
	Hash     string `json:"hash,omitempty" mapstructure:"hash"`
	Note     string `json:"note,omitempty" mapstructure:"note"`
}

// ResolvePolicyFilePath returns the absolute path of the policy document for
// a config loaded from configPath: PolicyFile as given when absolute, else
// relative to the config file's directory (the data dir when configPath is
// empty). Empty PolicyFile means DefaultPolicyFileName.
func ResolvePolicyFilePath(cfg *Config, configPath string) string {
	name := DefaultPolicyFileName
	if cfg != nil && strings.TrimSpace(cfg.PolicyFile) != "" {
		name = strings.TrimSpace(cfg.PolicyFile)
	}
	name = expandHome(name)
	if filepath.IsAbs(name) {
		return filepath.Clean(name)
	}
	dir := ""
	if configPath != "" {
		dir = filepath.Dir(configPath)
	} else if cfg != nil {
		dir = cfg.DataDir
	}
	return filepath.Clean(filepath.Join(dir, name))
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

// policyFileErrors validates policy_file: a file name or path, never a
// directory reference and never a control character.
func (c *Config) policyFileErrors() []ValidationError {
	p := strings.TrimSpace(c.PolicyFile)
	if p == "" {
		return nil
	}
	if strings.ContainsAny(p, "\x00\r\n") {
		return []ValidationError{{Field: "policy_file", Message: "must not contain control characters"}}
	}
	if strings.HasSuffix(p, "/") || strings.HasSuffix(p, string(filepath.Separator)) || filepath.Base(p) == "." || filepath.Base(p) == ".." {
		return []ValidationError{{Field: "policy_file", Message: "must name a file, not a directory"}}
	}
	return nil
}

// MirrorEdited reports whether the mirrored keys of cfg (profiles and
// anonymous_profile) mean something else than the projection the core
// generates from the policy document (Spec 149 R6). The order of the profile
// list and of a profile's set-like lists (servers, switchable_to, tools.allow,
// tools.deny) has no meaning, and neither do repeats in them (except a
// repeated "*" in servers, see canonicalServers): a write publishes them as written, a restart
// reads them back in canonical order. nil and empty profile lists are equal.
func MirrorEdited(cfg *Config, profiles []ProfileConfig, anonymous string) bool {
	if cfg == nil {
		return false
	}
	return ProfilesChanged(CanonicalProfiles(cfg.Profiles), cfg.AnonymousProfile, CanonicalProfiles(profiles), anonymous)
}

// ProfilesChanged reports whether two sets of the policy-owned keys differ as
// written: unlike MirrorEdited, a reordered list inside a profile counts, so a
// write that only reorders one is still committed.
func ProfilesChanged(a []ProfileConfig, anonymousA string, b []ProfileConfig, anonymousB string) bool {
	if anonymousA != anonymousB || len(a) != len(b) {
		return true
	}
	if len(a) == 0 {
		return false
	}
	ja, errA := json.Marshal(sortedProfiles(a))
	jb, errB := json.Marshal(sortedProfiles(b))
	return errA != nil || errB != nil || !bytes.Equal(ja, jb)
}

// sortedProfiles orders a copy by name: the policy keys profiles by name, so
// the list order is never compared.
func sortedProfiles(in []ProfileConfig) []ProfileConfig {
	out := append([]ProfileConfig(nil), in...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// NewPolicyMirror is the marker the core writes.
func NewPolicyMirror() *PolicyMirror { return &PolicyMirror{Note: PolicyMirrorNote} }

// MirrorKeysInFile reads the mirrored keys and the marker of config file bytes
// (comments and trailing commas allowed, as when the config is loaded).
func MirrorKeysInFile(data []byte) (*Config, error) {
	std, err := hujson.Standardize(bytes.Clone(data))
	if err != nil {
		return nil, err
	}
	var onDisk struct {
		Profiles         []ProfileConfig `json:"profiles"`
		AnonymousProfile string          `json:"anonymous_profile"`
		PolicyMirror     *PolicyMirror   `json:"policy_mirror"`
	}
	if err := json.Unmarshal(std, &onDisk); err != nil {
		return nil, err
	}
	return &Config{Profiles: onDisk.Profiles, AnonymousProfile: onDisk.AnonymousProfile, PolicyMirror: onDisk.PolicyMirror}, nil
}

// CanonicalProfiles returns a copy of in with every set-like list sorted and
// without repeats. The input is not modified.
func CanonicalProfiles(in []ProfileConfig) []ProfileConfig {
	out := append([]ProfileConfig(nil), in...)
	for i := range out {
		p := &out[i]
		p.Servers = canonicalServers(p.Servers)
		if p.SwitchableTo != nil {
			st := sortedSet(*p.SwitchableTo)
			p.SwitchableTo = &st
		}
		if p.Tools != nil {
			tools := *p.Tools
			tools.Allow = sortedSet(tools.Allow)
			tools.Deny = sortedSet(tools.Deny)
			p.Tools = &tools
		}
	}
	return out
}

// canonicalServers is sortedSet, but a list holding "*" keeps its repeats:
// ["*"] is every server and ["*", "*"] is none (ProfileConfig.AllServers).
func canonicalServers(in []string) []string {
	if !slices.Contains(in, ProfileAllServers) {
		return sortedSet(in)
	}
	out := slices.Clone(in)
	slices.Sort(out)
	return out
}

func sortedSet(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return slices.Compact(out)
}
