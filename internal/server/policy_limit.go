package server

import (
	"sync"
	"sync/atomic"
	"time"

	policydoc "github.com/smart-mcp-proxy/mcpproxy-go/internal/policy"
	"github.com/smart-mcp-proxy/mcpproxy-go/internal/runtime"
)

// Spec 149 FR-055 (slice 6b): the budgets of `limit` rules.
//
// A core has one budget store, held here on the proxy (one per core
// process, in memory, so a restart starts every budget empty). Every
// dispatching door charges it through decideCallPolicy (policydoc.WithBudget)
// and gives the unit back when the admitted call is not dispatched
// (callPolicyResult.Release, deferred by every door; MarkDispatched right
// before the upstream call keeps it). Explain, effective-tools and the
// verification of suggestions only preview it (policydoc.WithBudgetPreview).
//
// The store follows the revision in force: every snapshot the runtime puts
// in force is synced into it as it is published (policydoc.Budgets.Sync:
// the budgets of removed rules are dropped, a rule whose unit changed starts
// spent for one window). A charging decision also syncs the revision in
// force when it was not synced yet, so the store can never decide on a
// revision it missed.

// policyLimitState is the core's one budget store.
type policyLimitState struct {
	// now is the clock the budgets read; unset = time.Now (tests set it).
	now atomic.Pointer[func() time.Time]

	once    sync.Once
	budgets *policydoc.Budgets

	mu sync.Mutex // serialises Sync
	// synced is the revision last synced, +1 (0 = never; a store with no
	// policy in force syncs as revision 0, i.e. 1 here).
	synced atomic.Uint64
}

// store is the budget store, created on first use.
func (s *policyLimitState) store() *policydoc.Budgets {
	s.once.Do(func() { s.budgets = policydoc.NewBudgets() })
	return s.budgets
}

// clock is the time a decision is made at.
func (s *policyLimitState) clock() time.Time {
	if now := s.now.Load(); now != nil {
		return (*now)()
	}
	return time.Now()
}

// setClock replaces the clock (tests).
func (s *policyLimitState) setClock(now func() time.Time) { s.now.Store(&now) }

// sync brings the store in line with the revision in force (compiled nil:
// no policy document, every budget dropped). It runs once per revision.
func (s *policyLimitState) sync(compiled *policydoc.Compiled, now time.Time) {
	var rev uint64
	if compiled != nil {
		rev = compiled.Revision
	}
	if s.synced.Load() == rev+1 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.synced.Load() == rev+1 {
		return
	}
	s.store().Sync(compiled, now)
	s.synced.Store(rev + 1)
}

// attachPolicyBudgets syncs the budget store on every policy snapshot the
// runtime publishes from now on, and once now.
func (p *MCPProxyServer) attachPolicyBudgets() {
	if p.mainServer == nil || p.mainServer.runtime == nil {
		return
	}
	rt := p.mainServer.runtime
	rt.OnPolicyPublished(func(snap *runtime.PolicySnapshot) {
		var compiled *policydoc.Compiled
		if snap != nil && snap.Active {
			compiled = snap.Compiled
		}
		p.policyLimits.sync(compiled, p.policyLimits.clock())
	})
	p.policyLimits.sync(p.livePolicyCompiled(), p.policyLimits.clock())
}

// policyBudgetOptions are the DecideCall options of a call that may be
// dispatched: the core's budget store, charged at now, after syncing it to
// the revision in force.
func (p *MCPProxyServer) policyBudgetOptions(now time.Time) []policydoc.DecideOption {
	p.policyLimits.sync(p.livePolicyCompiled(), now)
	return []policydoc.DecideOption{policydoc.WithBudget(p.policyLimits.store(), now)}
}

// policyBudgetPreview is the DecideCall option of a decision that must not
// charge anything (explain, suggestions): the live budgets, read only.
func (p *MCPProxyServer) policyBudgetPreview() policydoc.DecideOption {
	return policydoc.WithBudgetPreview(p.policyLimits.store(), p.policyLimits.clock())
}
