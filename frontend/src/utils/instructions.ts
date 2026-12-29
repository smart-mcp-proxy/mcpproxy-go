// Spec 146 PR-2: pure helpers for the reviewed upstream instructions UI.
//
// Every text these helpers handle was written by an upstream server. The UI
// renders it as plain text only (v-text / text interpolation, never v-html or
// Markdown), and `revealHidden` makes characters a reader cannot see visible,
// so a review never approves something it could not read.
import { i18n } from '@/i18n'
import type { AttentionItem, InstructionsResponse, InstructionsScanView, ReviewQueueRow } from '@/types'
import type { StatusTone } from '@/utils/healthTone'
import { lineDiff, type LineOp } from '@/utils/skills'
import {
  AttentionKindInstructionsReview,
  InstructionsStatusAbsent, InstructionsStatusApproved, InstructionsStatusBlocked, InstructionsStatusChanged,
  InstructionsStatusChecking, InstructionsStatusNone, InstructionsStatusOff, InstructionsStatusPending,
  InstructionsStatusUnusable, type InstructionsStatus,
} from '@/types/contracts'

// Translated on access, never at module load: the locale can change at runtime.
const t = (key: string, params?: Record<string, unknown>): string =>
  params ? i18n.global.t(key, params) : i18n.global.t(key)

/** Message key for each `instructions_status` value (terminology family `instructions_status`). */
export const INSTRUCTIONS_STATUS_KEYS: Record<InstructionsStatus, string> = {
  [InstructionsStatusNone]: 'servers.instructions.status.none',
  [InstructionsStatusChecking]: 'servers.instructions.status.checking',
  [InstructionsStatusPending]: 'servers.instructions.status.pending',
  [InstructionsStatusApproved]: 'servers.instructions.status.approved',
  [InstructionsStatusChanged]: 'servers.instructions.status.changed',
  [InstructionsStatusUnusable]: 'servers.instructions.status.unusable',
  [InstructionsStatusAbsent]: 'servers.instructions.status.absent',
  [InstructionsStatusBlocked]: 'servers.instructions.status.blocked',
  [InstructionsStatusOff]: 'servers.instructions.status.off',
}

export function instructionsStatusLabel(status: string | undefined | null): string {
  if (!status) return ''
  const key = INSTRUCTIONS_STATUS_KEYS[status as InstructionsStatus]
  return key ? t(key) : status
}

export function instructionsStatusTone(status: string | undefined | null): StatusTone {
  switch (status) {
    case InstructionsStatusApproved: return 'ok'
    case InstructionsStatusPending: case InstructionsStatusChanged: return 'review'
    case InstructionsStatusChecking: return 'busy'
    case InstructionsStatusBlocked: return 'error'
    case InstructionsStatusUnusable: case InstructionsStatusOff: return 'off'
    default: return 'neutral'
  }
}

/** The Instructions tab is offered to administrators once the core reports a state other than `none`. */
export function instructionsTabVisible(status: string | undefined | null): boolean {
  return !!status && status !== InstructionsStatusNone
}

/** Statuses whose current text an operator can approve (a hash-bound decision does not wait for `checking`). */
const APPROVABLE = new Set<string>([InstructionsStatusPending, InstructionsStatusChanged, InstructionsStatusChecking])

/** The hash an operator approval binds to, or '' when the current text cannot be approved. */
export function approvableInstructionsHash(v: InstructionsResponse | null | undefined): string {
  if (!v || !v.current?.hash || v.status === InstructionsStatusOff) return ''
  // A block does not stop a review: the text underneath it (record_status) can be approved and the block stays.
  const status = v.blocked ? v.record_status : v.status
  return status && APPROVABLE.has(status) ? v.current.hash : ''
}

/**
 * The `expected_instructions_hash` of a server approval (FR-009): the current
 * text the review shows when it waits for review, else '' (nothing sent, the
 * instructions stay as they are). Blocked or switched-off instructions are not
 * bound: the server approval never approves them.
 */
export function serverApprovalInstructionsHash(v: InstructionsResponse | null | undefined): string {
  if (!v || v.blocked || !APPROVABLE.has(v.status)) return ''
  return approvableInstructionsHash(v)
}

export const AUTOMATIC_APPROVERS = new Set(['baseline', 'scan', 'auto'])

export function isAutomaticApproval(by: string | undefined | null): boolean {
  return !!by && AUTOMATIC_APPROVERS.has(by)
}

export function approvedByLabel(by: string | undefined | null): string {
  switch (by) {
    case 'baseline': return 'automatically (first text, clean scan)'
    case 'scan': return 'automatically (clean scan, trust mode scan)'
    case 'auto': return 'automatically (trust mode auto)'
    case undefined: case null: case '': return 'unknown'
    default: return by
  }
}

function scanClean(s: InstructionsScanView | null | undefined): boolean {
  return !!s && s.complete && s.verdict === 'clean'
}

/**
 * Whether an approved copy is withheld from agents (FR-011): an automatic
 * approval whose served-copy check is not clean and complete. Blocked and
 * switched-off copies are not "withheld"; they have their own status.
 */
export function instructionsWithheld(v: InstructionsResponse | null | undefined): boolean {
  if (!v || !v.approved || v.served || v.blocked || v.status === InstructionsStatusOff) return false
  return isAutomaticApproval(v.approved.approved_by) && !scanClean(v.served_check)
}

/** Whether the record needs an administrator (the same rule as the `instructions_review` attention kind). */
export function instructionsNeedReview(v: InstructionsResponse | null | undefined): boolean {
  if (!v) return false
  return v.status === InstructionsStatusPending || v.status === InstructionsStatusChanged || instructionsWithheld(v)
}

/** A one-line answer to "what do agents get?". */
export function instructionsServedText(v: InstructionsResponse): string {
  if (v.status === InstructionsStatusOff) return t('servers.instructions.served.off')
  if (v.blocked) return t('servers.instructions.served.blocked')
  if (v.served && v.approved) return t('servers.instructions.served.approved')
  if (v.status === InstructionsStatusAbsent) return t('servers.instructions.served.absent')
  if (v.status === InstructionsStatusUnusable) return t('servers.instructions.served.unusable')
  if (instructionsWithheld(v)) return t('servers.instructions.served.withheld')
  if (v.approved) return t('servers.instructions.served.quarantinedOrDisabled')
  return t('servers.instructions.served.notApproved')
}

export function hashPrefix(hash: string | undefined | null): string {
  if (!hash) return ''
  return hash.length > 16 ? `${hash.slice(0, 16)}…` : hash
}

// Characters a reader cannot see, or that change how the text around them
// reads: C0/C1 controls (except line feed), soft hyphen, combining grapheme
// joiner, Hangul and Mongolian fillers, zero-width and bidirectional controls,
// unusual spaces, word joiners and invisible operators, the BOM, interlinear
// annotation marks, variation selectors and the tag block.
// Code points as numbers (not escapes) so the source stays plain ASCII.
const HIDDEN_RANGES: Array<[number, number]> = [
  [0x00, 0x09], [0x0b, 0x1f], [0x7f, 0xa0], [0xad, 0xad], [0x34f, 0x34f], [0x61c, 0x61c], [0x115f, 0x1160], [0x17b4, 0x17b5],
  [0x180b, 0x180f], [0x2000, 0x200f], [0x2028, 0x202f], [0x205f, 0x206f], [0x3000, 0x3000], [0x3164, 0x3164],
  [0xfe00, 0xfe0f], [0xfeff, 0xfeff], [0xffa0, 0xffa0], [0xfff9, 0xfffb], [0x1bca0, 0x1bca3], [0x1d173, 0x1d17a], [0xe0000, 0xe007f], [0xe0100, 0xe01ef],
]

function isHidden(cp: number): boolean {
  return HIDDEN_RANGES.some(([lo, hi]) => cp >= lo && cp <= hi)
}

function codePointLabel(ch: string): string {
  const cp = ch.codePointAt(0) ?? 0
  if (cp === 0x09) return '⟦TAB⟧'
  return `⟦U+${cp.toString(16).toUpperCase().padStart(4, '0')}⟧`
}

/**
 * The text with every hidden or control character replaced by a visible
 * `⟦U+XXXX⟧` marker (tab: `⟦TAB⟧`), and trailing spaces on a line shown as `·`.
 * Line feeds are kept so the text keeps its lines.
 */
export function revealHidden(text: string): string {
  return text
    .split('\n')
    .map(line => {
      let shown = ''
      for (const ch of line) shown += isHidden(ch.codePointAt(0) ?? 0) ? codePointLabel(ch) : ch
      const trailing = /( +)$/.exec(shown)
      return trailing ? shown.slice(0, shown.length - trailing[1].length) + '·'.repeat(trailing[1].length) : shown
    })
    .join('\n')
}

/** Whether `revealHidden` changed anything: the text holds characters a reader cannot see. */
export function hasHiddenCharacters(text: string): boolean {
  return revealHidden(text) !== text
}

export interface InstructionsDiff { tooLarge: boolean; ops: LineOp[] }

/** Line diff before → after, each line with its hidden characters revealed. */
export function instructionsDiff(before: string, after: string): InstructionsDiff {
  const res = lineDiff(before, after)
  return { tooLarge: res.tooLarge, ops: res.ops.map(op => (op.op === 'skip' ? op : { op: op.op, text: revealHidden(op.text) })) }
}

export type InstructionsAction = 'approve' | 'block' | 'unblock'

const MESSAGE_CODE = /^(server_replaced|review_out_of_date|instructions_unusable)\b(?=:|$)/

/** Operator-facing words for a refused instructions decision; nothing was written in any of them. */
export function instructionsErrorNotice(code: string | undefined, message: string | undefined, action: InstructionsAction): string {
  const resolved = code || MESSAGE_CODE.exec(message ?? '')?.[1] || (message && /out of date/i.test(message) ? 'review_out_of_date' : undefined)
  switch (resolved) {
    case 'review_out_of_date':
      return 'The instructions changed since you opened them, so nothing was approved. The newest text is shown now; review it again.'
    case 'server_replaced':
      return 'This server was removed and added again since you opened it, so nothing was changed. The page was reloaded; review it again.'
    case 'instructions_unusable':
      return 'This text cannot be approved (it is empty, too large, or review is off). Nothing was approved.'
    default:
      return `${action === 'approve' ? 'Approval' : action === 'block' ? 'Block' : 'Unblock'} failed: ${message || 'unknown error'}. Nothing was changed.`
  }
}

/** Whether an `instructions.changed` (or `review.changed`) frame is about this server. */
export function instructionsChangeIncludesServer(event: Event, serverName: string): boolean {
  const detail = (event as CustomEvent).detail
  const payload = detail?.payload ?? detail
  // `resync` (sent when the event stream reconnects) covers every server: a frame may have been missed.
  return payload?.resync === true || payload?.server === serverName || (Array.isArray(payload?.servers) && payload.servers.includes(serverName))
}

const ACTIVITY_ACTION_LABELS: Record<string, string> = {
  baselined: 'First text approved after a clean scan',
  auto_approved: 'Change approved automatically',
  held_changed: 'Change held for review',
  pending: 'Held for review',
  restored: 'Approved text restored',
  approved: 'Approved by an operator',
  blocked: 'Blocked',
  unblocked: 'Unblocked',
  unusable: 'Text unusable',
  absent: 'No instructions sent',
  withheld: 'Approved text withheld by the scan',
}

/** The Details line of an `instructions_change` activity row (the row never carries the text). */
export function instructionsActivitySummary(metadata: Record<string, unknown> | undefined | null): string {
  if (!metadata) return ''
  const action = typeof metadata.action === 'string' ? metadata.action : ''
  if (!action) return ''
  const label = ACTIVITY_ACTION_LABELS[action] ?? action
  const prev = typeof metadata.previous_hash === 'string' ? metadata.previous_hash : ''
  const cur = typeof metadata.current_hash === 'string' ? metadata.current_hash : ''
  const hashes = prev && cur && prev !== cur ? `${hashPrefix(prev)} → ${hashPrefix(cur)}` : hashPrefix(cur || prev)
  return hashes ? `${label} · ${hashes}` : label
}

// ---- Review queue ----
// The core's review queue (GET /api/v1/review) lists servers and tool/skill
// reviews; held instructions reach the Web UI as `instructions_review`
// attention items (administrator-only). The Review page merges them in.

export const REVIEW_KIND_INSTRUCTIONS_REVIEW = 'instructions_review'

export function instructionsReviewLink(server: string) {
  return { path: `/servers/${encodeURIComponent(server)}`, query: { tab: 'instructions' } }
}

/**
 * The queue rows with every server that has an `instructions_review` item
 * marked (`instructions_review: true`), and a row of kind
 * `instructions_review` added for a server the queue does not list.
 */
export function mergeInstructionsReviews(rows: ReviewQueueRow[], items: AttentionItem[] | undefined | null): ReviewQueueRow[] {
  const held = new Map<string, AttentionItem>()
  for (const item of items ?? []) {
    if (item.kind === AttentionKindInstructionsReview && item.subject?.type === 'server' && item.subject.name) held.set(item.subject.name, item)
  }
  if (held.size === 0) return rows
  const out = rows.map(r => (held.has(r.server) ? { ...r, instructions_review: true } : r))
  const listed = new Set(rows.map(r => r.server))
  for (const [server, item] of held) {
    if (listed.has(server)) continue
    // Attention items cover enabled servers only.
    out.push({ server, kind: REVIEW_KIND_INSTRUCTIONS_REVIEW, quarantined: false, enabled: true, instructions_review: true, since: item.since })
  }
  return out
}

// Exported for the status vocabulary test: every record status has words.
export const INSTRUCTIONS_RECORD_STATUSES = [
  InstructionsStatusChecking, InstructionsStatusPending, InstructionsStatusApproved,
  InstructionsStatusChanged, InstructionsStatusUnusable, InstructionsStatusAbsent,
] as const
