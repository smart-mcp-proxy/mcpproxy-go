package autoroute

import "slices"

// The projections of FR-021: what each kind of caller is shown of the verdicts.

// States of a projection. When the shown session was served a fallback, the
// state is that fallback's reason instead.
const (
	// StateDecided: Decision is the verdict in force.
	StateDecided = "decided"
	// StateNoSession: no session initialized on an auto-routed endpoint yet.
	StateNoSession = "no_session_evaluated"
	// StateNoRetained: the unscoped verdict expired; Decision is historical.
	StateNoRetained = "no_retained_verdict"
	// StateNoUnscoped: only scoped sessions connected; Decision is the most
	// recent of theirs.
	StateNoUnscoped = "no_unscoped_verdict"
	// StateNoCurrentAuthorized: there is no record for the caller's present
	// authorization. It is the one answer a scoped caller gets without a
	// record, so it does not tell whether anyone else connected.
	StateNoCurrentAuthorized = "no_current_authorized_verdict"
)

// Decision is the record a projection shows.
type Decision struct {
	Record
	// Historical marks a record that expired and is kept for display only.
	Historical bool `json:"historical,omitempty"`
}

// Projection is what every caller gets.
type Projection struct {
	State    string    `json:"state"`
	Decision *Decision `json:"decision,omitempty"`
}

// AdminView is what only administrators get.
type AdminView struct {
	// OtherScopes counts the live scopes besides the one shown.
	OtherScopes int `json:"other_scopes"`
	// OverriddenByEnvironment: the budget comes from the environment, so an
	// edit of context_budget_tokens is saved without effect.
	OverriddenByEnvironment bool `json:"overridden_by_environment,omitempty"`
	Snapshot
}

// AdminStatus is the administrator projection.
type AdminStatus struct {
	Projection
	AdminView
}

// Status is the `auto_routing` object of GET /api/v1/routing.
type Status struct {
	// Applied reports whether sessions are served the chosen rung.
	Applied      bool `json:"applied"`
	BudgetTokens int  `json:"budget_tokens"`
	Projection
	*AdminView // nil for a scoped caller
}

// Summary is the `auto_routing` object of GET /api/v1/status.
type Summary struct {
	State      string `json:"state"`
	Rung       Rung   `json:"rung,omitempty"`
	Reason     Reason `json:"reason,omitempty"`
	Historical bool   `json:"historical,omitempty"`
	// Decision is the scoped record shown in place of an unscoped one.
	Decision *Decision `json:"decision,omitempty"`
}

// Summary shortens s for the status endpoint.
func (s *Status) Summary() Summary {
	out := Summary{State: s.State}
	if d := s.Decision; d != nil {
		out.Rung, out.Reason, out.Historical = d.Rung, d.Reason, d.Historical
		if s.State == StateNoUnscoped {
			out.Decision = d
		}
	}
	return out
}

func current(rec Record) Projection {
	p := Projection{State: StateDecided, Decision: &Decision{Record: rec}}
	switch rec.Reason {
	case CatalogPending, TokenizerUnavailable, MeasurementError:
		p.State = string(rec.Reason)
	}
	return p
}

// Caller is the projection for one scope: its own record or nothing. A record
// that measured a server the caller no longer reaches is withheld.
func (t *Tracker) Caller(scopeKey string, reaches func(server string) bool) Projection {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(t.now())
	if st := t.scopes[scopeKey]; st != nil && !slices.ContainsFunc(st.servers, func(s string) bool { return !reaches(s) }) {
		return current(st.latest)
	}
	return Projection{State: StateNoCurrentAuthorized}
}

// Admin is the administrator projection: the unscoped verdict, or the nearest
// thing to it, named as what it is.
func (t *Tracker) Admin() AdminStatus {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := AdminStatus{AdminView: AdminView{Snapshot: t.snapshotLocked()}}

	scoped := 0
	var own *Record
	for i := range out.Latest { // newest first
		if out.Latest[i].Scope.Category != ScopeUnscoped {
			scoped++
		} else if own == nil {
			own = &out.Latest[i]
		}
	}
	out.OtherScopes = scoped
	if own != nil {
		out.Projection = current(*own)
		return out
	}
	if b, ok := t.last[Scope{Category: ScopeUnscoped}]; ok {
		out.Projection = Projection{State: StateNoRetained, Decision: &Decision{Record: b.rec, Historical: true}}
		return out
	}
	if scoped > 0 {
		out.Projection = Projection{State: StateNoUnscoped, Decision: &Decision{Record: out.Latest[0]}}
		out.OtherScopes--
		return out
	}
	var newest boundRecord
	for _, b := range t.last {
		if b.seq > newest.seq {
			newest = b
		}
	}
	if newest.seq == 0 {
		out.State = StateNoSession
		return out
	}
	out.Projection = Projection{State: StateNoUnscoped, Decision: &Decision{Record: newest.rec, Historical: true}}
	return out
}
