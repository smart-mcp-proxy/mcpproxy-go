// Spec 149 FR-041: the policy save path shared by the profile editor and the
// history's rollback. The candidate is diffed against the head first (shown
// with the backup notice before anything is sent), then written with the base
// revision the editor loaded in If-Match. The outcome is one of five kinds the
// pages render the same way.

import api from '@/services/api'
import type { ApiError } from '@/services/api'
import type { PolicyCandidateView, PolicyDocument, PolicyIssue, PolicyProposal, PolicyRevision, PolicyRuleOp, PolicyWriteOutcome } from '@/types/policy'

export type PolicySaveResult =
  | { kind: 'applied'; revision: PolicyRevision | null; label: string; warnings: PolicyIssue[]; noChange: boolean }
  | { kind: 'proposal'; proposal: PolicyProposal }
  | { kind: 'conflict'; current: number | null; message: string }
  | { kind: 'invalid'; errors: PolicyIssue[]; warnings: PolicyIssue[]; message: string }
  | { kind: 'refused'; error: ApiError }

/** The answer of POST /policy/diff, with whether the head moved since `base`. */
export interface PolicyPreview {
  view: PolicyCandidateView
  stale: boolean
}

export async function previewPolicyDocument(document: PolicyDocument, base: number): Promise<PolicyPreview> {
  const view = await api.diffPolicy({ document })
  return { view, stale: view.base_revision !== base }
}

/** POST /policy/diff for per-rule ops, with whether the head moved since `base`. */
export async function previewPolicyOps(ops: PolicyRuleOp[], base: number): Promise<PolicyPreview> {
  const view = await api.diffPolicy({ ops })
  return { view, stale: view.base_revision !== base }
}

/** PATCH /policy/rules against `base` (If-Match). Never throws. */
export async function savePolicyOps(ops: PolicyRuleOp[], base: number, extra: { reason?: string; decision_id?: string } = {}): Promise<PolicySaveResult> {
  try {
    return outcomeToResult(await api.patchPolicyRules(ops, base, extra))
  } catch (err) {
    return errorToResult(err)
  }
}

export function outcomeToResult(out: PolicyWriteOutcome): PolicySaveResult {
  if (out.status === 202 && out.proposal) return { kind: 'proposal', proposal: out.proposal }
  return { kind: 'applied', revision: out.revision ?? null, label: out.label ?? '', warnings: out.warnings ?? [], noChange: out.no_change === true }
}

export function errorToResult(err: unknown): PolicySaveResult {
  // Duck-typed: callers (and tests) may hand in any thrown value.
  const e = (err && typeof err === 'object' ? err : { message: String(err) }) as ApiError
  if (typeof e.status !== 'number') (e as { status: number }).status = 0
  if (e.status === 409 && (e.code === 'revision_conflict' || e.code === 'proposal_stale')) {
    return { kind: 'conflict', current: e.current_revision ?? null, message: e.message }
  }
  if (e.status === 422 && e.code === 'policy_invalid') return { kind: 'invalid', errors: e.errors ?? [], warnings: e.warnings ?? [], message: e.message }
  return { kind: 'refused', error: e }
}

/** Writes the whole document against `base` (If-Match). Never throws. */
export async function savePolicyDocument(document: PolicyDocument, base: number): Promise<PolicySaveResult> {
  try {
    return outcomeToResult(await api.putPolicy(document, base))
  } catch (err) {
    return errorToResult(err)
  }
}

/** Rolls back to a kept revision against `base` (If-Match). Never throws. */
export async function rollbackPolicyTo(to: number, base: number): Promise<PolicySaveResult> {
  try {
    return outcomeToResult(await api.rollbackPolicy(to, base))
  } catch (err) {
    return errorToResult(err)
  }
}

export function conflictText(current: number | null): string {
  return current
    ? `The policy changed while you were editing (it is now at revision ${current}). Nothing was saved. Reload to start from the current policy.`
    : 'The policy changed while you were editing. Nothing was saved. Reload to start from the current policy.'
}

export function proposalText(p: PolicyProposal): string {
  return `The change widens access, so it was stored as proposal ${p.id} and waits for an administrator to approve it. Nothing changed yet.`
}

export const LABEL_TEXT: Record<string, string> = {
  narrowing: 'Narrows access',
  widening: 'Widens access',
  initial: 'First revision',
}

const SUMMARY_PARTS: Array<[keyof import('@/types/policy').PolicySummary, string]> = [
  ['profiles_added', 'profiles added'],
  ['profiles_changed', 'profiles changed'],
  ['profiles_removed', 'profiles removed'],
  ['rules_added', 'rules added'],
  ['rules_changed', 'rules changed'],
  ['rules_removed', 'rules removed'],
  ['bindings_added', 'bindings added'],
  ['bindings_changed', 'bindings changed'],
  ['bindings_removed', 'bindings removed'],
]

/** A one-line summary of a revision or proposal ("rules added: work/deny-1; …"). */
export function summaryText(s: import('@/types/policy').PolicySummary | null | undefined): string {
  if (!s) return ''
  const parts: string[] = []
  for (const [key, label] of SUMMARY_PARTS) {
    const list = s[key]
    if (Array.isArray(list) && list.length) parts.push(`${label}: ${list.join(', ')}`)
  }
  if (s.requires_changed) parts.push('requires changed')
  if (s.version_changed) parts.push('version changed')
  return parts.join('; ')
}
