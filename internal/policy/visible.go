package policy

import "strings"

// ProfileVisibleTo is p as a scoped caller that sees only the servers
// visible reports may read it (Spec 149 FR-033, Spec 118): servers it cannot
// see are dropped from the server list, and a rule is kept only when every
// tool selector names a visible server or every tool ("*:*").
// The result shares no slices with p.
func ProfileVisibleTo(p Profile, visible func(server string) bool) Profile {
	out := p
	out.Servers = nil
	if p.CoversAllServers() {
		// The all-servers scope names no server: nothing to hide.
		out.Servers = []string{AllServers}
	}
	for _, s := range p.Servers {
		if p.CoversAllServers() {
			break
		}
		if visible(s) {
			out.Servers = append(out.Servers, s)
		}
	}
	if p.Rules != nil {
		rules := []Rule{}
		for _, r := range *p.Rules {
			if RuleVisibleTo(r, visible) {
				rules = append(rules, r)
			}
		}
		out.Rules = &rules
	}
	if len(p.Classify) > 0 {
		out.Classify = map[string]string{}
		for sel, tier := range p.Classify {
			if selectorVisible(sel, visible) {
				out.Classify[sel] = tier
			}
		}
	}
	return out
}

// RuleVisibleTo reports whether every tool selector of r names a visible
// server, or every tool.
func RuleVisibleTo(r Rule, visible func(server string) bool) bool {
	for _, sel := range r.Tools {
		if !selectorVisible(sel, visible) {
			return false
		}
	}
	return true
}

// selectorVisible: a server named outright must be visible; a server glob
// is visible only as "*:*" (it names nothing). Any other glob could name a
// server or a tool the caller cannot see (finance-*, *:approve), so it is
// withheld.
func selectorVisible(sel string, visible func(string) bool) bool {
	server, tool, _ := strings.Cut(sel, ":")
	if server == "*" {
		// Every server: visible only when the tool part names no tool either
		// (*:approve could be a tool only an unseen server has).
		return tool == "" || tool == "*"
	}
	if strings.ContainsAny(server, "*?[") {
		return false
	}
	return visible(server)
}
