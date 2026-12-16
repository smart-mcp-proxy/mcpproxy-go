package policy

import (
	"sort"
	"sync"
	"time"
)

// Budgets of limit rules (FR-055, research R12): a sliding-window counter
// per (caller identity, profile, rule id), kept in memory and reset on
// restart. A call is admitted when fewer than N charged calls lie inside
// the window (now - window, now]; never more than N dispatched calls in any
// window of that length. The clock is the caller's: every method takes the
// time, nothing here reads it.
//
// Each budget keeps the timestamp of every charged call still inside the
// window, whatever the current N (at most MaxLimitPerWindow, the
// validation maximum), so lowering and raising a limit within the same
// unit never forgets a call: 5 -> 2 -> 5 admits nothing extra. When a
// rule's unit changes (per_minute <-> per_hour) the history the new window
// needs was not kept, so the rule's budgets start spent for one window of
// the new length, for every caller of the rule (a caller seen under the old
// unit and one never seen cannot be told apart once the old window has
// moved on). Budgets of rules no longer in the policy are dropped by Sync.
//
// Budgets is safe for concurrent use. Check and charge are one step under
// one lock, so concurrent calls cannot both take the last unit, and a call
// charged by several rules takes a unit from each or from none.
type Budgets struct {
	mu      sync.Mutex
	rules   map[budgetRuleKey]*ruleBudget
	reserve int    // reservations since the last sweep
	lastGen uint64 // generations are unique across the store
	// revision is the newest policy revision Sync saw.
	revision uint64
}

func (b *Budgets) newRule(window time.Duration) *ruleBudget {
	b.lastGen++
	return &ruleBudget{window: window, gen: b.lastGen, callers: map[Identity][]time.Time{}, pending: map[Identity]int{}}
}

// reset starts the rule's budgets spent for one window of the new length.
func (b *Budgets) reset(rb *ruleBudget, window time.Duration, now time.Time) {
	b.lastGen++
	rb.window = window
	rb.spentUntil = now.Add(window)
	rb.gen = b.lastGen
	rb.callers = map[Identity][]time.Time{}
	// Pending units are kept: those calls are not dispatched yet and are
	// charged to this budget, under its new unit, when they are.
}

// BudgetKey names one budget.
type BudgetKey struct {
	Caller  Identity
	Profile string
	Rule    string
}

// BudgetRequest asks for one unit of a budget under the rule's limit as the
// revision in force has it.
type BudgetRequest struct {
	Key   BudgetKey
	Limit Limit
	// Revision is the policy revision the request was decided under; 0 when
	// unknown. A request older than the revision the store last synced keeps
	// the store's unit for its rule: it never resets a budget to an old unit.
	Revision uint64
}

// BudgetRefusal says which request found its budget spent and how long
// until the call could pass.
type BudgetRefusal struct {
	// Index is the first request (in the order given) whose budget is spent.
	Index int
	// RetryAfter is how long until every request of the call has a unit
	// again, should nothing else be charged meanwhile.
	RetryAfter time.Duration
}

// Reservation holds the units one call took. Release gives them back.
type Reservation struct {
	b     *Budgets
	once  sync.Once
	units []reservedUnit
	// released is set (under b.mu) once Release gave the units back.
	released bool
	// pending: the units wait for the dispatch (ReservePending) and count
	// in ruleBudget.pending until Restamp or Release.
	pending bool
}

type reservedUnit struct {
	rule   budgetRuleKey
	caller Identity
	gen    uint64
	at     time.Time
}

type budgetRuleKey struct{ profile, rule string }

type ruleBudget struct {
	window time.Duration
	// spentUntil: after a unit change no call is admitted before this time.
	spentUntil time.Time
	// gen changes when the budget is reset or recreated, so a release
	// taken before gives nothing back to the new budget.
	gen     uint64
	callers map[Identity][]time.Time // sorted, oldest first
	// pending counts the units reserved by ReservePending and not yet
	// dispatched or released, per caller: they hold no time and never leave
	// the window while they wait.
	pending map[Identity]int
	// dropped: the rule left the policy while calls it admitted still wait
	// for their dispatch. The record stays, holding only those pending
	// units, so a rule restored before they are dispatched still counts
	// them; it goes once the last one is dispatched or released.
	dropped bool
	// n is the rule's N in the newest revision Sync saw (0 before any
	// Sync): a request decided under an older revision is counted against
	// the newer revision's limit.
	n int
}

// stale reports whether the request was decided under a revision older
// than the newest one Sync saw.
func (b *Budgets) stale(r BudgetRequest) bool {
	return r.Revision != 0 && r.Revision < b.revision
}

// drop removes the rule's budget, or keeps only its pending units.
func (b *Budgets) drop(rk budgetRuleKey, rb *ruleBudget) {
	if len(rb.pending) == 0 {
		delete(b.rules, rk)
		return
	}
	b.lastGen++
	rb.gen = b.lastGen
	rb.dropped = true
	rb.spentUntil = time.Time{}
	rb.callers = map[Identity][]time.Time{}
}

// restore brings a dropped rule back into the policy with an empty budget
// under window: only the pending units it kept count.
func (b *Budgets) restore(rb *ruleBudget, window time.Duration) {
	b.lastGen++
	rb.gen = b.lastGen
	rb.dropped = false
	rb.window = window
	rb.spentUntil = time.Time{}
	rb.callers = map[Identity][]time.Time{}
}

// settlePending ends one pending unit of caller; a dropped rule's record
// goes with its last pending unit.
func (b *Budgets) settlePending(rk budgetRuleKey, rb *ruleBudget, caller Identity) {
	rb.dropPending(caller)
	if rb.dropped && len(rb.pending) == 0 {
		delete(b.rules, rk)
	}
}

// sweepEvery bounds the memory held by callers that went idle: every so
// many reservations, budgets whose units all left their window are dropped.
const sweepEvery = 1024

// NewBudgets returns an empty store.
func NewBudgets() *Budgets {
	return &Budgets{rules: map[budgetRuleKey]*ruleBudget{}}
}

// Window is the length of the limit's sliding window and its N; ok is false
// for a limit that is not exactly one positive window (validation refuses
// it).
func (l Limit) Window() (window time.Duration, n int, ok bool) {
	switch {
	case l.PerMinute > 0 && l.PerHour == 0:
		return time.Minute, l.PerMinute, true
	case l.PerHour > 0 && l.PerMinute == 0:
		return time.Hour, l.PerHour, true
	}
	return 0, 0, false
}

// Reserve takes one unit from every requested budget in one atomic step,
// or none when any is spent. A request with an invalid limit counts as
// spent (fail closed).
func (b *Budgets) Reserve(now time.Time, reqs ...BudgetRequest) (*Reservation, *BudgetRefusal) {
	return b.reserveUnits(now, false, reqs)
}

// ReservePending is Reserve for a call whose dispatch comes later: its
// units count as taken until Restamp (the dispatch) charges them at that
// time or Release gives them back, however long the call waits, so a call
// that waits longer than a window still never shares a window with N other
// dispatched calls. Every pending reservation must end in Restamp or
// Release; one that never does keeps its unit.
func (b *Budgets) ReservePending(now time.Time, reqs ...BudgetRequest) (*Reservation, *BudgetRefusal) {
	return b.reserveUnits(now, true, reqs)
}

func (b *Budgets) reserveUnits(now time.Time, pending bool, reqs []BudgetRequest) (*Reservation, *BudgetRefusal) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if refused := b.check(now, true, reqs); refused != nil {
		return nil, refused
	}
	res := &Reservation{b: b, units: make([]reservedUnit, 0, len(reqs)), pending: pending}
	for _, r := range reqs {
		rk := budgetRuleKey{r.Key.Profile, r.Key.Rule}
		rb := b.rules[rk]
		if rb == nil || (rb.dropped && b.stale(r)) {
			continue // a stale request on a rule the newer revision removed
		}
		if pending {
			rb.pending[r.Key.Caller]++
			res.units = append(res.units, reservedUnit{rule: rk, caller: r.Key.Caller, at: now})
			continue
		}
		entries := rb.callers[r.Key.Caller]
		i := sort.Search(len(entries), func(i int) bool { return entries[i].After(now) })
		entries = append(entries, time.Time{})
		copy(entries[i+1:], entries[i:])
		entries[i] = now
		rb.callers[r.Key.Caller] = entries
		res.units = append(res.units, reservedUnit{rule: rk, caller: r.Key.Caller, gen: rb.gen, at: now})
	}
	b.reserve++
	if b.reserve >= sweepEvery {
		b.sweep(now)
	}
	return res, nil
}

// Check answers as Reserve would, without charging anything and without
// starting the spent window of a unit change (explain, FR-023).
func (b *Budgets) Check(now time.Time, reqs ...BudgetRequest) *BudgetRefusal {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.check(now, false, reqs)
}

// check runs under b.mu. With apply set it records a unit change and prunes
// entries that left the window; without it, it changes nothing.
func (b *Budgets) check(now time.Time, apply bool, reqs []BudgetRequest) *BudgetRefusal {
	var refused *BudgetRefusal
	spent := func(i int, wait time.Duration) {
		if wait < 0 {
			wait = 0
		}
		if refused == nil {
			refused = &BudgetRefusal{Index: i, RetryAfter: wait}
		} else if wait > refused.RetryAfter {
			refused.RetryAfter = wait
		}
	}
	for i, r := range reqs {
		window, n, ok := r.Limit.Window()
		if !ok || n > MaxLimitPerWindow {
			spent(i, 0)
			continue
		}
		rk := budgetRuleKey{r.Key.Profile, r.Key.Rule}
		rb := b.rules[rk]
		if b.stale(r) {
			// Decided under an older revision. A rule the newer revision
			// removed is neither recreated nor restored for it (it takes no
			// unit); a rule still in force counts it under the newer
			// revision's limit.
			if rb == nil || rb.dropped {
				continue
			}
			if rb.n > 0 {
				window, n = rb.window, rb.n
			}
		}
		if rb == nil {
			if apply {
				rb = b.newRule(window)
				b.rules[rk] = rb
			}
			continue // a new budget is empty
		}
		if rb.dropped {
			// The rule is in use again (a caller that does not Sync).
			if apply {
				b.restore(rb, window)
			} else if held := rb.pending[r.Key.Caller]; held >= n {
				spent(i, window)
				continue
			} else {
				continue
			}
		}
		if rb.window != window {
			if !apply {
				spent(i, window)
				continue
			}
			b.reset(rb, window, now)
		}
		if now.Before(rb.spentUntil) {
			spent(i, rb.spentUntil.Sub(now))
			continue
		}
		entries := rb.callers[r.Key.Caller]
		cut := pruneIndex(entries, now, window)
		if apply && cut > 0 {
			entries = append(entries[:0:0], entries[cut:]...)
			if len(entries) == 0 {
				delete(rb.callers, r.Key.Caller)
			} else {
				rb.callers[r.Key.Caller] = entries
			}
			cut = 0
		}
		inside := entries[cut:]
		held := rb.pending[r.Key.Caller]
		if count := len(inside) + held; count >= n || count >= MaxLimitPerWindow {
			// The (count-n)th oldest dispatched unit must leave the window
			// first; when that is not enough, a pending unit must be
			// dispatched and leave: a whole window from now at the earliest.
			k := count - n
			if k < 0 {
				k = 0
			}
			if k < len(inside) {
				spent(i, inside[k].Add(window).Sub(now))
			} else {
				spent(i, window)
			}
		}
	}
	return refused
}

// pruneIndex is the number of leading entries outside (now - window, now].
func pruneIndex(entries []time.Time, now time.Time, window time.Duration) int {
	edge := now.Add(-window)
	return sort.Search(len(entries), func(i int) bool { return entries[i].After(edge) })
}

// Release gives the call's units back: the call was not dispatched, or it
// waits for approval (FR-050 charges it again at dispatch). It is safe to
// call more than once and on nil; a unit that already left its window, or
// whose budget was reset or dropped since, is not given back.
func (r *Reservation) Release() {
	if r == nil || r.b == nil {
		return
	}
	r.once.Do(func() {
		b := r.b
		b.mu.Lock()
		defer b.mu.Unlock()
		r.released = true
		for _, u := range r.units {
			rb := b.rules[u.rule]
			if r.pending {
				if rb != nil {
					b.settlePending(u.rule, rb, u.caller)
				}
				continue
			}
			if rb == nil || rb.gen != u.gen {
				continue
			}
			entries := rb.callers[u.caller]
			i := sort.Search(len(entries), func(i int) bool { return !entries[i].Before(u.at) })
			if i >= len(entries) || !entries[i].Equal(u.at) {
				continue
			}
			entries = append(entries[:i:i], entries[i+1:]...)
			if len(entries) == 0 {
				delete(rb.callers, u.caller)
			} else {
				rb.callers[u.caller] = entries
			}
		}
	})
}

// Pending reports whether the reservation's units still wait for the
// dispatch (ReservePending, no Restamp or Release yet). False on nil.
func (r *Reservation) Pending() bool {
	if r == nil || r.b == nil {
		return false
	}
	r.b.mu.Lock()
	defer r.b.mu.Unlock()
	return r.pending && !r.released
}

// Restamp moves the call's units to now, the time it was dispatched: a unit
// counts from the dispatch, so a call admitted at one time and sent later
// (a call_tools element waiting for a worker) is counted in the windows its
// dispatch falls in. A unit that already left the window while it waited
// (it was pruned) is counted again at now, so later calls see it. A unit is
// never moved earlier; a unit whose budget was reset or dropped since, or
// that was released, is left alone. Release after Restamp gives the unit
// back as before.
//
// A unit taken by Reserve stops counting once it leaves the window, so a
// call that waits longer than a whole window between Reserve and its
// dispatch can share a window with N other dispatched calls. A caller that
// dispatches later uses ReservePending, whose units count until Restamp.
func (r *Reservation) Restamp(now time.Time) {
	if r == nil || r.b == nil {
		return
	}
	b := r.b
	b.mu.Lock()
	defer b.mu.Unlock()
	if r.released {
		return
	}
	if r.pending {
		// The dispatch: each unit leaves the pending count of its budget and
		// is charged at now, under the budget's unit in force (a unit change,
		// or a removal and restore of the rule, while the call waited kept
		// the pending unit counted). A rule no longer in the policy charges
		// nothing.
		r.pending = false
		for k := range r.units {
			u := &r.units[k]
			rb := b.rules[u.rule]
			if rb == nil {
				continue
			}
			dropped := rb.dropped
			b.settlePending(u.rule, rb, u.caller)
			if dropped {
				continue
			}
			entries := rb.callers[u.caller]
			j := sort.Search(len(entries), func(j int) bool { return entries[j].After(now) })
			entries = append(entries, time.Time{})
			copy(entries[j+1:], entries[j:])
			entries[j] = now
			rb.callers[u.caller] = entries
			u.at, u.gen = now, rb.gen
		}
		return
	}
	for k := range r.units {
		u := &r.units[k]
		if !now.After(u.at) {
			continue
		}
		rb := b.rules[u.rule]
		if rb == nil || rb.gen != u.gen {
			continue
		}
		entries := rb.callers[u.caller]
		i := sort.Search(len(entries), func(i int) bool { return !entries[i].Before(u.at) })
		switch {
		case i < len(entries) && entries[i].Equal(u.at):
			entries = append(entries[:i:i], entries[i+1:]...)
		case !u.at.After(now.Add(-rb.window)):
			// Pruned as it left the window while the call waited: count it
			// again from its dispatch.
		default:
			continue
		}
		j := sort.Search(len(entries), func(j int) bool { return entries[j].After(now) })
		entries = append(entries, time.Time{})
		copy(entries[j+1:], entries[j:])
		entries[j] = now
		rb.callers[u.caller] = entries
		u.at = now
	}
}

func (rb *ruleBudget) dropPending(caller Identity) {
	if n := rb.pending[caller]; n > 1 {
		rb.pending[caller] = n - 1
	} else {
		delete(rb.pending, caller)
	}
}

// Sync brings the budgets in line with a revision that came into force at
// now: budgets of rules no longer in the policy as limit rules are dropped,
// a unit change starts the rule's budgets spent for one window from now,
// and a limit change within the same unit keeps every counted call. Rules
// not seen before get a record of their unit (no unit taken), so a unit
// change between two revisions is caught before the rule's first call. It
// also drops idle callers. A nil policy drops every budget.
func (b *Budgets) Sync(c *Compiled, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if c != nil && c.Revision > b.revision {
		b.revision = c.Revision
	}
	for rk, rb := range b.rules {
		var rule *CompiledRule
		if c != nil {
			if cp := c.Profiles[rk.profile]; cp != nil {
				for i := range cp.Limit {
					if cp.Limit[i].ID == rk.rule {
						rule = &cp.Limit[i]
						break
					}
				}
			}
		}
		if rule == nil {
			b.drop(rk, rb)
			continue
		}
		window, n, ok := rule.Limit.Window()
		if !ok {
			b.drop(rk, rb)
			continue
		}
		rb.n = n
		if rb.dropped {
			b.restore(rb, window)
			continue
		}
		if window != rb.window {
			b.reset(rb, window, now)
		}
	}
	// Record the unit of every limit rule not seen yet, so a unit change in
	// a later revision is caught even before the rule's first call.
	if c != nil {
		for name, cp := range c.Profiles {
			if cp == nil {
				continue
			}
			for i := range cp.Limit {
				rk := budgetRuleKey{name, cp.Limit[i].ID}
				if window, n, ok := cp.Limit[i].Limit.Window(); ok && b.rules[rk] == nil {
					b.rules[rk] = b.newRule(window)
					b.rules[rk].n = n
				}
			}
		}
	}
	b.sweep(now)
}

// Sweep drops callers whose units all left the window. The per-rule record
// (its unit and spent window) stays until Sync drops the rule: it is what
// tells a later unit change apart, and there is at most one per limit rule.
func (b *Budgets) Sweep(now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sweep(now)
}

func (b *Budgets) sweep(now time.Time) {
	b.reserve = 0
	for _, rb := range b.rules {
		for caller, entries := range rb.callers {
			if cut := pruneIndex(entries, now, rb.window); cut == len(entries) {
				delete(rb.callers, caller)
			} else if cut > 0 {
				rb.callers[caller] = append(entries[:0:0], entries[cut:]...)
			}
		}
	}
}

// entries and callers are for tests.
func (b *Budgets) entries(k BudgetKey) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if rb := b.rules[budgetRuleKey{k.Profile, k.Rule}]; rb != nil {
		return len(rb.callers[k.Caller])
	}
	return 0
}

func (b *Budgets) callers() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, rb := range b.rules {
		n += len(rb.callers)
	}
	return n
}
