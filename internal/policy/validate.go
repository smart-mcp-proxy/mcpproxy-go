package policy

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
)

// Env is what a document is checked against for warnings. A nil map means
// "not known here" and switches the matching warnings off (offline validate
// without a config, for example).
type Env struct {
	// Servers are the configured upstream server names.
	Servers map[string]struct{}
	// Tools are the known tools, "server:tool" -> intrinsic tier.
	Tools map[string]profile.Tier
	// Tokens are the agent token names; Clients the client ids (API-key and
	// browser-login clients alike).
	Tokens  map[string]struct{}
	Clients map[string]struct{}
}

// ruleIDPattern: a slug of at most 64 characters (data-model §1).
var ruleIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

var validEffects = map[string]struct{}{
	EffectAllow: {}, EffectDeny: {}, EffectRequire: {}, EffectAsk: {}, EffectLimit: {},
}

// ImplementedFeatures returns the `requires` entries this build enforces on
// every dispatching door (FR-004), sorted. Empty in slice 1.
func ImplementedFeatures() []string { return sortedKeys(implementedFeatures) }

func sortedKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for f := range set {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

// RequiredFeatures returns the features doc uses and so must list in
// `requires`, sorted.
func RequiredFeatures(doc *Document) []string {
	set := map[string]struct{}{}
	for _, p := range doc.Profiles {
		for _, r := range p.RuleList() {
			if len(r.Args) > 0 {
				set[FeatureArgs] = struct{}{}
			}
			if r.When != "" {
				set[FeatureCEL] = struct{}{}
			}
			switch r.Effect {
			case EffectAsk:
				set[FeatureAsk] = struct{}{}
			case EffectLimit:
				set[FeatureLimit] = struct{}{}
			}
		}
	}
	for _, p := range doc.Profiles {
		if slices.Contains(p.Servers, AllServers) {
			set[FeatureAllServers] = struct{}{}
		}
	}
	for _, b := range doc.Bindings {
		if b.Subject.User != "" || b.Subject.Group != "" {
			set[FeatureUsers] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for f := range set {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

type validator struct {
	doc        *Document
	env        *Env
	accept     map[string]struct{} // features accepted in `requires`
	listed     map[string]bool
	errs, warn []Issue
}

func (v *validator) err(path, code, format string, args ...any) {
	v.errs = append(v.errs, Issue{Path: path, Code: code, Message: fmt.Sprintf(format, args...)})
}

func (v *validator) warnf(path, code, format string, args ...any) {
	if len(v.warn) >= MaxWarnings {
		return
	}
	v.warn = append(v.warn, Issue{Path: path, Code: code, Message: fmt.Sprintf(format, args...)})
}

// Validate is the one validator of a policy document (FR-003): file load,
// REST, CLI, the MCP tool and the Web UI all call it and so return the same
// errors and warnings, each with a JSON pointer. It reuses the Spec 108 slug,
// tier, unannotated and glob rules of internal/config. env may be nil.
func Validate(doc *Document, env *Env) (errs, warns []Issue) {
	return validate(doc, env, implementedFeatures)
}

// validate is Validate with the set of features accepted in `requires`:
// implementedFeatures for every document that can be put in force,
// decidableFeatures for Compile.
func validate(doc *Document, env *Env, accept map[string]struct{}) (errs, warns []Issue) {
	if env == nil {
		env = &Env{}
	}
	v := &validator{doc: doc, env: env, accept: accept, listed: map[string]bool{}}
	if doc == nil {
		v.err("", CodeInvalidType, "no document")
		return v.errs, v.warn
	}

	if doc.Version != Version {
		if doc.Version == "" {
			v.err("/version", CodeUnknownVersion, "version is missing; this build reads %q", Version)
		} else {
			v.err("/version", CodeUnknownVersion, "unknown version %q; this build reads %q", doc.Version, Version)
		}
	}
	if len(doc.Requires) > MaxListValues {
		v.err("/requires", CodeTooManyValues, "requires lists %d entries; at most %d", len(doc.Requires), MaxListValues)
	}
	for i, f := range doc.Requires {
		v.listed[f] = true
		if _, known := knownFeatures[f]; !known {
			v.err(ptr("/requires", i), CodeUnknownFeature, "unknown feature %q; the v1 features are args, cel, ask, limit, users and all_servers", f)
			continue
		}
		if _, ok := v.accept[f]; !ok {
			v.err(ptr("/requires", i), CodeUnsupportedFeature, "feature %q is not supported by this build; the document cannot be enforced and is rejected", f)
		}
	}

	if len(doc.Profiles) > MaxProfiles {
		v.err("/profiles", CodeTooManyProfiles, "the document has %d profiles; at most %d", len(doc.Profiles), MaxProfiles)
	}
	total := 0
	for _, p := range doc.Profiles {
		total += len(p.RuleList())
	}
	if total > MaxRules {
		v.err("/profiles", CodeTooManyRules, "the document has %d rules; at most %d", total, MaxRules)
	}

	names := make([]string, 0, len(doc.Profiles))
	for name := range doc.Profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		v.profile(name, doc.Profiles[name])
	}
	v.bindings()
	sortIssues(v.errs)
	sortIssues(v.warn)
	return v.errs, v.warn
}

// sortIssues orders issues by path then code, so every surface prints them
// in the same order.
func sortIssues(in []Issue) {
	sort.SliceStable(in, func(i, j int) bool {
		if in[i].Path != in[j].Path {
			return in[i].Path < in[j].Path
		}
		return in[i].Code < in[j].Code
	})
}

func (v *validator) serverKnown(s string) bool {
	if v.env.Servers == nil {
		return true
	}
	_, ok := v.env.Servers[s]
	return ok
}

// toolPatternWarnings emits the Spec 108 "outside the profile" warning and
// the unknown-tool warning for one "server:tool" pattern or exact identity.
// inProfile nil is the all-servers scope: no server is outside it.
func (v *validator) toolPatternWarnings(path, profileName string, inProfile map[string]struct{}, pattern string) {
	server, literal := config.ProfilePatternServer(pattern)
	if !literal {
		return
	}
	if _, ok := inProfile[server]; !ok && inProfile != nil {
		v.warnf(path, CodeServerOutsideProfile, "profile %q: %q names server %q outside the profile; ignored", profileName, pattern, server)
		return
	}
	if v.env.Tools == nil || !v.serverKnown(server) {
		return
	}
	serverHasTools, matched := false, false
	for id := range v.env.Tools {
		if strings.HasPrefix(id, server+":") {
			serverHasTools = true
			if profile.PatternMatches(pattern, id) {
				matched = true
				break
			}
		}
	}
	if serverHasTools && !matched {
		v.warnf(path, CodeUnknownTool, "profile %q: %q matches no known tool of server %q", profileName, pattern, server)
	}
}

func (v *validator) profile(name string, p Profile) {
	base := ptr("", "profiles", name)
	if !config.IsValidProfileSlug(name) {
		v.err(base, CodeInvalidSlug, "invalid profile name %q: lowercase letters, digits, '-' and '_', starting with a letter or digit, at most 63 characters", name)
	} else if config.IsReservedProfileSlug(name) {
		v.err(base, CodeReservedSlug, "profile name %q is reserved", name)
	}
	if n := utf8.RuneCountInString(p.Title); n > config.ProfileTitleMaxLen {
		v.err(base+"/title", CodeTooLong, "title too long (%d characters, at most %d)", n, config.ProfileTitleMaxLen)
	}
	if n := utf8.RuneCountInString(p.Description); n > config.ProfileDescriptionMaxLen {
		v.err(base+"/description", CodeTooLong, "description too long (%d characters, at most %d)", n, config.ProfileDescriptionMaxLen)
	}

	inProfile := make(map[string]struct{}, len(p.Servers))
	if len(p.Servers) > MaxListValues {
		v.err(base+"/servers", CodeTooManyValues, "servers lists %d entries; at most %d", len(p.Servers), MaxListValues)
	}
	if len(p.Servers) == 0 {
		v.warnf(base+"/servers", CodeNoServers, "profile %q has no servers; it exposes no tools (deny-all placeholder)", name)
	}
	// The all-servers scope (#2315): "*" alone, with the feature listed.
	allServers := p.CoversAllServers()
	if allServers {
		inProfile = nil
		if !v.listed[FeatureAllServers] {
			v.err(ptr(base, "servers", 0), CodeUnlistedFeature, "profile %q uses the all-servers scope %q: list %q in `requires`", name, AllServers, FeatureAllServers)
		}
	} else if slices.Contains(p.Servers, AllServers) {
		v.err(base+"/servers", CodeAllServersMixed, "profile %q: %q (all servers) must be the only entry in servers, alone; it cannot be mixed with server names", name, AllServers)
	}
	for i, s := range p.Servers {
		if allServers || s == AllServers {
			continue
		}
		inProfile[s] = struct{}{}
		if strings.ContainsAny(s, "*?[") {
			v.warnf(ptr(base, "servers", i), CodeServerPattern, "profile %q: server %q is an exact name, not a pattern; use [%q] alone for every server", name, s, AllServers)
			continue
		}
		if !v.serverKnown(s) {
			v.warnf(ptr(base, "servers", i), CodeUnknownServer, "profile %q references unknown server %q; it will be skipped", name, s)
		}
	}

	if p.MaxTier != "" && !config.IsValidProfileTier(p.MaxTier) {
		v.err(base+"/max_tier", CodeInvalidEnum, "invalid max_tier %q: must be one of read, write, destructive", p.MaxTier)
	}
	if p.Unannotated != "" && !config.IsValidUnannotatedPolicy(p.Unannotated) {
		v.err(base+"/unannotated", CodeInvalidEnum, "invalid unannotated %q: must be one of deny, as_write, as_read", p.Unannotated)
	}

	classifyKeys := make([]string, 0, len(p.Classify))
	for k := range p.Classify {
		classifyKeys = append(classifyKeys, k)
	}
	sort.Strings(classifyKeys)
	for _, k := range classifyKeys {
		path := ptr(base, "classify", k)
		if !config.IsValidToolPattern(k) || strings.ContainsRune(k, '*') {
			v.err(path, CodeInvalidGlob, "invalid classify key %q: an exact \"server:tool\" identity, no '*'", k)
			continue
		}
		if !config.IsValidProfileTier(p.Classify[k]) {
			v.err(path, CodeInvalidEnum, "invalid classify tier %q: must be one of read, write, destructive", p.Classify[k])
		}
		v.toolPatternWarnings(path, name, inProfile, k)
	}

	if c := p.Capabilities; c != nil && c.Policy != "" && c.Policy != PolicyCapabilityPropose {
		v.err(base+"/capabilities/policy", CodeInvalidEnum, "invalid capabilities.policy %q: must be %q or unset", c.Policy, PolicyCapabilityPropose)
	}

	if p.SwitchableTo != nil {
		if len(*p.SwitchableTo) > MaxListValues {
			v.err(base+"/switchable_to", CodeTooManyValues, "switchable_to lists %d entries; at most %d", len(*p.SwitchableTo), MaxListValues)
		}
		for i, target := range *p.SwitchableTo {
			path := ptr(base, "switchable_to", i)
			if target == name {
				v.err(path, CodeSelfReference, "switchable_to cannot include the profile itself")
				continue
			}
			if _, ok := v.doc.Profiles[target]; !ok {
				v.warnf(path, CodeUnknownProfile, "profile %q switchable_to references unknown profile %q; ignored", name, target)
			}
		}
	}
	if p.ToolResponseLimit != nil && *p.ToolResponseLimit < 0 {
		v.err(base+"/tool_response_limit", CodeInvalidValue, "invalid tool_response_limit %d: 0 (no limit) or a positive number of characters", *p.ToolResponseLimit)
	}

	rules := p.RuleList()
	ids := map[string]int{}
	for i, r := range rules {
		rp := ptr(base, "rules", i)
		if first, dup := ids[r.ID]; dup && r.ID != "" {
			v.err(rp+"/id", CodeDuplicateRuleID, "duplicate rule id %q (already used by rule %d of profile %q)", r.ID, first, name)
		} else {
			ids[r.ID] = i
		}
		v.rule(name, p, inProfile, rp, r)
	}
	v.disjointRequires(name, base, rules)
}

func (v *validator) rule(profileName string, p Profile, inProfile map[string]struct{}, rp string, r Rule) {
	if !ruleIDPattern.MatchString(r.ID) {
		v.err(rp+"/id", CodeInvalidSlug, "invalid rule id %q: lowercase letters, digits, '-' and '_', starting with a letter or digit, at most %d characters", r.ID, MaxRuleIDLength)
	}
	if n := utf8.RuneCountInString(r.Description); n > config.ProfileDescriptionMaxLen {
		v.err(rp+"/description", CodeTooLong, "rule description too long (%d characters, at most %d)", n, config.ProfileDescriptionMaxLen)
	}
	_, effectOK := validEffects[r.Effect]
	if !effectOK {
		v.err(rp+"/effect", CodeInvalidEnum, "unknown effect %q: must be one of allow, deny, require, ask, limit", r.Effect)
	}
	conditional := r.Conditional()

	// Selector: exactly one of tools / match.
	hasTools, hasMatch := len(r.Tools) > 0, r.Match != nil
	if hasTools == hasMatch {
		v.err(rp, CodeInvalidSelector, "rule %q must select tools with exactly one of `tools` or `match`", r.ID)
	}
	if len(r.Tools) > MaxListValues {
		v.err(rp+"/tools", CodeTooManyValues, "tools lists %d patterns; at most %d", len(r.Tools), MaxListValues)
	}
	for j, pat := range r.Tools {
		path := ptr(rp, "tools", j)
		if !config.IsValidToolPattern(pat) {
			v.err(path, CodeInvalidGlob, "invalid tool pattern %q: \"server:tool\" with '*' as the only wildcard", pat)
			continue
		}
		v.toolPatternWarnings(path, profileName, inProfile, pat)
	}
	if hasMatch {
		if r.Effect == EffectAllow || (r.Effect == EffectDeny && !conditional) {
			v.err(rp+"/match", CodeMatchNotAllowed, "a tier selector is not allowed on an %s rule; use max_tier, or select the tools with `tools`", map[bool]string{true: "allow", false: "unconditional deny"}[r.Effect == EffectAllow])
		}
		if !config.IsValidProfileTier(r.Match.Tier) {
			v.err(rp+"/match/tier", CodeInvalidEnum, "invalid tier %q: must be one of read, write, destructive", r.Match.Tier)
		}
	}

	if r.Effect == EffectRequire && !conditional {
		v.err(rp, CodeRequireWithoutConditions, "require rule %q has no condition: give it `args` and/or `when`", r.ID)
	}

	switch {
	case r.Effect == EffectLimit && r.Limit == nil:
		v.err(rp, CodeLimitMissing, "limit rule %q needs a `limit` block", r.ID)
	case r.Effect == EffectLimit:
		v.limit(rp+"/limit", *r.Limit)
	case r.Limit != nil && effectOK:
		v.err(rp+"/limit", CodeLimitNotAllowed, "a `limit` block is only allowed on a limit rule")
	}

	if r.Args != nil && len(r.Args) == 0 {
		v.err(rp+"/args", CodeInvalidValue, "rule %q: `args` must not be empty; leave it out for a rule without argument matchers", r.ID)
	}

	// Features the rule uses must be listed in `requires` (FR-004).
	if len(r.Args) > 0 && !v.listed[FeatureArgs] {
		v.err(rp+"/args", CodeUnlistedFeature, "rule %q uses argument matchers: list %q in `requires`", r.ID, FeatureArgs)
	}
	if r.When != "" && !v.listed[FeatureCEL] {
		v.err(rp+"/when", CodeUnlistedFeature, "rule %q uses a CEL condition: list %q in `requires`", r.ID, FeatureCEL)
	}
	if (r.Effect == EffectAsk || r.Effect == EffectLimit) && !v.listed[r.Effect] {
		v.err(rp+"/effect", CodeUnlistedFeature, "rule %q uses effect %s: list %q in `requires`", r.ID, r.Effect, r.Effect)
	}

	keys := make([]string, 0, len(r.Args))
	for k := range r.Args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v.matcher(ptr(rp, "args", k), k, r.Args[k])
	}
	if r.When != "" {
		// Type-checked and cost-estimated here (FR-015): a condition that
		// does not compile, is not boolean or is over the limits is an error.
		if _, err := compileCEL(r.When); err != nil {
			v.err(rp+"/when", CodeInvalidCEL, "rule %q: invalid CEL condition: %v", r.ID, err)
		}
	}

	if r.Effect == EffectAllow && conditional && hasTools {
		v.allowRestrictsNothing(profileName, p, rp, r)
	}
}

func (v *validator) limit(path string, l Limit) {
	if (l.PerMinute != 0) == (l.PerHour != 0) {
		v.err(path, CodeInvalidLimit, "a limit sets exactly one of per_minute or per_hour")
	}
	for key, n := range map[string]int{"per_minute": l.PerMinute, "per_hour": l.PerHour} {
		if n < 0 || n > MaxLimitPerWindow {
			v.err(path+"/"+key, CodeInvalidLimit, "%s must be between 1 and %d, got %d", key, MaxLimitPerWindow, n)
		}
	}
}

// validArgPath checks the argument path dialect: 1 to 8 non-empty
// dot-separated segments.
func validArgPath(p string) (string, bool) {
	segs := strings.Split(p, ".")
	if len(segs) > MaxPathSegments {
		return fmt.Sprintf("argument path %q has %d segments; at most %d", p, len(segs), MaxPathSegments), false
	}
	for _, s := range segs {
		if s == "" {
			return fmt.Sprintf("argument path %q has an empty segment", p), false
		}
	}
	return "", true
}

func (v *validator) matcher(path, argPath string, m Matcher) {
	if msg, ok := validArgPath(argPath); !ok {
		v.err(path, CodeInvalidPath, "%s", msg)
	}
	kinds := m.Kinds()
	if len(kinds) != 1 {
		if len(kinds) == 0 {
			v.err(path, CodeInvalidMatcher, "matcher for %q has no kind; give exactly one of %s", argPath, strings.Join(MatcherKinds(), ", "))
		} else {
			v.err(path, CodeInvalidMatcher, "matcher for %q has %d kinds (%s); give exactly one", argPath, len(kinds), strings.Join(kinds, ", "))
		}
	}
	for name, list := range map[string]int{"one_of": len(m.OneOf), "not_one_of": len(m.NotOneOf), "subset_of": len(m.SubsetOf), "path_prefix": len(m.PathPrefix)} {
		if list > MaxListValues {
			v.err(path+"/"+name, CodeTooManyValues, "%s lists %d values; at most %d", name, list, MaxListValues)
		}
	}
	for name, present := range map[string]bool{"one_of": m.OneOf != nil, "not_one_of": m.NotOneOf != nil, "subset_of": m.SubsetOf != nil, "path_prefix": m.PathPrefix != nil} {
		if !present {
			continue
		}
		if n := map[string]int{"one_of": len(m.OneOf), "not_one_of": len(m.NotOneOf), "subset_of": len(m.SubsetOf), "path_prefix": len(m.PathPrefix)}[name]; n == 0 {
			v.err(path+"/"+name, CodeInvalidMatcher, "%s must list at least one value", name)
		}
	}
	numbers := map[string][]Scalar{"one_of": m.OneOf, "not_one_of": m.NotOneOf, "subset_of": m.SubsetOf}
	if m.Equals != nil {
		numbers["equals"] = []Scalar{*m.Equals}
	}
	if m.NotEquals != nil {
		numbers["not_equals"] = []Scalar{*m.NotEquals}
	}
	for name, list := range numbers {
		for _, sc := range list {
			if f, ok := sc.Value.(float64); ok && !operandNumberExact(f) {
				v.err(path+"/"+name, CodeInvalidMatcher, "number %v is too large to compare exactly (at most 2^53 in magnitude); write it as a string", f)
			}
		}
	}
	for name, b := range map[string]*float64{"min": m.Min, "max": m.Max} {
		if b != nil && !operandNumberExact(*b) {
			v.err(path+"/"+name, CodeInvalidMatcher, "%s %v is too large to compare exactly (at most 2^53 in magnitude)", name, *b)
		}
	}
	for j, pfx := range m.PathPrefix {
		if !strings.HasPrefix(pfx, "/") || !cleanPathValue(pfx) || escapesRoot(pfx) {
			v.err(ptr(path, "path_prefix", j), CodePathNotAbsolute, "path_prefix entry %q is not an absolute POSIX path", pfx)
		}
	}
	for name, re := range map[string]*string{"matches": m.Matches, "not_matches": m.NotMatches} {
		if re == nil {
			continue
		}
		if len(*re) > MaxRegexLength {
			v.err(path+"/"+name, CodeInvalidRegex, "%s pattern is %d characters; at most %d", name, len(*re), MaxRegexLength)
			continue
		}
		if _, err := compileAnchored(*re); err != nil {
			v.err(path+"/"+name, CodeInvalidRegex, "%s pattern does not compile under RE2: %v", name, err)
		}
	}
	for name, n := range map[string]*int{"max_length": m.MaxLength, "min_length": m.MinLength} {
		if n != nil && *n < 0 {
			v.err(path+"/"+name, CodeInvalidMatcher, "%s must not be negative", name)
		}
	}
	for name, b := range map[string]*bool{"present": m.Present, "forbid": m.Forbid} {
		if b != nil && !*b {
			v.err(path+"/"+name, CodeInvalidMatcher, "%s takes only `true`", name)
		}
	}
}

// allowRestrictsNothing warns when a conditional allow rule only names tools
// the profile already admits without it (spec Edge Cases): its conditions
// restrict nothing, `require` is what was meant.
func (v *validator) allowRestrictsNothing(profileName string, p Profile, rp string, r Rule) {
	if v.env.Tools == nil {
		return
	}
	pc := ProjectProfile(profileName, p)
	cp := profile.Compile(&pc)
	for id, tier := range v.env.Tools {
		matched := false
		for _, pat := range r.Tools {
			if profile.PatternMatches(pat, id) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		server, tool := splitIdentity(id)
		if ok, _, _ := cp.Decide(server, tool, tier); ok {
			v.warnf(rp, CodeAllowRestrictsNothing, "rule %q: %s is already admitted by the profile, so the conditions of this allow restrict nothing; use a require rule to restrict it", r.ID, id)
			return
		}
	}
}

func splitIdentity(id string) (string, string) {
	if i := strings.IndexByte(id, ':'); i >= 0 {
		return id[:i], id[i+1:]
	}
	return id, ""
}

// pinnedValues returns the operand set of an equals / one_of matcher, keyed
// by the operand's JSON encoding.
func pinnedValues(m Matcher) (map[string]struct{}, bool) {
	var vals []Scalar
	switch {
	case m.Equals != nil:
		vals = []Scalar{*m.Equals}
	case m.OneOf != nil:
		vals = m.OneOf
	default:
		return nil, false
	}
	out := map[string]struct{}{}
	for _, s := range vals {
		b, _ := json.Marshal(s.Value)
		out[string(b)] = struct{}{}
	}
	return out, true
}

func selectorsOverlap(a, b Rule, env *Env) bool {
	if a.Match != nil || b.Match != nil {
		return true
	}
	for _, pa := range a.Tools {
		for _, pb := range b.Tools {
			if pa == pb || profile.PatternMatches(pa, pb) || profile.PatternMatches(pb, pa) {
				return true
			}
			for id := range env.Tools {
				if profile.PatternMatches(pa, id) && profile.PatternMatches(pb, id) {
					return true
				}
			}
		}
	}
	return false
}

func sharesArgPath(a, b Rule) bool {
	for path := range b.Args {
		if _, ok := a.Args[path]; ok {
			return true
		}
	}
	return false
}

// disjointRequires warns about two require rules that can apply to one tool
// and pin the same argument path to disjoint equals / one_of values: no call
// can satisfy both.
func (v *validator) disjointRequires(profileName, base string, rules []Rule) {
	for j := 0; j < len(rules); j++ {
		if rules[j].Effect != EffectRequire {
			continue
		}
		if len(rules[j].Args) == 0 {
			continue
		}
		for k := j + 1; k < len(rules); k++ {
			if len(v.warn) >= MaxWarnings {
				return
			}
			if rules[k].Effect != EffectRequire || !sharesArgPath(rules[j], rules[k]) || !selectorsOverlap(rules[j], rules[k], v.env) {
				continue
			}
			for path, mk := range rules[k].Args {
				mj, ok := rules[j].Args[path]
				if !ok {
					continue
				}
				sj, okj := pinnedValues(mj)
				sk, okk := pinnedValues(mk)
				if !okj || !okk {
					continue
				}
				disjoint := true
				for val := range sk {
					if _, both := sj[val]; both {
						disjoint = false
						break
					}
				}
				if disjoint {
					v.warnf(ptr(base, "rules", k, "args", path), CodeDisjointRequires, "profile %q: require rules %q and %q pin argument %q to disjoint values; no call can satisfy both", profileName, rules[j].ID, rules[k].ID, path)
				}
			}
		}
	}
}

func (v *validator) bindings() {
	seen := map[SubjectKey]int{}
	for i, b := range v.doc.Bindings {
		bp := ptr("/bindings", i)
		s := b.Subject
		key := s.Key()
		if key == "" {
			v.err(bp+"/subject", CodeInvalidSubject, "a subject names exactly one of token, client, user, group or anonymous: true")
		} else if first, dup := seen[key]; dup {
			v.err(bp+"/subject", CodeDuplicateBinding, "two bindings for subject %s (bindings %d and %d)", key, first, i)
		} else {
			seen[key] = i
		}
		if s.Client != "" && !auth.ValidClientID(s.Client) {
			v.err(bp+"/subject/client", CodeInvalidSubject, "invalid client id %q", s.Client)
		}
		if s.User != "" && !v.listed[FeatureUsers] {
			v.err(bp+"/subject/user", CodeUnlistedFeature, "user subjects need feature %q in `requires`", FeatureUsers)
		}
		if s.Group != "" && !v.listed[FeatureUsers] {
			v.err(bp+"/subject/group", CodeUnlistedFeature, "group subjects need feature %q in `requires`", FeatureUsers)
		}

		switch {
		case s.Anonymous && b.Mode != "":
			v.err(bp+"/mode", CodeModeNotAllowed, "the anonymous binding takes no mode")
		case b.Mode != "" && b.Mode != ModeLocked && b.Mode != ModeSwitchable:
			v.err(bp+"/mode", CodeInvalidEnum, "invalid mode %q: must be locked or switchable", b.Mode)
		case s.Client != "" && b.Mode == "":
			// A Spec 108 client credential always carries its mode.
			v.err(bp+"/mode", CodeInvalidEnum, "a client binding needs mode locked or switchable")
		}

		switch {
		case b.Profile == "" && b.Mode == ModeSwitchable && !s.Anonymous:
			// A switchable binding with no starting profile (Spec 108: a
			// switchable client credential may carry no pin).
		case b.Profile == "":
			v.err(bp+"/profile", CodeMissingProfile, "the binding names no profile")
		default:
			if _, ok := v.doc.Profiles[b.Profile]; !ok {
				v.warnf(bp+"/profile", CodeUnknownProfile, "binding names unknown profile %q; the subject resolves to deny-all", b.Profile)
			}
		}

		if s.Token != "" && v.env.Tokens != nil {
			if _, ok := v.env.Tokens[s.Token]; !ok {
				v.warnf(bp+"/subject/token", CodeUnknownToken, "binding names unknown token %q", s.Token)
			}
		}
		if s.Client != "" && v.env.Clients != nil {
			if _, ok := v.env.Clients[s.Client]; !ok {
				v.warnf(bp+"/subject/client", CodeUnknownClient, "binding names unknown client %q", s.Client)
			}
		}
	}
}
