package config

import (
	"strings"
	"testing"
)

// Issue #2315: a profile whose servers list is the single entry "*" covers
// every configured server, present and future.

func TestProfileAllServers_Helpers(t *testing.T) {
	if ProfileAllServers != "*" {
		t.Fatalf("ProfileAllServers = %q", ProfileAllServers)
	}
	all := ProfileConfig{Name: "ro", Servers: []string{"*"}}
	if !all.AllServers() {
		t.Fatal(`["*"] must be all servers`)
	}
	for _, p := range []ProfileConfig{
		{Servers: nil}, {Servers: []string{}}, {Servers: []string{"github"}}, {Servers: []string{"*", "github"}},
	} {
		if p.AllServers() {
			t.Fatalf("%v must not be all servers", p.Servers)
		}
	}
	if !all.IncludesServer("anything") || all.IncludesServer("") {
		t.Fatal("IncludesServer: every non-empty name for an all-servers profile")
	}
	named := ProfileConfig{Servers: []string{"github"}}
	if !named.IncludesServer("github") || named.IncludesServer("notion") {
		t.Fatal("IncludesServer: exact names for a named list")
	}
}

func TestProfileAllServers_EffectiveServersFollowsTheConfig(t *testing.T) {
	cfg := &Config{Servers: []*ServerConfig{{Name: "github"}, nil, {Name: "notion"}, {Name: ""}}}
	p := ProfileConfig{Name: "ro", Servers: []string{"*"}}
	if got := strings.Join(p.EffectiveServers(cfg), ","); got != "github,notion" {
		t.Fatalf("EffectiveServers = %q", got)
	}
	// A server added later is covered without editing the profile.
	cfg.Servers = append(cfg.Servers, &ServerConfig{Name: "later"})
	if got := strings.Join(p.EffectiveServers(cfg), ","); got != "github,notion,later" {
		t.Fatalf("EffectiveServers after add = %q", got)
	}
}

func TestProfileAllServers_Validate(t *testing.T) {
	cfg := &Config{
		Servers:  []*ServerConfig{{Name: "github"}},
		Profiles: []ProfileConfig{{Name: "ro", Servers: []string{"*"}, Tools: &ProfileToolRules{Deny: []string{"vault:*"}}}},
	}
	warns, err := ValidateProfilesDetailed(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range warns {
		if strings.Contains(w.Message, "unknown server") || strings.Contains(w.Message, "outside the profile") {
			t.Fatalf("an all-servers profile must not warn: %s", w.Message)
		}
	}
	// Mixed with names "*" is ignored with a warning: a config written
	// before #2315 still loads (the policy document refuses it).
	cfg.Profiles[0].Servers = []string{"*", "github"}
	warns, err = ValidateProfilesDetailed(cfg)
	if err != nil {
		t.Fatal(err)
	}
	mixed := false
	for _, w := range warns {
		if strings.Contains(w.Message, "alone") {
			mixed = true
		}
		if strings.Contains(w.Message, `unknown server "*"`) {
			t.Fatalf("no unknown-server warning for *: %s", w.Message)
		}
	}
	if !mixed {
		t.Fatalf("want the mixed warning, got %+v", warns)
	}
	if got := strings.Join(cfg.Profiles[0].EffectiveServers(cfg), ","); got != "github" {
		t.Fatalf("mixed: EffectiveServers = %q", got)
	}
}
