// Spec 149 US7 (FR-045, FR-045a, FR-046): what the Activity page says about a
// call a policy rule refused or let through, and where a policy_change row links to.

import type { RouteLocationRaw } from 'vue-router'
import type { ActivityPolicyAdmission, ActivityPolicyChange, ActivityPolicyRule, ActivityRecord } from '@/types/api'
import type { StatusTone } from '@/utils/healthTone'

// The refusal reasons of FR-020 and the admission reasons of FR-021b, in words.
const REASONS: Record<string, string> = {
  allowed_by_rule: 'An allow rule matched the call, so it was allowed.',
  denied_by_rule: 'A deny rule matched the call, so it was denied.',
  requirement_failed: 'A requirement of a require rule did not hold for the call.',
  allow_conditions_failed: 'The tool is admitted only by allow rules with conditions, and none of them held for the call.',
  rate_limited: 'A limit rule had no calls left in its window.',
  approval_denied: 'An ask rule needed a person to confirm the call, and the call was declined.',
  approval_unavailable: 'An ask rule needed a person to confirm the call, but the client could not ask.',
  approval_requested: 'An ask rule matched the call, so the client was asked for a person\'s approval.',
  approved: 'An ask rule matched the call, and a person approved it in the client.',
  rule_unevaluable: 'A rule could not be evaluated for this call (for example its condition failed at run time), so the call was refused.',
}

export function refusalReasonText(reason: string): string {
  return REASONS[reason] ?? reason
}

// Spec 149 FR-050: the statuses of the rows the ask step writes beside its
// refusals. Neither is a refusal, so neither offers a fix.
const DECISION_LABELS: Record<string, string> = {
  blocked: 'Blocked',
  approval_requested: 'Approval requested',
  approved: 'Approved by a person',
}

/** The words for a policy_decision row's decision. */
export function policyDecisionLabel(decision: string | undefined): string {
  if (!decision) return 'Blocked'
  return DECISION_LABELS[decision] ?? decision
}

/** Whether a policy_decision row is a refusal (only a refusal offers a fix). */
export function isPolicyRefusal(status: string | undefined): boolean {
  return status === 'blocked'
}

/** What let a call through when no allow rule decided it (reason within_max_tier). */
export function tierAdmissionText(a: Pick<ActivityPolicyAdmission, 'tier' | 'max_tier'>): string {
  const tool = a.tier ? `The tool is ${a.tier} tier, and the profile` : 'The profile'
  return `No allow rule decided this call. ${tool} ${a.max_tier ? `allows up to ${a.max_tier}` : 'sets no tier limit'}.`
}

/** The rule that decided a call, refused or let through, for RuleReference; null when none is recorded. */
export function callPolicyRef(a: Pick<ActivityRecord, 'policy_rule' | 'policy_admission'> | null | undefined): ActivityPolicyRule | null {
  if (a?.policy_rule) return a.policy_rule
  const admission = a?.policy_admission
  if (!admission?.rule_id) return null
  return { ...admission, rule_id: admission.rule_id, effect: admission.effect ?? '', args_complete: true }
}

/**
 * The one compact chip of a call's policy decision (Spec 124 FR-062a). Colour
 * is for the refusal only; null when the row carries no decision.
 */
export function callPolicyChip(a: (Pick<ActivityRecord, 'policy_rule' | 'policy_admission'> & { status?: string }) | null | undefined): { text: string; tone: StatusTone } | null {
  const rule = callPolicyRef(a)
  if (a?.policy_rule && rule) {
    if (a.status === 'approval_requested') return { text: `approval asked by ${rule.rule_id}`, tone: 'off' }
    if (a.status === 'approved') return { text: `approved, asked by ${rule.rule_id}`, tone: 'off' }
    return { text: `refused by ${rule.rule_id}`, tone: 'review' }
  }
  const admission = a?.policy_admission
  if (!admission) return null
  if (!rule) return { text: admission.tier ? `allowed by tier: ${admission.tier}` : 'allowed by tier', tone: 'off' }
  return { text: admission.reason === 'approved' ? `approved, asked by ${rule.rule_id}` : `allowed by ${rule.rule_id}`, tone: 'off' }
}

/** The profile editor opened at the rule, as it was at the decision's revision. */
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
