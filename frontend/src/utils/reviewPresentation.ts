import { i18n } from '@/i18n'
import type { ReviewScan, ReviewTool, ServerReviewResponse } from '@/types'

// Pure presentation rules for the web review screen. The native app maintains
// its own presentation and should be updated separately for wording parity.

const t = (key: string, params?: Record<string, unknown>): string => i18n.global.t(key, params ?? {})

export type ScanBannerSeverity = 'error' | 'warning' | 'success' | 'info'
export type ScanBannerAction = 'rescan' | 'scan-now' | 'none'

export interface ScanBanner {
  severity: ScanBannerSeverity
  text: string
  action: ScanBannerAction
}

/**
 * The scan line of the review screen. Returns null when the payload carries no
 * scan at all. The risk score is shown only for a scan that covers every
 * captured definition as it is now (`coverage: current`); a missing coverage
 * (an older core) reads as `none`.
 */
export function scanBanner(scan: ReviewScan | undefined | null, definitionsCaptured: boolean): ScanBanner | null {
  if (!scan) return null
  const coverage = definitionsCaptured ? (scan.coverage || 'none') : 'not_captured'
  switch (coverage) {
    case 'current': {
      const severity: ScanBannerSeverity = scan.verdict === 'dangerous' ? 'error' : scan.verdict === 'clean' ? 'success' : 'warning'
      const tools = scan.tools_scanned ?? 0
      return {
        severity,
        text: t('review.presentation.scanBaseline', { verdict: scan.verdict, risk: scan.risk_score ?? 0, count: tools }),
        action: 'none',
      }
    }
    case 'stale': {
      const names = scan.unscanned_tools ?? []
      const count = names.length
      const list = count > 0 ? ` (${names.join(', ')})` : ''
      return { severity: 'warning', text: t('review.presentation.scanStale', { count, list, verdict: scan.verdict }), action: 'rescan' }
    }
    case 'not_captured':
      return { severity: 'warning', text: t('review.presentation.scanNotChecked'), action: 'none' }
    case 'tools_not_scanned':
      return { severity: 'warning', text: t('review.presentation.scanNoDefinitions'), action: 'rescan' }
    case 'scanning':
      return { severity: 'info', text: t('review.presentation.scanInProgress'), action: 'none' }
    default:
      return { severity: 'warning', text: t('review.presentation.scanNotScanned'), action: 'scan-now' }
  }
}

export interface ReviewHeadline {
  state: 'review' | 'approved'
  title: string
  subtitle: string
}

const needsReview = (tool: ReviewTool) => tool.approval_status === 'pending' || tool.approval_status === 'changed'

/** Heading and subtitle: a server that is not quarantined and has nothing pending reads as approved. */
export function reviewHeadline(review: ServerReviewResponse): ReviewHeadline {
  const name = review.server.name
  if (review.server.quarantined) {
    return { state: 'review', title: t('review.presentation.reviewTitle', { name }), subtitle: t('review.presentation.reviewSubtitle') }
  }
  const tools = review.tools
  const pending = tools.filter(needsReview).length
  const approvedUnblocked = tools.filter(tool => tool.approval_status === 'approved' && !tool.disabled).length
  const blocked = tools.filter(tool => tool.disabled).length
  const readiness = t(`review.presentation.readiness.${readinessKey(review.server.readiness)}`)
  if (pending > 0) {
    return {
      state: 'review',
      title: t('review.presentation.reviewTitle', { name }),
      subtitle: t('review.presentation.pendingSubtitle', { count: pending, approved: approvedUnblocked, blocked, readiness }),
    }
  }
  if (tools.length === 0) {
    // Approved without seeing tools: still an approved server, just with nothing captured yet.
    return { state: 'approved', title: t('review.presentation.approvedTitle', { name }), subtitle: t('review.presentation.noToolsSubtitle', { readiness }) }
  }
  return { state: 'approved', title: t('review.presentation.approvedTitle', { name }), subtitle: t('review.presentation.approvedSubtitle', { approved: approvedUnblocked, blocked, total: tools.length, readiness }) }
}

function readinessKey(readiness: string | undefined): string {
  switch (readiness) {
    case 'disabled': return 'disabled'
    case 'connecting': return 'connecting'
    case 'connected': return 'connected'
    case 'auth_required': return 'authRequired'
    case 'error': return 'error'
    case 'disconnected': return 'disconnected'
    default: return 'unknown'
  }
}

export type ToolControl = 'allow-toggle' | 'approve-reject' | 'approved' | 'blocked'

/** Which control a tool row gets: the quarantine checkbox, Approve/Reject, or a plain state. */
export function toolState(tool: ReviewTool, quarantined: boolean): ToolControl {
  if (quarantined) return 'allow-toggle'
  if (tool.approval_status === 'approved') return tool.disabled ? 'blocked' : 'approved'
  return 'approve-reject'
}

// ---------------------------------------------------------------------------
// Default selection (Spec 109 fix-review-defaults, D43). The core decides which
// tools start checked (`default_allowed`); these helpers only read it. A payload
// from an older core has no field, which reads as false: every tool starts
// unchecked, so a mismatched core fails closed. The macOS app
// (ReviewPresentation in ReviewQueueView.swift) uses the same sentences.
// ---------------------------------------------------------------------------

export const REVIEW_SELECTION_HINT = t('review.presentation.selectionHint')

/** How the review tool list is ordered. */
export type ReviewSortOrder = 'review' | 'name' | 'server'
export const REVIEW_SORT_OPTIONS: { value: ReviewSortOrder; label: string }[] = [
  { value: 'review', label: t('review.presentation.sortOptions.review') },
  { value: 'name', label: t('review.presentation.sortOptions.name') },
  { value: 'server', label: t('review.presentation.sortOptions.server') },
]
const reviewRank = (t: ReviewTool) => (t.approval_status === 'changed' ? 0 : t.approval_status === 'pending' ? 1 : 2)

/**
 * The list in the chosen order, as a new array. 'review' puts what the
 * operator has to decide first (changed tools, then pending ones) and keeps
 * the server's order inside each group; 'server' is the order the core sent.
 */
export function sortReviewTools(tools: ReviewTool[], order: ReviewSortOrder): ReviewTool[] {
  if (order === 'server') return tools.slice()
  if (order === 'name') return tools.slice().sort((a, b) => a.name.localeCompare(b.name))
  return tools.map((tool, index) => ({ tool, index })).sort((a, b) => reviewRank(a.tool) - reviewRank(b.tool) || a.index - b.index).map(x => x.tool)
}

const isCleanRead = (t: ReviewTool) => t.tier === 'read' && t.scan_verdict === 'clean'

/**
 * The hint above the tool list. The core also pre-checks a tool that is
 * already approved (an auto-approved tool on a server still in quarantine, for
 * example), whatever its tier or scan state; when such a tool is on screen the
 * hint says so, or "only read-only tools with a clean scan" would be untrue.
 */
export const REVIEW_SELECTION_HINT_WITH_APPROVED = t('review.presentation.selectionHintWithApproved')
export function selectionHint(tools: ReviewTool[]): string {
  const approvedExtra = tools.some(tool => tool.default_allowed === true && tool.approval_status === 'approved' && !isCleanRead(tool))
  return approvedExtra ? t('review.presentation.selectionHintWithApproved') : t('review.presentation.selectionHint')
}

/** What the user explicitly chose for one tool, with the payload they saw. */
export interface SelectionChoice {
  allowed: boolean
  tool: ReviewTool
}

/** The names that start checked: the core's `default_allowed`, a missing field counting as false. */
export function initialSelection(tools: ReviewTool[]): string[] {
  return tools.filter(t => t.default_allowed === true).map(t => t.name)
}

function sameValue(a: unknown, b: unknown): boolean {
  if (a === b) return true
  if (a === null || b === null || typeof a !== 'object' || typeof b !== 'object') return false
  if (Array.isArray(a) !== Array.isArray(b)) return false
  const left = a as Record<string, unknown>
  const right = b as Record<string, unknown>
  const keys = new Set([...Object.keys(left), ...Object.keys(right)])
  for (const key of keys) {
    if (!sameValue(left[key], right[key])) return false
  }
  return true
}

/**
 * The selection after a reload. An explicit uncheck always survives; an
 * explicit check survives only while the tool's payload is the one the user
 * saw (a changed definition, verdict or tier falls back to the default).
 */
export function mergeSelection(tools: ReviewTool[], choices: Map<string, SelectionChoice>): string[] {
  return tools.filter(tool => {
    const choice = choices.get(tool.name)
    if (!choice) return tool.default_allowed === true
    if (!choice.allowed) return false
    return sameValue(choice.tool, tool) ? true : tool.default_allowed === true
  }).map(t => t.name)
}

/** Primary approve button: the exact count, or the blind-approval wording when nothing is captured. */
export function approveLabel(selected: number, total: number, definitionsCaptured: boolean): string {
  if (!definitionsCaptured || total === 0) return t('review.presentation.approveWithoutTools')
  return t('review.presentation.approveServer', { selected, count: total })
}

/** Tooltip of the approve-everything action: it does not re-enable tools blocked earlier. */
export const APPROVE_ALL_HINT = t('review.presentation.approveAllHint')

/** The explicit approve-everything action. */
export function approveAllLabel(total: number): string {
  return t('review.presentation.approveAll', { count: total })
}

// ---------------------------------------------------------------------------
// Scale controls (UX-03). Filtering and paging only decide which rows are
// DRAWN. The selection and the block list are always computed from the full
// tool list, so a filter, a page change or a refresh can never approve a tool
// the reviewer did not check, nor drop one they did.
// ---------------------------------------------------------------------------

export const REVIEW_PAGE_SIZES = [25, 50, 100] as const

export interface ReviewFilters {
  query: string
  tier: string // 'all' or a tier name
  state: string // 'all' | 'pending' | 'changed' | 'approved'
  selection: string // 'all' | 'allowed' | 'blocked'
}

export const NO_REVIEW_FILTERS: ReviewFilters = { query: '', tier: 'all', state: 'all', selection: 'all' }

export function hasActiveFilters(f: ReviewFilters): boolean {
  return f.query.trim() !== '' || f.tier !== 'all' || f.state !== 'all' || f.selection !== 'all'
}

/** Review-local filters over the FULL tool list; `allowed` is the full selection. */
export function filterReviewTools(tools: ReviewTool[], f: ReviewFilters, allowed: ReadonlySet<string>): ReviewTool[] {
  const q = f.query.trim().toLowerCase()
  return tools.filter(t => {
    if (q && !t.name.toLowerCase().includes(q) && !(t.description ?? '').toLowerCase().includes(q)) return false
    if (f.tier !== 'all' && t.tier !== f.tier) return false
    if (f.state !== 'all' && t.approval_status !== f.state) return false
    if (f.selection === 'allowed' && !allowed.has(t.name)) return false
    if (f.selection === 'blocked' && allowed.has(t.name)) return false
    return true
  })
}

/** Clamp a 1-based page into range for `total` rows. */
export function clampPage(page: number, total: number, pageSize: number): number {
  const pages = Math.max(1, Math.ceil(total / pageSize))
  return Math.min(Math.max(1, page), pages)
}

// ---------------------------------------------------------------------------
// Launch identity (UX-10). Only the backend-redacted review payload is shown.
// ---------------------------------------------------------------------------

const SAFE_WORD = /^[A-Za-z0-9_@%+=:,./-]+$/

/** POSIX sh single-quote an argument unless it is made only of safe characters. */
export function posixQuote(word: string): string {
  if (word === '') return "''"
  if (SAFE_WORD.test(word)) return word
  return `'${word.replace(/'/g, `'\\''`)}'`
}

/** The copyable launch line: command and arguments, POSIX-quoted. */
export function formatLaunchCommand(command: string, args: string[] = []): string {
  return [command, ...args].map(posixQuote).join(' ')
}

// Spec 117 PR-2 (#1566): binding an approval to the reviewed definitions, the same rule as the
// macOS tray (ReviewPresentation.expectedHashes) and the CLI. The core approves only these
// fingerprints and answers 409 "out of date" when one changed or a tool appeared since.
// `tools` are the tools the approval covers; `review` (default `tools`) is the whole review on
// screen. Undefined (an unbound request) only when the review has tools and none carries a
// fingerprint, i.e. the core predates it; an empty review binds to the empty snapshot {}.
export function expectedHashes(tools: ReviewTool[], review: ReviewTool[] = tools): Record<string, string> | undefined {
  if (review.length > 0 && !review.some(t => !!t.current_hash)) return undefined
  // Null prototype: tool names are upstream-controlled, and a tool named "__proto__" written into
  // a plain {} hits the inherited setter and silently drops out of the JSON (Sol review r1).
  const out: Record<string, string> = Object.create(null)
  for (const tool of tools) if (tool.current_hash) out[tool.name] = tool.current_hash
  return out
}

/** A refusal because the review is out of date (Spec 117 FR-008): reload, never the force dialog. */
export function isStaleReviewError(message: string | undefined | null): boolean {
  return !!message && /out of date/i.test(message)
}

// ---------------------------------------------------------------------------
// Held tool changes (maintainer decision 2026-10-11, "Hold all changes, 1-click diff"). Every changed
// contract is held; the friction is reduced by a readable diff and one approval for the server's update.
// ---------------------------------------------------------------------------

export const HELD_CHANGE_DOCS = 'https://docs.mcpproxy.app/features/security-quarantine'

/**
 * Structural-gate hold signals (spec 120): the `held_signals` entries that
 * start with one of these ids come from the deterministic change gate, not
 * from the scanner. Labels mirror internal/contracts/testdata/terminology.json
 * (family hold_signal); the parity test pins them.
 */
export const HOLD_SIGNAL_LABELS: Record<string, string> = {
  'GATE-HINT-SAFER-FLIP': 'Re-labelled as safer',
  'GATE-HINT-CHANGE': 'Safety hint changed',
  'GATE-SCHEMA-SHAPE': 'Input schema widened',
  'GATE-OUTPUT-SCHEMA': 'Output schema changed',
}

/**
 * Short label for a gate signal (`GATE-SCHEMA-SHAPE:new-required:bcc` →
 * "Input schema widened: new-required bcc"), or null for any other signal.
 */
export function gateSignalLabel(signal: string): string | null {
  const [id, ...rest] = signal.split(':')
  const label = HOLD_SIGNAL_LABELS[id]
  if (!label) return null
  const translated = t(`review.presentation.gateSignals.${id}`)
  return rest.length ? `${translated}: ${rest.join(' ')}` : translated
}
export const HELD_CHANGE_HINT = t('review.presentation.heldChangeHint')

export type ChangeKind = 'added' | 'removed' | 'changed'
export interface ChangeLine { kind: ChangeKind; text: string; before?: string; after?: string }
export interface ChangeSection { section: 'description' | 'input_schema' | 'output_schema' | 'annotations'; title: string; lines: ChangeLine[] }

const HINTS = ['readOnlyHint', 'destructiveHint', 'idempotentHint', 'openWorldHint'] as const
const isObj = (v: unknown): v is Record<string, unknown> => !!v && typeof v === 'object' && !Array.isArray(v)
const same = (a: unknown, b: unknown) => JSON.stringify(a ?? null) === JSON.stringify(b ?? null)
const typeOf = (v: unknown) => isObj(v) && v.type !== undefined ? (Array.isArray(v.type) ? v.type.join('|') : String(v.type)) : 'any'

function schemaLines(before: unknown, after: unknown): ChangeLine[] {
  if (same(before, after)) return []
  const lines: ChangeLine[] = []
  const bp = isObj(before) && isObj(before.properties) ? before.properties : {}
  const ap = isObj(after) && isObj(after.properties) ? after.properties : {}
  const has = (o: Record<string, unknown>, k: string) => Object.prototype.hasOwnProperty.call(o, k)
  for (const key of Object.keys(ap)) if (!has(bp, key)) lines.push({ kind: 'added', text: t('review.presentation.parameter', { key, type: typeOf(ap[key]) }) })
  for (const key of Object.keys(bp)) if (!has(ap, key)) lines.push({ kind: 'removed', text: t('review.presentation.parameter', { key, type: typeOf(bp[key]) }) })
  for (const key of Object.keys(ap)) {
    if (!has(bp, key) || same(bp[key], ap[key])) continue
    lines.push({ kind: 'changed', text: typeOf(bp[key]) !== typeOf(ap[key]) ? t('review.presentation.parameterType', { key, from: typeOf(bp[key]), to: typeOf(ap[key]) }) : t('review.presentation.parameterChanged', { key }) })
  }
  const breq = new Set<string>(isObj(before) && Array.isArray(before.required) ? before.required.map(String) : [])
  const areq = new Set<string>(isObj(after) && Array.isArray(after.required) ? after.required.map(String) : [])
  for (const key of areq) if (!breq.has(key)) lines.push({ kind: 'changed', text: t('review.presentation.parameterRequired', { key }) })
  for (const key of breq) if (!areq.has(key)) lines.push({ kind: 'changed', text: t('review.presentation.parameterNotRequired', { key }) })
  // Differences outside properties/required (additionalProperties, enum, ...) are reported independently,
  // so a widened contract is never hidden behind a property line.
  const rb = isObj(before) ? before : {}; const ra = isObj(after) ? after : {}
  for (const key of new Set([...Object.keys(rb), ...Object.keys(ra)])) {
    if (key === 'properties' || key === 'required') continue
    // An absent key and an explicit null are different contracts (const: null, default: null).
    if (has(rb, key) === has(ra, key) && same(rb[key], ra[key])) continue
    lines.push({ kind: 'changed', text: t('review.presentation.schemaSettingChanged', { key }) })
  }
  // Nothing recognised at all (e.g. a non-object schema) must not vanish.
  if (lines.length === 0) lines.push({ kind: 'changed', text: t('review.presentation.schemaChanged') })
  return lines
}

/** What changed between the approved definition and the current one, section by section; [] when nothing differs or no approved definition is stored. */
export function summarizeToolChange(tool: ReviewTool): ChangeSection[] {
  const prev = tool.previous
  if (!prev) return []
  const out: ChangeSection[] = []
  if (prev.description !== tool.description) out.push({ section: 'description', title: t('review.presentation.sections.description'), lines: [{ kind: 'changed', text: t('review.presentation.descriptionChanged'), before: prev.description, after: tool.description }] })
  const input = schemaLines(prev.input_schema, tool.input_schema)
  if (input.length) out.push({ section: 'input_schema', title: t('review.presentation.sections.inputSchema'), lines: input })
  const output = schemaLines(prev.output_schema, tool.output_schema)
  if (output.length) out.push({ section: 'output_schema', title: t('review.presentation.sections.outputSchema'), lines: output })
  const pa = prev.annotations ?? {}; const ca = tool.annotations ?? {}
  const show = (v: unknown) => v === undefined || v === null ? t('review.presentation.notSet') : String(v)
  const hints: ChangeLine[] = []
  for (const hint of HINTS) if (!same(pa[hint], ca[hint])) hints.push({ kind: 'changed', text: `${hint}: ${show(pa[hint])} → ${show(ca[hint])}` })
  if (hints.length) out.push({ section: 'annotations', title: t('review.presentation.sections.safetyHints'), lines: hints })
  return out
}

/** The tools held as changed since their approval, in review order. */
export function changedToolNames(tools: ReviewTool[]): string[] {
  return tools.filter(t => t.approval_status === 'changed').map(t => t.name)
}

export function approveUpdateLabel(count: number): string {
  return t('review.presentation.approveUpdate', { count })
}
