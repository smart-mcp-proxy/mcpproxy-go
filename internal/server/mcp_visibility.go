package server

import (
	"context"
	"strings"

	"go.uber.org/zap"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/profile"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/storage"
)

// Visibility reasons returned by the resolvers below (Spec 085 FR-011).
// Callers use them to pick a response shape: scope failures are SILENT
// (an agent never learns a tool exists on a server it cannot access), the
// rest surface as locked/not-found with remediation.
const (
	visReasonNotIndexed          = "not_indexed"
	visReasonServerNotInScope    = "server_not_in_scope"
	visReasonServerQuarantined   = "server_quarantined"
	visReasonToolPendingApproval = "tool_pending_approval"
	visReasonToolChangedApproval = "tool_changed_approval"
	visReasonToolNotCallable     = "tool_not_callable"
	// visReasonToolNoApprovalRecord is the Spec 105 FR-009 implicit-pending
	// case: the tool is in the server's discovery snapshot and the quarantine
	// gate is active, but NO approval record exists yet (implicitPendingApproval).
	// It is withheld exactly like a stored pending record, but its remediation
	// differs — nothing is listed in the review UI to approve, the server's
	// next discovery pass files the record — so describe_tool answers with
	// the same no-record body dispatch does (toolPendingApprovalResult).
	visReasonToolNoApprovalRecord = "tool_no_approval_record"
	// visReasonToolUnresolved is the Spec 105 FR-009 (research D4) identity
	// case: the server is known, connected and the authority on its own tool
	// set, and the raw name has no registration identity on it — discovery
	// has not completed for the live connection, or its completed result
	// does not list the name (a stale index document, a kept migration-alias
	// record). Dispatch refuses such a name for every caller, so describe_tool
	// withholds its definition with the plain not-found shape (astra r2 C2).
	visReasonToolUnresolved = "tool_unresolved"
	// visReasonToolPolicyExcluded is the Spec 108 FR-011 defense-in-depth
	// reason: indexedToolVisible's own CompiledPolicy.Decide re-check found
	// the tool excluded, even though SearchToolsAdmitted already filtered it
	// out before the cut. Treated exactly like visReasonServerNotInScope by
	// the retrieve_tools loop (invisible, never "locked", never counted) —
	// FR-013 forbids naming or describing a profile-hidden tool, and a
	// "locked" entry would do both.
	visReasonToolPolicyExcluded = "tool_policy_excluded"
)

// The two resolvers share one set of step helpers (serverInScope,
// describeGateReason, isToolCallable) so they can never drift apart, but they
// are deliberately NOT the same predicate:
//
//   - indexedToolVisible — SEARCH visibility. Reproduces the merge-base
//     retrieve_tools filter semantics exactly (FR-006/FR-007 byte-identity):
//     scope → isToolCallable, nothing else. See the merge-base filter loop
//     (main: internal/server/mcp.go ~:1345-1363) and isToolCallable
//     (main: ~:5306-5357), which never consult ServerConfig.Quarantined or a
//     pending/changed approval Status at this point.
//   - toolVisibleToSession — describe_tool visibility. STRICTLY NARROWER:
//     the contract (contracts/describe_tool.md §Visibility pipeline) adds the
//     index-presence, server-quarantine and pending/changed-approval gates on
//     top of the search gates. Because it only ever ADDS gates, describe_tool
//     can never return a definition the same session's retrieve_tools would
//     not (FR-011, Constitution IV) — the invariant is an upper bound, and
//     holds by construction.

// toolVisibleToSession is describe_tool's id resolver (Spec 085 FR-011,
// research.md R10). Check order per the contract:
//
//	index presence → profile+agent scope → server quarantine →
//	tool approval (pending/changed, Spec 032) → isToolCallable
//
// The empty reason means visible.
//
// The pair arrives ALREADY SPLIT into server and RAW tool name (describe's
// splitServerTool, suggestCanonicalToolID's index read) and is consulted
// exactly from here — never normalized a second time (Spec 105 FR-009): a
// raw name that begins with the server's own prefix ("a:erase" on "a",
// canonical id "a:a:erase") would otherwise be gated on the sibling "erase"
// while the index lookup above already resolved its own document, so a
// pending "a:erase" rendered its definition on the approved sibling's gate
// and an approved one was withheld on the pending sibling's.
func (p *MCPProxyServer) toolVisibleToSession(ctx context.Context, serverName, toolName string) (visible bool, reason string) {
	authCtx := auth.AuthContextFromContext(ctx)
	view := p.indexedProfileView(ctx)
	profileScope := view.scope

	// Spec 105 FR-010 G2: for a SCOPED caller (agent token), scope is
	// checked BEFORE index presence. An id whose server is outside the
	// caller's effective scope must answer the same reason whether or not a
	// hidden document happens to exist under that exact (server, tool) pair
	// — checking index presence first let the mere existence of a hidden
	// collision (e.g. a case-different "b:read" on a server outside scope,
	// alongside an authorized "B:read") swap the answer from not_indexed (no
	// suggestion attempted below) to server_not_in_scope, silently
	// suppressing the did-you-mean a token would otherwise get when the
	// hidden document didn't exist at all. The scope predicate itself only
	// reads the caller's own auth/profile state, never the index, so
	// reordering costs nothing for a genuinely visible id.
	//
	// Gated to auth.IsScopedCaller (codex round-1 review, MUST-FIX): a
	// profile-scoped ADMINISTRATOR is not a scoped caller, and reordering
	// unconditionally changed WHICH reason it gets back even outside any
	// hidden-collision scenario (e.g. a genuinely nonexistent server: index-
	// first gave not_indexed pre-fix, scope-first gives server_not_in_scope
	// post-fix) — which then fed the suggestion gate below and silently
	// dropped a case-correction suggestion a profile-scoped admin used to
	// get. FR-010 requires admin resolution unchanged; only the agent-facing
	// order actually needed to move.
	if auth.IsScopedCaller(ctx) {
		if !p.serverInScope(authCtx, profileScope, serverName) {
			return false, visReasonServerNotInScope
		}
		if !p.toolIndexed(serverName, toolName) {
			return false, visReasonNotIndexed
		}
	} else {
		if !p.toolIndexed(serverName, toolName) {
			return false, visReasonNotIndexed
		}
		if !p.serverInScope(authCtx, profileScope, serverName) {
			return false, visReasonServerNotInScope
		}
	}
	// Spec 108 FR-011/T023 (zcode review round 1): describe_tool's contract
	// makes NO shape change for an excluded tool — the caller must see the
	// SAME uniform not-found response a nonexistent id gets
	// (contracts/mcp-tools.md "describe_tool"), for EVERY excluded tool,
	// including one that also happens to be quarantined, pending/changed, or
	// operator-disabled. Ordered right after the scope gate (before the
	// identity/lock gates below) precisely so it wins over their more
	// specific reasons: those gates exist to narrow what an otherwise-
	// admitted tool reveals, and a policy exclusion must never be
	// downgraded to a shape that confirms the tool's existence (a lock
	// reason does exactly that). Safe to run even when profileName is
	// legacy or "" (policy is then nil, or Decide only ever agrees with the
	// scope check already passed above).
	if p.toolPolicyExcluded(view, serverName, toolName) {
		return false, visReasonToolPolicyExcluded
	}
	// Spec 105 FR-009 (research D4), astra r2 C2: an index document is not a
	// registration identity. A name the KNOWN, CONNECTED server's completed
	// discovery does not list — a stale document whose Bleve delete failed,
	// a kept migration-alias record — or a server whose discovery has not
	// completed for the live connection is refused by every dispatch path,
	// so describe_tool must not render its definition (Spec 098 FR-002: a
	// dispatch refusal never reads as available). Ordered AFTER the scope
	// gate so scope stays silent, and BEFORE the lock gates so a stale
	// pending record cannot report a lock for a tool that no longer exists.
	// Search (indexedToolVisible) deliberately does NOT take this gate: the
	// retrieve_tools listing stays index-based (Spec 085), and a stale hit
	// there self-heals through the dispatch body. Adding a gate here keeps
	// the FR-011 upper bound (describe ⊆ search) by construction.
	if p.resolveExactToolIdentity(serverName, toolName).Unresolved() {
		return false, visReasonToolUnresolved
	}
	// describe_tool-only strict gates (contract steps 3–4) — ordered BEFORE
	// callability so a quarantined/pending id reports its real lock, not a
	// generic "disabled".
	if gateReason := p.describeGateReason(serverName, toolName); gateReason != "" {
		return false, gateReason
	}
	if !p.isExactToolCallable(serverName, toolName) {
		return false, visReasonToolNotCallable
	}
	return true, ""
}

// indexedProfileView resolves the profile toolVisibleToSession decides with.
func (p *MCPProxyServer) indexedProfileView(ctx context.Context) directProfileView {
	name, scope, idx := p.resolveActiveProfileWithIndex(ctx)
	if res := p.ResolveProfileV3(ctx, idx); res.Scope != nil {
		name, scope = res.Name, res.Scope
	}
	return directProfileView{name: name, scope: scope, index: idx}
}

// toolPolicyExcluded reports whether the tool policy of the profile in view
// excludes the tool (Spec 108 FR-011). It reads the state snapshot, never the
// search index.
func (p *MCPProxyServer) toolPolicyExcluded(view directProfileView, serverName, toolName string) bool {
	if view.name == "" || view.index == nil {
		return false
	}
	policy := view.index.PolicyFor(view.name)
	if policy == nil {
		return false
	}
	annotations, found := p.EffectiveAnnotations(serverName, toolName)
	admitted, _, _ := policy.Decide(serverName, toolName, profile.IntrinsicTier(annotations, found))
	return !admitted
}

// unknownToolMayBeExcluded reports whether the state snapshot has no such tool
// and the profile's policy would exclude one by that name for some annotations.
// Answering such a name like a hidden tool keeps a caller from telling the two
// apart.
func (p *MCPProxyServer) unknownToolMayBeExcluded(view directProfileView, serverName, toolName string) bool {
	if view.name == "" || view.index == nil {
		return false
	}
	policy := view.index.PolicyFor(view.name)
	if policy == nil {
		return false
	}
	if _, found := p.EffectiveAnnotations(serverName, toolName); found {
		return false
	}
	for _, tier := range []profile.Tier{profile.TierUnannotated, profile.TierRead, profile.TierWrite, profile.TierDestructive} {
		if admitted, _, _ := policy.Decide(serverName, toolName, tier); !admitted {
			return true
		}
	}
	return false
}

// indexedToolVisible is the SEARCH visibility step for tools that are index
// hits by construction (the retrieve_tools result loop), for callers that
// have already resolved the per-request scope once. It is behavior-preserving
// with the merge-base inline filter (main: internal/server/mcp.go
// ~:1345-1363): profile+agent scope, then isToolCallable — server quarantine
// and pending/changed approvals are deliberately NOT gated here, because the
// merge-base FULL-mode result set did not gate them (FR-006). The quarantine
// second pass (collectQuarantinedToolMatches + `seen` dedupe) keeps handling
// quarantined servers exactly where it always did.
//
// The pair arrives ALREADY SPLIT (the retrieve loop derives the raw name from
// the index hit once, config.RawToolName) and is consulted exactly — see
// toolVisibleToSession for why a second normalization is wrong.
//
// policy is the Spec 108 compiled policy for the caller's effective profile
// (nil when none is in effect, or the profile is legacy — Decide would only
// ever agree with serverInScope's own verdict for a legacy profile, so
// callers may pass nil for it unconditionally without changing behaviour).
// It is consulted here purely as POST-CUT defense in depth (T022):
// SearchToolsAdmitted already applies the identical decision before the
// ranked cut, so this branch should not fire in the steady state; it exists
// for the narrow window between a config/annotation change and the next
// search, and for any future caller of this shared step that does not itself
// go through SearchToolsAdmitted.
func (p *MCPProxyServer) indexedToolVisible(authCtx *auth.AuthContext, profileScope *profile.ProfileScope, policy *profile.CompiledPolicy, serverName, toolName string) (visible bool, reason string) {
	// Profile scope (Spec 057) + agent-token server scope (Spec 028) —
	// applied BEFORE any classification so an agent never learns a tool
	// exists on a server it cannot access.
	if !p.serverInScope(authCtx, profileScope, serverName) {
		return false, visReasonServerNotInScope
	}

	// Callability: disabled/blocked tools are non-existent for discovery.
	if !p.isExactToolCallable(serverName, toolName) {
		return false, visReasonToolNotCallable
	}

	if policy != nil {
		annotations, found := p.EffectiveAnnotations(serverName, toolName)
		intrinsic := profile.IntrinsicTier(annotations, found)
		if admitted, _, _ := policy.Decide(serverName, toolName, intrinsic); !admitted {
			return false, visReasonToolPolicyExcluded
		}
	}

	return true, ""
}

// describeGateReason evaluates the describe_tool-only gates (contract steps
// 3–4) that search does NOT apply:
//
//	(3) server-level quarantine: a quarantined server's tool definitions
//	    (descriptions/schemas) are withheld — potential TPA payloads.
//	(4) tool-level approval (Spec 032): pending/changed tools are locked
//	    pending review. Same gating as the call path (mcp.go
//	    handleCallToolVariant): only when quarantine is enabled and the
//	    server doesn't skip it.
//
// Returns "" when neither gate fires.
//
// Spec 098 FR-002: both gates now read from the shared toolGate primitive, so
// describe_tool, dispatch and the preflight evaluator consult exactly one
// evaluation of the quarantine/approval state. The gate order (server
// quarantine, then the tool-level lock) is unchanged.
//
// The pair arrives already normalized by toolVisibleToSession, so the gate is
// read exactly rather than normalized a second time.
func (p *MCPProxyServer) describeGateReason(serverName, toolName string) string {
	gate := p.evaluateExactToolGate(serverName, toolName)
	if gate.serverQuarantined() {
		return visReasonServerQuarantined
	}
	switch gate.lockStatus {
	case storage.ToolApprovalStatusPending:
		if isImplicitPendingApproval(gate.approval) {
			return visReasonToolNoApprovalRecord
		}
		return visReasonToolPendingApproval
	case storage.ToolApprovalStatusChanged:
		return visReasonToolChangedApproval
	}
	return ""
}

// approvalLocked is describeGateReason's tool-level step (4) on its own, for a
// read path that has already answered the server-level quarantine gate: the
// tool's stored description and schema are held back while its approval is
// pending or changed. A failed read of the server or approval record counts as
// locked — the definition is not returned on a verdict that could not be read.
func (p *MCPProxyServer) approvalLocked(serverName, toolName string) bool {
	gate := p.evaluateExactToolGate(serverName, toolName)
	return gate.lockStatus != "" || gate.storageErr != nil
}

// exactCandidateWithheld reports whether query is a whole canonical
// "server:tool" id — the shape the index resolves to one document
// (index.exactQualifiedTool) — whose server the caller may see and whose tool
// `withheld` says the retrieve_tools loops will not return. The split is the
// one handleCallToolVariant applies: the first colon ends the server name, the
// rest is the raw tool name. A caller out of scope gets false: the scoped
// searches already reject that candidate before the cut, and nothing about it
// may be learned here.
func exactCandidateWithheld(query string, inScope func(serverName string) bool, withheld func(serverName, toolName string) bool) bool {
	if strings.ContainsAny(query, " \t\r\n") {
		return false
	}
	serverName, toolName, ok := strings.Cut(query, ":")
	if !ok || serverName == "" || toolName == "" || !inScope(serverName) {
		return false
	}
	return withheld(serverName, toolName)
}

// normalizeServerTool strips the indexed "server:tool" prefix from toolName
// (result.Tool.Name keeps the prefix when ServerName is set) — exactly like
// isToolCallable, so approval/config lookups key consistently.
//
// Spec 105 FR-009: only the SERVER's own prefix is an indexing artifact. When
// serverName is already known and the first ":"-segment is something else,
// the colon belongs to the raw tool name ("ns:erase" on server "a") and is
// kept, so every gate keyed on this pair — tier classification, approval,
// config denial, callability — evaluates the exact identity that is
// dispatched instead of the suffix tool's.
func normalizeServerTool(serverName, toolName string) (string, string) {
	if prefix, rest, ok := strings.Cut(toolName, ":"); ok {
		switch {
		case serverName == "":
			serverName, toolName = prefix, rest
		case prefix == serverName:
			toolName = rest
		}
	}
	return serverName, toolName
}

// serverInScope is the scope step shared by both resolvers — the former
// serverDiscoverable closure (agent-token scope, Spec 049 FR-007, + profile
// scope, Spec 057). Also used directly by the quarantined-tool discovery
// pass, so the three can never drift.
func (p *MCPProxyServer) serverInScope(authCtx *auth.AuthContext, profileScope *profile.ProfileScope, serverName string) bool {
	if authCtx != nil && !authCtx.IsAdmin() && !authCtx.CanAccessServer(serverName) {
		return false
	}
	return profileScope.Allows(serverName)
}

// scopedIndexedToolCount returns the number of indexed tools belonging to
// servers discoverable admits (Spec 105 FR-005 G4): a scoped caller's
// `debug.total_indexed_tools` must count its own authorized population, not
// the whole fleet's document count, regardless of whether the search that
// produced the response ran against the shared index or an already-scoped
// per-profile one — this always re-derives the count from the shared index's
// server_name facet, so the two paths can never disagree about the count for
// the identical effective scope.
func (p *MCPProxyServer) scopedIndexedToolCount(discoverable func(serverName string) bool) int {
	count, err := p.index.ScopedDocumentCount(discoverable)
	if err != nil {
		p.logger.Warn("Failed to get scoped document count", zap.Error(err))
		return 0
	}
	if count > 0x7FFFFFFF { // Check for potential overflow
		return 0x7FFFFFFF
	}
	return int(count)
}

// usageStatEligible reports whether a recorded tool-usage stat for
// (serverName, toolName) belongs to the CURRENT authorized population and is
// fully approved (Spec 105 FR-005 G2): a scoped caller's usage_summary must
// exclude a stale record for a tool that was removed, hidden by scope, or is
// still pending/changed review. Population membership alone would admit a
// pending tool (it is indexed); approval alone never checks that the tool
// still exists (mcp_direct_callability.go) — both are required. Deliberately
// stricter than indexedToolVisible (the SEARCH gate, which stays permissive
// for pending/changed tools per FR-006 byte-identity): usage ranking is not
// search, and a still-under-review tool should not be recommended by name.
//
// policy is the Spec 108 compiled policy for the caller's effective profile
// (nil when none is in effect, or the profile is legacy), consulted exactly
// like indexedToolVisible/toolVisibleToSession's own policy gate (FR-011): a
// usage record's tool is fleet-wide (IncrementToolUsage keys only on tool
// name, so ANY earlier caller's calls create it, not necessarily this one's),
// so without this gate a caller whose profile policy excludes the tool could
// still see it NAMED in usage_summary.top_tools — a stronger disclosure than
// tools[] (which already omits it) or hidden_by_profile (which already
// counts it as hidden) ever intends.
func (p *MCPProxyServer) usageStatEligible(authCtx *auth.AuthContext, profileScope *profile.ProfileScope, policy *profile.CompiledPolicy, serverName, toolName string) bool {
	if !p.serverInScope(authCtx, profileScope, serverName) {
		return false
	}
	if p.lookupIndexedTool(serverName, toolName) == nil {
		return false
	}
	if !p.isExactToolCallable(serverName, toolName) {
		return false
	}
	if p.describeGateReason(serverName, toolName) != "" {
		return false
	}
	if policy != nil {
		annotations, found := p.EffectiveAnnotations(serverName, toolName)
		intrinsic := profile.IntrinsicTier(annotations, found)
		if admitted, _, _ := policy.Decide(serverName, toolName, intrinsic); !admitted {
			return false
		}
	}
	return true
}

// toolIndexed reports whether the tool is present in the shared search index
// (describe_tool visibility step 1 — ids resolve against the same corpus
// search ranks over).
func (p *MCPProxyServer) toolIndexed(serverName, toolName string) bool {
	return p.lookupIndexedTool(serverName, toolName) != nil
}

// lookupIndexedTool resolves a (server, RAW tool) pair to its indexed metadata
// — the same corpus retrieve_tools ranks over, so describe_tool definitions
// and search entries render from identical inputs. nil when absent. The
// indexed Name is the canonical "<server>:<raw>" id and is matched exactly
// (Spec 105 FR-009): a bare-name alternate could only match when a raw name
// equals a sibling's canonical id (raw "a:erase" on server "a" → the "erase"
// doc), rendering one tool's schema under another's id.
func (p *MCPProxyServer) lookupIndexedTool(serverName, toolName string) *config.ToolMetadata {
	tools, err := p.index.GetToolsByServer(serverName)
	if err != nil {
		return nil
	}
	full := serverName + ":" + toolName
	for _, tool := range tools {
		if tool.Name == full {
			return tool
		}
	}
	return nil
}

// splitServerTool splits a "<server>:<tool>" id. Whitespace is never
// significant in a canonical id, so both segments are trimmed. ok=false when
// the id has no server prefix or either segment is blank.
func splitServerTool(id string) (serverName, toolName string, ok bool) {
	parts := strings.SplitN(strings.TrimSpace(id), ":", 2)
	if len(parts) != 2 {
		return "", "", false
	}
	serverName, toolName = strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	if serverName == "" || toolName == "" {
		return "", "", false
	}
	return serverName, toolName, true
}

// suggestCanonicalToolID resolves an id that differs from an indexed one only
// by letter case to its canonical form.
//
// Spec 102 T056: this stays the INDEX-backed resolver, byte-identical, for the
// retrieve surfaces. The direct surface has its own — suggestDirectToolID in
// mcp_describe_direct.go — because it must draw from the catalog and gate on the
// direct listing's rules (the operation-permission tier and withheld display-
// name collisions, neither of which exists here). The seam is therefore the
// call site in resolveDescribeDefinition rather than a branch inside this
// function: threading a surface flag through here would put direct-only rules
// inside the predicate three retrieve-path callers share. Case is NOT folded on any resolution
// path: server and tool names are exact keys in the approval, quarantine,
// profile and agent-scope stores, so accepting a miscased id would route a
// call around gates keyed on the exact name. The correction is therefore only
// ever suggested — and only when the corrected pair is visible to this
// session, so a suggestion can never confirm that an out-of-scope or
// quarantined tool exists.
func (p *MCPProxyServer) suggestCanonicalToolID(ctx context.Context, serverName, toolName string) (string, bool) {
	servers, err := p.index.GetAllIndexedServerNames()
	if err != nil {
		return "", false
	}
	for _, server := range servers {
		if !strings.EqualFold(server, serverName) {
			continue
		}
		tools, terr := p.index.GetToolsByServer(server)
		if terr != nil {
			continue
		}
		for _, tool := range tools {
			bare := config.RawToolName(tool)
			if !strings.EqualFold(bare, toolName) || (server == serverName && bare == toolName) {
				continue
			}
			if visible, _ := p.toolVisibleToSession(ctx, server, bare); visible {
				return server + ":" + bare, true
			}
		}
	}
	return "", false
}

// EffectiveAnnotations returns the (server, tool) pair's effective
// annotations for Spec 108 profile-policy enforcement (T013): the ONE
// annotation source for CompiledPolicy.Decide (via profile.IntrinsicTier),
// SearchToolsAdmitted's predicate, "view as" and the access explainer — the
// index itself stores no annotation field and gains none (FR-011, no
// index-schema change, no reindex). It is a thin wrapper over
// resolveExactToolIdentity, the SAME identity seam every dispatch path
// already uses (Spec 105 FR-009), so discovery and execution classify a
// tool from one source and can never disagree; it is also the documented
// hook for per-server annotation_overrides once open PR #1323 lands (that
// PR only needs to change what resolveExactToolIdentity resolves, never this
// call site or any of its callers).
//
// found=false (the current snapshot does not list this exact server:tool
// name at all) tells the caller to fail closed: profile.IntrinsicTier(nil,
// false) is TierDestructive regardless of the returned annotations, which
// are nil in that case. found=true does not by itself certify that the
// annotations are current for the LIVE connection generation (a
// disconnected server can retain a previous connection's stamp) — dispatch
// enforces currency separately via the epoch-pinned certified() check
// (mcp.go); this seam only answers "what does the snapshot say", the same
// answer every other dispatch-adjacent reader of toolIdentity gets.
//
// This delegates to lookupExactToolAnnotations (mcp.go) rather than
// re-resolving: same identity, same seam, one implementation.
func (p *MCPProxyServer) EffectiveAnnotations(serverName, toolName string) (annotations *config.ToolAnnotations, found bool) {
	return p.lookupExactToolAnnotations(serverName, toolName)
}
