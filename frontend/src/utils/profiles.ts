import type { ApiError } from '@/services/api'
import type { BindingRef, GuardFix } from '@/types/api'
import { i18n } from '@/i18n'

// Spec 108-i: the words the Web UI uses for profile concepts. One place, so the
// editor, the cards, the chip and the explainer cannot drift from the
// Terminology table (spec.md) or from the CLI's output.

export type Tier = 'read' | 'write' | 'destructive'

// Max tool tier, as the editor's segmented control labels it.
export const MAX_TIER_OPTIONS: Array<{ value: '' | Tier; label: string }> = [
  { value: 'read', get label() { return i18n.global.t('misc.profiles.maxTierRead') } },
  { value: 'write', get label() { return i18n.global.t('misc.profiles.maxTierWrite') } },
  { value: 'destructive', get label() { return i18n.global.t('misc.profiles.maxTierDestructive') } },
  { value: '', get label() { return i18n.global.t('misc.profiles.maxTierNoCap') } },
]

// The short form used in a chip: "Work · Read-only · locked by credential".
// With the profile's tool counts (visible tools by the tier the profile gives
// them), an explicit allow that admits a tool ABOVE the cap is named: a read
// cap with one allowed write tool reads "Read-only + 1 write exception", never
// plain "Read-only" (Spec 115 UI-003, G7).
export function tierPhrase(maxTier: string | undefined, counts?: { write?: number; destructive?: number }): string {
  const t = i18n.global.t
  const writes = counts?.write ?? 0
  const destructives = counts?.destructive ?? 0
  const exceptionNoun = (n: number): string => {
    const form = new Intl.PluralRules(i18n.global.locale.value).select(n)
    const known = form === 'one' || form === 'few' || form === 'many' ? form : 'other'
    return t(`misc.profiles.exception.${known}`)
  }
  switch (maxTier) {
    case 'read': {
      if (writes && destructives) return t('misc.profiles.readOnlyWriteDestructive', { writes, destructives, noun: exceptionNoun(writes + destructives) })
      if (writes) return t('misc.profiles.readOnlyWrite', { writes, noun: exceptionNoun(writes) })
      if (destructives) return t('misc.profiles.readOnlyDestructive', { destructives, noun: exceptionNoun(destructives) })
      return t('misc.profiles.readOnly')
    }
    case 'write':
      return destructives
        ? t('misc.profiles.readWriteDestructive', { destructives, noun: exceptionNoun(destructives) })
        : t('misc.profiles.readWrite')
    case 'destructive': return t('misc.profiles.everything')
    default: return ''
  }
}

export const UNANNOTATED_OPTIONS: Array<{ value: '' | 'deny' | 'as_write' | 'as_read'; label: string }> = [
  { value: 'deny', get label() { return i18n.global.t('misc.profiles.hide') } },
  { value: 'as_write', get label() { return i18n.global.t('misc.profiles.treatAsWrite') } },
  { value: 'as_read', get label() { return i18n.global.t('misc.profiles.treatAsRead') } },
]

export function unannotatedLabel(value: string | undefined): string {
  return UNANNOTATED_OPTIONS.find(option => option.value === value)?.label ?? i18n.global.t('misc.profiles.default')
}

// How a client credential is bound, in words (Terminology: Locked / Switchable).
export function modeLabel(mode: string | undefined): string {
  return mode === 'locked' ? i18n.global.t('misc.profiles.modeLocked') : i18n.global.t('misc.profiles.modeSwitchable')
}

// Why a tool is hidden or not callable, in words: the FR-010 reasons plus the
// rest of profile.AccessReasons that a view-as listing and the explainer can
// return (Spec 108-j J7). One map for the editor table, Tools view-as and the
// Activity "Why?" text; utils/accessReason.ts adds the row-dependent word.
export function reasonText(reason: string | undefined): string {
  const t = i18n.global.t
  switch (reason) {
    case 'server_not_in_profile': return t('misc.profiles.reasonServerNotInProfile')
    case 'denied_by_rule': return t('misc.profiles.reasonDeniedByRule')
    case 'unannotated_hidden': return t('misc.profiles.reasonUnannotatedHidden')
    case 'above_tier_cap': return t('misc.profiles.reasonAboveTierCap')
    case 'credential': return t('misc.profiles.reasonCredential')
    case 'profile': return t('misc.profiles.reasonProfile')
    case 'server_in_scope': return t('misc.profiles.reasonServerInScope')
    case 'token_permission': return t('misc.profiles.reasonTokenPermission')
    case 'global_gate': return t('misc.profiles.reasonGlobalGate')
    case 'server_state': return t('misc.profiles.reasonServerState')
    case 'tool_approval': return t('misc.profiles.reasonToolApproval')
    case '':
    case undefined: return t('misc.profiles.reasonVisible')
    default: return reason.replaceAll('_', ' ')
  }
}

// How a call's or session's profile was resolved, in words (Spec 108-j J10).
// `none` and an empty source carry no suffix.
export function profileSourceLabel(source: string | undefined): string {
  switch (source) {
    case 'pin': return i18n.global.t('misc.profiles.sourcePin')
    case 'binding': return i18n.global.t('misc.profiles.sourceBinding')
    case 'url': return i18n.global.t('misc.profiles.sourceUrl')
    case 'session': return i18n.global.t('misc.profiles.sourceSession')
    case 'anonymous': return i18n.global.t('misc.profiles.sourceAnonymous')
    default: return ''
  }
}

// Spec 108-j J8 (FR-046): who a blocked Activity record is explained for, in
// order: the client, else the token, else an anonymous caller, else the profile
// the call was recorded under. Nothing to explain for (null) means no "Why?".
export interface ExplainSubject { kind: 'client' | 'token' | 'profile' | 'anonymous'; name?: string }
export function explainSubjectForRecord(record: {
  client_id?: string
  token_name?: string
  profile?: string
  profile_source?: string
}): ExplainSubject | null {
  if (record.client_id) return { kind: 'client', name: record.client_id }
  if (record.token_name) return { kind: 'token', name: record.token_name }
  if (record.profile_source === 'anonymous') return { kind: 'anonymous' }
  if (record.profile) return { kind: 'profile', name: record.profile }
  return null
}

// Spec 108-j J9: what a blocked record can offer. `allow` edits a rule or the
// tier of one tool (the editor opens focused on it); `open` is the profile
// itself (code execution and management are profile switches, and a server outside
// the profile is added in the profile editor, not on a tool row).
export function blockedProfileAction(reason: string | undefined): 'allow' | 'open' | null {
  switch (reason) {
    case 'profile_tier':
    case 'profile_rule':
    case 'profile_unannotated':
      return 'allow'
    case 'profile_code_execution':
    case 'profile_management':
    case 'profile_server_scope':
      return 'open'
    default:
      return null
  }
}

export const STEP_LABELS: Record<string, string> = {
  get credential() { return i18n.global.t('misc.profiles.stepCredential') },
  get profile() { return i18n.global.t('misc.profiles.stepProfile') },
  get server_in_scope() { return i18n.global.t('misc.profiles.stepServerInScope') },
  get tool_rule() { return i18n.global.t('misc.profiles.stepToolRule') },
  get tier_cap() { return i18n.global.t('misc.profiles.stepTierCap') },
  get token_permission() { return i18n.global.t('misc.profiles.stepTokenPermission') },
  get global_gate() { return i18n.global.t('misc.profiles.stepGlobalGate') },
  get server_state() { return i18n.global.t('misc.profiles.stepServerState') },
  get tool_approval() { return i18n.global.t('misc.profiles.stepToolApproval') },
}

export function credentialLabel(state: string | undefined): string {
  switch (state) {
    case 'client': return i18n.global.t('misc.profiles.credentialClient')
    case 'admin_key': return i18n.global.t('misc.profiles.credentialAdminKey')
    case 'none': return i18n.global.t('misc.profiles.credentialNone')
    case 'revoked': return i18n.global.t('misc.profiles.credentialRevoked')
    case 'expired': return i18n.global.t('misc.profiles.credentialExpired')
    default: return i18n.global.t('misc.profiles.credentialUnknown')
  }
}

// The fix-button text for a row without a usable client credential
// (labels.json credential_cta, identical on macOS). Only a client that holds
// the admin key is an "upgrade"; a revoked or expired credential is a
// "reconnect"; an installed client that never connected (none, or the
// stat-only unknown) is simply "Connect". A client credential needs no button.
export function credentialCta(state: string | undefined): string {
  switch (state) {
    case 'client': return ''
    case 'admin_key': return i18n.global.t('misc.profiles.credentialUpgrade')
    case 'revoked':
    case 'expired': return i18n.global.t('misc.profiles.credentialReconnect')
    default: return i18n.global.t('misc.profiles.credentialConnect')
  }
}

// --- errors ----------------------------------------------------------------

export function errorMessage(err: unknown, fallback = i18n.global.t('misc.profiles.somethingWentWrong')): string {
  if (err instanceof Error && err.message) return err.message
  if (typeof err === 'string' && err) return err
  return fallback
}

export function isGuardRefusal(err: unknown): err is ApiError & { bindings?: BindingRef[]; fixes?: GuardFix[] } {
  return (err as ApiError | undefined)?.code === 'binding_bypassable_without_auth'
}

export function isForbidden(err: unknown): boolean {
  return (err as ApiError | undefined)?.status === 403
}

// A 403 anywhere reads as "not an administrator", never as a lost API key.
export function describeError(err: unknown, fallback?: string): string {
  if (isForbidden(err)) return i18n.global.t('misc.profiles.requiresAdministrator')
  return errorMessage(err, fallback)
}

// "server:tool" of an effective-tools row.
export function toolKey(row: { server: string; tool: string }): string {
  return `${row.server}:${row.tool}`
}

// A data-test/DOM-safe form of "server:tool": profile-tool-row-<server>__<tool>.
export function toolRowId(row: { server: string; tool: string }): string {
  return `${row.server}__${row.tool}`
}

// --- Try it hits -------------------------------------------------------------

export interface TryHitRow { key: string; server: string; tool: string; description: string }

function text(value: unknown): string {
  return typeof value === 'string' ? value : ''
}

// One POST /profiles/try hit as a row. The real shape is the retrieve_tools hit
// {score, tool: {name: "server:tool", server_name, description, annotations}},
// the one the CLI's tryResultRow reads. A flat {server, name, description} item
// is accepted too. Only string fields are read, so an unexpected value can
// never print as "[object Object]"; an unnamed hit gets an empty key.
export function tryHitRow(item: Record<string, unknown>): TryHitRow {
  const nested = typeof item.tool === 'object' && item.tool !== null ? (item.tool as Record<string, unknown>) : null
  const t = nested ?? item
  let name = text(t.name) || text(item.tool)
  let server = text(t.server_name) || text(t.server) || text(item.server_name) || text(item.server)
  const colon = name.indexOf(':')
  if (colon > 0) {
    if (!server) server = name.slice(0, colon)
    name = name.slice(colon + 1)
  }
  return {
    key: name ? (server ? `${server}:${name}` : name) : '',
    server,
    tool: name,
    description: text(t.description) || text(item.description),
  }
}
