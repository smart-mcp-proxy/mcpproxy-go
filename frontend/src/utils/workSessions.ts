import { i18n } from '@/i18n'
import type { ActivityRecord, WorkSessionTimelineResponse } from '@/types/api'

// Spec 124 PR-3: pure helpers of the work-session list and timeline.

/** Rows the timeline door returns on each side of the position by default. */
export const TIMELINE_CONTEXT_DEFAULT = 20
/** The most rows the door accepts on one side. */
export const TIMELINE_CONTEXT_MAX = 250
/** The most rows one page holds, the positioned row included. */
export const TIMELINE_PAGE_MAX = 500
/** Rows one "load earlier / later" adds. */
export const TIMELINE_CONTEXT_STEP = 50

/**
 * A session summary tells this many distinct MCP connections apart and stops
 * counting there (`maxSummaryConnections` in internal/storage/work_sessions.go),
 * so a `connection_count` of this value means "this many or more".
 */
export const WORK_SESSION_CONNECTIONS_COUNTED = 4096

/**
 * What "No single owner" means, in the list and in the timeline alike. The
 * flag is set when the rows do not all name one credential or user: rows of
 * two credentials, or rows that name none (FR-014).
 */
export const OWNERLESS_NOTE =
  'Recorded before every row carried its credential: the rows of this session do not all name one credential or user, the token shown is at most one of them, and the counts are of all the rows'

export const TIMELINE_AT_DEFAULT = 'first_failure'

/**
 * The `at` value the timeline door accepts: `first_failure`, `failure:<n>`
 * (n >= 1), `row:<activity id>` or `end`. Anything else, including an absent
 * value, is the default, so a hand-edited address never produces a 400.
 */
export function normalizeTimelineAt(raw: string | null | undefined): string {
  const value = (raw ?? '').trim()
  if (value === 'end' || value === TIMELINE_AT_DEFAULT) return value
  // The door and the CLI read the ordinal as a number, so `failure:02` is the
  // second failure; the address keeps the plain form.
  // An ordinal past the session's failures stays what it is: the door answers
  // that there is no such failure, which is what the address asked for. (Past
  // 18 digits the door could not read it as a number; it is no failure either.)
  const ordinal = /^failure:0*([1-9][0-9]*)$/.exec(value)
  if (ordinal) return `failure:${ordinal[1].length > 18 ? '9'.repeat(18) : ordinal[1]}`
  if (/^row:.+$/.test(value)) return value
  return TIMELINE_AT_DEFAULT
}

/**
 * The row types that carry a work session but are never rows of its timeline:
 * the administrator-only types are not indexed into a session
 * (`IsAdminOnlyActivityType` in internal/storage/activity_models.go), so
 * `at=row:<id>` has no such row for them.
 */
const NOT_IN_A_TIMELINE = new Set(['client_request', 'skill_access', 'skill_quarantine_change', 'instructions_change', 'policy_change', 'tool_title_approved', 'tool_title_withheld'])

/**
 * Whether "open the session timeline at this row" can find the row. (A
 * call_tool_* row folded into its call's row opens at that row.)
 */
export function hasTimelineRow(activity: { work_session_id?: string; type?: string }): boolean {
  return !!activity.work_session_id && !NOT_IN_A_TIMELINE.has(activity.type ?? '')
}

/**
 * call_tool_read / _write / _destructive are the built-ins an agent calls an
 * upstream tool through. Each such call is stored twice: the upstream
 * tool_call row and a call_tool_* row for the same dispatch (the "mirror",
 * `storage.IsCallToolMirror`). The session timeline door leaves the mirror out.
 */
const CALL_TOOL_PREFIX = 'call_tool_'

type CallRowFields = Pick<ActivityRecord, 'type' | 'tool_name' | 'server_name' | 'metadata'>

/** Whether a row is the call_tool_* mirror of an upstream tool_call row. */
export function isCallToolMirror(activity: { type?: string; tool_name?: string } | null | undefined): boolean {
  return activity?.type === 'internal_tool_call' && (activity.tool_name ?? '').startsWith(CALL_TOOL_PREFIX)
}

/**
 * The name a timeline row gives its call: `server:tool`. A built-in is named
 * by itself (the server on its row is the one it was asked about), except a
 * call_tool_* row, which is named by the tool it called.
 */
export function timelineCallName(kind: string, activity: Partial<CallRowFields> | null | undefined): string {
  if (!activity) return ''
  if (isCallToolMirror(activity)) {
    const target = activity.metadata?.target_tool
    const server = activity.server_name || activity.metadata?.target_server
    if (typeof target === 'string' && target && typeof server === 'string' && server) return `${server}:${target}`
  }
  if (kind === 'internal_call' && activity.tool_name) return activity.tool_name
  if (activity.server_name && activity.tool_name) return `${activity.server_name}:${activity.tool_name}`
  return activity.tool_name || activity.server_name || ''
}

/**
 * What carried a call: the call_tool_* variant, and how long that call took
 * end to end. Read from the call_tool_* row the door folds into the call's row
 * (`call_tool`), else from the call row's own `variant_duration_ms` / `_us`,
 * which only the call_tool_* handler writes (with `tool_variant`). A row's
 * `tool_variant` alone does not say a variant carried it: a call on the
 * direct tool surface records the variant its annotations recommend. Null for
 * a call no variant carried and for every other built-in.
 */
export function callToolCarrier(
  activity: Partial<CallRowFields> | null | undefined,
  callTool?: (Partial<CallRowFields> & { duration_ms?: number; duration_us?: number }) | null,
): { variant: string; endToEndMs?: number } | null {
  if (!activity) return null
  if (isCallToolMirror(activity)) return { variant: activity.tool_name as string }
  if (activity.type !== 'tool_call') return null
  const meta = activity.metadata ?? {}
  const us = meta.variant_duration_us
  const ms = meta.variant_duration_ms
  const ownTime = typeof us === 'number' && Number.isFinite(us) ? us / 1000
    : typeof ms === 'number' && Number.isFinite(ms) ? ms : undefined
  let variant: unknown
  if (isCallToolMirror(callTool)) variant = callTool!.tool_name
  else if (ownTime !== undefined) variant = meta.tool_variant
  if (typeof variant !== 'string' || !variant.startsWith(CALL_TOOL_PREFIX)) return null
  if (ownTime !== undefined) return { variant, endToEndMs: ownTime }
  if (callTool) {
    if (typeof callTool.duration_ms === 'number' && Number.isFinite(callTool.duration_ms)) return { variant, endToEndMs: callTool.duration_ms }
    if (typeof callTool.duration_us === 'number' && Number.isFinite(callTool.duration_us)) return { variant, endToEndMs: callTool.duration_us / 1000 }
  }
  return { variant }
}

/** Quotes a word for a POSIX shell when it needs it. */
function shellWord(word: string): string {
  if (/^[A-Za-z0-9_.:@/+=-]+$/.test(word)) return word
  return `'${word.replace(/'/g, `'\\''`)}'`
}

export interface TimelineCliView {
  id: string
  at: string
  before: number
  after: number
  includeBodies?: boolean
}

/** The `mcpproxy activity session` command that prints the same view (FR-064). */
export function timelineCliCommand(view: TimelineCliView): string {
  const words = ['mcpproxy', 'activity', 'session', shellWord(view.id)]
  if (view.at && view.at !== TIMELINE_AT_DEFAULT) words.push('--at', shellWord(view.at))
  // The door shortens `after` when both sides do not fit one page; the CLI
  // refuses such a request instead, so the command names what the door answered.
  const after = Math.max(0, Math.min(view.after, TIMELINE_PAGE_MAX - 1 - view.before))
  if (view.before !== TIMELINE_CONTEXT_DEFAULT) words.push('--before', String(view.before))
  if (after !== TIMELINE_CONTEXT_DEFAULT) words.push('--after', String(after))
  if (view.includeBodies) words.push('--include-bodies')
  return words.join(' ')
}

/**
 * The query of the Tool calls view for one session (FR-065), as a `linkTo`
 * patch. A session's count is of attempts, and the Tool calls view lists one
 * row per attempt (refused ones included) when no Type filter overrides it, so
 * the patch clears `type`: the rows then match the count, with no companion
 * decision listed twice. The page's time range is dropped: neither the list
 * nor a timeline applied it.
 */
export function sessionCallsPatch(id: string): Record<string, string> {
  return { view: 'calls', session: id, type: '', from: '', to: '' }
}

const two = (n: number) => String(n).padStart(2, '0')

/** `850ms`, `12s`, `41m 05s`, `2h 03m`, `1d 02h`. */
export function formatSessionDuration(ms: number | null | undefined): string {
  const value = typeof ms === 'number' && Number.isFinite(ms) && ms > 0 ? Math.floor(ms) : 0
  if (value < 1000) return `${value}ms`
  const seconds = Math.floor(value / 1000)
  if (seconds < 60) return `${seconds}s`
  const minutes = Math.floor(seconds / 60)
  if (minutes < 60) return `${minutes}m ${two(seconds % 60)}s`
  const hours = Math.floor(minutes / 60)
  if (hours < 24) return `${hours}h ${two(minutes % 60)}m`
  return `${Math.floor(hours / 24)}d ${two(hours % 24)}h`
}

export interface FailureNavigation {
  label: string
  /** The `at` value of the previous failure, when there is one. */
  prev?: string
  next?: string
}

/**
 * "failure N of M" and the two steps, from one page. `failure_index` is the
 * number of the failure at or before the position, so on a row that is not a
 * failure "previous" is that failure itself.
 */
export function failureNavigation(
  page: Pick<WorkSessionTimelineResponse, 'rows' | 'position' | 'failure_index' | 'failure_total' | 'lifetime_failures'>,
  at: string = '',
): FailureNavigation {
  const total = page.failure_total
  const index = page.failure_index
  const t = i18n.global.t
  if (total <= 0) {
    return {
      label: page.lifetime_failures > 0 ? t('misc.workSessions.noFailuresLeft') : t('misc.workSessions.noFailures'),
      prev: undefined,
      next: undefined,
    }
  }
  const positioned = page.rows.find(row => row.index === page.position)
  // The door found the position and then could not read the row (retention
  // removed it in between): the row is missing from the page. A position that
  // was asked for as a failure is that failure, not a row after it.
  const askedForFailure = at === `failure:${index}` || (at === TIMELINE_AT_DEFAULT && index >= 1)
  const onFailure = positioned ? positioned.failed === true : askedForFailure
  const next = index < total ? `failure:${index + 1}` : undefined
  if (onFailure) {
    return { label: t('misc.workSessions.failureOf', { index, total }), prev: index > 1 ? `failure:${index - 1}` : undefined, next }
  }
  if (index < 1) return { label: t('misc.workSessions.beforeFailure', { total }), prev: undefined, next }
  // Without the row there is no telling whether it was that failure or a row
  // after it: the door counted the failures up to the position, no more.
  const label = positioned
    ? t('misc.workSessions.afterFailure', { index, total })
    : t('misc.workSessions.atOrAfterFailure', { index, total })
  return { label, prev: `failure:${index}`, next }
}

/**
 * The agent token of a session, for display. A client's own credential
 * (`client-<id>`) is the client itself, already named in the client cell, so it
 * is not shown as a token (the rule the connections table follows).
 */
export function sessionTokenName(session: { token_name?: string; client_id?: string }): string {
  const token = session.token_name ?? ''
  if (!token) return ''
  return session.client_id && token === `client-${session.client_id}` ? '' : token
}

const upstreamEventLabels = (): Record<string, string> => {
  const t = i18n.global.t
  return {
    connection_lost: t('misc.workSessions.connectionLost'),
    process_exited: t('misc.workSessions.processExited'),
    oauth_refresh_failed: t('misc.workSessions.tokenRefreshFailed'),
    login_required: t('misc.workSessions.loginRequired'),
    connection_restored: t('misc.workSessions.connectionRestored'),
  }
}

/** The short name of an upstream event kind; an unknown kind keeps its value. */
export function upstreamEventLabel(activity: ActivityRecord | undefined): string {
  const kind = typeof activity?.metadata?.kind === 'string' ? activity.metadata.kind : ''
  return upstreamEventLabels()[kind] ?? (kind || i18n.global.t('misc.workSessions.upstreamEvent'))
}

/** True for the one event kind that reports a recovery, not a problem. */
export function isRecoveryEvent(activity: ActivityRecord | undefined): boolean {
  return activity?.metadata?.kind === 'connection_restored'
}

/**
 * A tool name cut into the parts it may wrap between: each part but the last
 * ends with a ":" or a "_". Joined, the parts are the name again. A narrow
 * cell then breaks `time:get_current_time` after `time:` or `get_`, and not
 * in the middle of a word.
 */
export function softBreakSegments(name: string): string[] {
  return name.match(/[^:_]*[:_]|[^:_]+/g) ?? []
}

/**
 * Whether the response a call_tool_* row recorded says more than the call
 * row's: not when it is the same text, or a CallToolResult of text blocks only
 * whose text (blocks joined by a newline, as the call row joins them) is the
 * call row's response.
 */
export function callToolResponseAdds(variant: string | undefined, call: string | undefined): boolean {
  if (!variant || variant === call) return false
  // The call row shows no response: the variant's is all there is.
  if (!call) return true
  let result: unknown
  try { result = JSON.parse(variant) } catch { return true }
  if (!result || typeof result !== 'object' || Array.isArray(result)) return true
  const keys = Object.keys(result)
  if (keys.some(k => k !== 'content')) return true
  const blocks = (result as { content?: unknown }).content
  if (!Array.isArray(blocks)) return true
  const texts: string[] = []
  for (const b of blocks) {
    // Another block, or one with annotations or _meta, says more.
    if (!b || typeof b !== 'object' || Object.keys(b).length !== 2 || (b as any).type !== 'text' || typeof (b as any).text !== 'string') return true
    texts.push((b as any).text)
  }
  return texts.join('\n') !== (call ?? '')
}
