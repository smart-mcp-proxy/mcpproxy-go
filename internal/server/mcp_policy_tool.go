package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/auth"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/httpapi"
	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// The `policy` MCP tool (Spec 149, contracts/cli-and-mcp.md): read, check and
// change the policy document. It is visible to an administrator credential
// (the `profiles` tool's predicate) and to a session whose effective profile
// sets capabilities.policy: propose; every other session does not see it, and
// the filter is re-run at tools/call. Every submit through MCP is classified:
// narrowing applies, widening becomes a proposal, also for an administrator
// (FR-032).

const policyToolName = "policy"

const policyUnknownToolText = "unknown tool: " + policyToolName

var policyToolOperations = []string{"read", "schema", "validate", "diff", "explain", "suggest", "submit", "proposal_status"}

var policyMutatingOps = map[string]bool{"submit": true}

func buildPolicyTool() mcp.Tool {
	return mcp.NewTool(policyToolName,
		mcp.WithDescription("Read and change the MCPProxy policy (policy.yaml, mcpproxy.policy/v1). "+
			"Operations: read, schema, validate, diff, explain, suggest, submit, proposal_status; a scoped caller may send only rule `ops` on its own effective profile. "+
			"Every submit is classified: a narrowing change applies at once, a widening change is stored as a proposal that a person must approve in the Web UI or with `mcpproxy policy proposals approve <id>` - tell your user when that happens."),
		mcp.WithTitleAnnotation("Read and change the policy"),
		mcp.WithReadOnlyHintAnnotation(false),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithIdempotentHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(false),
		mcp.WithString("operation", mcp.Required(), mcp.Enum(policyToolOperations...), mcp.Description("The operation.")),
		mcp.WithString("view", mcp.Enum("effective", "full"), mcp.Description("read: effective (your profile) or full (administrators).")),
		mcp.WithNumber("base_revision", mcp.Description("submit: the revision you read (read returns it).")),
		mcp.WithArray("ops", mcp.Description("validate/diff/submit: rule operations [{op: add|replace|remove, profile, id, rule}]."), mcp.Items(map[string]any{"type": "object"})),
		mcp.WithObject("document", mcp.Description("validate/diff/submit/explain: a whole policy document (administrators only).")),
		mcp.WithString("reason", mcp.Description("submit: why (kept with a proposal).")),
		mcp.WithString("decision_id", mcp.Description("submit/suggest: the refused call this answers.")),
		mcp.WithString("tool", mcp.Description("explain: server:tool.")),
		mcp.WithString("subject", mcp.Description("explain: token:<name>, client:<id>, profile:<name> or anonymous (administrators only).")),
		mcp.WithObject("arguments", mcp.Description("explain: sample call arguments; the answer names the rule that decides the call.")),
		mcp.WithString("id", mcp.Description("proposal_status: one proposal id; omit for all of yours.")),
	)
}

func (p *MCPProxyServer) buildPolicyServerTool() mcpserver.ServerTool {
	return mcpserver.ServerTool{Tool: buildPolicyTool(), Handler: p.handlePolicy}
}

// policyToolCaller resolves who calls: an administrator by the `profiles`
// predicate, else a scoped caller with its effective profile. visible is
// false when the caller may not see the tool.
func (p *MCPProxyServer) policyToolCaller(ctx context.Context) (c runtime.PolicyCaller, res ProfileResolution, visible bool) {
	rt := p.runtimeForProfiles()
	if rt == nil {
		return c, res, false
	}
	actor := profilesActor(ctx)
	if _, adminVisible := p.adminToolAccess(ctx); adminVisible {
		return runtime.PolicyCaller{Actor: actor, Admin: true}, res, true
	}
	ac := auth.AuthContextFromContext(ctx)
	if ac == nil || ac.IsAdmin() || ac.Anonymous {
		return c, res, false
	}
	idx, ok := profileRequestIndexFromContext(ctx)
	if !ok {
		idx = p.profileIndexCurrent(ctx)
	}
	res = p.ResolveProfileV3(ctx, idx)
	if res.Name == "" {
		return c, res, false
	}
	c = runtime.PolicyCaller{Actor: actor, Profile: res.Name}
	return c, res, rt.CanProposePolicy(c)
}

// filterPolicyTool drops `policy` from a tools/list the caller may not see.
func (p *MCPProxyServer) filterPolicyTool(ctx context.Context, tools []mcp.Tool) []mcp.Tool {
	idx := -1
	for i, tool := range tools {
		if tool.Name == policyToolName {
			idx = i
			break
		}
	}
	if idx < 0 {
		return tools
	}
	if _, _, visible := p.policyToolCaller(ctx); visible {
		return tools
	}
	out := make([]mcp.Tool, 0, len(tools)-1)
	out = append(out, tools[:idx]...)
	return append(out, tools[idx+1:]...)
}

// policyErrorText renders err as the REST error body: the policy codes
// first (httpapi.PolicyErrorBody), then the profiles mapping for the explain
// and argument errors.
func policyErrorText(err error) string {
	var argErr *profilesArgError
	if !errors.As(err, &argErr) {
		if status, body := httpapi.PolicyErrorBody(err); status != 500 {
			if raw, mErr := json.Marshal(body); mErr == nil {
				return string(raw)
			}
		}
	}
	return profilesErrorText(err)
}

func (p *MCPProxyServer) handlePolicy(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	p.recordMCPSurface()
	p.recordBuiltinTool(policyToolName)
	caller, res, visible := p.policyToolCaller(ctx)
	if !visible {
		return mcp.NewToolResultError(policyUnknownToolText), nil
	}
	start := time.Now()
	sessionID := sessionIDFromContext(ctx)
	requestID := mintCorrelationID(policyToolName)
	args := activityArgsFromRequest(request)

	data, err := p.runPolicyOperation(ctx, caller, res, request.GetArguments())
	var result *mcp.CallToolResult
	var responseText, errText string
	if err != nil {
		errText = policyErrorText(err)
		result = mcp.NewToolResultError(errText)
	} else if raw, mErr := json.Marshal(data); mErr != nil {
		errText = policyErrorText(mErr)
		result = mcp.NewToolResultError(errText)
	} else {
		responseText = string(raw)
		result = mcp.NewToolResultText(responseText)
	}
	recorded := policyToolActivityArgs(args)
	if errText != "" {
		if _, sampled := args["arguments"]; sampled {
			errText = "[withheld]"
		}
		p.emitActivityInternalToolCall(ctx, policyToolName, "", "", "", sessionID, requestID, "error", errText, measuredSince(start), recorded, nil, nil, "")
	} else {
		var recordedResponse interface{} = redactBuiltinResponseForActivity(responseText)
		if _, sampled := args["arguments"]; sampled {
			// The answer to explain with sample arguments may quote them
			// (a schema error names the value): withheld like the arguments.
			recordedResponse = "[withheld]"
		}
		p.emitActivityInternalToolCall(ctx, policyToolName, "", "", "", sessionID, requestID, "success", "", measuredSince(start), recorded, recordedResponse, nil, "")
	}
	return result, nil
}

// policyToolActivityArgs is what the policy tool's activity row records of
// its arguments: explain's sample `arguments` are never recorded (Spec 149
// FR-023), only that they were given.
func policyToolActivityArgs(args map[string]any) map[string]any {
	if _, ok := args["arguments"]; !ok {
		return args
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		out[k] = v
	}
	out["arguments"] = "[withheld]"
	return out
}

// policyToolArgs decodes the candidate arguments.
func policyToolArgs(args map[string]any) (*policydoc.Document, []policydoc.RuleOp, error) {
	var doc *policydoc.Document
	var ops []policydoc.RuleOp
	if raw, ok := args["document"]; ok && raw != nil {
		b, err := json.Marshal(raw)
		if err != nil {
			return nil, nil, invalidArg("document", err.Error())
		}
		d, issues := policydoc.Parse(b)
		if d == nil || len(issues) > 0 {
			return nil, nil, &runtime.PolicyInvalidError{Errors: issues}
		}
		doc = d
	}
	if raw, ok := args["ops"]; ok && raw != nil {
		b, err := json.Marshal(raw)
		if err != nil {
			return nil, nil, invalidArg("ops", err.Error())
		}
		dec := json.NewDecoder(strings.NewReader(string(b)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&ops); err != nil {
			return nil, nil, invalidArg("ops", "must be a list of {op, profile, id, rule}: "+err.Error())
		}
	}
	return doc, ops, nil
}

func argUint(args map[string]any, key string) (uint64, bool, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return 0, false, nil
	}
	f, ok := raw.(float64)
	if !ok || f < 0 || f != float64(uint64(f)) {
		return 0, true, invalidArg(key, "must be a non-negative integer")
	}
	return uint64(f), true, nil
}

func (p *MCPProxyServer) runPolicyOperation(ctx context.Context, caller runtime.PolicyCaller, res ProfileResolution, args map[string]any) (any, error) {
	op, _, err := argString(args, "operation")
	if err != nil {
		return nil, err
	}
	valid := false
	for _, name := range policyToolOperations {
		valid = valid || name == op
	}
	if !valid {
		return nil, &profilesArgError{
			msg:   fmt.Sprintf("unknown operation %q; valid: %s", op, strings.Join(policyToolOperations, ", ")),
			field: "operation",
		}
	}
	// refuse answers a write attempt refused before the runtime saw it, and
	// records its policy_change row (FR-024).
	refuse := func(err error) (any, error) {
		if rt := p.runtimeForProfiles(); rt != nil {
			rt.RecordPolicyWriteRefusal(caller.Actor, runtime.PolicySourceMCP, err)
		}
		return nil, err
	}
	if policyMutatingOps[op] {
		if cfg := p.currentConfig(); cfg != nil {
			if cfg.ReadOnlyMode {
				return refuse(&profilesArgError{msg: "Operation not allowed in read-only mode"})
			}
			if cfg.DisableManagement {
				return refuse(&profilesArgError{msg: "Server management is disabled for security"})
			}
		}
	}
	rt := p.runtimeForProfiles()
	if rt == nil {
		return nil, runtime.ErrPolicyUnavailable
	}
	switch op {
	case "schema":
		return json.RawMessage(policydoc.Schema()), nil
	case "read":
		return p.policyRead(rt, caller, args, func(server string) bool {
			return p.serverInScope(auth.AuthContextFromContext(ctx), res.Scope, server)
		})
	case "validate", "diff":
		doc, ops, err := policyToolArgs(args)
		if err != nil {
			return nil, err
		}
		if doc != nil && !caller.Admin {
			return nil, &runtime.PolicyForbiddenError{Reason: "a scoped caller may send only rule operations on its own profile"}
		}
		v, err := rt.ValidatePolicyCandidate(ctx, caller, doc, ops)
		if err != nil {
			return nil, err
		}
		if op == "validate" {
			return map[string]any{"valid": v.Valid, "errors": v.Errors, "warnings": v.Warnings, "requires": v.Requires}, nil
		}
		return v, nil
	case "submit":
		base, present, err := argUint(args, "base_revision")
		if err != nil {
			return refuse(err)
		}
		if !present {
			return refuse(missingArg(op, "base_revision"))
		}
		doc, ops, err := policyToolArgs(args)
		if err != nil {
			return refuse(err)
		}
		reason, _, err := argString(args, "reason")
		if err != nil {
			return refuse(err)
		}
		decision, _, err := argString(args, "decision_id")
		if err != nil {
			return refuse(err)
		}
		out, err := rt.SubmitPolicy(ctx, runtime.PolicySubmission{
			Caller: caller, Door: runtime.PolicySourceMCP, Base: base,
			Document: doc, Ops: ops, Reason: reason, DecisionID: decision,
		})
		if err != nil {
			return nil, err
		}
		return policySubmitResult(out), nil
	case "proposal_status":
		id, _, err := argString(args, "id")
		if err != nil {
			return nil, err
		}
		if id != "" {
			return rt.GetPolicyProposal(caller, id)
		}
		list, err := rt.ListPolicyProposals(caller, "")
		if err != nil {
			return nil, err
		}
		if list == nil {
			list = []runtime.PolicyProposalView{}
		}
		return map[string]any{"proposals": list}, nil
	case "explain":
		return p.policyExplain(ctx, caller, res, args)
	default: // suggest (Spec 149 FR-037a): an administrator, or a proposer for its own refusals
		id, _, err := argString(args, "decision_id")
		if err != nil {
			return nil, err
		}
		if id == "" {
			return nil, missingArg(op, "decision_id")
		}
		notFound := &profilesArgError{msg: "decision not found", field: "decision_id"}
		if !caller.Admin && !rt.CanProposePolicy(caller) {
			return nil, notFound
		}
		out, err := rt.SuggestPolicy(ctx, id)
		if errors.Is(err, runtime.ErrSuggestionNotFound) {
			return nil, notFound
		}
		return out, err
	}
}

// policySubmitResult is {applied: revision, label} or {proposal: id, ...}.
func policySubmitResult(out *runtime.PolicyOutcome) map[string]any {
	switch {
	case out.Proposal != nil:
		return map[string]any{"proposal": out.Proposal.ID, "state": out.Proposal.State, "label": out.Proposal.Label,
			"message": "the change widens access and needs an administrator's approval (Web UI, or `mcpproxy policy proposals approve " + out.Proposal.ID + "`)"}
	case out.NoChange:
		return map[string]any{"no_change": true}
	default:
		m := map[string]any{"label": out.Label, "warnings": out.Warnings}
		if out.Revision != nil {
			m["applied"] = out.Revision.ID
		}
		return m
	}
}

// policyRead is `read`: the caller's own profile, or the whole document for
// an administrator.
func (p *MCPProxyServer) policyRead(rt *runtime.Runtime, caller runtime.PolicyCaller, args map[string]any, visible func(string) bool) (any, error) {
	view, _, err := argString(args, "view")
	if err != nil {
		return nil, err
	}
	if view == "" {
		view = "effective"
		if caller.Admin {
			view = "full"
		}
	}
	if view != "effective" && view != "full" {
		return nil, invalidArg("view", "must be effective or full")
	}
	if view == "full" && !caller.Admin {
		return nil, &runtime.PolicyForbiddenError{Reason: "view full is for administrators"}
	}
	snap := rt.PolicySnapshot()
	if snap == nil || !snap.Active || snap.Document == nil {
		return map[string]any{"revision": 0, "active": false}, nil
	}
	if view == "full" {
		return map[string]any{"revision": snap.Revision, "hash": snap.Hash, "document": snap.Document}, nil
	}
	out := map[string]any{"revision": snap.Revision, "profile": caller.Profile}
	if pr, ok := snap.Document.Profiles[caller.Profile]; ok && caller.Profile != "" {
		if !caller.Admin {
			pr = policydoc.ProfileVisibleTo(pr, visible)
		}
		out["rules"] = pr
	}
	return out, nil
}

// policyExplain is `explain`. A scoped caller explains a tool of a server it
// can see under its own profile; subject and document are administrator
// arguments.
func (p *MCPProxyServer) policyExplain(ctx context.Context, caller runtime.PolicyCaller, res ProfileResolution, args map[string]any) (any, error) {
	views := p.adminViews()
	if views == nil {
		return nil, runtime.ErrEvaluatorUnavailable
	}
	tool, err := requireString(args, "explain", "tool")
	if err != nil {
		return nil, err
	}
	// Spec 149 FR-023: sample arguments decide a call and name the rule.
	if raw, ok := args["arguments"]; ok && raw != nil {
		sample, isObj := raw.(map[string]any)
		if !isObj {
			return nil, invalidArg("arguments", "must be an object")
		}
		ctx = runtime.WithExplainArguments(ctx, sample)
	}
	subject, _, err := argString(args, "subject")
	if err != nil {
		return nil, err
	}
	cand, _, err := policyToolArgs(args)
	if err != nil {
		return nil, err
	}
	q := httpapi.ExplainRequest{Tool: tool, Candidate: cand}
	if !caller.Admin {
		if cand != nil {
			return nil, &runtime.PolicyForbiddenError{Reason: "a candidate document is for administrators"}
		}
		if subject != "" {
			return nil, &runtime.PolicyForbiddenError{Reason: "subject is for administrators"}
		}
		server, _, _ := strings.Cut(tool, ":")
		ac := auth.AuthContextFromContext(ctx)
		if !p.serverInScope(ac, res.Scope, server) {
			return nil, &profilesArgError{msg: "tool not found", field: "tool"}
		}
		out := httpapi.ScopedExplain(ctx, views.ExplainAccess, ac, caller.Profile, tool)
		if out == nil {
			// A tool the caller cannot see answers like one that does not exist.
			return nil, &profilesArgError{msg: "tool not found", field: "tool"}
		}
		return out, nil
	}
	kind, name, _ := strings.Cut(subject, ":")
	switch kind {
	case "":
	case "token":
		q.Token = name
	case "client":
		q.Client = name
	case "profile":
		q.Profile = name
	case "anonymous":
		q.Anonymous = true
	default:
		return nil, invalidArg("subject", "must be token:<name>, client:<id>, profile:<name> or anonymous")
	}
	return views.ExplainAccess(ctx, q)
}
