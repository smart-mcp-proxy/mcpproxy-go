package policy

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// T129: the sliding-window budgets of limit rules (FR-055, research R12).
// Every test injects the clock; none sleeps.

var budgetT0 = time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

func at(sec int) time.Time { return budgetT0.Add(time.Duration(sec) * time.Second) }

func budgetReq(rule string, l Limit) BudgetRequest {
	return BudgetRequest{Key: BudgetKey{Caller: Identity{Kind: "token", Name: "t"}, Profile: "ops", Rule: rule}, Limit: l}
}

func perMinute(n int) Limit { return Limit{PerMinute: n} }
func perHour(n int) Limit   { return Limit{PerHour: n} }

// mustReserve takes one unit and fails the test when the budget is spent.
func mustReserve(t *testing.T, b *Budgets, now time.Time, reqs ...BudgetRequest) *Reservation {
	t.Helper()
	res, refused := b.Reserve(now, reqs...)
	if refused != nil {
		t.Fatalf("at %s: refused (index %d, retry %s), want a unit", now.Sub(budgetT0), refused.Index, refused.RetryAfter)
	}
	if res == nil {
		t.Fatal("no reservation for an admitted call")
	}
	return res
}

func mustRefuse(t *testing.T, b *Budgets, now time.Time, reqs ...BudgetRequest) *BudgetRefusal {
	t.Helper()
	res, refused := b.Reserve(now, reqs...)
	if refused == nil {
		t.Fatalf("at %s: admitted, want refused", now.Sub(budgetT0))
	}
	if res != nil {
		t.Fatal("a refused call holds a reservation")
	}
	return refused
}

// TestBudget_SlidingWindow: five calls under per_minute: 5, a sixth 12 s
// later is refused (a refilling bucket would admit it), and the sixth
// passes once the first call leaves the window.
func TestBudget_SlidingWindow(t *testing.T) {
	b := NewBudgets()
	r := budgetReq("five", perMinute(5))
	for i := 0; i < 5; i++ {
		mustReserve(t, b, at(i), r)
	}
	refused := mustRefuse(t, b, at(12), r)
	if refused.Index != 0 {
		t.Fatalf("index %d, want 0", refused.Index)
	}
	// The first call (t=0) leaves the window at t=60.
	if refused.RetryAfter != 48*time.Second {
		t.Fatalf("retry after %s, want 48s", refused.RetryAfter)
	}
	mustRefuse(t, b, at(59), r)
	mustReserve(t, b, at(60), r)
	// The window is full again: t=1..4 and t=60.
	mustRefuse(t, b, at(60), r)
	mustReserve(t, b, at(61), r)
}

func TestBudget_PerHour(t *testing.T) {
	b := NewBudgets()
	r := budgetReq("hourly", perHour(2))
	mustReserve(t, b, at(0), r)
	mustReserve(t, b, at(1800), r)
	refused := mustRefuse(t, b, at(3000), r)
	if refused.RetryAfter != 600*time.Second {
		t.Fatalf("retry after %s, want 600s", refused.RetryAfter)
	}
	mustReserve(t, b, at(3600), r)
}

// TestBudget_KeysAreSeparate: caller identity, profile and rule id each
// make their own budget (FR-019: two tokens selecting one profile by URL
// stay distinct).
func TestBudget_KeysAreSeparate(t *testing.T) {
	b := NewBudgets()
	base := budgetReq("one", perMinute(1))
	mustReserve(t, b, at(0), base)
	mustRefuse(t, b, at(0), base)
	for _, k := range []BudgetKey{
		{Caller: Identity{Kind: "token", Name: "u"}, Profile: "ops", Rule: "one"},
		{Caller: Identity{Kind: "client", Name: "t"}, Profile: "ops", Rule: "one"},
		{Caller: Identity{Kind: "token", Name: "t"}, Profile: "dev", Rule: "one"},
		{Caller: Identity{Kind: "token", Name: "t"}, Profile: "ops", Rule: "two"},
	} {
		mustReserve(t, b, at(0), BudgetRequest{Key: k, Limit: perMinute(1)})
	}
}

// TestBudget_ReserveRelease: a released unit is given back, once; a
// release after the unit left the window or after a reset is a no-op.
func TestBudget_ReserveRelease(t *testing.T) {
	b := NewBudgets()
	r := budgetReq("two", perMinute(2))
	first := mustReserve(t, b, at(0), r)
	mustReserve(t, b, at(1), r)
	mustRefuse(t, b, at(2), r)
	first.Release()
	first.Release() // idempotent: gives back one unit, not two
	mustReserve(t, b, at(3), r)
	mustRefuse(t, b, at(4), r)

	// A release of a unit that has already left the window frees nothing.
	b2 := NewBudgets()
	old := mustReserve(t, b2, at(0), r)
	mustReserve(t, b2, at(70), r)
	mustReserve(t, b2, at(71), r)
	old.Release()
	mustRefuse(t, b2, at(72), r)

	// A nil reservation is safe to release.
	var none *Reservation
	none.Release()
}

// TestBudget_ReleaseTakesItsOwnUnit: releasing an older reservation gives
// back that unit, not the newest one, so the retry time of what is left is
// right.
func TestBudget_ReleaseTakesItsOwnUnit(t *testing.T) {
	b := NewBudgets()
	r := budgetReq("two", perMinute(2))
	first := mustReserve(t, b, at(0), r)
	mustReserve(t, b, at(30), r)
	first.Release()
	mustReserve(t, b, at(31), r)
	refused := mustRefuse(t, b, at(32), r)
	// Left in the window: t=30 and t=31; the next unit frees at t=90.
	if refused.RetryAfter != 58*time.Second {
		t.Fatalf("retry after %s, want 58s", refused.RetryAfter)
	}
}

// TestBudget_AllOrNothing: a call charged by several rules takes a unit
// from each or from none.
func TestBudget_AllOrNothing(t *testing.T) {
	b := NewBudgets()
	a := budgetReq("a", perMinute(5))
	z := budgetReq("z", perMinute(1))
	mustReserve(t, b, at(0), a, z)
	refused := mustRefuse(t, b, at(1), a, z)
	if refused.Index != 1 {
		t.Fatalf("index %d, want 1 (rule z)", refused.Index)
	}
	// a was not charged by the refused call: four units are left.
	for i := 0; i < 4; i++ {
		mustReserve(t, b, at(2), a)
	}
	mustRefuse(t, b, at(2), a)
}

// TestBudget_ConcurrentLastUnit: with one unit left, concurrent
// reservations dispatch exactly one (check and charge are one step).
func TestBudget_ConcurrentLastUnit(t *testing.T) {
	for round := 0; round < 20; round++ {
		b := NewBudgets()
		r := budgetReq("five", perMinute(5))
		for i := 0; i < 4; i++ {
			mustReserve(t, b, at(0), r)
		}
		const callers = 32
		var wg sync.WaitGroup
		var mu sync.Mutex
		granted := 0
		start := make(chan struct{})
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if res, refused := b.Reserve(at(1), r); refused == nil && res != nil {
					mu.Lock()
					granted++
					mu.Unlock()
				}
			}()
		}
		close(start)
		wg.Wait()
		if granted != 1 {
			t.Fatalf("round %d: %d calls took the last unit, want exactly 1", round, granted)
		}
	}
}

// TestBudget_LoweringGrantsNoFreshUnits: lowering a spent rule from
// per_minute: 5 to 2 keeps the five counted calls; 5 -> 2 -> 5 within the
// window admits no extra call.
func TestBudget_LoweringGrantsNoFreshUnits(t *testing.T) {
	b := NewBudgets()
	for i := 0; i < 5; i++ {
		mustReserve(t, b, at(i), budgetReq("r", perMinute(5)))
	}
	mustRefuse(t, b, at(10), budgetReq("r", perMinute(2)))
	mustRefuse(t, b, at(20), budgetReq("r", perMinute(5)))
	// Lowered to 2 with three calls having left the window: still refused
	// until only one is left inside.
	mustRefuse(t, b, at(62), budgetReq("r", perMinute(2)))
	mustReserve(t, b, at(63), budgetReq("r", perMinute(2)))

	// Raising keeps the counted calls as well.
	b2 := NewBudgets()
	mustReserve(t, b2, at(0), budgetReq("r", perMinute(1)))
	mustRefuse(t, b2, at(1), budgetReq("r", perMinute(1)))
	mustReserve(t, b2, at(2), budgetReq("r", perMinute(2)))
	mustRefuse(t, b2, at(3), budgetReq("r", perMinute(2)))
}

// TestBudget_UnitChangeStartsSpent: per_minute: 1 -> per_hour: 5 starts
// the budget spent for one hour, for every caller of the rule (the history
// a new window needs was not kept).
func TestBudget_UnitChangeStartsSpent(t *testing.T) {
	b := NewBudgets()
	mustReserve(t, b, at(0), budgetReq("r", perMinute(1)))
	refused := mustRefuse(t, b, at(100), budgetReq("r", perHour(5)))
	if refused.RetryAfter != time.Hour {
		t.Fatalf("retry after %s, want 1h", refused.RetryAfter)
	}
	other := BudgetRequest{Key: BudgetKey{Caller: Identity{Kind: "token", Name: "new"}, Profile: "ops", Rule: "r"}, Limit: perHour(5)}
	mustRefuse(t, b, at(200), other)
	mustRefuse(t, b, at(3699), budgetReq("r", perHour(5)))
	for i := 0; i < 5; i++ {
		mustReserve(t, b, at(3700), budgetReq("r", perHour(5)))
	}
	mustRefuse(t, b, at(3700), budgetReq("r", perHour(5)))

	// And back: per_hour -> per_minute is spent for one minute.
	mustRefuse(t, b, at(3710), budgetReq("r", perMinute(10)))
	mustReserve(t, b, at(3770), budgetReq("r", perMinute(10)))
}

// TestBudget_ReleaseAcrossUnitChange: a reservation taken before a unit
// change gives nothing back to the new, spent budget.
func TestBudget_ReleaseAcrossUnitChange(t *testing.T) {
	b := NewBudgets()
	res := mustReserve(t, b, at(0), budgetReq("r", perMinute(1)))
	mustRefuse(t, b, at(1), budgetReq("r", perHour(1)))
	res.Release()
	mustRefuse(t, b, at(2), budgetReq("r", perHour(1)))
}

const budgetSyncDoc = `version: mcpproxy.policy/v1
requires: [limit]
profiles:
  ops:
    servers: [github]
    rules:
%s`

// TestBudget_SyncDropsRemovedRules: Sync with a new revision drops the
// budgets of rules that are gone (and of rules that are no longer limit
// rules), applies a unit change at the revision's time and keeps the rest.
func TestBudget_SyncDropsRemovedRules(t *testing.T) {
	b := NewBudgets()
	for _, id := range []string{"kept", "gone", "effect-changed", "unit-changed"} {
		mustReserve(t, b, at(0), budgetReq(id, perMinute(1)))
	}
	c := mustCompile(t, fmt.Sprintf(budgetSyncDoc,
		"      - {id: kept, effect: limit, tools: [\"github:*\"], limit: {per_minute: 1}}\n"+
			"      - {id: effect-changed, effect: deny, tools: [\"github:nothing\"]}\n"+
			"      - {id: unit-changed, effect: limit, tools: [\"github:*\"], limit: {per_hour: 3}}\n"))
	b.Sync(c, at(10))
	mustRefuse(t, b, at(20), budgetReq("kept", perMinute(1)))
	mustReserve(t, b, at(20), budgetReq("gone", perMinute(1)))
	mustReserve(t, b, at(20), budgetReq("effect-changed", perMinute(1)))
	// Spent for one hour from the revision (t=10), not from the first call.
	mustRefuse(t, b, at(3609), budgetReq("unit-changed", perHour(3)))
	mustReserve(t, b, at(3610), budgetReq("unit-changed", perHour(3)))

	// A profile that is gone takes its budgets with it.
	other := BudgetRequest{Key: BudgetKey{Caller: Identity{Kind: "token", Name: "t"}, Profile: "dev", Rule: "kept"}, Limit: perMinute(1)}
	mustReserve(t, b, at(3700), other)
	b.Sync(c, at(3701))
	mustReserve(t, b, at(3702), other)
}

// TestBudget_PreviewTakesNothing: Check answers like Reserve without
// charging (explain, FR-023).
func TestBudget_PreviewTakesNothing(t *testing.T) {
	b := NewBudgets()
	r := budgetReq("one", perMinute(1))
	for i := 0; i < 3; i++ {
		if refused := b.Check(at(0), r); refused != nil {
			t.Fatalf("check refused an unspent budget: %+v", refused)
		}
	}
	mustReserve(t, b, at(0), r)
	refused := b.Check(at(10), r)
	if refused == nil || refused.RetryAfter != 50*time.Second {
		t.Fatalf("check: %+v, want refused with retry 50s", refused)
	}
	// A preview of a unit change does not start the spent window.
	if refused := b.Check(at(11), budgetReq("one", perHour(1))); refused == nil {
		t.Fatal("check of a changed unit admitted, want spent")
	}
	mustRefuse(t, b, at(20), r)
	mustReserve(t, b, at(60), r)
}

// TestBudget_BoundedAndPruned: entries outside the window are dropped, a
// budget never holds more than MaxLimitPerWindow entries, and idle callers
// are forgotten.
func TestBudget_BoundedAndPruned(t *testing.T) {
	b := NewBudgets()
	r := budgetReq("max", perMinute(MaxLimitPerWindow))
	for i := 0; i < MaxLimitPerWindow; i++ {
		mustReserve(t, b, at(0), r)
	}
	mustRefuse(t, b, at(1), r)
	if n := b.entries(r.Key); n != MaxLimitPerWindow {
		t.Fatalf("%d entries, want %d", n, MaxLimitPerWindow)
	}
	mustReserve(t, b, at(60), r)
	if n := b.entries(r.Key); n != 1 {
		t.Fatalf("%d entries after the window moved, want 1", n)
	}
	b.Sweep(at(200))
	if n := b.callers(); n != 0 {
		t.Fatalf("%d callers kept after every unit left the window, want 0", n)
	}
}

// TestBudget_ClockStepsBack: a clock that steps back never frees a unit.
func TestBudget_ClockStepsBack(t *testing.T) {
	b := NewBudgets()
	r := budgetReq("one", perMinute(1))
	mustReserve(t, b, at(100), r)
	mustRefuse(t, b, at(50), r)
	mustRefuse(t, b, at(159), r)
	mustReserve(t, b, at(160), r)
}

// TestBudget_SyncUnitChangeBeforeFirstCall: a unit change between two
// revisions starts the rule spent even when no call was charged yet.
func TestBudget_SyncUnitChangeBeforeFirstCall(t *testing.T) {
	b := NewBudgets()
	b.Sync(mustCompile(t, fmt.Sprintf(budgetSyncDoc, "      - {id: r, effect: limit, tools: [\"github:*\"], limit: {per_minute: 5}}\n")), at(0))
	b.Sync(mustCompile(t, fmt.Sprintf(budgetSyncDoc, "      - {id: r, effect: limit, tools: [\"github:*\"], limit: {per_hour: 1}}\n")), at(10))
	mustRefuse(t, b, at(20), budgetReq("r", perHour(1)))
	mustReserve(t, b, at(3610), budgetReq("r", perHour(1)))
}

// TestBudget_ReleaseAfterRuleRecreated: a reservation of a dropped rule
// gives nothing back to the rule recreated under the same id.
func TestBudget_ReleaseAfterRuleRecreated(t *testing.T) {
	b := NewBudgets()
	old := mustReserve(t, b, at(0), budgetReq("r", perMinute(1)))
	b.Sync(nil, at(0))
	mustReserve(t, b, at(0), budgetReq("r", perMinute(1)))
	old.Release()
	mustRefuse(t, b, at(1), budgetReq("r", perMinute(1)))
}

// TestBudget_RestampAtDispatch: a unit reserved at one time and dispatched
// later counts from its dispatch: under per_minute: 1, a call reserved at 0
// and dispatched at 20 keeps the budget spent until 80, not 60 (never more
// than N dispatched calls in any window). Release after a restamp still
// gives the unit back; a restamp of a reset budget changes nothing.
func TestBudget_RestampAtDispatch(t *testing.T) {
	b := NewBudgets()
	r := budgetReq("r", perMinute(1))
	res := mustReserve(t, b, at(0), r)
	res.Restamp(at(20))
	refused := mustRefuse(t, b, at(61), r)
	if refused.RetryAfter != 19*time.Second {
		t.Fatalf("retry after %s, want 19s (the unit counts from its dispatch at 20)", refused.RetryAfter)
	}
	mustReserve(t, b, at(81), r)

	// Restamp then Release: the unit is found at its new time.
	b2 := NewBudgets()
	res2 := mustReserve(t, b2, at(0), r)
	res2.Restamp(at(5))
	res2.Release()
	mustReserve(t, b2, at(6), r)

	// A clock that steps back never moves a unit earlier.
	b3 := NewBudgets()
	res3 := mustReserve(t, b3, at(10), r)
	res3.Restamp(at(5))
	refused = mustRefuse(t, b3, at(66), r)
	if refused.RetryAfter != 4*time.Second {
		t.Fatalf("retry after %s, want 4s", refused.RetryAfter)
	}

	// After a unit change reset the budget, a restamp adds nothing.
	b4 := NewBudgets()
	res4 := mustReserve(t, b4, at(0), r)
	mustRefuse(t, b4, at(1), budgetReq("r", perHour(5))) // resets the rule, spent
	res4.Restamp(at(2))
	if n := b4.entries(r.Key); n != 0 {
		t.Fatalf("entries after restamp of a reset budget = %d, want 0", n)
	}
	var nilRes *Reservation
	nilRes.Restamp(at(3)) // nil-safe

	// A unit pruned while its call waited is counted again at dispatch.
	b5 := NewBudgets()
	res5 := mustReserve(t, b5, at(0), r)
	mustReserve(t, b5, at(61), r) // the pending unit left the window
	res5.Restamp(at(65))
	refused = mustRefuse(t, b5, at(70), r)
	if refused.RetryAfter != 55*time.Second {
		t.Fatalf("retry after %s, want 55s (both units must leave: the one dispatched at 65 leaves at 125)", refused.RetryAfter)
	}
	mustRefuse(t, b5, at(122), r) // the unit dispatched at 65 counts until 125
	mustReserve(t, b5, at(126), r)

	// A released reservation is never counted again by Restamp.
	b6 := NewBudgets()
	res6 := mustReserve(t, b6, at(0), r)
	res6.Release()
	res6.Restamp(at(70))
	mustReserve(t, b6, at(71), r)
}

// TestBudget_PendingUnitCountsUntilDispatch: a unit reserved for a dispatch
// that comes later (ReservePending) counts until it is dispatched or
// released, however long the call waits, so a call that waits more than a
// window never shares a window with N other dispatched calls (round-3
// review: reserve at 0, another call at 61, the first dispatches at 65).
func TestBudget_PendingUnitCountsUntilDispatch(t *testing.T) {
	r := budgetReq("r", perMinute(1))
	b := NewBudgets()
	res, refused := b.ReservePending(at(0), r)
	if refused != nil || res == nil {
		t.Fatalf("pending reserve refused: %+v", refused)
	}
	// Still waiting at 61 and 3600: the unit counts.
	if got := mustRefuse(t, b, at(61), r); got.RetryAfter != time.Minute {
		t.Fatalf("retry after %s, want 1m (the pending unit counts a whole window from now)", got.RetryAfter)
	}
	b.Sweep(at(3600))
	mustRefuse(t, b, at(3600), r)
	res.Restamp(at(3605))
	if got := mustRefuse(t, b, at(3610), r); got.RetryAfter != 55*time.Second {
		t.Fatalf("retry after %s, want 55s (counts from its dispatch at 3605)", got.RetryAfter)
	}
	mustReserve(t, b, at(3666), r)

	// Restamp at the reserve time itself still dispatches the unit.
	b1 := NewBudgets()
	res1, _ := b1.ReservePending(at(0), r)
	res1.Restamp(at(0))
	mustReserve(t, b1, at(61), r)

	// Release gives a pending unit back; a second Release or a Restamp
	// after it changes nothing.
	b2 := NewBudgets()
	res2, _ := b2.ReservePending(at(0), r)
	res2.Release()
	res2.Release()
	res2.Restamp(at(1))
	mustReserve(t, b2, at(2), r)

	// A unit change while a call waits keeps its pending unit counted: the
	// reset window ends at 61, the pending unit still holds the one unit
	// (round-4 review), and its dispatch at 65 is charged under the new
	// unit.
	b3 := NewBudgets()
	res3, _ := b3.ReservePending(at(0), budgetReq("r", perHour(1)))
	mustRefuse(t, b3, at(1), r) // unit change: spent until 61
	mustRefuse(t, b3, at(62), r)
	res3.Restamp(at(65))
	mustRefuse(t, b3, at(66), r)
	mustReserve(t, b3, at(126), r)

	// A rule removed and restored while a call waits (round-5 review): the
	// pending unit still counts under the restored rule and is charged at
	// its dispatch. A rule removed and not restored charges nothing at the
	// dispatch, and its record goes with the last pending unit.
	with := mustCompile(t, fmt.Sprintf(budgetSyncDoc, "      - {id: r, effect: limit, tools: [\"github:*\"], limit: {per_minute: 1}}\n"))
	without := mustCompile(t, fmt.Sprintf(budgetSyncDoc, "      - {id: other, effect: limit, tools: [\"github:*\"], limit: {per_minute: 1}}\n"))
	b7 := NewBudgets()
	b7.Sync(with, at(0))
	res7, _ := b7.ReservePending(at(0), r)
	b7.Sync(without, at(1))
	b7.Sync(with, at(2))
	mustRefuse(t, b7, at(10), r) // the pending unit still holds the one unit
	res7.Restamp(at(20))
	mustRefuse(t, b7, at(21), r)
	mustReserve(t, b7, at(81), r)

	b8 := NewBudgets()
	b8.Sync(with, at(0))
	res8, _ := b8.ReservePending(at(0), r)
	b8.Sync(without, at(1))
	b8.Sync(without, at(2)) // a later revision without it keeps the hold
	res8.Restamp(at(3))
	if n := b8.entries(r.Key); n != 0 {
		t.Fatalf("entries after the dispatch of a removed rule's unit = %d, want 0", n)
	}
	if n := len(b8.rules); n != 1 {
		t.Fatalf("rule records = %d, want 1 (the removed rule's record goes with its last pending unit)", n)
	}
	b8.Sync(with, at(4))
	mustReserve(t, b8, at(5), r)

	// Release of a removed rule's pending unit drops its record too.
	b9 := NewBudgets()
	b9.Sync(with, at(0))
	res9, _ := b9.ReservePending(at(0), r)
	b9.Sync(without, at(1))
	res9.Release()
	if n := len(b9.rules); n != 1 {
		t.Fatalf("rule records after release = %d, want 1", n)
	}

	// Several pending units: each counts; the retry names the oldest
	// dispatched unit when that frees one.
	b4 := NewBudgets()
	r2 := budgetReq("r", perMinute(2))
	d := mustReserve(t, b4, at(0), r2)
	_ = d
	p, _ := b4.ReservePending(at(10), r2)
	if got := mustRefuse(t, b4, at(20), r2); got.RetryAfter != 40*time.Second {
		t.Fatalf("retry after %s, want 40s (the dispatched unit at 0 leaves first)", got.RetryAfter)
	}
	p.Restamp(at(30))
	mustReserve(t, b4, at(61), r2)
	mustRefuse(t, b4, at(62), r2)
}

// TestBudget_StaleRevisionNeverResetsTheUnit: a request decided under a
// revision older than the one the store last synced keeps the store's unit
// (the newer revision's): it neither resets the budget to its old unit nor
// erases the current counts (round-1 review of the doors).
func TestBudget_StaleRevisionNeverResetsTheUnit(t *testing.T) {
	b := NewBudgets()
	hourly := mustCompile(t, fmt.Sprintf(budgetSyncDoc, "      - {id: r, effect: limit, tools: [\"github:*\"], limit: {per_hour: 1}}\n"))
	minutely := mustCompile(t, fmt.Sprintf(budgetSyncDoc, "      - {id: r, effect: limit, tools: [\"github:*\"], limit: {per_minute: 1}}\n"))
	hourly.Revision, minutely.Revision = 3, 4
	b.Sync(hourly, at(0))
	b.Sync(minutely, at(0)) // unit change: spent until 60
	cur := budgetReq("r", perMinute(1))
	cur.Revision = 4
	mustReserve(t, b, at(60), cur)
	stale := budgetReq("r", perHour(1))
	stale.Revision = 3
	// The stale request is decided under the current unit: spent until 120,
	// and the budget keeps its minute window and its count.
	if got := mustRefuse(t, b, at(70), stale); got.RetryAfter != 50*time.Second {
		t.Fatalf("stale retry after %s, want 50s (the current minute window)", got.RetryAfter)
	}
	mustRefuse(t, b, at(70), cur)
	mustReserve(t, b, at(121), cur)
	// A stale request is counted against the newer revision's N too: the
	// old per_hour 1 decided under revision 3 is per_minute 1 now, and an
	// old higher cap is never applied in the current window.
	staleHigh := budgetReq("r", perHour(10))
	staleHigh.Revision = 3
	mustRefuse(t, b, at(130), staleHigh)

	// A stale request on a rule the newer revision removed neither
	// recreates nor restores its budget: re-adding the rule starts it empty.
	without := mustCompile(t, fmt.Sprintf(budgetSyncDoc, "      - {id: other, effect: limit, tools: [\"github:*\"], limit: {per_minute: 1}}\n"))
	without.Revision = 5
	b.Sync(without, at(140))
	gone := budgetReq("r", perMinute(1))
	gone.Revision = 4
	mustReserve(t, b, at(141), gone)
	if n := b.entries(gone.Key); n != 0 {
		t.Fatalf("entries after a stale request on a removed rule = %d, want 0", n)
	}
	minutely.Revision = 6
	b.Sync(minutely, at(142))
	cur.Revision = 6
	mustReserve(t, b, at(143), cur)

	// A request with no revision (a library caller) still applies its unit.
	mustRefuse(t, b, at(144), budgetReq("r", perHour(5)))
}
