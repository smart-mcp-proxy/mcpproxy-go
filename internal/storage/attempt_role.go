package storage

import (
	"strings"

	"go.etcd.io/bbolt"
)

// ErrorClassProxyPolicy is the error class of a call MCPProxy itself refused.
// It mirrors callerr.ClassProxyPolicy; storage cannot import callerr.
const ErrorClassProxyPolicy = "proxy_policy"

// FaultDomainClient is the fault domain of a call that failed through the
// caller's own fault. It mirrors callerr.DomainClient. A proxy_policy row in
// this domain is a call whose arguments failed MCPProxy's pre-dispatch
// validation (callerr.ValidationOutcome, error_type invalid_params): MCPProxy
// did not refuse it for a policy, the caller sent invalid arguments.
const FaultDomainClient = "client"

// AttemptRole says what one activity row contributes to the counts of its
// work session (Spec 124 D2).
//
// Every tool-call attempt has exactly ONE counted row, so counting needs no
// state besides the row itself:
//
//   - a tool_call row is the counted row of its attempt;
//   - an internal_tool_call named call_tool_* mirrors a tool_call and is never
//     counted; any other internal_tool_call (a builtin) is counted;
//   - a blocking policy_decision is counted only when it is the sole row of its
//     attempt. One emitted next to a tool_call row carries Companion and is not
//     counted again;
//   - everything else (warnings, prompts, system rows) is not an attempt.
//
// The emit sites uphold "one counted row per attempt"; the handler-path test in
// internal/server pins it.
type AttemptRole struct {
	// Counted: the row is the counted row of an attempt.
	Counted bool
	// Failed: the attempt's final outcome is not success.
	Failed bool
	// Block: the failure is a refusal by MCPProxy itself (FR-016). Blocks are
	// failures, counted apart.
	Block bool
}

// AttemptRoleOf classifies a row. It is pure: the same row always gets the
// same role.
func AttemptRoleOf(r *ActivityRecord) AttemptRole {
	if r == nil {
		return AttemptRole{}
	}
	switch r.Type {
	case ActivityTypeToolCall:
		return countedRole(r)
	case ActivityTypeInternalToolCall:
		if IsCallToolMirror(r) {
			return AttemptRole{}
		}
		return countedRole(r)
	case ActivityTypePolicyDecision:
		if r.Companion || !isBlockingDecision(r.Status) {
			return AttemptRole{}
		}
		return AttemptRole{Counted: true, Failed: true, Block: true}
	default:
		return AttemptRole{}
	}
}

// IsAttemptRow reports whether a row is listed by the attempts selection
// (ActivityFilter.Attempts): a tool_call or internal_tool_call row, or a
// blocking policy_decision that is the counted row of its attempt. The
// call_tool_* mirrors are left to ActivityFilter.ExcludeCallToolSuccess, as on
// every other list.
func IsAttemptRow(r *ActivityRecord) bool {
	if r == nil {
		return false
	}
	switch r.Type {
	case ActivityTypeToolCall, ActivityTypeInternalToolCall:
		return true
	case ActivityTypePolicyDecision:
		return AttemptRoleOf(r).Counted
	default:
		return false
	}
}

// indexedAsUncountedDecisionTx reports whether a blocking policy_decision is
// indexed in its work session as NOT the counted row of its attempt. A
// decision written before Spec 124 carries no Companion mark; the work-session
// backfill paired it with its tool_call row by shape and recorded the verdict
// in the index, so the attempts selection reads it there. A row with no index
// entry keeps the verdict of its own fields.
func indexedAsUncountedDecisionTx(tx *bbolt.Tx, r *ActivityRecord, key []byte) bool {
	if r.Type != ActivityTypePolicyDecision || r.WorkSessionID == "" {
		return false
	}
	rows := tx.Bucket([]byte(WorkSessionRowsBucket))
	if rows == nil {
		return false
	}
	v := rows.Get(workSessionRowKey(r.WorkSessionID, key))
	if v == nil {
		return false
	}
	flags, _ := parseIndexValue(v)
	return flags&rowFlagCounted == 0
}

// IsCallToolMirror reports whether a row is the call_tool_read / _write /
// _destructive row that mirrors a tool_call row: the variant handler writes it
// right after the upstream tool_call row of the same dispatch (same request id,
// same work session), and a shed call's mirror follows the limiter's rejected
// tool_call row. It is never the counted row of its attempt, and the session
// timeline shows the call once, as its tool_call row.
func IsCallToolMirror(r *ActivityRecord) bool {
	return r != nil && r.Type == ActivityTypeInternalToolCall && strings.HasPrefix(r.ToolName, InternalCallToolPrefix)
}

func countedRole(r *ActivityRecord) AttemptRole {
	role := AttemptRole{Counted: true, Failed: r.Status != ActivityStatusSuccess}
	if role.Failed {
		role.Block = refusedByPolicy(r)
	}
	return role
}

// refusedByPolicy reports whether a failed tool_call or internal_tool_call row
// is a refusal by MCPProxy's own policy (spec 124 "Failure", FR-016):
// quarantine, a profile, a token, a limit, a blocking policy decision. A call
// whose arguments failed pre-dispatch validation also carries the proxy_policy
// class, in the client fault domain; the caller sent invalid arguments, so it
// is a plain failure.
func refusedByPolicy(r *ActivityRecord) bool {
	if r.Status == ActivityStatusBlocked || r.Status == ActivityStatusRejected {
		return true
	}
	return r.ErrorClass == ErrorClassProxyPolicy && !IsValidationRefusal(r)
}

// IsValidationRefusal reports whether a row is a call MCPProxy refused before
// dispatch because its arguments did not match the tool's input schema
// (Spec 085, error_type invalid_params).
func IsValidationRefusal(r *ActivityRecord) bool {
	return r != nil && r.ErrorClass == ErrorClassProxyPolicy && r.FaultDomain == FaultDomainClient &&
		r.Status != ActivityStatusSuccess && r.Status != ActivityStatusBlocked && r.Status != ActivityStatusRejected
}

// IsPolicyBlock reports whether a row is a failed call attempt that MCPProxy's
// own policy refused, by the rule the work-session counts use. Unlike
// AttemptRoleOf it does not ask whether the row is the counted row of its
// attempt: a blocking policy_decision is a block whether or not a tool_call row
// stands next to it.
func IsPolicyBlock(r *ActivityRecord) bool {
	if r == nil {
		return false
	}
	switch r.Type {
	case ActivityTypeToolCall, ActivityTypeInternalToolCall:
		return r.Status != ActivityStatusSuccess && refusedByPolicy(r)
	case ActivityTypePolicyDecision:
		return isBlockingDecision(r.Status) || r.Status == ActivityStatusRejected
	default:
		return false
	}
}

// isBlockingDecision reports whether a policy_decision status is a refusal.
// Both spellings exist in stored rows.
func isBlockingDecision(status string) bool {
	return status == ActivityStatusBlocked || status == "block"
}
