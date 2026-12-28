package autoroute

import (
	"fmt"
	"testing"
	"time"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func newTestTracker() (*Tracker, *fakeClock) {
	c := &fakeClock{t: time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)}
	return NewTracker(c.now), c
}

func input(key, rev string, budget int, c [3]Candidate) Input {
	return Input{ScopeKey: key, Scope: Scope{Category: ScopeUnscoped}, Revision: rev, Budget: budget, Encoding: "cl100k_base", Candidates: c}
}

func TestTrackerReusesVerdictForAnUnchangedRevision(t *testing.T) {
	tr, clock := newTestTracker()
	first := tr.Bind(input("a", "r1", 1000, measured(950, 500, 300)))
	clock.t = clock.t.Add(time.Minute)
	again := tr.Bind(input("a", "r1", 1000, measured(950, 500, 300)))
	if !again.DecidedAt.Equal(first.DecidedAt) {
		t.Fatalf("an unchanged revision was decided again: %v then %v", first.DecidedAt, again.DecidedAt)
	}
	if n := len(tr.Snapshot().Recent); n != 1 {
		t.Fatalf("recent has %d records, want 1", n)
	}
}

// SC-003, both directions.
func TestTrackerHysteresis(t *testing.T) {
	tr, _ := newTestTracker()
	tr.Bind(input("a", "r0", 1000, measured(950, 500, 300)))
	for i := range 100 {
		got := tr.Bind(input("a", fmt.Sprintf("grow%d", i), 1000, measured(1030, 500, 300)))
		if got.Rung != DirectFull || got.Reason != HeldByHysteresis {
			t.Fatalf("session %d at 103%%: %s/%s", i, got.Rung, got.Reason)
		}
	}
	got := tr.Bind(input("a", "over", 1000, measured(1150, 500, 300)))
	if got.Rung != DirectDeferred || got.PreviousRung != DirectFull || got.PriorEligibility == nil || !got.PriorEligibility.DirectFull {
		t.Fatalf("at 115%%: %+v", got)
	}
	if got := tr.Bind(input("a", "s92", 1000, measured(920, 500, 300))); got.Rung != DirectDeferred {
		t.Fatalf("at 92%%: %s", got.Rung)
	}
	if got := tr.Bind(input("a", "s88", 1000, measured(880, 500, 300))); got.Rung != DirectFull {
		t.Fatalf("at 88%%: %s", got.Rung)
	}
}

func TestTrackerScopesAreIndependent(t *testing.T) {
	tr, _ := newTestTracker()
	tr.Bind(input("a", "r1", 1000, measured(950, 500, 300)))
	got := tr.Bind(input("b", "r2", 1000, measured(1050, 500, 300)))
	if got.Rung != DirectDeferred || got.PriorEligibility != nil || got.PreviousRung != "" {
		t.Fatalf("scope b inherited history from a: %+v", got)
	}
}

func TestTrackerBudgetChangeResetsHistory(t *testing.T) {
	t.Run("seen at the next session", func(t *testing.T) {
		tr, _ := newTestTracker()
		tr.Bind(input("a", "r1", 1000, measured(990, 500, 300)))
		got := tr.Bind(input("a", "r2", 950, measured(990, 500, 300)))
		if got.Rung != DirectDeferred || got.PriorEligibility != nil {
			t.Fatalf("history survived a budget change: %+v", got)
		}
	})
	t.Run("changed and restored between sessions", func(t *testing.T) {
		tr, _ := newTestTracker()
		tr.Bind(input("a", "r1", 1000, measured(990, 500, 300)))
		tr.ObserveBudget(2000)
		tr.ObserveBudget(1000)
		got := tr.Bind(input("a", "r2", 1000, measured(1050, 500, 300)))
		if got.Rung != DirectDeferred || got.PriorEligibility != nil {
			t.Fatalf("history survived a budget change: %+v", got)
		}
	})
	t.Run("same value keeps it", func(t *testing.T) {
		tr, _ := newTestTracker()
		tr.Bind(input("a", "r1", 1000, measured(990, 500, 300)))
		tr.ObserveBudget(1000)
		if got := tr.Bind(input("a", "r2", 1000, measured(1050, 500, 300))); got.Rung != DirectFull {
			t.Fatalf("an unchanged budget reset history: %+v", got)
		}
	})
}

func TestTrackerHistoryExpires(t *testing.T) {
	tr, clock := newTestTracker()
	tr.Bind(input("a", "r1", 1000, measured(950, 500, 300)))
	tr.Hold("a")
	tr.Release("a")
	clock.t = clock.t.Add(48 * time.Hour)
	held := tr.Bind(input("a", "r2", 1000, measured(1050, 500, 300)))
	if held.Reason != HeldByHysteresis {
		t.Fatalf("while a session is open: %s", held.Reason)
	}
	tr.Release("a")
	tr.Release("a")
	tr.Release("a") // one too many must not count
	// A day from the end of the last session, the verdict is gone.
	clock.t = clock.t.Add(24*time.Hour - time.Minute)
	if s := tr.Snapshot(); len(s.Latest) != 1 {
		t.Fatalf("expired early")
	}
	clock.t = clock.t.Add(time.Minute)
	if s := tr.Snapshot(); len(s.Latest) != 0 {
		t.Fatalf("an expired verdict is still reported as latest")
	}
	got := tr.Bind(input("a", "r2", 1000, measured(1050, 500, 300)))
	if got.Rung != DirectDeferred || got.PriorEligibility != nil {
		t.Fatalf("after expiry: %+v", got)
	}
}

func TestTrackerFallback(t *testing.T) {
	tr, _ := newTestTracker()
	good := tr.Bind(input("a", "r1", 1000, measured(950, 500, 300)))

	fb := Input{ScopeKey: "a", Scope: Scope{Category: ScopeUnscoped}, Budget: 1000, Fallback: CatalogPending}
	got := tr.Bind(fb)
	if got.Rung != RetrieveCompact || got.Reason != CatalogPending {
		t.Fatalf("fallback: %s/%s", got.Rung, got.Reason)
	}
	for _, c := range got.Candidates {
		if c.Tokens != nil || c.UnavailableReason != CatalogPending || c.ListedTools != nil {
			t.Fatalf("a fallback must not carry numbers: %+v", c)
		}
	}
	tr.Bind(fb)
	if s := tr.Snapshot(); len(s.Latest) != 1 || s.Latest[0].Reason != CatalogPending || len(s.Recent) != 2 {
		t.Fatalf("latest/recent after repeated fallback: %+v", s)
	}

	// Recovery reuses the verdict, which becomes the latest again.
	if again := tr.Bind(input("a", "r1", 1000, measured(950, 500, 300))); !again.DecidedAt.Equal(good.DecidedAt) {
		t.Fatal("recovery decided again")
	}
	if s := tr.Snapshot(); s.Latest[0].Reason != Fitted {
		t.Fatalf("latest after recovery: %s", s.Latest[0].Reason)
	}
	// And the fallback left the history alone.
	if held := tr.Bind(input("a", "r2", 1000, measured(1050, 500, 300))); held.Reason != HeldByHysteresis {
		t.Fatalf("fallback changed the history: %s", held.Reason)
	}
}

func TestTrackerSnapshotBoundsAndOrder(t *testing.T) {
	tr, clock := newTestTracker()
	if s := tr.Snapshot(); s.Latest == nil || s.Recent == nil || len(s.Latest) != 0 {
		t.Fatalf("an empty snapshot must have empty, non-nil lists: %+v", s)
	}
	for i := range 30 {
		clock.t = clock.t.Add(time.Second)
		tr.Bind(input(fmt.Sprint(i%3), fmt.Sprint(i), 1000, measured(100+i, 50, 30)))
	}
	s := tr.Snapshot()
	if len(s.Recent) != 20 || len(s.Latest) != 3 {
		t.Fatalf("recent=%d latest=%d", len(s.Recent), len(s.Latest))
	}
	if s.Recent[0].Revision != "29" || s.Latest[0].Revision != "29" || s.Latest[2].Revision != "27" {
		t.Fatalf("not newest first: %s %s %s", s.Recent[0].Revision, s.Latest[0].Revision, s.Latest[2].Revision)
	}
}

// The listings can stay byte-identical while what retrieve_tools finds moves.
func TestTrackerReusedVerdictCarriesCurrentCounts(t *testing.T) {
	tr, _ := newTestTracker()
	in := input("a", "r1", 1000, measured(950, 500, 300))
	in.Candidates[2].DiscoverableTools = Int(1)
	first := tr.Bind(in)
	in.Candidates[2].DiscoverableTools = Int(2)
	again := tr.Bind(in)
	if got := *again.Candidates[2].DiscoverableTools; got != 2 {
		t.Fatalf("discoverable tools = %d, want 2", got)
	}
	if got := *first.Candidates[2].DiscoverableTools; got != 1 {
		t.Fatalf("an earlier record changed to %d", got)
	}
	if !again.DecidedAt.Equal(first.DecidedAt) || !again.Candidates[0].Eligible {
		t.Fatalf("the verdict was not reused: %+v", again)
	}
	if n := len(tr.Snapshot().Recent); n != 1 {
		t.Fatalf("recent has %d records, want 1", n)
	}
}

// Bind is one accepted initialize.
func (t *Tracker) Bind(in Input) Record {
	t.ObserveBudget(in.Budget)
	rec, _ := t.Propose(in)
	t.Publish(in, rec)
	return rec
}

func reachesAll(string) bool { return true }

// An initialize that measured for budget A finishes after budget B took over.
func TestTracker_ALateVerdictKeepsTheNewBudgetsHistory(t *testing.T) {
	tr := NewTracker(time.Now)
	tr.ObserveBudget(900)
	late := input("a", "old", 900, measured(850, 500, 300))
	rec, _ := tr.Propose(late)
	tr.Bind(input("a", "r1", 1000, measured(950, 500, 300)))
	tr.Publish(late, rec)
	if got := tr.Bind(input("a", "r2", 1000, measured(1050, 500, 300))); got.Reason != HeldByHysteresis {
		t.Fatalf("the history of the budget in force was lost: %+v", got)
	}
}

// Telemetry counts decisions, not sessions (FR-026).
func TestTracker_ProposeTellsADecisionFromAReuse(t *testing.T) {
	tr, clock := newTestTracker()
	in := input("a", "r1", 1000, measured(950, 500, 300))
	tr.ObserveBudget(in.Budget)
	propose := func(in Input, want bool) {
		t.Helper()
		rec, decided := tr.Propose(in)
		if decided != want {
			t.Fatalf("decided = %v, want %v", decided, want)
		}
		tr.Publish(in, rec)
	}
	propose(in, true)
	propose(in, false)
	tr.Release("a")
	tr.Release("a")
	clock.t = clock.t.Add(24 * time.Hour)
	propose(in, true) // expired: decided again from the same measurement
	pending := in
	pending.Fallback = CatalogPending
	propose(pending, true)
	propose(in, false)
}
