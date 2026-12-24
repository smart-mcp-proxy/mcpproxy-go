/**
 * What the header switcher says about `routing_mode: "auto"` (Spec 104): the
 * latest verdict for a session without a token or profile scope, or the
 * nearest thing to it, named as what it is.
 */
import type { AutoRoutingDecision, AutoRoutingStatus } from '@/types'

/** Kept in step with AutoRoutingPresentation.swift. */
export const RUNG_LABELS: Record<string, string> = {
  direct_full: 'All tools, full schemas',
  direct_deferred: 'All tools, signatures',
  retrieve_compact: 'Search first',
}

const REASONS: Record<string, string> = {
  fitted: 'Fits the budget. More complete lists are preferred.',
  held_by_hysteresis: 'Kept from the previous session: a list size is within 10% of the budget.',
  budget_below_all: 'Nothing fits the budget, so search first is served.',
  catalog_pending: 'Not measured: servers were still starting.',
  tokenizer_unavailable: 'Not measured: token counting is off or failed.',
  measurement_error: 'Not measured: measuring failed, see the core log.',
}

export const AUTO_ROUTING_FALLBACKS = ['catalog_pending', 'tokenizer_unavailable', 'measurement_error']

export interface AutoRoutingCandidateView {
  rung: string
  label: string
  /** "8,214 tokens", or "not measured". */
  figure: string
  chosen: boolean
}

export interface AutoRoutingView {
  /** What the decision below is, or why there is none. */
  heading: string
  /** Label of the served list; empty without a decision. */
  served: string
  /** "8,214 of 12,000 tokens"; "budget 12,000 tokens" when nothing was measured. */
  figures: string
  reason: string
  /** The reason is something the operator should act on. */
  warn: boolean
  candidates: AutoRoutingCandidateView[]
  notes: string[]
}

const count = (n: number) => n.toLocaleString('en-US')

export function rungLabel(rung: string): string {
  return RUNG_LABELS[rung] ?? rung
}

function heading(status: AutoRoutingStatus): string {
  const d = status.decision
  switch (status.state) {
    case 'no_session_evaluated':
      return 'No decision yet: no client has connected to /mcp since the start.'
    case 'no_unscoped_verdict': {
      const scope = d?.scope?.profile ? `profile ${d.scope.profile}` : 'a scoped client'
      return `Only clients with a token or profile have connected. Latest,${d?.historical ? ' now expired,' : ''} for ${scope}:`
    }
    case 'no_retained_verdict':
      return 'The last decision has expired. It was:'
    case 'no_current_authorized_verdict':
      return 'No decision for this credential.'
    default:
      return d ? 'Latest session got' : 'No decision reported.'
  }
}

function figures(d: AutoRoutingDecision): string {
  const tokens = d.candidates?.find((c) => c.rung === d.rung)?.tokens
  const budget = count(d.budget_tokens)
  return tokens == null ? `budget ${budget} tokens` : `${count(tokens)} of ${budget} tokens`
}

export function autoRoutingView(status: AutoRoutingStatus | null | undefined): AutoRoutingView {
  const d = status?.decision
  const view: AutoRoutingView = {
    heading: status ? heading(status) : 'No decision reported.',
    served: '',
    figures: '',
    reason: '',
    warn: false,
    candidates: [],
    notes: [],
  }
  if (!status) return view
  if (d) {
    view.served = rungLabel(d.rung)
    view.figures = figures(d)
    view.reason = REASONS[d.reason] ?? d.reason
    view.warn = d.reason === 'budget_below_all' || d.reason === 'tokenizer_unavailable' || d.reason === 'measurement_error'
    if (!AUTO_ROUTING_FALLBACKS.includes(d.reason)) {
      view.candidates = (d.candidates ?? []).map((c) => ({
        rung: c.rung,
        label: rungLabel(c.rung),
        figure: c.tokens == null ? 'not measured' : `${count(c.tokens)} tokens`,
        chosen: c.rung === d.rung,
      }))
    }
    if (d.budget_tokens !== status.budget_tokens) {
      view.notes.push(`The budget is now ${count(status.budget_tokens)} tokens, for new sessions.`)
    }
  } else {
    view.figures = `budget ${count(status.budget_tokens)} tokens`
  }
  if (status.other_scopes) {
    view.notes.push(
      status.other_scopes === 1
        ? '1 other scope has its own decision.'
        : `${status.other_scopes} other scopes have their own decisions.`
    )
  }
  if (status.overridden_by_environment) {
    view.notes.push('MCPPROXY_CONTEXT_BUDGET_TOKENS sets the budget; the saved setting has no effect.')
  }
  return view
}
