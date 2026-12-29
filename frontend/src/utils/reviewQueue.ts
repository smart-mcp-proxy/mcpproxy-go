import { i18n } from '@/i18n'
import type { ReviewQueueRow } from '@/types'
import { REVIEW_KIND_INSTRUCTIONS_REVIEW, instructionsReviewLink } from '@/utils/instructions'

// The scope line and row subtitles below render on the Review page, in the
// sidebar badge tooltip and in ReviewQueueList, so every fragment goes through
// the review catalog (Spec 147). tests/unit/i18n-catalog.spec.ts keeps
// copy-looking literals out of these return statements.

const t = (key: string, params?: Record<string, unknown>): string => i18n.global.t(key, params ?? {})

// UX-04: the review queue lists every server that is owed a review, including
// disabled ones. Only enabled servers hold up a live agent, so those are the
// "active blockers" (the same population the Home attention list counts).
// A core that predates the `enabled` field omits it; that reads as enabled.
export function isActiveBlocker(row: ReviewQueueRow): boolean {
  return row.enabled !== false
}

export interface ReviewQueueSummary { total: number; active: number; deferred: number }

export function summarizeReviewQueue(rows: ReviewQueueRow[] | undefined): ReviewQueueSummary {
  const list = rows ?? []
  const active = list.filter(isActiveBlocker).length
  return { total: list.length, active, deferred: list.length - active }
}

export function reviewQueueScopeText(s: ReviewQueueSummary): string {
  if (s.total === 0) return t('review.queue.nothingWaiting')
  const blockers = t('review.queue.activeBlockers', { count: s.active })
  if (s.deferred === 0) return t('review.queue.scopeActive', { count: s.total, blockers })
  const where = t('review.queue.deferredServers', { count: s.deferred })
  return t('review.queue.scopeDeferred', { count: s.total, blockers, where })
}

// Spec 125: held skills. The core sends skills_pending / skills_changed and
// skill_review rows to administrators only.
export const REVIEW_KIND_SKILL_REVIEW = 'skill_review'

export function heldSkillCount(row: ReviewQueueRow): number {
  return (row.skills_pending ?? 0) + (row.skills_changed ?? 0)
}

function heldSkillsText(row: ReviewQueueRow): string {
  const total = heldSkillCount(row)
  if (total === 0) return ''
  const changed = row.skills_changed ?? 0
  const head = t('review.queue.rowSkills', { count: total })
  return changed > 0 ? `${head} · ${t('review.queue.rowChanged', { count: changed })}` : head
}

// The one-line summary under a queue row's server name.
export function reviewQueueRowSubtitle(row: ReviewQueueRow): string {
  const instructions = row.instructions_review ? t('review.queue.rowInstructionsShort') : ''
  if (row.kind === REVIEW_KIND_INSTRUCTIONS_REVIEW) return t('review.queue.rowInstructionsReview')
  if (row.kind === 'server_review') {
    return instructions ? `${t('review.queue.rowServerReview')} · ${instructions}` : t('review.queue.rowServerReview')
  }
  const skills = heldSkillsText(row)
  const parts = row.kind === REVIEW_KIND_SKILL_REVIEW
    ? [skills]
    : [t('review.queue.rowTools', { count: row.pending ?? 0, changed: t('review.queue.rowChanged', { count: row.changed ?? 0 }) }), skills]
  if (instructions) parts.push(instructions)
  return parts.filter(Boolean).join(' · ')
}

// A queue action opens the Skills tab with the same scope as the queue.
export function serverSkillsReviewLink(server: string) {
  return { path: `/servers/${encodeURIComponent(server)}`, query: { tab: 'skills', state: 'needs-review' } }
}

// The row's Review link: a skill-only row opens the Skills tab, every other
// row the tool review (keeping a ?change= filter).
export function reviewQueueRowLink(row: ReviewQueueRow, change?: string) {
  if (row.kind === REVIEW_KIND_SKILL_REVIEW) return serverSkillsReviewLink(row.server)
  // Spec 146: an instructions-only row opens the server's Instructions tab.
  if (row.kind === REVIEW_KIND_INSTRUCTIONS_REVIEW) return instructionsReviewLink(row.server)
  return { path: `/review/${encodeURIComponent(row.server)}`, query: { ...(change ? { change } : {}) } }
}

export type ReviewSort = 'name' | 'impact' | 'age'

export function sortReviewRows(rows: ReviewQueueRow[], sort: ReviewSort): ReviewQueueRow[] {
  const out = rows.slice()
  const byName = (a: ReviewQueueRow, b: ReviewQueueRow) => a.server.localeCompare(b.server)
  if (sort === 'impact') {
    const impact = (r: ReviewQueueRow) => (r.pending ?? 0) + (r.changed ?? 0) + heldSkillCount(r) + (r.instructions_review ? 1 : 0) + (r.kind === 'server_review' ? (r.tools_captured ?? 0) : 0)
    // Active blockers first, then the most tools and skills waiting.
    out.sort((a, b) => Number(isActiveBlocker(b)) - Number(isActiveBlocker(a)) || impact(b) - impact(a) || byName(a, b))
  } else if (sort === 'age') {
    // Oldest waiting first; rows with no timestamp last.
    const t = (r: ReviewQueueRow) => (r.since ? Date.parse(r.since) : Number.POSITIVE_INFINITY)
    out.sort((a, b) => (t(a) === t(b) ? byName(a, b) : t(a) - t(b)))
  } else {
    out.sort(byName)
  }
  return out
}
