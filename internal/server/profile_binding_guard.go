package server

import (
	"sort"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
	"go.uber.org/zap"
)

type bindingGuardTool struct {
	server string
	tool   string
	tier   profile.Tier
}

// bindingGuardActive is the fail-closed runtime half of FR-008a. It reads
// current client bindings on every anonymous request because token bindings
// can change without publishing a config snapshot. Policy comparisons use the
// same profile index and the currently published tool snapshot that execution
// uses; a newly discovered tool can therefore activate the guard immediately.
func (p *MCPProxyServer) bindingGuardActive(idx *profileIndex) bool {
	cfg := p.currentConfig()
	if idx != nil && idx.cfg != nil {
		cfg = idx.cfg
	}
	if config.EffectiveRequireMCPAuth(cfg) {
		return false
	}
	if p.storage == nil {
		// A production proxy always has storage. A bare proxy used by unit
		// tests has no credential records to inspect, so it has no bindings.
		return false
	}
	tokens, err := p.storage.ListAgentTokens()
	if err != nil {
		if p.logger != nil {
			p.logger.Error("cannot inspect client bindings for anonymous profile guard", zap.Error(err))
		}
		return true
	}
	oauthBindings, err := runtime.LoadOAuthBindings(p.storage, time.Now())
	if err != nil {
		if p.logger != nil {
			p.logger.Error("cannot inspect browser-login bindings for anonymous profile guard", zap.Error(err))
		}
		return true
	}
	tokens = runtime.GuardState{Tokens: tokens, OAuthBindings: oauthBindings}.EffectiveTokens(time.Now())
	if cfg == nil || idx == nil || idx.cfg == nil {
		// During a publication gap the guard cannot compare reachability. Any
		// live named client binding therefore denies anonymous access until a
		// coherent index/snapshot pair is available again.
		for i := range tokens {
			if activeNamedClientBinding(&tokens[i], time.Now()) {
				return true
			}
		}
		return false
	}
	now := time.Now()
	var tools []bindingGuardTool
	toolsLoaded := false
	for i := range tokens {
		token := &tokens[i]
		if !activeNamedClientBinding(token, now) {
			continue
		}
		if !toolsLoaded {
			tools = p.bindingGuardTools()
			toolsLoaded = true
		}
		if bindingBypassable(idx, cfg, token, tools, p.livePolicyCompiled()) {
			return true
		}
	}
	return false
}

// activeNamedClientBinding is the guard's "counts as a binding" predicate: a
// named client binding or a guard-bound token (Spec 115 FR-012a).
func activeNamedClientBinding(token *auth.AgentToken, now time.Time) bool {
	return runtime.ActiveGuardedBinding(token, now)
}

// guardEvaluation evaluates FR-008a over explicit (config, tokens) states with
// ONE published tool snapshot, loaded lazily so the common auth-on / no-binding
// path never walks the tool set.
type guardEvaluation struct {
	p      *MCPProxyServer
	tools  []bindingGuardTool
	loaded bool
	now    time.Time
}

func (p *MCPProxyServer) newGuardEvaluation() *guardEvaluation {
	return &guardEvaluation{p: p, now: time.Now()}
}

// bypassable is bypassable(b, state): an active named binding is bypassable
// when the state's config leaves auth off and an anonymous caller could reach
// more than the binding. A state with no config fails closed.
func (e *guardEvaluation) bypassable(cfg *config.Config, idx *profileIndex, token *auth.AgentToken, compiled *policydoc.Compiled) bool {
	if !runtime.ActiveGuardedBinding(token, e.now) || config.EffectiveRequireMCPAuth(cfg) {
		return false
	}
	if cfg == nil || idx == nil || idx.cfg == nil {
		return true
	}
	if !e.loaded {
		e.tools = e.p.bindingGuardTools()
		e.loaded = true
	}
	if compiled == nil {
		compiled = e.p.livePolicyCompiled()
	}
	return bindingBypassable(idx, cfg, token, e.tools, compiled)
}

// BindingGuardDelta is the FR-008a "one condition function" (plan D2):
// Delta = {b in bindings(candidate) : bypassable(b, candidate) and not
// (b in bindings(current) and bypassable(b, current))}, binding identity =
// token name (unique across client credentials and guard-bound tokens, Spec
// 115). A candidate with require_mcp_auth on yields an empty delta.
// Every API path that could create the condition refuses on a non-empty
// delta; the runtime guard and the warnings reuse the same evaluator.
func (p *MCPProxyServer) BindingGuardDelta(current, candidate runtime.GuardState) []runtime.BindingRef {
	if config.EffectiveRequireMCPAuth(candidate.Config) {
		return nil
	}
	e := p.newGuardEvaluation()
	curIdx := newProfileIndex(current.Config)
	candIdx := newProfileIndex(candidate.Config)
	already := make(map[string]bool)
	currentTokens := current.EffectiveTokens(e.now)
	for i := range currentTokens {
		t := &currentTokens[i]
		if e.bypassable(current.Config, curIdx, t, current.Policy) {
			already[t.Name] = true
		}
	}
	var out []runtime.BindingRef
	candidateTokens := candidate.EffectiveTokens(e.now)
	for i := range candidateTokens {
		t := &candidateTokens[i]
		if !already[t.Name] && e.bypassable(candidate.Config, candIdx, t, candidate.Policy) {
			out = append(out, runtime.BindingRefOf(t))
		}
	}
	runtime.SortBindingRefs(out)
	return out
}

// BindingGuardValue is the guard state of one (config, bindings) state as a
// value (Spec 149 research R14): the bindings bypassable without
// authentication, and whether anonymous callers are therefore held to
// deny-all. The classifier compares two of them; a change that moves either
// part is widening.
func (p *MCPProxyServer) BindingGuardValue(state runtime.GuardState) policydoc.GuardValue {
	var out policydoc.GuardValue
	if config.EffectiveRequireMCPAuth(state.Config) {
		return out
	}
	e := p.newGuardEvaluation()
	idx := newProfileIndex(state.Config)
	tokens := state.EffectiveTokens(e.now)
	for i := range tokens {
		t := &tokens[i]
		if e.bypassable(state.Config, idx, t, state.Policy) {
			out.Bypassable = append(out.Bypassable, t.Name)
		}
	}
	sort.Strings(out.Bypassable)
	out.AnonymousHeld = len(out.Bypassable) > 0
	return out
}

// BindingGuardFixes lists the remediations for a refusal. require_mcp_auth
// always works; set_anonymous_profile carries a target only when making the
// first refused binding's own profile the anonymous profile would leave NO
// binding of the delta bypassable (the same evaluator, on a candidate with
// that anonymous_profile) — otherwise it has no target and its label reads
// "a profile not wider than <p>".
func (p *MCPProxyServer) BindingGuardFixes(candidate runtime.GuardState, delta []runtime.BindingRef) []runtime.GuardFix {
	fixes := []runtime.GuardFix{{Kind: profile.GuardFixRequireMCPAuth}}
	anon := runtime.GuardFix{Kind: profile.GuardFixSetAnonymousProfile}
	if len(delta) > 0 && candidate.Config != nil {
		target := delta[0].Profile
		dangling := false
		for _, b := range delta {
			dangling = dangling || !configHasProfileNamed(candidate.Config, b.Profile)
		}
		if dangling {
			// Spec 115 FR-012b: a dangling pin is deny-all for its credential, so
			// no anonymous_profile can be narrow enough and pointing anonymous at
			// the missing profile is not a fix. Only auth on (or revoking or
			// reassigning the binding) works.
			return fixes
		}
		alt := *candidate.Config
		alt.AnonymousProfile = target
		altIdx := newProfileIndex(&alt)
		e := p.newGuardEvaluation()
		qualifies := true
		fixTokens := candidate.EffectiveTokens(e.now)
		for i := range fixTokens {
			t := &fixTokens[i]
			if e.bypassable(&alt, altIdx, t, candidate.Policy) {
				qualifies = false
				break
			}
		}
		if qualifies {
			anon.Target = target
		}
	}
	return append(fixes, anon)
}

// BindingGuardActiveBindings returns the bindings that are bypassable right
// now under the live config, token store and published tool snapshot.
func (p *MCPProxyServer) BindingGuardActiveBindings() []runtime.BindingRef {
	cfg := p.currentConfig()
	if p.storage == nil || cfg == nil || config.EffectiveRequireMCPAuth(cfg) {
		return nil
	}
	tokens, err := p.storage.ListAgentTokens()
	if err != nil {
		if p.logger != nil {
			p.logger.Error("cannot inspect client bindings for the binding guard", zap.Error(err))
		}
		return nil
	}
	oauthBindings, err := runtime.LoadOAuthBindings(p.storage, time.Now())
	if err != nil {
		if p.logger != nil {
			p.logger.Error("cannot inspect browser-login bindings for the binding guard", zap.Error(err))
		}
		return nil
	}
	idx := p.profileIndexFor(cfg)
	e := p.newGuardEvaluation()
	tokens = runtime.GuardState{Tokens: tokens, OAuthBindings: oauthBindings}.EffectiveTokens(e.now)
	var out []runtime.BindingRef
	for i := range tokens {
		if e.bypassable(cfg, idx, &tokens[i], nil) {
			out = append(out, runtime.BindingRefOf(&tokens[i]))
		}
	}
	runtime.SortBindingRefs(out)
	return out
}

var _ runtime.BindingGuard = (*MCPProxyServer)(nil)

// compiled carries the state's conditional rules (Spec 149 FR-018): after
// the Spec 108 checks, policydoc.RulesBypassable compares them per tool; nil
// (no policy document) leaves the Spec 108 comparison alone.
func bindingBypassable(idx *profileIndex, cfg *config.Config, token *auth.AgentToken, tools []bindingGuardTool, compiled *policydoc.Compiled) bool {
	if token == nil || token.ProfilePin == "" || idx == nil || idx.cfg == nil || cfg == nil {
		return false
	}
	boundReach, ok := bindingReachableProfiles(idx, token.ProfilePin, token.ProfileMode == auth.ProfileModeSwitchable)
	if !ok {
		// Spec 115 FR-012b: a dangling bound base is deny-all for the
		// CREDENTIALED request, but omitting the credential still yields the
		// anonymous resolution, which is wider unless it is deny-all too. The
		// binding is therefore bypassable whenever anonymous access grants
		// anything (it used to read "already deny-all, cannot be bypassed",
		// which let profiles delete force=true plus auth-off disable the
		// standing guard).
		return anonymousReachResolves(idx, cfg)
	}
	if cfg.AnonymousProfile == "" {
		return true // anonymous currently means unrestricted access
	}
	anonymousReach, ok := bindingReachableProfiles(idx, cfg.AnonymousProfile, true)
	if !ok {
		// A dangling anonymous base is itself deny-all.
		return false
	}
	boundPolicies := make([]*profile.CompiledPolicy, 0, len(boundReach))
	boundServers := make(map[string]struct{})
	for _, name := range boundReach {
		pos := idx.position(name)
		if pos < 0 {
			continue // dangling switchable target is deny-all
		}
		policy := idx.PolicyAt(pos)
		if policy == nil {
			continue
		}
		boundPolicies = append(boundPolicies, policy)
		for _, server := range idx.effectiveServersForCandidate(pos, []string{"*"}) {
			boundServers[server] = struct{}{}
		}
	}
	if len(boundPolicies) == 0 {
		// No bound-reachable profile resolves: the same dangling case as above.
		return anonymousReachResolves(idx, cfg)
	}

	maxBoundCap, maxBoundUnannotated := 0, 0
	allBoundCodeExecutionOff, allBoundManagementOff := true, true
	for _, policy := range boundPolicies {
		if tierCapRank(policy.Cap) > maxBoundCap {
			maxBoundCap = tierCapRank(policy.Cap)
		}
		if unannotatedRank(policy.Unannotated) > maxBoundUnannotated {
			maxBoundUnannotated = unannotatedRank(policy.Unannotated)
		}
		allBoundCodeExecutionOff = allBoundCodeExecutionOff && cfg.EnableCodeExecution && !policy.CodeExecution
		allBoundManagementOff = allBoundManagementOff && !profileManagementEnabled(policy)
	}

	for _, name := range anonymousReach {
		pos := idx.position(name)
		if pos < 0 {
			continue // dangling anonymous-reachable profiles are deny-all
		}
		policy := idx.PolicyAt(pos)
		if policy == nil {
			continue
		}
		for _, server := range idx.effectiveServersForCandidate(pos, []string{"*"}) {
			if _, covered := boundServers[server]; !covered {
				return true
			}
		}
		if tierCapRank(policy.Cap) > maxBoundCap || unannotatedRank(policy.Unannotated) > maxBoundUnannotated {
			return true
		}
		if cfg.EnableCodeExecution && policy.CodeExecution && allBoundCodeExecutionOff {
			return true
		}
		if profileManagementEnabled(policy) && allBoundManagementOff {
			return true
		}
		for _, tool := range tools {
			admitted, _, _ := policy.Decide(tool.server, tool.tool, tool.tier)
			if !admitted {
				continue
			}
			admittedByBinding := false
			for _, bound := range boundPolicies {
				if allowed, _, _ := bound.Decide(tool.server, tool.tool, tool.tier); allowed {
					admittedByBinding = true
					break
				}
			}
			if !admittedByBinding {
				return true
			}
		}
	}
	return rulesBypassable(compiled, cfg, anonymousReach, boundReach, tools)
}

// rulesBypassable is the rule part of the guard (Spec 149 FR-018, T096):
// the profiles reachable without and with the credential, compared per tool
// by policydoc.RulesBypassable.
func rulesBypassable(compiled *policydoc.Compiled, cfg *config.Config, anonymousReach, boundReach []string, tools []bindingGuardTool) bool {
	if compiled == nil {
		return false
	}
	// A profile the compiled document does not hold comes from a Spec 108
	// write (create, rename) checked against the document in force. It
	// carries no conditional rule (Spec 108 cannot express one), so it is
	// compiled from the state's own configuration and compared beside the
	// document's profiles.
	var fromCfg *policydoc.Compiled
	fromCfgDone := false
	lookup := func(n string) *policydoc.CompiledProfile {
		if cp := compiled.Profiles[n]; cp != nil {
			return cp
		}
		if !fromCfgDone {
			fromCfgDone = true
			if cfg != nil {
				if doc, issues := policydoc.FromConfig(cfg.Profiles, "", nil); doc != nil && len(issues) == 0 {
					fromCfg, _ = policydoc.Compile(doc, 0, "")
				}
			}
		}
		if fromCfg != nil {
			return fromCfg.Profiles[n]
		}
		return nil
	}
	pick := func(names []string) []*policydoc.CompiledProfile {
		out := make([]*policydoc.CompiledProfile, 0, len(names))
		for _, n := range names {
			if cp := lookup(n); cp != nil {
				out = append(out, cp)
			}
		}
		return out
	}
	gtools := make([]policydoc.GuardTool, 0, len(tools))
	for _, t := range tools {
		gtools = append(gtools, policydoc.GuardTool{Server: t.server, Tool: t.tool, Intrinsic: t.tier})
	}
	return policydoc.RulesBypassable(pick(anonymousReach), pick(boundReach), gtools)
}

// anonymousReachResolves reports whether anonymous access under cfg grants
// anything at all: anonymous_profile unset (unrestricted), or at least one
// anonymous-reachable profile that resolves to a policy. Only a dangling
// anonymous base (deny-all both ways) answers false (Spec 115 data-model §5).
func anonymousReachResolves(idx *profileIndex, cfg *config.Config) bool {
	if cfg.AnonymousProfile == "" {
		return true
	}
	reach, ok := bindingReachableProfiles(idx, cfg.AnonymousProfile, true)
	if !ok {
		return false
	}
	for _, name := range reach {
		if pos := idx.position(name); pos >= 0 && idx.PolicyAt(pos) != nil {
			return true
		}
	}
	return false
}

func bindingReachableProfiles(idx *profileIndex, base string, switchable bool) ([]string, bool) {
	pos := idx.position(base)
	if pos < 0 {
		return nil, false
	}
	reachable := []string{base}
	if switchable {
		if policy := idx.PolicyAt(pos); policy != nil {
			for name := range policy.SwitchableTo {
				if idx.position(name) >= 0 {
					reachable = append(reachable, name)
				}
			}
		}
	}
	return reachable, true
}

func tierCapRank(tier profile.Tier) int {
	switch tier {
	case profile.TierRead:
		return 1
	case profile.TierWrite:
		return 2
	case profile.TierDestructive:
		return 3
	default:
		// TierUnannotated is the no-cap sentinel. It admits the same finite
		// tier set as TierDestructive, so treating it as wider would reject
		// otherwise identical profiles during the binding comparison.
		return 3
	}
}

func unannotatedRank(value string) int {
	switch value {
	case config.ProfileUnannotatedDeny:
		return 1
	case config.ProfileUnannotatedAsWrite:
		return 2
	default:
		return 3 // as_read is the most permissive policy
	}
}

func profileManagementEnabled(policy *profile.CompiledPolicy) bool {
	return policy != nil && policy.ManagementTools != nil && *policy.ManagementTools
}

func (p *MCPProxyServer) bindingGuardTools() []bindingGuardTool {
	if p.mainServer == nil || p.mainServer.runtime == nil {
		return nil
	}
	supervisor := p.mainServer.runtime.Supervisor()
	if supervisor == nil || supervisor.StateView() == nil {
		return nil
	}
	snapshot := supervisor.StateView().Snapshot()
	if snapshot == nil {
		return nil
	}
	var tools []bindingGuardTool
	for serverName, status := range snapshot.Servers {
		if status == nil || !status.ToolsDiscovered {
			continue
		}
		for _, info := range status.Tools {
			// StateView stores the upstream's raw tool name. A raw name may
			// itself start with "<server>:"; keep it intact so the guard
			// compares the same exact registration identity as dispatch.
			annotations, found := p.EffectiveAnnotations(serverName, info.Name)
			tools = append(tools, bindingGuardTool{
				server: serverName,
				tool:   info.Name,
				tier:   profile.IntrinsicTier(annotations, found),
			})
		}
	}
	return tools
}
