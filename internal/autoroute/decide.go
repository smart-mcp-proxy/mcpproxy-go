// Package autoroute decides which tool surface a session gets under
// routing_mode "auto" (Spec 104): the richest of three candidates whose real,
// measured tools/list fits a token budget. It is pure state and arithmetic;
// measuring is the caller's job (internal/server/auto_routing.go).
package autoroute

import "time"

// Rung is one of the three candidate surfaces, named as in the Spec 103 bench.
type Rung string

const (
	DirectFull      Rung = "direct_full"
	DirectDeferred  Rung = "direct_deferred"
	RetrieveCompact Rung = "retrieve_compact" // the floor: served when nothing else is eligible
)

// Rungs is the preference order, richest first. It is not a size order.
var Rungs = [3]Rung{DirectFull, DirectDeferred, RetrieveCompact}

// Reason explains a verdict. The last three are fallbacks: nothing was
// measured, the floor is served, and no history is written.
type Reason string

const (
	Fitted               Reason = "fitted"
	HeldByHysteresis     Reason = "held_by_hysteresis"
	BudgetBelowAll       Reason = "budget_below_all"
	CatalogPending       Reason = "catalog_pending"
	TokenizerUnavailable Reason = "tokenizer_unavailable"
	MeasurementError     Reason = "measurement_error"
)

// Reasons is every reason, for those that count them.
var Reasons = [6]Reason{Fitted, HeldByHysteresis, BudgetBelowAll, CatalogPending, TokenizerUnavailable, MeasurementError}

// HysteresisPercent is the fixed band around the budget (FR-007).
const HysteresisPercent = 10

// Scope is the display form of the authorization a verdict was measured for.
// Category is separate from Profile because a profile may be named "unscoped".
type Scope struct {
	Category string `json:"category"`
	Profile  string `json:"profile,omitempty"`
}

const (
	ScopeUnscoped = "unscoped"
	ScopeToken    = "token_scoped"
	ScopeProfile  = "profile"
)

// Candidate is one measured surface. Numbers are nil when unavailable, so a
// missing measurement can never read as zero tokens.
type Candidate struct {
	Rung                Rung   `json:"rung"`
	Tokens              *int   `json:"tokens"`
	UnavailableReason   Reason `json:"unavailable_reason,omitempty"`
	Eligible            bool   `json:"eligible"`
	ListedTools         *int   `json:"listed_tools"`
	ListedServers       *int   `json:"listed_servers"`
	DiscoverableTools   *int   `json:"discoverable_tools"`
	DiscoverableServers *int   `json:"discoverable_servers"`
}

// Int returns a pointer to n, for Candidate's optional numbers.
func Int(n int) *int { return &n }

// Eligibility holds one flag per rung.
type Eligibility struct {
	DirectFull      bool `json:"direct_full"`
	DirectDeferred  bool `json:"direct_deferred"`
	RetrieveCompact bool `json:"retrieve_compact"`
}

func (e Eligibility) of(r Rung) bool {
	switch r {
	case DirectFull:
		return e.DirectFull
	case DirectDeferred:
		return e.DirectDeferred
	default:
		return e.RetrieveCompact
	}
}

// History is what the previous verdict of a scope left behind.
type History struct {
	Rung     Rung
	Eligible Eligibility
}

// Record is the observable explanation of one verdict (FR-020). It carries no
// tool or server name.
type Record struct {
	Rung              Rung         `json:"rung"`
	Reason            Reason       `json:"reason"`
	Held              bool         `json:"held"`
	Candidates        [3]Candidate `json:"candidates"`
	BudgetTokens      int          `json:"budget_tokens"`
	HysteresisPercent int          `json:"hysteresis_percent"`
	Encoding          string       `json:"encoding,omitempty"`
	Scope             Scope        `json:"scope"`
	Revision          string       `json:"revision,omitempty"`
	DecidedAt         time.Time    `json:"decided_at"`
	PreviousRung      Rung         `json:"previous_rung,omitempty"`
	// PriorEligibility is nil when the scope had no history.
	PriorEligibility *Eligibility `json:"prior_eligibility"`
}

// Verdict is the outcome of Decide.
type Verdict struct {
	Rung     Rung
	Reason   Reason
	Held     bool
	Eligible Eligibility
}

// unavailableServerReserve is the room kept for one unavailable-server entry
// in the first tools/list page: what an entry with a typical server name takes
// (Spec 128 SC-003). It is an estimate, a long name takes more. At most
// maxUnavailableServerEntries are listed; the rest is only a count.
const (
	unavailableServerReserve    = 40
	maxUnavailableServerEntries = 20
)

// directSurfaceBudget is the budget a direct surface is judged against.
// Those pages carry _meta.app.mcpproxy/unavailable_servers, which is not part
// of the measured listing and changes when a server goes down. Reserving
// min(reachable, 20) * 40 tokens keeps a short outage from moving the session
// to another surface, and normally keeps the delivered page inside the
// configured budget. Zero means the outcomes are off, so nothing is reserved. A reserve
// at least as large as the budget leaves no room: the surface does not fit.
func directSurfaceBudget(budget, reachableServers int) int {
	if reachableServers < 0 {
		reachableServers = 0
	}
	if reachableServers > maxUnavailableServerEntries {
		reachableServers = maxUnavailableServerEntries
	}
	reserve := reachableServers * unavailableServerReserve
	if reserve >= budget {
		return 0
	}
	return budget - reserve
}

// eligible applies the FR-007 table. tokens is an integer, so comparing with
// the band rounded towards the budget is the same as the exact comparison.
func eligible(tokens, budget int, prior *bool) bool {
	band := budget / (100 / HysteresisPercent)
	switch {
	case prior == nil:
		return tokens <= budget
	case *prior:
		return tokens-budget <= band
	default:
		return tokens < budget-band
	}
}

// Decide picks the first eligible candidate in preference order; the floor is
// unconditional. Every candidate must carry a measurement. The two direct
// surfaces are judged against budget minus the unavailable-server reserve
// (see directSurfaceBudget); the floor is not, because its page has no such
// list. The recorded budget stays the configured one.
func Decide(candidates [3]Candidate, budget int, h *History, reachableServers int) Verdict {
	var ok, plain [3]bool
	for i, c := range candidates {
		var prior *bool
		if h != nil {
			p := h.Eligible.of(c.Rung)
			prior = &p
		}
		limit := budget
		if c.Rung != RetrieveCompact {
			limit = directSurfaceBudget(budget, reachableServers)
		}
		ok[i] = eligible(*c.Tokens, limit, prior)
		plain[i] = *c.Tokens <= limit
	}
	v := Verdict{
		Rung:     first(ok),
		Reason:   Fitted,
		Eligible: Eligibility{DirectFull: ok[0], DirectDeferred: ok[1], RetrieveCompact: ok[2]},
	}
	switch {
	case h != nil && v.Rung == h.Rung && v.Rung != first(plain):
		v.Reason, v.Held = HeldByHysteresis, true
	case v.Rung == RetrieveCompact && plain == [3]bool{}:
		v.Reason = BudgetBelowAll
	}
	return v
}

func first(ok [3]bool) Rung {
	for i, r := range Rungs {
		if ok[i] {
			return r
		}
	}
	return RetrieveCompact
}
