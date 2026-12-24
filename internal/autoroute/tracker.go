package autoroute

import (
	"slices"
	"sync"
	"time"
)

const (
	// historyTTL is how long a scope keeps its verdict and hysteresis after
	// its last session ended.
	historyTTL = 24 * time.Hour
	maxRecent  = 20
)

// Input is one session's measurement. Fallback, when set, says why there is
// none; Candidates and Revision are then ignored.
type Input struct {
	ScopeKey   string // identifies the authorization; never exposed
	Scope      Scope
	Revision   string
	Budget     int
	Encoding   string
	Candidates [3]Candidate
	Fallback   Reason
}

type scopeState struct {
	verdict  *Record // last measured verdict, nil until there is one
	eligible Eligibility
	latest   Record // what the last session of the scope was bound to
	open     int    // sessions still bound
	endedAt  time.Time
	seq      uint64
}

type boundRecord struct {
	rec Record
	seq uint64
}

// Tracker keeps the verdict and hysteresis history of each scope.
type Tracker struct {
	now func() time.Time

	mu     sync.Mutex
	budget int
	scopes map[string]*scopeState
	recent []Record // newest first
	seq    uint64
	// last keeps what each scope label was last bound to, for display after
	// the scope itself expired. It never takes part in a decision.
	last map[Scope]boundRecord
}

// NewTracker returns an empty tracker reading time from now.
func NewTracker(now func() time.Time) *Tracker {
	return &Tracker{now: now, scopes: map[string]*scopeState{}, last: map[Scope]boundRecord{}}
}

// Bind returns the verdict for one new session: the scope's current one while
// its revision is unchanged, a fresh one otherwise. Release undoes it.
func (t *Tracker) Bind(in Input) Record {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.observeBudgetLocked(in.Budget)
	now := t.now()
	t.pruneLocked(now)

	st := t.scopes[in.ScopeKey]
	if st == nil {
		st = &scopeState{}
		t.scopes[in.ScopeKey] = st
	}

	var rec Record
	switch {
	case in.Fallback != "":
		rec = fallbackRecord(in, now)
		// One pending window is one entry, however many sessions hit it.
		if st.seq == 0 || st.latest.Reason != in.Fallback {
			t.rememberLocked(rec)
		}
	case st.verdict != nil && st.verdict.Revision == in.Revision:
		// Identical listings do not mean identical counts: a new tool may only
		// be findable through retrieve_tools.
		for i, c := range in.Candidates {
			v := &st.verdict.Candidates[i]
			v.ListedTools, v.ListedServers = c.ListedTools, c.ListedServers
			v.DiscoverableTools, v.DiscoverableServers = c.DiscoverableTools, c.DiscoverableServers
		}
		rec = *st.verdict
	default:
		rec = decideRecord(in, st, now)
		verdict := rec
		st.verdict = &verdict
		t.rememberLocked(rec)
	}
	t.seq++
	st.latest, st.seq = rec, t.seq
	t.last[rec.Scope] = boundRecord{rec: rec, seq: t.seq}
	st.open++
	return rec
}

// Hold counts one more session on a scope that Bind returned a verdict for.
func (t *Tracker) Hold(scopeKey string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if st := t.scopes[scopeKey]; st != nil {
		st.open++
	}
}

// Release tells that a session of the scope ended.
func (t *Tracker) Release(scopeKey string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if st := t.scopes[scopeKey]; st != nil && st.open > 0 {
		st.open--
		st.endedAt = t.now()
	}
}

func decideRecord(in Input, st *scopeState, now time.Time) Record {
	var h *History
	if st.verdict != nil {
		h = &History{Rung: st.verdict.Rung, Eligible: st.eligible}
	}
	v := Decide(in.Candidates, in.Budget, h)
	rec := newRecord(in, now)
	rec.Rung, rec.Reason, rec.Held = v.Rung, v.Reason, v.Held
	rec.Encoding, rec.Revision, rec.Candidates = in.Encoding, in.Revision, in.Candidates
	for i := range rec.Candidates {
		rec.Candidates[i].Eligible = v.Eligible.of(rec.Candidates[i].Rung)
	}
	if h != nil {
		rec.PreviousRung, rec.PriorEligibility = h.Rung, &h.Eligible
	}
	st.eligible = v.Eligible
	return rec
}

func fallbackRecord(in Input, now time.Time) Record {
	rec := newRecord(in, now)
	rec.Rung, rec.Reason = RetrieveCompact, in.Fallback
	for i, r := range Rungs {
		rec.Candidates[i] = Candidate{Rung: r, UnavailableReason: in.Fallback}
	}
	return rec
}

func newRecord(in Input, now time.Time) Record {
	return Record{BudgetTokens: in.Budget, HysteresisPercent: HysteresisPercent, Scope: in.Scope, DecidedAt: now}
}

func (t *Tracker) rememberLocked(rec Record) {
	t.recent = slices.Insert(t.recent, 0, rec)
	if len(t.recent) > maxRecent {
		t.recent = t.recent[:maxRecent]
	}
}

// ObserveBudget resets every scope's history when the effective budget moved.
// Bind does it too; calling it on config reloads also catches a budget that
// was changed and restored with no session in between.
func (t *Tracker) ObserveBudget(budget int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.observeBudgetLocked(budget)
}

func (t *Tracker) observeBudgetLocked(budget int) {
	if t.budget != budget {
		for _, st := range t.scopes {
			st.verdict = nil
		}
	}
	t.budget = budget
}

func (t *Tracker) pruneLocked(now time.Time) {
	for key, st := range t.scopes {
		if st.open == 0 && now.Sub(st.endedAt) >= historyTTL {
			delete(t.scopes, key)
		}
	}
}

// Snapshot is the administrator view: the record each live scope was last
// bound to, and the recent verdicts, both newest first and never nil.
type Snapshot struct {
	Latest []Record `json:"latest"`
	Recent []Record `json:"recent"`
}

// Snapshot returns a copy of the current state.
func (t *Tracker) Snapshot() Snapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.snapshotLocked()
}

func (t *Tracker) snapshotLocked() Snapshot {
	t.pruneLocked(t.now())

	states := make([]*scopeState, 0, len(t.scopes))
	for _, st := range t.scopes {
		states = append(states, st)
	}
	slices.SortFunc(states, func(a, b *scopeState) int { return int(b.seq) - int(a.seq) })

	s := Snapshot{Latest: make([]Record, 0, len(states)), Recent: append([]Record{}, t.recent...)}
	for _, st := range states {
		s.Latest = append(s.Latest, st.latest)
	}
	return s
}
