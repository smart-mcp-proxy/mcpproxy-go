package config

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// DefaultPolicyFileName is the policy document's file name when policy_file
// is not set (Spec 149 FR-025).
const DefaultPolicyFileName = "policy.yaml"

// PolicyMirrorNote is the note the generated mirror carries.
const PolicyMirrorNote = "profiles and anonymous_profile below are generated from policy_file; edit that file"

// PolicyMirror is the generated-mirror marker of Spec 149 research R6.
type PolicyMirror struct {
	Revision uint64 `json:"revision" mapstructure:"revision"`
	Hash     string `json:"hash" mapstructure:"hash"`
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
// anonymous_profile) differ from the projection the core generates from the
// policy document (Spec 149 R6). nil and empty profile lists are equal.
func MirrorEdited(cfg *Config, profiles []ProfileConfig, anonymous string) bool {
	if cfg == nil {
		return false
	}
	if cfg.AnonymousProfile != anonymous {
		return true
	}
	if len(cfg.Profiles) != len(profiles) {
		return true
	}
	if len(profiles) == 0 {
		return false
	}
	a, errA := json.Marshal(sortedProfiles(cfg.Profiles))
	b, errB := json.Marshal(sortedProfiles(profiles))
	return errA != nil || errB != nil || !bytes.Equal(a, b)
}

// sortedProfiles orders a copy by name: the mirror is compared by content,
// not by list order (the policy keys profiles by name).
func sortedProfiles(in []ProfileConfig) []ProfileConfig {
	out := append([]ProfileConfig(nil), in...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
