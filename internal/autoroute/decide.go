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
// unconditional. Every candidate must carry a measurement.
func Decide(candidates [3]Candidate, budget int, h *History) Verdict {
	var ok, plain [3]bool
	for i, c := range candidates {
		var prior *bool
		if h != nil {
			p := h.Eligible.of(c.Rung)
			prior = &p
		}
		ok[i] = eligible(*c.Tokens, budget, prior)
		plain[i] = *c.Tokens <= budget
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
