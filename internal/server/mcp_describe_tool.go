package server

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/config"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/contracts"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/preflight"
)

// maxDescribeToolIDs caps a describe_tool batch (Spec 085 FR-010). Matches the
// search default k and keeps describe_tool from becoming a bulk-dump loophole.
const maxDescribeToolIDs = 5

// describeToolTokenBudget is the ceiling on the marshalled describe_tool
// definition under tiktoken cl100k_base (Spec 099 FR-015). It replaces the
// spec-085 budget of 150: check mode costs ~+108 tokens once per session on two
// surfaces — about one upstream tool schema — and the ceiling is deliberately
// tight (the definition measures 243) so the next prose addition has to argue
// for itself. If it is ever hit, the answer is shorter prose or a trimmed
// parameter set, not a raised ceiling.
const describeToolTokenBudget = 250

// describeErr* are the per-id error codes of the describe_tool contract
// (specs/085-compact-router/contracts/describe_tool.md).
//
// Spec 099 FR-011 retires `invisible`: an out-of-scope id now reports
// not_found, byte-indistinguishable from an id that does not exist. A distinct
// code confirmed that a tool the session may not see exists — the leak the
// contract's shared not-found remediation was already written to prevent, and
// the one the spec-098 evaluator prevents on every other surface. The
// vocabulary is now not_found | quarantined | pending_approval | changed |
// disabled.
const (
	describeErrNotFound        = "not_found"
	describeErrQuarantined     = "quarantined"
	describeErrPendingApproval = "pending_approval"
	describeErrChanged         = "changed"
	describeErrDisabled        = "disabled"
	// describeErrServerUnavailable: the id's server is in the caller's reach
	// but not usable now (Spec 128 FR-009).
	describeErrServerUnavailable = "server_unavailable"
)

// describeNotFoundRemediation is the standard "gone between listing and
// describe" hint (spec edge case). Deliberately reused for out-of-scope ids so
// the remediation text never confirms that an invisible tool exists.
//
// Spec 102 FR-009 made it surface-neutral: describe_tool is now registered on
// the direct surface too, where retrieve_tools is not exposed at all, so the
// old text told a stuck agent to call a tool it cannot see.
const describeNotFoundRemediation = "Tool not found or no longer available; list tools again."

// describeDiscoveryPendingRemediation is the not-found remediation for a name
// on a server whose tool discovery has not completed for the live connection
// (Spec 105 FR-009, research D4): there is no tool list to refresh from yet,
// so the caller should retry shortly — the same remediation dispatch answers
// (unresolvedToolIdentityMessage).
const describeDiscoveryPendingRemediation = "Tool not found: tool discovery has not completed for this server yet; retry shortly, once its tools have been discovered."

// describeNoApprovalRecordRemediation is the describe_tool answer for a tool
// the server's discovery snapshot contains that has NO approval record yet
// while the quarantine gate is active (Spec 105 FR-009 implicit pending). It
// carries the same instruction as the dispatch body
// (toolPendingApprovalResult, reason no_approval_record): there is nothing
// in the review UI to approve yet, the server's next discovery pass files the
// record, so the agent is pointed at re-discovery rather than at the approve
// flow.
func describeNoApprovalRecordRemediation(serverName string) string {
	return "In the server's tool list but no approval record exists for it yet, so it is withheld while tool-level quarantine is active for the server. " +
		preflight.NoApprovalRecordRemediation(serverName)
}

// describeMalformedIDRemediation is the answer to an id that does not parse.
// Promoted from an inline literal so the surface-neutral wording lives in one
// place.
//
// It names ONLY the canonical form on purpose, even though the shared tool_ids
// prose advertises both (FR-011). This string is emitted exclusively by the
// INDEXED surface — the direct surface answers every unresolvable id with the
// plain not-found remediation instead, since a distinct "malformed" code there
// would tell a caller which of its ids were well-formed. So the one surface
// that can produce it accepts colon ids only, and telling its caller otherwise
// would send them round a loop that cannot succeed.
const describeMalformedIDRemediation = "Tool ids must use '<server>:<tool>' format, exactly as listed."

// buildDescribeToolTool constructs the describe_tool definition (Spec 085
// FR-010/FR-011, Spec 099 FR-001/FR-002/FR-007). ONE builder feeds both
// surfaces that register the tool — the default /mcp server and the
// retrieve_tools routing mode — so the two schemas cannot drift.
//
// The definition is budgeted at ≤describeToolTokenBudget tokens under tiktoken
// cl100k_base (the profiler's pinned encoder) — keep the prose short. The
// budget rose from 150 to 250 with check mode (Spec 099 FR-015); the exact
// bytes are additionally pinned by the tools/list goldens, so a prose edit
// shows up as a reviewable diff rather than silent drift under the ceiling.
func buildDescribeToolTool() mcp.Tool {
	return mcp.NewTool("describe_tool",
		mcp.WithDescription("Return full JSON Schema + long description for listed tools. Use when a signature is marked lossy ('~') or you need the exact schema before calling. With check:true it returns one availability verdict per id, not schemas ('ready', or a reason code with retryable/action), to gate a plan before its first call."),
		mcp.WithTitleAnnotation("Describe Tool"),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(false),
		mcp.WithArray("tool_ids",
			mcp.Required(),
			mcp.Description("Tool ids as listed: '<server>:<tool>' or '<server>__<tool>'. Max 5, or 50 with check:true."),
			mcp.WithStringItems(),
		),
		mcp.WithBoolean("check",
			mcp.Description("Check availability only, no schemas (default false)."),
		),
		// The three annotation filters carry no per-property prose: their names
		// and semantics are the ones the discovery surfaces already teach, and
		// restating them here priced ~18 tokens on every session of every
		// surface that registers this tool (FR-007/FR-015). The surface that
		// taught them is no longer named either: describe_tool is registered on
		// the direct surface too (Spec 102 FR-009), where retrieve_tools does
		// not exist.
		mcp.WithObject("filters",
			mcp.Description("check:true only. Annotation filters."),
			mcp.Properties(map[string]any{
				"read_only_only":      map[string]any{"type": "boolean"},
				"exclude_destructive": map[string]any{"type": "boolean"},
				"exclude_open_world":  map[string]any{"type": "boolean"},
			}),
		),
	)
}

// resolveDescribeDefinition resolves one id to its definition inputs on the
// given surface, or returns the per-id error entry to report instead.
//
// The two surfaces answer from different authorities and with different id
// grammars; everything downstream — the shared builder, the score deletion, the
// additive output_schema — is common.
//
// The fourth return is the DIRECT surface's registered display name
// ("<server>__<tool>"), empty on the indexed surface. It is what the direct
// surface can actually be asked to call, so the assembly seam swaps it over the
// canonical "<server>:<tool>" the shared builder emits (#1083).
func (p *MCPProxyServer) resolveDescribeDefinition(
	ctx context.Context,
	surface describeSurface,
	id string,
) (*config.ToolMetadata, toolEntryOpts, string, map[string]interface{}) {
	if surface == describeSurfaceDirect {
		entry, ok := p.resolveDirectDescribeID(ctx, id)
		if !ok {
			// One answer for malformed, unknown, withheld and invisible: on this
			// surface a distinct code would confirm the tool exists.
			remediation := describeNotFoundRemediation
			if corrected, ok := p.suggestDirectToolID(ctx, id); ok {
				remediation = fmt.Sprintf("Tool not found. Tool ids are case-sensitive — did you mean '%s'?", corrected)
			}
			return nil, toolEntryOpts{}, "", describeToolIDError(id, describeErrNotFound, remediation)
		}
		// The catalog entry carries the UPSTREAM annotations. Letting the
		// builder fall back to its StateView lookup would silently downgrade a
		// listed-but-pending destructive tool to call_with "read", because the
		// StateView does not carry it (D10).
		return entry.toolMetadata(), toolEntryOpts{annotationsOverride: entry.Annotations, direct: true}, entry.DisplayName, nil
	}

	serverName, toolName, ok := splitServerTool(id)
	if !ok {
		return nil, toolEntryOpts{}, "", describeToolIDError(id, describeErrNotFound, describeMalformedIDRemediation)
	}

	visible, reason := p.toolVisibleToSession(ctx, serverName, toolName)
	if !visible {
		code, remediation := p.describeVisibilityError(reason, serverName, toolName)
		// Spec 105 FR-010 G2: the case-correction suggestion is attempted for
		// visReasonNotIndexed AND visReasonServerNotInScope alike, not only
		// the former. suggestCanonicalToolID itself only ever offers a
		// correction that is VISIBLE to this session (over the authorized
		// corpus), so broadening which reasons attempt it cannot disclose
		// anything — what it fixes is the other direction: an id whose
		// literal (server, tool) pair happens to be a HIDDEN document (so the
		// reason is server_not_in_scope, not not_indexed) must offer the same
		// suggestion a nonexistent id with no hidden collision would, or the
		// hidden document's mere existence silently swallows a did-you-mean
		// the caller would otherwise receive. visReasonToolUnresolved is left
		// out deliberately: that reason fires only for a server already
		// inside scope, and its remediation ("discovery has not completed" vs
		// plain not-found) is chosen by resolution state, not by a
		// disclosure concern this gap is about.
		//
		// Gated to SCOPED AGENT callers (codex round-1 review, MUST-FIX): a
		// profile-scoped administrator is not a scoped agent and is not one
		// of FR-010's named exceptions to SC-005 byte-parity — it must keep
		// the PRE-fix rule (suggestion attempted only on visReasonNotIndexed)
		// exactly, even though that leaves the admin-facing asymmetry this
		// widening fixes for agent tokens unfixed for admins. That asymmetry
		// is out of this gap's scope, not a regression: FR-010 is explicit
		// that "administrator resolution [is] unchanged and tested
		// separately".
		suggestReasons := reason == visReasonNotIndexed
		if auth.IsScopedCaller(ctx) {
			suggestReasons = suggestReasons || reason == visReasonServerNotInScope
		}
		if suggestReasons {
			if canonical, ok := p.suggestCanonicalToolID(ctx, serverName, toolName); ok {
				remediation = fmt.Sprintf("Tool not found. Tool ids are case-sensitive — did you mean '%s'?", canonical)
			}
		}
		return nil, toolEntryOpts{}, "", describeToolIDError(id, code, remediation)
	}

	meta := p.lookupIndexedTool(serverName, toolName)
	if meta == nil {
		// Disappeared between the visibility check and the lookup.
		return nil, toolEntryOpts{}, "", describeToolIDError(id, describeErrNotFound, describeNotFoundRemediation)
	}
	return meta, toolEntryOpts{}, "", nil
}

// applyDirectSurfaceIdentity rewrites a definition so every identifier in it is
// one the DIRECT surface can actually be asked for (#1083).
//
// The shared builder emits the canonical "<server>:<tool>" name and a `call_with`
// naming one of the call_tool_read/write/destructive intent variants. Both are
// right on the indexed surface and wrong on this one: the direct surface
// registers "<server>__<tool>" and exposes no intent variants at all, so an
// agent that followed either field verbatim got "tool not found" for both.
// Deferred mode makes that a live path rather than a curiosity — recovering a
// schema through describe_tool is exactly what it tells agents to do.
//
// `call_with` is dropped rather than retargeted: it answers "which variant do I
// dispatch through", a question this surface does not have. The permission
// signal it carried is not lost — `annotations` travels on the same definition
// and is the source `call_with` was derived from.
func applyDirectSurfaceIdentity(entry map[string]interface{}, displayName string) {
	if displayName == "" {
		return
	}
	entry["name"] = displayName
	delete(entry, "call_with")
}

// applyDescribeOutputSchema attaches the tool's declared output schema to a
// definition (Spec 102 D2/FR-006). Absent — not empty — when the tool declares
// none, and absent when what it declares is not valid JSON, since emitting a
// broken schema is worse than emitting none.
func applyDescribeOutputSchema(entry map[string]interface{}, outputSchemaJSON string) {
	if outputSchemaJSON == "" {
		return
	}
	raw := json.RawMessage(outputSchemaJSON)
	if !json.Valid(raw) {
		return
	}
	entry["output_schema"] = raw
}

// describeToolIDError renders one per-id error entry.
func describeToolIDError(id, code, remediation string) map[string]interface{} {
	return map[string]interface{}{
		"id":          id,
		"error":       code,
		"remediation": remediation,
	}
}

// describeVisibilityError maps a toolVisibleToSession reason to the contract's
// per-id error code + remediation, reusing the existing Spec 049 remediation
// text where applicable. Scope failures produce the plain not-found answer —
// code AND remediation — so the response never confirms that an out-of-scope
// tool exists (Spec 099 FR-011; the remediation was already shared, only the
// code moved).
func (p *MCPProxyServer) describeVisibilityError(reason, serverName, toolName string) (code, remediation string) {
	switch reason {
	case visReasonServerNotInScope:
		return describeErrNotFound, describeNotFoundRemediation
	case visReasonServerQuarantined:
		return describeErrQuarantined, disabledToolRemediation(contracts.DisabledStatusServerQuarantined)
	case visReasonToolPendingApproval:
		return describeErrPendingApproval, disabledToolRemediation(contracts.DisabledStatusPendingApproval)
	case visReasonToolNoApprovalRecord:
		// Spec 105 FR-009 implicit pending: nothing is listed to approve yet,
		// so the approve-flow remediation would be a dead end. Same
		// remediation dispatch answers for this case (toolPendingApprovalResult).
		return describeErrPendingApproval, describeNoApprovalRecordRemediation(serverName)
	case visReasonToolChangedApproval:
		return describeErrChanged, disabledToolRemediation(contracts.DisabledStatusPendingApproval)
	case visReasonToolNotCallable:
		return describeErrDisabled, disabledToolRemediation(p.classifyDisabledTool(serverName, toolName))
	case visReasonToolUnresolved:
		// Spec 105 FR-009 (research D4), astra r2 C2: the not-found shape
		// dispatch's refusal maps to. The remediation depends on WHY the
		// name is unresolved, exactly as unresolvedToolIdentityMessage's does:
		// no completed discovery for the live connection → retry shortly;
		// a completed discovery that does not list the name → list again.
		if !p.resolveExactToolIdentity(serverName, toolName).DiscoveryDone {
			return describeErrNotFound, describeDiscoveryPendingRemediation
		}
		return describeErrNotFound, describeNotFoundRemediation
	default: // visReasonNotIndexed and anything future
		return describeErrNotFound, describeNotFoundRemediation
	}
}

// describeSurface names the id-resolution authority for ONE describe_tool
// registration (Spec 102 FR-011).
//
// describe_tool is a single builder and a single handler on purpose — the
// schemas and the response shape must not drift between surfaces. What DOES
// differ is which corpus an id resolves against, and the answer is not a
// property of the request: /mcp and the retrieve_tools routing mode resolve
// against the search index, /mcp/all and the direct routing mode against the
// published catalog. So the surface is bound at REGISTRATION time rather than
// sniffed from the context, which would make it spoofable and untestable.
type describeSurface int

const (
	// describeSurfaceIndexed is every pre-102 registration: ids resolve through
	// toolVisibleToSession against the shared search index. Byte-identical to
	// the pre-102 behaviour, which the frozen describe-plain corpus pins.
	describeSurfaceIndexed describeSurface = iota
	// describeSurfaceDirect is the direct enumeration surface: ids resolve
	// through the published catalog, in either accepted form.
	describeSurfaceDirect
)

// describeToolHandler builds the describe_tool handler for one surface.
func (p *MCPProxyServer) describeToolHandler(surface describeSurface) mcpserver.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return p.handleDescribeToolOnSurface(ctx, request, surface)
	}
}

// handleDescribeTool is the indexed-surface handler, kept as a method so the
// pre-102 registrations and their tests are untouched.
func (p *MCPProxyServer) handleDescribeTool(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return p.handleDescribeToolOnSurface(ctx, request, describeSurfaceIndexed)
}

// handleDescribeToolOnSurface implements the describe_tool built-in (Spec 085 US2,
// FR-010/011/012): a batch of 1–5 "<server>:<tool>" ids resolves to full
// definitions — field-equal to the full-mode retrieve_tools rendering over
// {name, description, inputSchema, server, annotations, call_with}, with the
// ranked-only score absent — plus per-id errors for ids that don't resolve.
//
// Every id runs through p.toolVisibleToSession — retrieve_tools' search gates
// (scope → callability) plus the STRICTER describe-only contract gates
// (index presence, server quarantine, pending/changed approval). Because it
// only adds gates on top of search's, describe_tool can never return a
// definition the same session's search would not (FR-011, Constitution IV).
// The handler never consults the response mode: output is identical under
// full and compact (FR-012).
//
// Spec 099 adds the `check: true` branch (mcp_describe_check.go), which answers
// verdict-only availability from the shared preflight evaluator instead of
// definitions. Everything below it is the definition path, unchanged.
func (p *MCPProxyServer) handleDescribeToolOnSurface(ctx context.Context, request mcp.CallToolRequest, surface describeSurface) (*mcp.CallToolResult, error) {
	p.recordMCPSurface()
	p.recordBuiltinTool("describe_tool")

	startTime := time.Now()
	var sessionID string
	if sess := mcpserver.ClientSessionFromContext(ctx); sess != nil {
		sessionID = sess.SessionID()
	}
	requestID := mintCorrelationID("describe_tool")

	// Spec 099 FR-001/FR-012a: mode selection and its strict validation run
	// before tool_ids is touched, so a misused new parameter is reported as
	// what it is. A rejected request executes nothing and therefore records
	// nothing — no verdict, and no internal_tool_call either, matching the REST
	// surface's 400 class.
	mode, err := parseDescribeToolMode(request)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if surface == describeSurfaceDirect && anonymousProfileCaller(ctx) {
		ctx = p.cacheDirectProfileView(ctx)
	}
	if mode.check {
		return p.handleDescribeToolCheck(ctx, request, mode, surface, sessionID, requestID)
	}

	emitError := func(errMsg string, args map[string]interface{}) {
		p.emitActivityInternalToolCall(ctx, "describe_tool", "", "", "", sessionID, requestID,
			"error", errMsg, measuredSince(startTime), args, nil, nil, "")
	}

	ids, err := request.RequireStringSlice("tool_ids")
	if err != nil {
		emitError(err.Error(), nil)
		return mcp.NewToolResultError(fmt.Sprintf("Missing required parameter 'tool_ids': %v", err)), nil
	}
	args := map[string]interface{}{"tool_ids": ids}
	if len(ids) == 0 {
		errMsg := "Missing required parameter 'tool_ids': provide 1-5 tool ids in '<server>:<tool>' format"
		emitError(errMsg, args)
		return mcp.NewToolResultError(errMsg), nil
	}
	// Anti-bulk-loophole (spec edge case): >5 ids fails the whole batch — no
	// partial dump.
	if len(ids) > maxDescribeToolIDs {
		errMsg := fmt.Sprintf("too many tool_ids: %d (max %d). Narrow your selection.", len(ids), maxDescribeToolIDs)
		emitError(errMsg, args)
		return mcp.NewToolResultError(errMsg), nil
	}

	definitions := make([]map[string]interface{}, 0, len(ids))
	idErrors := make([]map[string]interface{}, 0)
	var defServers []string
	outcomes := p.describeOutcomesFor(ctx, surface, ids)
	for _, id := range ids {
		outcome, final := outcomes.answer(id)
		if final {
			idErrors = append(idErrors, outcome)
			continue
		}
		meta, opts, directDisplayName, idErr := p.resolveDescribeDefinition(ctx, surface, id)
		if idErr != nil {
			if outcome != nil {
				idErr = outcome
			}
			idErrors = append(idErrors, idErr)
			continue
		}

		// FR-010: the definition IS the full-mode entry (same builder, so the
		// shared fields cannot drift) minus the ranked-only score — a lookup
		// is not a ranked search.
		opts.describe = true
		entry := p.buildToolEntry(&config.SearchResult{Tool: meta}, config.ToolResponseModeFull, opts)
		delete(entry, "score")

		// Spec 102 D2: `output_schema` is ADDITIVE and lands at the
		// definition-assembly seam, not inside buildFullToolEntry — putting it
		// in the shared builder would change full-mode retrieve_tools bytes for
		// every tool that declares one (R2), which FR-010 forbids.
		applyDescribeOutputSchema(entry, meta.OutputSchemaJSON)

		// #1083: on the direct surface the shared builder's canonical name and
		// intent-variant `call_with` are both uncallable. Applied at the same
		// assembly seam as output_schema, for the same reason — doing it inside
		// the shared builder would change indexed-surface bytes.
		applyDirectSurfaceIdentity(entry, directDisplayName)

		// Spec 149 FR-022: the rules that apply to this visible tool.
		annotations := meta.Annotations
		if opts.annotationsOverride != nil {
			annotations = opts.annotationsOverride
		}
		if rules := p.applicableRulesFor(ctx, meta.ServerName, config.RawToolName(meta), annotations); len(rules) > 0 {
			entry["policy_rules"] = rules
		}

		definitions = append(definitions, entry)
		defServers = append(defServers, meta.ServerName)
	}

	response := map[string]interface{}{
		"definitions": definitions,
		"errors":      idErrors,
	}
	// /mcp/s/<server> already sent its server's instructions at initialize.
	if _, single := describeConfinedServer(ctx); !single {
		// Spec 146 FR-020: an explicit describe_tool always carries the
		// approved copy.
		if si, _ := p.upstreamInstructionsFor(defServers); si != nil {
			response["server_instructions"] = si
		}
	}

	jsonResult, err := json.Marshal(response)
	if err != nil {
		emitError(err.Error(), args)
		return mcp.NewToolResultError(fmt.Sprintf("Failed to serialize definitions: %v", err)), nil
	}

	activityArgs := injectAuthMetadata(ctx, args)
	p.emitActivityInternalToolCall(ctx, "describe_tool", "", "", "", sessionID, requestID,
		"success", "", measuredSince(startTime), activityArgs, response, nil, "")

	return mcp.NewToolResultText(string(jsonResult)), nil
}
