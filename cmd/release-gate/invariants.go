package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/smart-mcp-proxy/mcpproxy-go/internal/gatereport"
)

// ============================================================================
// FR-011 — activity-log completeness with request-id correlation
// ============================================================================

// activityCheckResult carries the empirical correlation-mode finding.
type activityCheckResult struct {
	CorrelationMode string   // "header" | "recorded-id"
	Resolved        int      // calls whose request id resolved via ?request_id=
	Missing         []string // nonces with no activity record
	Unresolvable    []string // request ids that failed to resolve
	Limitation      string   // recorded when header correlation is unsupported
}

// checkActivityRequestIDs asserts FR-011: 100% of the correlated tool calls
// issued during the matrix run appear in the activity log, and every
// recorded request id resolves via GET /api/v1/activity?request_id=.
//
// Empirical probe (per stage instructions): each issued call carried a
// caller-chosen X-Request-Id. If querying by that header id finds every
// call's activity record, header correlation works end-to-end and is used.
// Otherwise the check locates each call by its unique argument nonce and
// proves the RECORDED request id (the attempt id the dispatch minted) round-
// trips through the ?request_id= filter, and reports the limitation instead
// of hiding it. A REST call is held to the header: its row stores the
// response's X-Request-Id as transport_request_id, which ?request_id=
// matches, so a REST header miss fails the invariant. An MCP call has no
// X-Request-Id (the /mcp chain installs none) and only gets the fallback.
func checkActivityRequestIDs(ctx context.Context, c *Client, calls []issuedCall, timeout time.Duration) (*activityCheckResult, error) {
	if len(calls) == 0 {
		return nil, fmt.Errorf("no issued calls recorded by the matrix run; nothing to correlate")
	}
	res := &activityCheckResult{}

	// The activity log write is asynchronous; poll until every nonce lands.
	// Every request, the header probe's included, shares the deadline, so a
	// slow paged scan cannot overrun it (a zero timeout means one pass,
	// unbounded).
	deadline := invariantNow().Add(timeout)
	pollCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		pollCtx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	timedOut := func(err error) bool {
		return errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil
	}
	// A deadline reached inside a pass reports the last complete pass, whose
	// findings say why the calls did not resolve.
	var last *activityCheckResult
	// useLastPass reports the last completed pass (or nothing) instead of a
	// partial one.
	useLastPass := func() {
		if last == nil {
			res.Missing, res.Unresolvable, res.Resolved = nil, nil, 0
			return
		}
		res.Missing, res.Unresolvable, res.Resolved = last.Missing, last.Unresolvable, last.Resolved
	}
	deadlineFailure := func(during string) (*activityCheckResult, error) {
		useLastPass()
		if last == nil {
			// Nothing a partial pass found is reported as resolved.
			return res, fmt.Errorf("activity invariant failed: polling deadline reached while %s, before a full pass completed", during)
		}
		return res, fmt.Errorf("activity invariant failed: polling deadline reached while %s; last pass: %d/%d calls resolved (missing nonces: %v; unresolvable request ids: %v)",
			during, res.Resolved, len(calls), res.Missing, res.Unresolvable)
	}
	// Empirical probe: does the caller's X-Request-Id land on activity records?
	headerHits, restCalls := 0, 0
	for _, call := range calls {
		if call.Via == "rest" {
			restCalls++
		}
		if call.HeaderRequestID == "" {
			continue
		}
		// An MCP probe also asks for call_tool_* wrappers, which the default
		// list hides: a wrapper that recorded the header is a failure too.
		recs, err := activityByRequestID(pollCtx, c, call.HeaderRequestID, call.Via == "mcp")
		if timedOut(err) {
			return deadlineFailure("probing X-Request-Id " + call.HeaderRequestID)
		}
		// A lookup cut at the page bound still checks the rows it read, but
		// never counts as a header hit.
		incomplete := errors.Is(err, errLookupIncomplete)
		if err != nil && !incomplete {
			return nil, err
		}
		// An MCP probe passes only on a complete, empty answer: matches it
		// did not read may be the header.
		if call.Via == "mcp" && incomplete {
			return res, fmt.Errorf("activity invariant failed: MCP probe header %s: %v; /mcp must not record X-Request-Id", call.HeaderRequestID, err)
		}
		// An MCP probe id is unique to the gate's MCP session and /mcp records
		// no X-Request-Id: no row at all may come back for it, the echo call's
		// or any other the session made (retrieve_tools, wrappers).
		if call.Via == "mcp" && len(recs) > 0 {
			return res, fmt.Errorf("activity invariant failed: MCP probe header %s returned %d activity record(s); /mcp must not record X-Request-Id", call.HeaderRequestID, len(recs))
		}
		// Two distinct tool_call rows with one attempt id are two attempts
		// sharing it, seen here even if they are gone by the time the gate
		// polls.
		if a, b := toolCallsSharingAttemptID(recs); a != nil {
			return res, fmt.Errorf("activity invariant failed: ?request_id=%s returned tool_call rows %s and %s with one request_id %s", call.HeaderRequestID, a.ID, b.ID, a.RequestID)
		}
		// No row may come back without the id: a door that answers an
		// unmatched filter with the unfiltered page would otherwise pass as a
		// plain miss.
		if !allCarryRequestID(recs, call.HeaderRequestID) {
			return res, fmt.Errorf("activity invariant failed: ?request_id=%s returned rows that carry neither the id as request_id nor as transport_request_id", call.HeaderRequestID)
		}
		if tc := findToolCallByNonce(recs, call); !incomplete && tc != nil && carriesRequestID(tc, call.HeaderRequestID) && allCarryRequestID(recs, call.HeaderRequestID) && (call.Via == "rest" || tc.TransportRequestID == "") {
			headerHits++
		}
	}
	// The header probe only names the mode. Every call, REST ones included,
	// is still verified below (REST: the row carries the response header as
	// transport_request_id; all: the attempt id resolves), so a server that
	// put the header in request_id instead cannot pass on the probe alone.
	if headerHits == len(calls) {
		res.CorrelationMode = "header"
	} else {
		res.CorrelationMode = "recorded-id"
		res.Limitation = fmt.Sprintf(
			"caller-supplied X-Request-Id did not find every tool_call activity record "+
				"(%d/%d header lookups matched); correlation uses per-call argument nonces and the "+
				"core-recorded request ids instead", headerHits, len(calls))
	}

	for {
		recent, err := recentToolActivities(pollCtx, c, calls)
		if timedOut(err) {
			return deadlineFailure("listing tool_call rows")
		}
		if err != nil {
			return nil, err
		}
		res.Missing = res.Missing[:0]
		res.Unresolvable = res.Unresolvable[:0]
		res.Resolved = 0
		// A shared attempt id seen in this pass is final: the pass is
		// reported and the check fails, so a later pass that no longer sees
		// the second row cannot pass over it.
		dupThisPass := false
		// dupNonces are the calls a shared attempt id refused this pass;
		// resolvedNonces those that passed every per-call check.
		dupNonces := map[string]bool{}
		resolvedNonces := map[string]bool{}
		markDup := func(nonce string) {
			dupThisPass = true
			dupNonces[nonce] = true
		}
		// observed collects every row this pass read (the list and every
		// lookup), so attempt ids are compared across separate answers too.
		observed := append([]activityRecord(nil), recent...)
		// Across the pass: a row of an issued call whose attempt id another
		// tool_call row carries, where the two came from separate answers
		// (say, two calls' older retries, each seen only by its own header
		// lookup), refuses that call too.
		reconcileObserved := func() {
			for _, call := range calls {
				if dupNonces[call.Nonce] {
					continue
				}
				if a, b := listedRowSharingAttemptID(observed, call); a != nil {
					res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("nonce %s: tool_call rows %s and %s (seen across this pass's answers) share request_id %s", call.Nonce, a.ID, b.ID, a.RequestID))
					markDup(call.Nonce)
					if resolvedNonces[call.Nonce] {
						res.Resolved--
					}
				}
			}
		}
		// Each issued call gets an attempt id of its own: two calls sharing
		// one would each still find their own row by it. The listed rows are
		// grouped first, so every call of a conflicting group is refused,
		// whatever the filtered lookups return.
		attemptOwners := map[string][]string{}
		for _, call := range calls {
			if rec := findToolCallByNonce(recent, call); rec != nil && rec.RequestID != "" {
				attemptOwners[rec.RequestID] = append(attemptOwners[rec.RequestID], call.Nonce)
			}
		}
		// Every listed tool_call row counts, not only each call's newest: an
		// older row (of another call or none) carrying a call's attempt id
		// means two attempts share it, even when the filtered lookup omits it.
		for _, call := range calls {
			// The upstream tool_call row, not a wrapper (call_tool_*,
			// internal_tool_call) that carries the same arguments.
			rec := findToolCallByNonce(recent, call)
			if rec == nil {
				res.Missing = append(res.Missing, call.Nonce)
				continue
			}
			if rec.RequestID == "" {
				res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("nonce %s: empty request_id", call.Nonce))
				continue
			}
			// The lookups below must return this very record, found by its id.
			if rec.ID == "" {
				res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("nonce %s: activity record has no id", call.Nonce))
				continue
			}
			if owners := attemptOwners[rec.RequestID]; len(owners) > 1 {
				res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("nonce %s: request_id %s is the attempt id of every one of nonces %v", call.Nonce, rec.RequestID, owners))
				markDup(call.Nonce)
				continue
			}
			if dup := otherToolCallWithRequestID(recent, rec); dup != nil {
				res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("nonce %s: request_id %s is also carried by listed tool_call row %s", call.Nonce, rec.RequestID, dup.ID))
				markDup(call.Nonce)
				continue
			}
			// The call's older listed rows (retries) must not share an
			// attempt id with any other listed tool_call row either: among
			// themselves, another call's rows, or rows of no issued call.
			if a, b := listedRowSharingAttemptID(recent, call); a != nil {
				res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("nonce %s: listed tool_call rows %s and %s share request_id %s", call.Nonce, a.ID, b.ID, a.RequestID))
				markDup(call.Nonce)
				continue
			}
			// An MCP attempt id is minted by the dispatch, never the probe
			// header (checked here too: the probe may have run before the row
			// was written).
			if call.Via == "mcp" && call.HeaderRequestID != "" && rec.RequestID == call.HeaderRequestID {
				res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("MCP nonce %s: request_id is the probe header %s", call.Nonce, call.HeaderRequestID))
				continue
			}
			if call.Via != "rest" && rec.TransportRequestID != "" {
				res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("MCP nonce %s: row carries transport_request_id %s, but /mcp records none", call.Nonce, rec.TransportRequestID))
				continue
			}
			if call.Via == "mcp" && call.HeaderRequestID != "" {
				// The call_tool_* wrapper is written by its own event: wait
				// for it (it shares the attempt id), so the probe below runs
				// once both rows can be seen, and it must not carry the header.
				all, err := activityByRequestID(pollCtx, c, rec.RequestID, true)
				observed = append(observed, all...)
				if timedOut(err) {
					return deadlineFailure("waiting for the call_tool_* row of MCP nonce " + call.Nonce)
				}
				// The rows read count for the shared-attempt check even when
				// the lookup is incomplete.
				if dup := otherToolCallWithRequestID(all, rec); dup != nil {
					res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("MCP nonce %s: request_id %s is also carried by tool_call row %s", call.Nonce, rec.RequestID, dup.ID))
					markDup(call.Nonce)
					continue
				}
				if a, b := toolCallsSharingAttemptID(all); a != nil {
					res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("MCP nonce %s: tool_call rows %s and %s share request_id %s", call.Nonce, a.ID, b.ID, a.RequestID))
					markDup(call.Nonce)
					continue
				}
				if errors.Is(err, errLookupIncomplete) {
					res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("MCP nonce %s: %v", call.Nonce, err))
					continue
				}
				if err != nil {
					return nil, err
				}
				if !allCarryRequestID(all, rec.RequestID) {
					res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("MCP nonce %s: ?request_id=%s returned rows that carry neither the id as request_id nor as transport_request_id", call.Nonce, rec.RequestID))
					continue
				}
				// The wrapper-inclusive answer must hold the call's own row as
				// the default lookups do: the nonce-bearing tool_call with its
				// attempt id and no transport id (none on /mcp).
				if got := findByRecordID(all, rec.ID); got == nil || got.Type != "tool_call" || !echoArgumentIs(got, call) || got.RequestID != rec.RequestID || got.TransportRequestID != "" {
					res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("MCP nonce %s: ?request_id=%s&include_call_tool=true does not return the call's tool_call row %s as listed", call.Nonce, rec.RequestID, rec.ID))
					continue
				}

				wrapper := findCallToolWrapperByNonce(all, call.Nonce)
				if wrapper == nil {
					res.Missing = append(res.Missing, call.Nonce+" (call_tool_* row)")
					continue
				}
				if wrapper.ID == "" || wrapper.ID == rec.ID {
					res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("MCP nonce %s: call_tool_* row has no record id of its own (%q)", call.Nonce, wrapper.ID))
					continue
				}
				if wrapper.RequestID != rec.RequestID {
					res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("MCP nonce %s: call_tool_* row has request_id %q, want the call's attempt id %s", call.Nonce, wrapper.RequestID, rec.RequestID))
					continue
				}
				if wrapper.TransportRequestID != "" {
					res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("MCP nonce %s: call_tool_* row carries transport_request_id %s, but /mcp records none", call.Nonce, wrapper.TransportRequestID))
					continue
				}
				// Probe again now both rows exist: the first probe may have
				// run on an empty log, where a filter that ignores an
				// unmatched id cannot show itself.
				byHeader, err := activityByRequestID(pollCtx, c, call.HeaderRequestID, true)
				if timedOut(err) {
					return deadlineFailure("probing MCP header " + call.HeaderRequestID)
				}
				// The probe's rows count for the shared-attempt accounting,
				// which runs before either failure below is returned, so the
				// report does not count a call they refuse as resolved.
				observed = append(observed, byHeader...)
				// Only a complete, empty answer passes: matches it did not
				// read may be the header.
				if errors.Is(err, errLookupIncomplete) {
					reconcileObserved()
					// An answer that finished after the deadline still fails
					// the check, but the counts are the last completed pass's.
					if pollCtx.Err() != nil || (timeout > 0 && !invariantNow().Before(deadline)) {
						useLastPass()
					}
					return res, fmt.Errorf("activity invariant failed: MCP probe header %s: %v; /mcp must not record X-Request-Id", call.HeaderRequestID, err)
				}
				if err != nil {
					// A failure that finished after the deadline reports the
					// last completed pass, with the error itself.
					if pollCtx.Err() != nil || (timeout > 0 && !invariantNow().Before(deadline)) {
						useLastPass()
						return res, err
					}
					return nil, err
				}
				// Any row at all fails the invariant outright, as in the first
				// probe: a later empty answer cannot undo a recorded header.
				// The call's own rows are named for the report.
				if len(byHeader) > 0 {
					what := "none of them the echo call's"
					if findByNonce(byHeader, call.Nonce) != nil || findByRecordID(byHeader, rec.ID) != nil || findByRecordID(byHeader, wrapper.ID) != nil {
						what = "the echo call's own row among them"
					}
					reconcileObserved()
					// An answer that finished after the deadline still fails
					// the check, but the counts are the last completed pass's.
					if pollCtx.Err() != nil || (timeout > 0 && !invariantNow().Before(deadline)) {
						useLastPass()
					}
					return res, fmt.Errorf("activity invariant failed: MCP probe header %s: ?request_id= returned %d row(s) (%s); /mcp must not record X-Request-Id", call.HeaderRequestID, len(byHeader), what)
				}
			}
			if call.Via == "rest" {
				if call.HeaderRequestID == "" {
					res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("REST nonce %s: no X-Request-Id recorded", call.Nonce))
					continue
				}
				// The ordinary list shows the same transport id the filtered
				// answers do.
				if rec.TransportRequestID != call.HeaderRequestID {
					res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("REST nonce %s: listed row carries transport_request_id %q, want %s", call.Nonce, rec.TransportRequestID, call.HeaderRequestID))
					continue
				}
				byHeader, err := activityByRequestID(pollCtx, c, call.HeaderRequestID, false)
				observed = append(observed, byHeader...)
				if timedOut(err) {
					return deadlineFailure("looking up REST X-Request-Id " + call.HeaderRequestID)
				}
				if dup := otherToolCallWithRequestID(byHeader, rec); dup != nil {
					res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("REST nonce %s: request_id %s is also carried by tool_call row %s", call.Nonce, rec.RequestID, dup.ID))
					markDup(call.Nonce)
					continue
				}
				// Any two rows of the answer, not only ones sharing the
				// listed row's id (say, two older retries of this call).
				if a, b := toolCallsSharingAttemptID(byHeader); a != nil {
					res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("REST nonce %s: tool_call rows %s and %s share request_id %s", call.Nonce, a.ID, b.ID, a.RequestID))
					markDup(call.Nonce)
					continue
				}
				if errors.Is(err, errLookupIncomplete) {
					res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("REST nonce %s: %v", call.Nonce, err))
					continue
				}
				if err != nil {
					return nil, err
				}
				// The row must carry the header id as its transport id: a
				// filter that ignored ?request_id= would return it anyway.
				// Its request_id must stay the attempt id the dispatch
				// minted, the one the unfiltered list shows: a row with the
				// header in both fields, or none, lost it.
				// It must also be the very record found by nonce, not another
				// row that happens to repeat its fields.
				if hit := findByRecordID(byHeader, rec.ID); hit == nil || hit.Type != "tool_call" || !echoArgumentIs(hit, call) || hit.TransportRequestID != call.HeaderRequestID || hit.RequestID == call.HeaderRequestID || hit.RequestID != rec.RequestID || !allCarryRequestID(byHeader, call.HeaderRequestID) {
					res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("REST X-Request-Id %s: no activity record", call.HeaderRequestID))
					continue
				}
			}
			byID, err := activityByRequestID(pollCtx, c, rec.RequestID, false)
			observed = append(observed, byID...)
			if timedOut(err) {
				return deadlineFailure("looking up request id " + rec.RequestID)
			}
			// The attempt id names one tool_call row: another one carrying it
			// as its own request_id (say, an older row of another call) means
			// two attempts share it, also in an incomplete answer.
			if dup := otherToolCallWithRequestID(byID, rec); dup != nil {
				res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("nonce %s: request_id %s is also carried by tool_call row %s", call.Nonce, rec.RequestID, dup.ID))
				markDup(call.Nonce)
				continue
			}
			if a, b := toolCallsSharingAttemptID(byID); a != nil {
				res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("nonce %s: tool_call rows %s and %s share request_id %s", call.Nonce, a.ID, b.ID, a.RequestID))
				markDup(call.Nonce)
				continue
			}
			if errors.Is(err, errLookupIncomplete) {
				res.Unresolvable = append(res.Unresolvable, fmt.Sprintf("nonce %s: %v", call.Nonce, err))
				continue
			}
			if err != nil {
				return nil, err
			}
			// The answer must hold the very record found by nonce, not only a
			// companion row (e.g. a policy_decision) sharing its request_id,
			// and that record must read the same there: its attempt id, and
			// the transport id its door records (none on /mcp).
			wantTransport := ""
			if call.Via == "rest" {
				wantTransport = call.HeaderRequestID
			}
			if got := findByRecordID(byID, rec.ID); got == nil || got.Type != "tool_call" || !echoArgumentIs(got, call) || got.RequestID != rec.RequestID || got.TransportRequestID != wantTransport || !allCarryRequestID(byID, rec.RequestID) {
				res.Unresolvable = append(res.Unresolvable, rec.RequestID)
				continue
			}
			res.Resolved++
			resolvedNonces[call.Nonce] = true
		}
		reconcileObserved()
		// A pass that finished after the deadline (or a cancellation) is not
		// accepted, even when its last response arrived in time. The deadline
		// is read first, so a cancellation that lands while it is read (and
		// so also ends pollCtx) is still reported as the caller's.
		expired := pollCtx.Err() != nil || (timeout > 0 && !invariantNow().Before(deadline))
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		if expired {
			return deadlineFailure("finishing a polling pass")
		}
		if dupThisPass {
			return res, fmt.Errorf("activity invariant failed: two attempts share one request_id (unresolvable: %v)", res.Unresolvable)
		}
		if len(res.Missing) == 0 && len(res.Unresolvable) == 0 {
			if res.CorrelationMode != "header" && restCalls > 0 {
				// Verified above: every REST call correlated by its header,
				// even when the probe ran before a REST row was persisted.
				res.Limitation = fmt.Sprintf(
					"%d/%d REST calls correlated by X-Request-Id; MCP calls carry no X-Request-Id "+
						"(%d/%d header lookups matched in the first probe), so they are correlated by argument nonce "+
						"and the core-recorded request id", restCalls, restCalls, headerHits, len(calls))
			}
			return res, nil
		}
		last = &activityCheckResult{
			Missing:      append([]string(nil), res.Missing...),
			Unresolvable: append([]string(nil), res.Unresolvable...),
			Resolved:     res.Resolved,
		}
		if time.Now().After(deadline) {
			return res, fmt.Errorf("activity invariant failed: %d/%d calls resolved (missing nonces: %v; unresolvable request ids: %v)",
				res.Resolved, len(calls), res.Missing, res.Unresolvable)
		}
		// One branch: pollCtx ends with the caller's context too, so a
		// cancellation is told apart from the deadline by ctx itself.
		select {
		case <-pollCtx.Done():
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			return deadlineFailure("waiting between polling passes")
		case <-time.After(2 * time.Second):
		}
	}
}

// toolCallsSharingAttemptID returns two distinct tool_call rows of recs with
// the same non-empty request_id, or nils.
func toolCallsSharingAttemptID(recs []activityRecord) (*activityRecord, *activityRecord) {
	byAttempt := map[string]*activityRecord{}
	for i := range recs {
		r := &recs[i]
		if r.Type != "tool_call" || r.RequestID == "" {
			continue
		}
		if first, ok := byAttempt[r.RequestID]; ok && first.ID != r.ID {
			return first, r
		}
		byAttempt[r.RequestID] = r
	}
	return nil, nil
}

// otherToolCallWithRequestID returns a tool_call row other than rec whose own
// request_id is rec's.
func otherToolCallWithRequestID(recs []activityRecord, rec *activityRecord) *activityRecord {
	for i := range recs {
		r := &recs[i]
		if r.Type == "tool_call" && r.RequestID == rec.RequestID && r.ID != rec.ID {
			return r
		}
	}
	return nil
}

// invariantNow is the activity invariant's clock (a test seam for the
// end-of-pass deadline check).
var invariantNow = time.Now

// includeCallTool also returns the call_tool_* wrapper rows the default list
// hides (include_call_tool=true).
// It pages through every match (up to requestIDLookupPages pages of 100), so
// a row past the first page is still seen.
func activityByRequestID(ctx context.Context, c *Client, requestID string, includeCallTool bool) ([]activityRecord, error) {
	const pageSize = 100
	var all []activityRecord
	// seen holds the first copy of each matching record, by record id.
	seen := map[string]activityRecord{}
	lastTotal := -1
	for page := 0; page < requestIDLookupPages; page++ {
		q := url.Values{}
		q.Set("request_id", requestID)
		q.Set("limit", strconv.Itoa(pageSize))
		q.Set("offset", strconv.Itoa(page*pageSize))
		if includeCallTool {
			q.Set("include_call_tool", "true")
		}
		recs, total, err := c.activitiesStrict(ctx, q)
		// A page with a malformed element still hands over its decodable
		// rows; they are scanned below before the lookup is reported
		// incomplete, so the callers' checks see them.
		var pageErr error
		if err != nil {
			if !errors.Is(err, errLookupIncomplete) || recs == nil {
				return all, err
			}
			pageErr = err
		}
		// Matching rows are counted once by record id, so a page that
		// repeats rows cannot make the answer look complete. A row that does
		// not carry the id is always kept (never deduplicated), so the
		// callers' every-row-carries-the-id checks see it; a second copy of
		// a record that differs in any field (an id, its type …) is a
		// conflict, kept for the callers' checks.
		added := 0
		for _, r := range recs {
			if !carriesRequestID(&r, requestID) {
				all = append(all, r)
				continue
			}
			// These make the answer incomplete, but the rest of the page is
			// still scanned (and kept) first.
			if r.ID == "" {
				all = append(all, r)
				if pageErr == nil {
					pageErr = fmt.Errorf("%w: ?request_id=%s returned a row without a record id", errLookupIncomplete, requestID)
				}
				continue
			}
			if first, ok := seen[r.ID]; ok {
				if !reflect.DeepEqual(first, r) {
					all = append(all, r)
					if pageErr == nil {
						pageErr = fmt.Errorf("%w: ?request_id=%s returned conflicting copies of record %s", errLookupIncomplete, requestID, r.ID)
					}
				}
				continue
			}
			seen[r.ID] = r
			all = append(all, r)
			added++
		}
		if pageErr != nil {
			return all, pageErr
		}
		// A total that shrank between pages leaves the offsets unreliable
		// (this page's rows are kept, for the callers' checks).
		if lastTotal >= 0 && total < lastTotal {
			return all, fmt.Errorf("%w: ?request_id=%s reported %d matches, then %d", errLookupIncomplete, requestID, lastTotal, total)
		}
		lastTotal = total
		// A page with rows but nothing new made no progress, whatever the
		// total says.
		if len(recs) > 0 && added == 0 {
			return all, fmt.Errorf("%w: ?request_id=%s reported %d matches, %d distinct rows read", errLookupIncomplete, requestID, total, len(seen))
		}
		// More distinct matches than the reported total contradicts it.
		if len(seen) > total {
			return all, fmt.Errorf("%w: ?request_id=%s reported %d matches but returned %d distinct rows", errLookupIncomplete, requestID, total, len(seen))
		}
		if len(seen) == total {
			return all, nil
		}
		// Matches remain but this page ended the answer (short or empty).
		if len(recs) < pageSize {
			return all, fmt.Errorf("%w: ?request_id=%s reported %d matches, %d distinct rows read", errLookupIncomplete, requestID, total, len(seen))
		}
	}
	return all, fmt.Errorf("%w: ?request_id=%s matched more than %d rows", errLookupIncomplete, requestID, len(seen))
}

// errLookupIncomplete marks a request-id lookup whose rows are not the whole
// answer: cut at its page bound while matches remained, paged inconsistently,
// or answered with something that is not an activity list.
var errLookupIncomplete = errors.New("lookup incomplete")

// requestIDLookupPages bounds how far activityByRequestID pages.
const requestIDLookupPages = 20

// recentToolActivityPages bounds how far back recentToolActivities pages.
const recentToolActivityPages = 20

// recentToolActivities pages the tool_call rows, newest first, until every
// call's nonce has its row, a short page ends the list, or the bound is
// reached. The API caps a page at 100 rows, so newer traffic cannot push a
// persisted call out of view.
func recentToolActivities(ctx context.Context, c *Client, calls []issuedCall) ([]activityRecord, error) {
	const pageSize = 100
	var all []activityRecord
	for page := 0; page < recentToolActivityPages; page++ {
		q := url.Values{}
		q.Set("type", "tool_call")
		q.Set("limit", strconv.Itoa(pageSize))
		q.Set("offset", strconv.Itoa(page*pageSize))
		recs, total, err := c.activities(ctx, q)
		if err != nil {
			return nil, err
		}
		all = append(all, recs...)
		if len(recs) < pageSize || (page+1)*pageSize >= total || everyCallListed(all, calls) {
			break
		}
	}
	return all, nil
}

func everyCallListed(recs []activityRecord, calls []issuedCall) bool {
	for _, call := range calls {
		if findToolCallByNonce(recs, call) == nil {
			return false
		}
	}
	return true
}

// findToolCallByNonce locates the tool_call record whose arguments embed the
// nonce: the canonical row of the upstream call.
// listedRowSharingAttemptID returns a tool_call row of recs whose echo
// argument is the call's nonce (the call or one of its retries, not a row
// that only mentions it) and another tool_call row of recs with the same
// non-empty request_id, or nils.
func listedRowSharingAttemptID(recs []activityRecord, call issuedCall) (*activityRecord, *activityRecord) {
	for i := range recs {
		r := &recs[i]
		if r.Type != "tool_call" || r.RequestID == "" || !echoArgumentIs(r, call) {
			continue
		}
		if dup := otherToolCallWithRequestID(recs, r); dup != nil {
			return r, dup
		}
	}
	return nil, nil
}

// findToolCallByNonce returns the first tool_call row whose echo argument is
// the nonce: a row that only mentions it elsewhere (a diagnostic argument) is
// not the call, so it neither selects the row nor ends the list scan.
func findToolCallByNonce(recs []activityRecord, call issuedCall) *activityRecord {
	for i := range recs {
		if recs[i].Type == "tool_call" && echoArgumentIs(&recs[i], call) {
			return &recs[i]
		}
	}
	return nil
}

// findCallToolWrapperByNonce locates the call_tool_* wrapper row (an
// internal_tool_call) whose arguments embed the nonce.
func findCallToolWrapperByNonce(recs []activityRecord, nonce string) *activityRecord {
	for i := range recs {
		if recs[i].Type == "internal_tool_call" && strings.HasPrefix(recs[i].ToolName, "call_tool_") && activityMatchesNonce(&recs[i], nonce) {
			return &recs[i]
		}
	}
	return nil
}

// findByNonce locates any activity record whose arguments embed the nonce.
func findByNonce(recs []activityRecord, nonce string) *activityRecord {
	for i := range recs {
		if activityMatchesNonce(&recs[i], nonce) {
			return &recs[i]
		}
	}
	return nil
}

// carriesRequestID reports whether a row holds id as its attempt id or as the
// X-Request-Id of the REST request that wrote it.
func carriesRequestID(rec *activityRecord, id string) bool {
	return id != "" && (rec.RequestID == id || rec.TransportRequestID == id)
}

// findByRecordID returns the activity record with id from recs, or nil.
func findByRecordID(recs []activityRecord, id string) *activityRecord {
	for i := range recs {
		if recs[i].ID == id {
			return &recs[i]
		}
	}
	return nil
}

// allCarryRequestID reports whether every row ?request_id=<id> returned holds
// id in one of the two fields the filter matches. A door that ignored the
// filter would answer with unrelated rows too.
func allCarryRequestID(recs []activityRecord, id string) bool {
	for i := range recs {
		if !carriesRequestID(&recs[i], id) {
			return false
		}
	}
	return true
}

// echoArgumentIs reports whether the row's echo argument is exactly the
// call's nonce: the argument key its cell's echo tool takes (text, or message
// on the oauth cell), at the top level or under the args object some
// recorders nest it in. The call's own tool_call row, unlike a wrapper, holds
// it there, and no other argument counts.
func echoArgumentIs(rec *activityRecord, call issuedCall) bool {
	key := toolsForCell(call.Cell).EchoArg
	holders := []map[string]any{rec.Arguments}
	if nested, ok := rec.Arguments["args"].(map[string]any); ok {
		holders = append(holders, nested)
	}
	for _, h := range holders {
		if v, ok := h[key].(string); ok && v == call.Nonce {
			return true
		}
	}
	return false
}

func activityMatchesNonce(rec *activityRecord, nonce string) bool {
	if rec.Arguments == nil {
		return false
	}
	raw, err := json.Marshal(rec.Arguments)
	if err != nil {
		return false
	}
	return strings.Contains(string(raw), nonce)
}

// ============================================================================
// FR-012 — counters must move under traffic
// ============================================================================

// takeCounterSnapshot reads the pinned counters. The telemetry payload may
// legitimately be unavailable (503) when the telemetry service is absent;
// that is recorded, not fatal.
func takeCounterSnapshot(ctx context.Context, c *Client) (*counterSnapshot, error) {
	snap := &counterSnapshot{TakenAt: time.Now().UTC()}
	ts, err := c.tokenStats(ctx)
	if err != nil {
		return nil, fmt.Errorf("token stats snapshot: %w", err)
	}
	snap.TokensToolListSize = ts.TotalServerToolListSize
	snap.TokensSaved = ts.SavedTokens

	u, err := c.usage(ctx)
	if err != nil {
		return nil, fmt.Errorf("usage snapshot: %w", err)
	}
	for _, t := range u.Tools {
		snap.UsageCalls += t.Calls
	}

	tp, available, err := c.telemetry(ctx)
	if err != nil {
		return nil, fmt.Errorf("telemetry snapshot: %w", err)
	}
	snap.TelemetryAvailable = available
	if available {
		for _, v := range tp.BuiltinToolCalls {
			snap.TelemetryBuiltin += v
		}
	}
	return snap, nil
}

// checkCountersMoved asserts FR-012 against the baseline snapshot taken at
// core boot (before the matrix upstreams connected and before any traffic):
//
//   - /api/v1/stats/tokens: total_server_tool_list_size must strictly
//     increase (five upstreams were indexed after the baseline);
//   - /api/v1/activity/usage: the per-tool call total must strictly increase
//     (matrix traffic); the usage aggregate is actor-owned and asynchronous,
//     so the check polls until movement or timeout;
//   - /api/v1/telemetry/payload: pinned to builtin_tool_calls only — pure
//     in-process counters that move with call_tool_*/retrieve_tools traffic
//     regardless of whether heartbeat SENDING is enabled. Network-dependent
//     fields are deliberately excluded. If the telemetry service is unavailable
//     (503) at the boot baseline, that sub-check is recorded as skipped with a
//     reason (FR-004 environment skip). If it is healthy at the baseline but
//     disappears under matrix traffic, that is a regression and the sub-check
//     FAILS rather than being masked as a skip.
func checkCountersMoved(ctx context.Context, c *Client, before *counterSnapshot, timeout time.Duration) ([]gatereport.Step, *counterSnapshot, error) {
	if before == nil {
		return nil, nil, fmt.Errorf("no baseline counter snapshot recorded by the matrix run")
	}
	deadline := time.Now().Add(timeout)
	var after *counterSnapshot
	var err error
	for {
		after, err = takeCounterSnapshot(ctx, c)
		if err != nil {
			return nil, nil, err
		}
		// The telemetry sub-check only skips when telemetry was unavailable at
		// the baseline (no reference point). If it was available at baseline we
		// must wait for it to actually move — a mid-run disappearance is a
		// regression, not a reason to stop polling early.
		telemetryMoved := !before.TelemetryAvailable ||
			(after.TelemetryAvailable && after.TelemetryBuiltin > before.TelemetryBuiltin)
		moved := after.TokensToolListSize > before.TokensToolListSize &&
			after.UsageCalls > before.UsageCalls &&
			telemetryMoved
		if moved || time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, after, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}

	var steps []gatereport.Step
	var failures []string
	addStep := func(name string, ok bool, detail string) {
		st := gatereport.Step{Name: name, Status: gatereport.StatusPass, Reason: detail}
		if !ok {
			st.Status = gatereport.StatusFail
			failures = append(failures, name+": "+detail)
		}
		steps = append(steps, st)
	}

	addStep("tokens-strictly-increase",
		after.TokensToolListSize > before.TokensToolListSize,
		fmt.Sprintf("total_server_tool_list_size %d -> %d", before.TokensToolListSize, after.TokensToolListSize))
	addStep("usage-calls-strictly-increase",
		after.UsageCalls > before.UsageCalls,
		fmt.Sprintf("usage call total %d -> %d", before.UsageCalls, after.UsageCalls))

	switch {
	case !before.TelemetryAvailable:
		// Telemetry was already unavailable at the boot baseline: this
		// environment has telemetry disabled, so there is nothing to assert
		// (FR-004 environment skip).
		steps = append(steps, gatereport.Step{
			Name:   "telemetry-builtin-tool-calls-increase",
			Status: gatereport.StatusSkipped,
			Reason: "telemetry payload unavailable (503) at baseline — telemetry service disabled in this environment; counter not asserted",
		})
	case after.TelemetryAvailable:
		addStep("telemetry-builtin-tool-calls-increase",
			after.TelemetryBuiltin > before.TelemetryBuiltin,
			fmt.Sprintf("builtin_tool_calls total %d -> %d", before.TelemetryBuiltin, after.TelemetryBuiltin))
	default:
		// Telemetry was healthy at the baseline but the endpoint went
		// unavailable (503) under matrix traffic — a real regression, not an
		// environment skip. Fail rather than mask it.
		addStep("telemetry-builtin-tool-calls-increase", false,
			fmt.Sprintf("telemetry payload became unavailable after a healthy baseline (builtin_tool_calls baseline %d) — endpoint regressed under matrix traffic", before.TelemetryBuiltin))
	}

	if len(failures) > 0 {
		return steps, after, fmt.Errorf("flat counters under traffic: %s", strings.Join(failures, "; "))
	}
	return steps, after, nil
}

// ============================================================================
// FR-013 — quarantine + approval end-to-end (Spec 032)
// ============================================================================

type quarantineFlowDeps struct {
	FixtureBinary string
	WorkDir       string
	ServerName    string
	// timeouts, overridable in tests
	AppearTimeout  time.Duration
	ConnectTimeout time.Duration
}

// quarantineFixtureAddRequest builds the POST /api/v1/servers body for the
// quarantine-flow fixture.
//
// Isolation is opted out PER SERVER: this fixture runs a host binary and the
// matrix run may have global docker isolation enabled for the docker cell, so
// without the opt-out the docker cell would wrap the host path in a container
// and the fixture would never start.
//
// Extracted so the wire shape is unit-testable: `isolation.enabled` is
// read-only on writes (GH #1142) and a body carrying it is answered with 400,
// which would fail add-server and every invariant downstream of it.
func quarantineFixtureAddRequest(serverName, binPath string) addServerRequest {
	enabled, isolate := true, false
	return addServerRequest{
		Name:      serverName,
		Command:   binPath,
		Args:      []string{"--transport", "stdio"},
		Protocol:  "stdio",
		Enabled:   &enabled,
		Isolation: &isolationRequest{EnabledOverride: &isolate},
	}
}

// checkQuarantineFlow adds a fresh stdio fixture server mid-run via the
// management API and asserts the full Spec 032 lifecycle:
//
//  1. the server lands in quarantine (a pre-approved server FAILS the check);
//  2. tool calls are blocked while quarantined;
//  3. unquarantine + tool approval succeed;
//  4. a post-approval call round-trips.
//
// The fixture binary is copied to a unique path so cleanup can never touch
// other processes.
func checkQuarantineFlow(ctx context.Context, c *Client, deps quarantineFlowDeps) (steps []gatereport.Step, cleanup func(), err error) {
	if deps.ServerName == "" {
		deps.ServerName = "gate-fresh-" + randomNonce()[:6]
	}
	if deps.AppearTimeout == 0 {
		deps.AppearTimeout = 30 * time.Second
	}
	if deps.ConnectTimeout == 0 {
		deps.ConnectTimeout = 60 * time.Second
	}
	binPath := filepath.Join(deps.WorkDir, "bin", "mcpfixture-"+deps.ServerName)
	if err := copyFile(deps.FixtureBinary, binPath); err != nil {
		return nil, func() {}, fmt.Errorf("copy fixture for fresh server: %w", err)
	}
	cleanup = func() {
		ctx := context.Background()
		_ = c.removeServer(ctx, deps.ServerName)
		_, _ = killByPattern(binPath)
	}

	step := func(name string, fn func() error) error {
		start := time.Now()
		stepErr := fn()
		s := gatereport.Step{Name: name, Status: gatereport.StatusPass, DurationMS: time.Since(start).Milliseconds()}
		if stepErr != nil {
			s.Status = gatereport.StatusFail
			s.Reason = stepErr.Error()
		}
		steps = append(steps, s)
		if stepErr != nil {
			return fmt.Errorf("step %s: %w", name, stepErr)
		}
		return nil
	}

	// Add WITHOUT an explicit quarantined value: the default path must land
	// the server in quarantine (issue #370 semantics).
	if err := step("add-server", func() error {
		return c.addServer(ctx, quarantineFixtureAddRequest(deps.ServerName, binPath))
	}); err != nil {
		return steps, cleanup, err
	}

	if err := step("enters-quarantine", func() error {
		deadline := time.Now().Add(deps.AppearTimeout)
		for time.Now().Before(deadline) {
			if err := ctx.Err(); err != nil {
				return err
			}
			srv, err := c.server(ctx, deps.ServerName)
			if err == nil && srv != nil {
				if !srv.Quarantined {
					return fmt.Errorf("server %s was NOT quarantined on add (quarantine transition not observed — pre-approved servers must fail this invariant)", deps.ServerName)
				}
				return nil
			}
			time.Sleep(time.Second)
		}
		return fmt.Errorf("server %s never appeared after add", deps.ServerName)
	}); err != nil {
		return steps, cleanup, err
	}

	if err := step("call-blocked-while-quarantined", func() error {
		text, callErr := c.callToolREST(ctx, deps.ServerName+":echo", map[string]any{"text": "must-not-execute"}, "")
		if callErr != nil {
			// An error surface is also a valid block.
			return nil
		}
		// The block response is the structured security payload with
		// status QUARANTINED_SERVER_BLOCKED. It legitimately echoes the
		// requested tool name and args back (requestedArgs), so the check
		// keys on the status marker, not on argument absence. A successful
		// execution would instead return the fixture's {"echo":{...}} with
		// no such marker.
		if strings.Contains(text, "QUARANTINED_SERVER_BLOCKED") {
			return nil
		}
		return fmt.Errorf("tool call was NOT blocked while quarantined: %s", truncateStr(text, 200))
	}); err != nil {
		return steps, cleanup, err
	}

	if err := step("approve", func() error {
		if err := c.unquarantineServer(ctx, deps.ServerName); err != nil {
			return fmt.Errorf("unquarantine: %w", err)
		}
		// Wait for the server to connect, then approve its tools (Spec 032
		// tool-level baseline).
		deadline := time.Now().Add(deps.ConnectTimeout)
		for time.Now().Before(deadline) {
			if err := ctx.Err(); err != nil {
				return err
			}
			srv, err := c.server(ctx, deps.ServerName)
			if err == nil && srv != nil && srv.Connected && srv.ToolCount >= 2 {
				return c.approveAllTools(ctx, deps.ServerName)
			}
			time.Sleep(time.Second)
		}
		return fmt.Errorf("server %s did not connect within %s after unquarantine", deps.ServerName, deps.ConnectTimeout)
	}); err != nil {
		return steps, cleanup, err
	}

	if err := step("post-approval-call", func() error {
		nonce := "gate-fresh-" + randomNonce()
		deadline := time.Now().Add(deps.ConnectTimeout)
		var lastErr error
		for time.Now().Before(deadline) {
			if err := ctx.Err(); err != nil {
				return err
			}
			text, callErr := c.callToolREST(ctx, deps.ServerName+":echo", map[string]any{"text": nonce}, "")
			if callErr == nil && strings.Contains(text, nonce) {
				return nil
			}
			if callErr != nil {
				lastErr = callErr
			} else {
				lastErr = fmt.Errorf("response missing nonce: %s", truncateStr(text, 200))
			}
			time.Sleep(2 * time.Second)
		}
		return fmt.Errorf("post-approval call did not round-trip: %v", lastErr)
	}); err != nil {
		return steps, cleanup, err
	}

	return steps, cleanup, nil
}

// ============================================================================
// shared: search assertion used by the upgrade check (FR-014)
// ============================================================================

// assertSearchHasResults verifies /api/v1/index/search returns at least one
// result for the query, containing wantSubstring in a tool name; polls until
// timeout (index open is asynchronous at startup). Fails on corrupted or
// absent indexes.
func assertSearchHasResults(ctx context.Context, c *Client, query, wantSubstring string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastDetail string
	for {
		resp, err := c.searchIndex(ctx, query, 20)
		if err == nil && len(resp.Results) > 0 {
			if wantSubstring == "" {
				return nil
			}
			for _, r := range resp.Results {
				if strings.Contains(r.Tool.Name, wantSubstring) || strings.Contains(r.Tool.ServerName, wantSubstring) {
					return nil
				}
			}
			lastDetail = fmt.Sprintf("%d results but none matched %q", len(resp.Results), wantSubstring)
		} else if err != nil {
			lastDetail = err.Error()
		} else {
			lastDetail = "0 results"
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("index search %q returned no usable results after %s: %s", query, timeout, lastDetail)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}
