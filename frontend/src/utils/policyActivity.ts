// Spec 149 US7 (FR-045 / FR-046): what the Activity page says about a call a
// policy rule refused, and where a policy_change row links to.

import type { RouteLocationRaw } from 'vue-router'
import type { ActivityPolicyChange, ActivityPolicyRule } from '@/types/api'

// The refusal reasons of FR-020, in words.
const REASONS: Record<string, string> = {
  denied_by_rule: 'A deny rule matched the call, so it was denied.',
  requirement_failed: 'A requirement of a require rule did not hold for the call.',
  allow_conditions_failed: 'The tool is admitted only by allow rules with conditions, and none of them held for the call.',
  rate_limited: 'A limit rule had no calls left in its window.',
  approval_denied: 'An ask rule needed a person to confirm the call, and the call was declined.',
  approval_unavailable: 'An ask rule needed a person to confirm the call, but the client could not ask.',
  rule_unevaluable: 'A rule could not be evaluated for this call (for example its condition failed at run time), so the call was refused.',
}

export function refusalReasonText(reason: string): string {
  return REASONS[reason] ?? reason
}

/** The profile editor opened at the rule, as it was at the refusal's revision. */
export function ruleLinkFor(ref: Pick<ActivityPolicyRule, 'profile' | 'rule_id' | 'revision'>): RouteLocationRaw {
  return { name: 'profile-editor', params: { name: ref.profile }, query: { rule: ref.rule_id, revision: String(ref.revision) } }
}

/**
 * Where a policy_change row links to: an applied change (also an approved
 * proposal or a rollback) to the diff of its new revision; a proposal event to
 * the proposal's own diff and Approve / Reject; a rejected write to nothing.
 */
export function policyChangeLinks(p: ActivityPolicyChange): { revision?: RouteLocationRaw; proposal?: RouteLocationRaw } {
  const out: { revision?: RouteLocationRaw; proposal?: RouteLocationRaw } = {}
  const applied = p.outcome === 'applied' || p.outcome === 'approved'
  if (applied && p.revision) out.revision = { name: 'profiles', query: { revision: String(p.revision) } }
  if (p.proposal_id && p.outcome !== 'rejected') out.proposal = { name: 'profiles', query: { proposal: p.proposal_id } }
  return out
}

const OUTCOMES: Record<string, string> = {
  applied: 'Applied',
  no_change: 'No change',
  proposed: 'Stored as a proposal',
  approved: 'Proposal approved',
  rejected_proposal: 'Proposal rejected',
  stale: 'Proposal went stale',
  rejected: 'Refused',
  invalid_file: 'Invalid file edit (not loaded)',
  conflict_file: 'File edit conflicted (not loaded)',
}

export function policyChangeOutcomeText(outcome: string): string {
  return OUTCOMES[outcome] ?? outcome
}

/** One line for a policy_change row in the table ("Applied: revision 4 → 5, widens access"). */
export function policyChangeSummary(p: ActivityPolicyChange): string {
  const parts = [policyChangeOutcomeText(p.outcome)]
  if (p.revision && p.base !== undefined) parts.push(`revision ${p.base || 'none'} → ${p.revision}`)
  else if (p.revision) parts.push(`revision ${p.revision}`)
  else if (p.base) parts.push(`against revision ${p.base}`)
  if (p.proposal_id) parts.push(`proposal ${p.proposal_id}`)
  if (p.label) parts.push(p.label === 'widening' ? 'widens access' : p.label === 'narrowing' ? 'narrows access' : p.label)
  return `${parts[0]}: ${parts.slice(1).join(', ')}`.replace(/: $/, '')
}
