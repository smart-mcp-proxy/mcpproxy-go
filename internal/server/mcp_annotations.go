package server

import (
	"context"
	"sort"
	"strings"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime/stateview"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/toolannotations"
)

// SessionRisk holds the result of analyzing all connected servers' tool annotations
// for the "lethal trifecta" risk combination (Spec 035 F2).
type SessionRisk struct {
	Level          string `json:"level"`           // "high", "medium", "low"
	HasOpenWorld   bool   `json:"has_open_world"`  // Any tool with openWorldHint=true or nil
	HasDestructive bool   `json:"has_destructive"` // Any non-read-only tool with destructiveHint=true or nil
	HasWrite       bool   `json:"has_write"`       // Any tool with readOnlyHint=false or nil
	LethalTrifecta bool   `json:"lethal_trifecta"` // All three categories present
	Warning        string `json:"warning,omitempty"`
}

// analyzeSessionRisk examines all connected servers' tool annotations to detect
// the "lethal trifecta" risk: open-world access + destructive capabilities + write access.
// Per MCP spec, nil annotation hints default to the most permissive interpretation:
//   - openWorldHint nil → true (assumes open world)
//   - destructiveHint nil → true (assumes destructive)
//   - readOnlyHint nil → false (assumes not read-only, i.e., can write)
//
// Unrestricted: every connected server contributes (analyzeSessionRiskScoped
// with an always-true discoverable predicate).
func analyzeSessionRisk(snapshot *stateview.ServerStatusSnapshot) SessionRisk {
	return analyzeSessionRiskScoped(snapshot, func(string) bool { return true })
}

// analyzeSessionRiskScoped is analyzeSessionRisk restricted to servers
// discoverable admits (Spec 105 FR-005 G3): a scoped caller's session_risk
// MUST be computed over its own authorized servers only, under the existing
// availability rules (connected) — otherwise the level (and the
// lethal-trifecta verdict) leaks the existence and annotation shape of a
// server outside the caller's scope, even though no tool name is named.
// Administrators are not a named SC-005 exception here and keep calling
// analyzeSessionRisk (discoverable admits everything) unchanged.
func analyzeSessionRiskScoped(snapshot *stateview.ServerStatusSnapshot, discoverable func(serverName string) bool) SessionRisk {
	return analyzeSessionRiskForCaller(snapshot, discoverable, sessionRiskCaller{})
}

// sessionRiskCaller is what limits the tools a caller can invoke beyond its
// server reach (issue #2283). The zero value limits nothing.
type sessionRiskCaller struct {
	// policy decides each tool as discovery and dispatch do (Spec 108
	// FR-010: deny and allow rules, the unannotated handling, max_tier).
	// nil when no profile applies.
	policy *profile.CompiledPolicy
	// permits is the credential's own permission check (an agent token's
	// read/write/destructive), nil when the credential has every tier.
	permits func(perm string) bool
}

// limits reports whether c narrows anything.
func (c sessionRiskCaller) limits() bool { return c.policy != nil || c.permits != nil }

// sessionRiskCallerFor is the caller's sessionRiskCaller. policy is the
// compiled Spec 108 policy retrieve_tools filtered discovery by. When a
// policy document is in force its Listing projection of the same profile is
// used instead: it adds the conditional allow rules, which may admit a call
// the projection refuses, so a tool such a rule could open counts as
// invocable. The credential is the dispatch gates' view of it (ScopedView
// with the anonymous confinement), and its permissions limit the tools only
// when they lack a tier.
func (p *MCPProxyServer) sessionRiskCallerFor(ctx context.Context, res ProfileResolution, policy *profile.CompiledPolicy) sessionRiskCaller {
	var c sessionRiskCaller
	if policy != nil {
		c.policy = policy
		if compiled := p.compiledPolicyFor(ctx); compiled != nil && policy.Name != "" {
			if cp := compiled.Profiles[policy.Name]; cp != nil && cp.Listing != nil {
				c.policy = cp.Listing
			}
		}
	}
	requestAuth := auth.AuthContextFromContext(ctx)
	confinedAnonymous := (requestAuth == nil || requestAuth.Anonymous) && res.anonymousConfinementActive()
	authCtx := auth.ScopedView(requestAuth, confinedAnonymous)
	if auth.IsNonAdmin(authCtx) {
		for _, t := range allTiers {
			if !authCtx.HasPermission(tierPermission(t)) {
				c.permits = authCtx.HasPermission
				break
			}
		}
	}
	return c
}

// ceiling is the highest tier the caller may use, TierUnannotated when
// nothing caps it: the lower of the profile's max_tier and the highest
// tier the credential permits.
func (c sessionRiskCaller) ceiling() profile.Tier {
	ceiling := profile.TierUnannotated
	if c.policy != nil {
		ceiling = c.policy.Cap
	}
	if c.permits != nil {
		top := profile.TierUnannotated
		for _, t := range allTiers {
			if c.permits(tierPermission(t)) {
				top = t
			}
		}
		if top != profile.TierUnannotated && top != profile.TierDestructive && (ceiling == profile.TierUnannotated || top < ceiling) {
			ceiling = top
		}
	}
	return ceiling
}

// analyzeSessionRiskForCaller is analyzeSessionRiskScoped over the tools the
// caller can invoke (issue #2283). A tool counts only when the caller's
// profile admits it (CompiledPolicy.Decide, the decision discovery and the
// dispatch floor use) and its credential holds the permission the dispatch
// requires for it (tierForAnnotations). An admitted tool whose tier is known
// — from its annotations or the profile's handling of an unannotated tool —
// and lies within the caller's ceiling contributes no flag above that tier.
// A tool whose tier is unknown keeps the MCP defaults (every flag), and one
// an allow rule admits above the cap counts in full: neither is ever made
// safe. With the zero sessionRiskCaller the result is exactly
// analyzeSessionRiskScoped's.
func analyzeSessionRiskForCaller(snapshot *stateview.ServerStatusSnapshot, discoverable func(serverName string) bool, caller sessionRiskCaller) SessionRisk {
	var hasOpenWorld, hasDestructive, hasWrite bool
	ceiling := caller.ceiling()

	for _, server := range snapshot.Servers {
		if !server.Connected || !discoverable(server.Name) {
			continue
		}

		for _, tool := range server.Tools {
			// The snapshot is the identity source the dispatch gates read
			// annotations from (resolveExactToolIdentityIn), so found=true.
			intrinsic := profile.IntrinsicTier(tool.Annotations, true)
			tier := intrinsic
			if caller.policy != nil {
				admitted, _, profileTier := caller.policy.Decide(server.Name, tool.Name, intrinsic)
				if !admitted {
					continue
				}
				tier = profileTier
			}
			if caller.permits != nil && !caller.permits(tierForAnnotations(tool.Annotations, true)) {
				continue
			}
			var openWorld, destructive, write bool
			classifyToolRisk(tool.Annotations, &openWorld, &destructive, &write)
			if ceiling != profile.TierUnannotated && tier != profile.TierUnannotated && tier <= ceiling {
				if tier < profile.TierDestructive {
					destructive = false
				}
				if tier < profile.TierWrite {
					write = false
				}
			}
			hasOpenWorld = hasOpenWorld || openWorld
			hasDestructive = hasDestructive || destructive
			hasWrite = hasWrite || write
		}
	}

	// Count how many risk categories are present
	riskCount := 0
	if hasOpenWorld {
		riskCount++
	}
	if hasDestructive {
		riskCount++
	}
	if hasWrite {
		riskCount++
	}

	risk := SessionRisk{
		HasOpenWorld:   hasOpenWorld,
		HasDestructive: hasDestructive,
		HasWrite:       hasWrite,
	}

	switch {
	case riskCount >= 3:
		risk.Level = "high"
		risk.LethalTrifecta = true
		risk.Warning = "LETHAL TRIFECTA DETECTED: This session combines open-world access, " +
			"destructive capabilities, and write access across connected servers. " +
			"A prompt injection attack could chain these to cause significant damage. " +
			"Consider using annotation filters (read_only_only, exclude_destructive, exclude_open_world) " +
			"to restrict tool discovery."
	case riskCount == 2:
		risk.Level = "medium"
	default:
		risk.Level = "low"
	}

	return risk
}

// buildSessionRiskResponse converts a SessionRisk into the map shape returned
// in the `session_risk` field of `retrieve_tools` responses. The structured
// fields are always populated; the prose `warning` is included only when
// includeWarning is true. See issue #406 — most tools lack annotations and
// trigger the trifecta by default, so the prose warning is opt-in.
func buildSessionRiskResponse(risk SessionRisk, includeWarning bool) map[string]interface{} {
	out := map[string]interface{}{
		"level":                 risk.Level,
		"has_open_world_tools":  risk.HasOpenWorld,
		"has_destructive_tools": risk.HasDestructive,
		"has_write_tools":       risk.HasWrite,
		"lethal_trifecta":       risk.LethalTrifecta,
	}
	if includeWarning && risk.Warning != "" {
		out["warning"] = risk.Warning
	}
	return out
}

// classifyToolRisk updates the risk flags based on a single tool's annotations.
// Nil hints are treated as their MCP spec defaults (most permissive).
func classifyToolRisk(annotations *config.ToolAnnotations, hasOpenWorld, hasDestructive, hasWrite *bool) {
	if annotations == nil {
		// No annotations at all — apply MCP spec defaults (all permissive)
		*hasOpenWorld = true
		*hasDestructive = true
		*hasWrite = true
		return
	}

	// openWorldHint: nil or true → open world
	if annotations.OpenWorldHint == nil || *annotations.OpenWorldHint {
		*hasOpenWorld = true
	}

	// readOnlyHint=true: neither destructive nor write capable. The MCP
	// schema makes destructiveHint meaningful only when readOnlyHint is
	// false, so its (default-true) value is ignored here (#2231), as in
	// contracts.AnnotationTier and the exclude_destructive filter.
	if annotations.ReadOnlyHint != nil && *annotations.ReadOnlyHint {
		return
	}

	// destructiveHint: nil or true → destructive
	if annotations.DestructiveHint == nil || *annotations.DestructiveHint {
		*hasDestructive = true
	}

	// readOnlyHint: nil or false → not read-only (write capable)
	*hasWrite = true
}

// annotatedSearchResult pairs a search result with its resolved annotations
// for use in annotation-based filtering (Spec 035 F4).
type annotatedSearchResult struct {
	serverName  string
	toolName    string
	annotations *config.ToolAnnotations
	resultIndex int // Index into the original search results slice
}

// filterByAnnotations filters annotated search results based on annotation criteria.
// Returns only the results that pass all active filters.
//
// Filter semantics (per MCP spec, nil hints default to most permissive):
//   - readOnlyOnly: keep only tools with readOnlyHint=true (explicit)
//   - excludeDestructive: exclude tools with destructiveHint=true or nil
//   - excludeOpenWorld: exclude tools with openWorldHint=true or nil
func filterByAnnotations(tools []annotatedSearchResult, readOnlyOnly, excludeDestructive, excludeOpenWorld bool) []annotatedSearchResult {
	// Fast path: no filters active
	if !readOnlyOnly && !excludeDestructive && !excludeOpenWorld {
		return tools
	}

	var filtered []annotatedSearchResult
	for _, tool := range tools {
		if shouldExclude(tool.annotations, readOnlyOnly, excludeDestructive, excludeOpenWorld) {
			continue
		}
		filtered = append(filtered, tool)
	}
	return filtered
}

// reasonCounts splits one filter's omissions by remediation class (Spec 094
// FR-004): missing annotations mean "fix the upstream server", an explicitly
// unsafe hint means "the filter is doing its job". Neither field is omitempty
// — a zero is information, not noise.
type reasonCounts struct {
	MissingAnnotation int `json:"missing_annotation"`
	Explicit          int `json:"explicit"`
}

// filterDiagnostics is the normative FR-003 block. The handler attaches it to
// a retrieve_tools response only when at least one annotation filter was
// active AND omitted at least one tool, so the happy path stays byte-identical
// to the pre-feature response.
//
// Counts and one suggestion string, never identities (FR-005): the block is
// therefore leak-proof even for a quarantined tool lingering in a stale index,
// and has a bounded serialized size.
type filterDiagnostics struct {
	MatchedBeforeFilters int                     `json:"matched_before_filters"`
	OmittedTotal         int                     `json:"omitted_total"`
	OmittedByFilter      map[string]reasonCounts `json:"omitted_by_filter"`
	Suggestion           string                  `json:"suggestion"`
}

// Suggestion templates (FR-006). Compile-time constants over the JSON-safe
// ASCII subset [a-zA-Z0-9 .,:;()'_-] — no quotes, backslashes or
// HTML-significant characters — so JSON encoding never expands them and the
// SC-003 size bound is exact arithmetic rather than an estimate.
const (
	suggestMissingPrefix  = "Tools matched but lack upstream annotations required by "
	suggestMissingSuffix  = "; publish annotations or retry without these filters."
	suggestExplicitPrefix = "Omitted tools are explicitly marked unsafe for "
	suggestExplicitSuffix = "; retry without these filters to inspect them."
)

// filterSuggestion renders the single actionable line. anyMissing selects by
// cause precedence: one unannotated omission anywhere is worth reporting as a
// fixable upstream gap, because that is the remediation the operator can act
// on. responsible must already be sorted; each name appears exactly once.
func filterSuggestion(responsible []string, anyMissing bool) string {
	names := strings.Join(responsible, ", ")
	if anyMissing {
		return suggestMissingPrefix + names + suggestMissingSuffix
	}
	return suggestExplicitPrefix + names + suggestExplicitSuffix
}

// filterByAnnotationsWithDiagnostics filters exactly like filterByAnnotations
// and additionally reports what it withheld (Spec 094). Diagnostics are
// derived from the candidate window this call already produced — no extra
// index queries, no upstream calls (FR-008).
//
// diag is always non-nil; the handler decides whether to attach it.
func filterByAnnotationsWithDiagnostics(tools []annotatedSearchResult, readOnlyOnly, excludeDestructive, excludeOpenWorld bool) (kept []annotatedSearchResult, diag *filterDiagnostics) {
	diag = &filterDiagnostics{
		MatchedBeforeFilters: len(tools),
		OmittedByFilter:      map[string]reasonCounts{},
	}

	for _, tool := range tools {
		filterKey, explicit, excluded := excludeReason(tool.annotations, readOnlyOnly, excludeDestructive, excludeOpenWorld)
		if !excluded {
			kept = append(kept, tool)
			continue
		}
		// An entry appears only once a filter has actually omitted something,
		// which is what keeps active-but-idle filters out of the map (FR-003).
		counts := diag.OmittedByFilter[filterKey]
		if explicit {
			counts.Explicit++
		} else {
			counts.MissingAnnotation++
		}
		diag.OmittedByFilter[filterKey] = counts
		diag.OmittedTotal++
	}

	responsible := make([]string, 0, len(diag.OmittedByFilter))
	anyMissing := false
	for key, counts := range diag.OmittedByFilter {
		responsible = append(responsible, key)
		if counts.MissingAnnotation > 0 {
			anyMissing = true
		}
	}
	sort.Strings(responsible)
	if len(responsible) > 0 {
		diag.Suggestion = filterSuggestion(responsible, anyMissing)
	}

	return kept, diag
}

// shouldExclude returns true if a tool should be excluded based on its annotations and active filters.
func shouldExclude(annotations *config.ToolAnnotations, readOnlyOnly, excludeDestructive, excludeOpenWorld bool) bool {
	return toolannotations.ShouldExclude(annotations, readOnlyOnly, excludeDestructive, excludeOpenWorld)
}

// The filter parameter names — used as the diagnostics map keys (Spec 094
// FR-003) and interpolated literally into the suggestion string (FR-006) — now
// live in internal/toolannotations (FilterKeyReadOnlyOnly and friends) and
// arrive here as the filterKey returned by excludeReason, so the server-side
// wording cannot diverge from the classifier's attribution keys. These aliases
// keep the server-local spelling for call sites that name a filter directly
// (the Spec-094 engagement counters in preflight_telemetry.go); they are
// definitionally the classifier's keys, so the two cannot drift.
const (
	filterKeyReadOnlyOnly     = toolannotations.FilterKeyReadOnlyOnly
	filterKeyExcludeDestruct  = toolannotations.FilterKeyExcludeDestruct
	filterKeyExcludeOpenWorld = toolannotations.FilterKeyExcludeOpenWorld
)

// excludeReason delegates to the shared classifier in internal/toolannotations
// (Spec 098 T005). The semantics — first-failing filter owns the omission,
// evaluated read-only → destructive → open-world, `explicit` distinguishing an
// unsafe hint from a missing one — are frozen by Spec 094 FR-004 and now live in
// one place so the preflight evaluator and retrieve_tools cannot drift apart.
func excludeReason(annotations *config.ToolAnnotations, readOnlyOnly, excludeDestructive, excludeOpenWorld bool) (filterKey string, explicit, excluded bool) {
	return toolannotations.ExcludeReason(annotations, readOnlyOnly, excludeDestructive, excludeOpenWorld)
}
