import { describe, it, expect } from 'vitest'
import { mount } from '@vue/test-utils'
import AutoRoutingDecision from '@/components/AutoRoutingDecision.vue'
import { autoRoutingView } from '@/utils/autoRouting'
import type { AutoRoutingStatus } from '@/types'

// Spec 104 FR-023. The wording mirrors AutoRoutingPresentationTests.swift.
const decided: AutoRoutingStatus = {
  state: 'decided',
  budget_tokens: 12000,
  other_scopes: 2,
  decision: {
    rung: 'direct_deferred',
    reason: 'fitted',
    budget_tokens: 12000,
    scope: { category: 'unscoped' },
    candidates: [
      { rung: 'direct_full', tokens: 15210 },
      { rung: 'direct_deferred', tokens: 8214 },
      { rung: 'retrieve_compact', tokens: 2950 },
    ],
  },
}

describe('auto routing decision', () => {
  it('shows the served list, the figures and the reason', () => {
    const w = mount(AutoRoutingDecision, { props: { status: decided } })
    expect(w.find('[data-test="auto-routing-served"]').text()).toBe('All tools, signatures')
    expect(w.find('[data-test="auto-routing-figures"]').text()).toBe('8,214 of 12,000 tokens')
    expect(w.find('[data-test="auto-routing-reason"]').text()).toBe('Fits the budget. More complete lists are preferred.')
    expect(w.find('[data-test="auto-routing-candidate-direct_full"]').text()).toContain('15,210 tokens')
    expect(w.find('[data-test="auto-routing-note"]').text()).toBe('2 other scopes have their own decisions.')
  })

  it('shows no measured figures for a fallback', () => {
    const v = autoRoutingView({
      state: 'catalog_pending',
      budget_tokens: 12000,
      decision: {
        rung: 'retrieve_compact',
        reason: 'catalog_pending',
        budget_tokens: 12000,
        candidates: [{ rung: 'retrieve_compact', tokens: null }],
      },
    })
    expect(v.served).toBe('Search first')
    expect(v.figures).toBe('budget 12,000 tokens')
    expect(v.reason).toBe('Not measured: servers were still starting.')
    expect(v.candidates).toEqual([])
  })

  it('names the states without an unscoped decision', () => {
    const none = autoRoutingView({ state: 'no_session_evaluated', budget_tokens: 9000 })
    expect(none.heading).toBe('No decision yet: no client has connected to /mcp since the start.')
    expect(none.figures).toBe('budget 9,000 tokens')

    const scoped = autoRoutingView({
      state: 'no_unscoped_verdict',
      budget_tokens: 9000,
      overridden_by_environment: true,
      decision: {
        rung: 'retrieve_compact',
        reason: 'budget_below_all',
        budget_tokens: 1000,
        scope: { category: 'profile', profile: 'work' },
      },
    })
    expect(scoped.heading).toBe('Only clients with a token or profile have connected. Latest, for profile work:')
    expect(scoped.warn).toBe(true)
    expect(scoped.notes).toEqual([
      'The budget is now 9,000 tokens, for new sessions.',
      'MCPPROXY_CONTEXT_BUDGET_TOKENS sets the budget; the saved setting has no effect.',
    ])
    expect(
      autoRoutingView({
        state: 'no_unscoped_verdict',
        budget_tokens: 1,
        decision: {
          rung: 'retrieve_compact',
          reason: 'fitted',
          budget_tokens: 1,
          scope: { category: 'profile', profile: 'work' },
          historical: true,
        },
      }).heading
    ).toBe('Only clients with a token or profile have connected. Latest, now expired, for profile work:')
    expect(autoRoutingView({ state: 'no_retained_verdict', budget_tokens: 1 }).heading).toBe(
      'The last decision has expired. It was:'
    )
    expect(autoRoutingView(null).heading).toBe('No decision reported.')
  })
})
