package httpapi

import (
	"errors"
	"net/http"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	internalRuntime "github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// Spec 149 error codes of the policy doors (contracts/rest-api.md).
const (
	PolicyCodePreconditionRequired = "precondition_required"
	PolicyCodeRevisionConflict     = "revision_conflict"
	PolicyCodeInvalid              = "policy_invalid"
	PolicyCodeForbidden            = "policy_forbidden"
	PolicyCodeProposalStale        = "proposal_stale"
	PolicyCodeProposalClosed       = "proposal_closed"
	PolicyCodeProposalNotFound     = "proposal_not_found"
	PolicyCodeProposalNotRebasable = "proposal_not_rebasable"
	PolicyCodeProposalCap          = "proposal_cap_reached"
	PolicyCodeRevisionNotKept      = "revision_not_kept"
	PolicyCodeFileInvalid          = "policy_file_invalid"
	PolicyCodeUnavailable          = "policy_unavailable"
	PolicyCodeBadRequest           = "bad_request"
)

// PolicyErrorBody maps a policy door error to its status and body. The MCP
// `policy` tool renders the same body as its error text, so the doors cannot
// drift. An unknown error is a generic 500 that leaks nothing.
func PolicyErrorBody(err error) (int, map[string]any) {
	status, body, known := policyErrorBody(err)
	if !known {
		// The Spec 108 refusals a policy write can meet too (the binding
		// guard, a missing profile).
		status, body, known = profilesErrorBody(err)
	}
	if !known {
		return http.StatusInternalServerError, map[string]any{"error": "policy operation failed"}
	}
	return status, body
}

func issuesOrEmpty(in []policy.Issue) []policy.Issue {
	if in == nil {
		return []policy.Issue{}
	}
	return in
}

func policyErrorBody(err error) (int, map[string]any, bool) {
	var conflict *internalRuntime.PolicyConflictError
	var invalid *internalRuntime.PolicyInvalidError
	var forbidden *internalRuntime.PolicyForbiddenError
	var req *requestError
	switch {
	case errors.As(err, &req):
		code := PolicyCodeBadRequest
		if req.status == http.StatusPreconditionRequired {
			code = PolicyCodePreconditionRequired
		}
		return req.status, errorBody(req.msg, code, ""), true
	case errors.As(err, &conflict):
		b := errorBody(conflict.Error(), PolicyCodeRevisionConflict, "")
		b["current_revision"] = conflict.Current
		return http.StatusConflict, b, true
	case errors.As(err, &invalid):
		b := errorBody(invalid.Error(), PolicyCodeInvalid, "")
		b["errors"], b["warnings"] = issuesOrEmpty(invalid.Errors), issuesOrEmpty(invalid.Warnings)
		return http.StatusUnprocessableEntity, b, true
	case errors.As(err, &forbidden):
		return http.StatusForbidden, errorBody(forbidden.Error(), PolicyCodeForbidden, ""), true
	case errors.Is(err, internalRuntime.ErrProposalNotFound):
		return http.StatusNotFound, errorBody(internalRuntime.ErrProposalNotFound.Error(), PolicyCodeProposalNotFound, ""), true
	case errors.Is(err, internalRuntime.ErrProposalStale):
		return http.StatusConflict, errorBody(err.Error(), PolicyCodeProposalStale, ""), true
	case errors.Is(err, internalRuntime.ErrProposalClosed):
		return http.StatusConflict, errorBody(err.Error(), PolicyCodeProposalClosed, ""), true
	case errors.Is(err, internalRuntime.ErrProposalNotRebasable):
		return http.StatusConflict, errorBody(err.Error(), PolicyCodeProposalNotRebasable, ""), true
	case errors.Is(err, internalRuntime.ErrProposalCapReached):
		return http.StatusTooManyRequests, errorBody(err.Error(), PolicyCodeProposalCap, ""), true
	case errors.Is(err, internalRuntime.ErrPolicyRevisionNotKept):
		return http.StatusNotFound, errorBody(internalRuntime.ErrPolicyRevisionNotKept.Error(), PolicyCodeRevisionNotKept, ""), true
	case errors.Is(err, internalRuntime.ErrPolicyNoCandidate):
		return http.StatusBadRequest, errorBody(err.Error(), PolicyCodeBadRequest, ""), true
	case errors.Is(err, internalRuntime.ErrPolicyFileInvalid):
		return http.StatusConflict, errorBody(err.Error(), PolicyCodeFileInvalid, ""), true
	case errors.Is(err, internalRuntime.ErrPolicyAlreadyMigrated):
		return http.StatusConflict, errorBody(err.Error(), "already_migrated", ""), true
	case errors.Is(err, internalRuntime.ErrPolicyUnavailable):
		return http.StatusServiceUnavailable, errorBody("policy store unavailable", PolicyCodeUnavailable, ""), true
	}
	return 0, nil, false
}
