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
}

func (b *Budgets) newRule(window time.Duration) *ruleBudget {
	b.lastGen++
	return &ruleBudget{window: window, gen: b.lastGen, callers: map[Identity][]time.Time{}}
}

// reset starts the rule's budgets spent for one window of the new length.
func (b *Budgets) reset(rb *ruleBudget, window time.Duration, now time.Time) {
	b.lastGen++
	rb.window = window
	rb.spentUntil = now.Add(window)
	rb.gen = b.lastGen
	rb.callers = map[Identity][]time.Time{}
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
	b.mu.Lock()
	defer b.mu.Unlock()
	if refused := b.check(now, true, reqs); refused != nil {
		return nil, refused
	}
	res := &Reservation{b: b, units: make([]reservedUnit, 0, len(reqs))}
	for _, r := range reqs {
		rk := budgetRuleKey{r.Key.Profile, r.Key.Rule}
		rb := b.rules[rk]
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
		if rb == nil {
			if apply {
				rb = b.newRule(window)
				b.rules[rk] = rb
			}
			continue // a new budget is empty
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
		if len(inside) >= n || len(inside) >= MaxLimitPerWindow {
			// The (len-n)th oldest unit must leave the window first.
			k := len(inside) - n
			if k < 0 {
				k = 0
			}
			spent(i, inside[k].Add(window).Sub(now))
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

// Restamp moves the call's units to now, the time it was dispatched: a unit
// counts from the dispatch, so a call admitted at one time and sent later
// (a call_tools element waiting for a worker) is counted in the windows its
// dispatch falls in. A unit that already left the window while it waited
// (it was pruned) is counted again at now, so later calls see it. A unit is
// never moved earlier; a unit whose budget was reset or dropped since, or
// that was released, is left alone. Release after Restamp gives the unit
// back as before.
//
// A call that waits longer than a whole window between Reserve and its
// dispatch can still share a window with N other dispatched calls: its
// unit stopped counting while it waited. Doors dispatch right after the
// decision; only a call_tools element queued behind slow calls waits, and
// the script's execution timeout bounds that wait.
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
			delete(b.rules, rk)
			continue
		}
		window, _, ok := rule.Limit.Window()
		if !ok {
			delete(b.rules, rk)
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
				if window, _, ok := cp.Limit[i].Limit.Window(); ok && b.rules[rk] == nil {
					b.rules[rk] = b.newRule(window)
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
