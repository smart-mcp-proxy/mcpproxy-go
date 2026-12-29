import { i18n } from '@/i18n'
import { formatDateTimeShort } from '@/utils/datetime'
import type { CredentialIssuer } from '@/types/api'

// Spec 115 UI vocabulary for worker credentials (client credentials and agent
// tokens issued for a task): who issued them, how they are bound, how long the
// lease runs, and their state. One place, so the Clients rows, the Tokens rows
// and the profile editor cannot drift (research D12).

// A lease is a credential whose lifetime at issue is at most 24 h: its expiry
// is the planned task end, not a warning (UI-005).
export const LEASE_THRESHOLD_MS = 24 * 60 * 60 * 1000

export interface LifecycleFields {
  revoked?: boolean
  revoked_at?: string | null
  expires_at?: string | null
  created_at?: string | null
  lease?: boolean
  credential_state?: string
  kind?: string
}

// A credential minted with `--expires never` carries Go's zero time
// ("0001-01-01T00:00:00Z") as its expires_at. It has no expiry at all: never
// expired, never a lease, never "expiring soon".
// A client credential must carry an expiry, so a zero one is never "Never".
export function isNeverExpires(value: string | null | undefined, kind?: string): boolean {
  if (!value || kind === 'client') return false
  const t = new Date(value).getTime()
  return !Number.isNaN(t) && new Date(t).getUTCFullYear() <= 1
}

// "Never" for a credential without an expiry, else the short date-time.
export function expiresText(value: string, kind?: string): string {
  return isNeverExpires(value, kind) ? i18n.global.t('misc.credentials.never') : formatDateTimeShort(value)
}

function ms(value: string | null | undefined, kind?: string): number | null {
  if (!value || isNeverExpires(value, kind)) return null
  const t = new Date(value).getTime()
  return Number.isNaN(t) ? null : t
}

// "45 min", "2 h 5 min", "3 d" — a compact remaining-time phrase.
export function durationText(remainingMs: number): string {
  const t = i18n.global.t
  const minutes = Math.max(0, Math.round(remainingMs / 60000))
  if (minutes < 1) return t('misc.credentials.lessThanMinute')
  if (minutes < 60) return t('misc.credentials.minutes', { minutes })
  const hours = Math.floor(minutes / 60)
  const rest = minutes % 60
  if (hours < 24) return rest
    ? t('misc.credentials.hoursMinutes', { hours, rest })
    : t('misc.credentials.hours', { hours })
  const days = Math.floor(hours / 24)
  return t('misc.credentials.days', { days })
}

// Whether the credential's lifetime at issue makes it a lease. The server's
// `lease` field wins; created/expires are the fallback for older payloads.
export function isLease(c: LifecycleFields): boolean {
  if (typeof c.lease === 'boolean') return c.lease
  const created = ms(c.created_at)
  const expires = ms(c.expires_at, c.kind)
  return created !== null && expires !== null && expires - created <= LEASE_THRESHOLD_MS
}

// "Lease ends in 45 min" while running, "Lease ended" afterwards; '' for a
// credential that is not a lease (the caller keeps today's expiry text).
export function leaseText(c: LifecycleFields, now: number = Date.now()): string {
  if (!isLease(c)) return ''
  const expires = ms(c.expires_at, c.kind)
  if (expires === null) return ''
  if (expires <= now) return i18n.global.t('misc.credentials.leaseEnded')
  return i18n.global.t('misc.credentials.leaseEndsIn', { duration: durationText(expires - now) })
}

// "via MCP · api_key", "via Web UI", "via CLI", "via REST", "via macOS app";
// '' for a record with no issuer (minted before Spec 115, or by connect).
export function issuerText(issuer: CredentialIssuer | null | undefined): string {
  if (!issuer) return ''
  const t = i18n.global.t
  switch (issuer.surface) {
    case 'mcp': return issuer.actor_kind ? t('misc.credentials.viaMcpActor', { actor: issuer.actor_kind }) : t('misc.credentials.viaMcp')
    case 'web': return t('misc.credentials.viaWebUi')
    case 'cli': return t('misc.credentials.viaCli')
    case 'macos': return t('misc.credentials.viaMacosApp')
    case 'api': return t('misc.credentials.viaRest')
    default: return issuer.surface ? t('misc.credentials.viaSurface', { surface: issuer.surface }) : ''
  }
}

// "Locked to X", "Switchable from X" for a client; "Pinned to X" for a token.
export function bindingText(kind: 'client' | 'token', profile: string | undefined, mode?: string): string {
  const t = i18n.global.t
  if (!profile) return kind === 'client' && mode === 'switchable' ? t('misc.credentials.allServersSwitchable') : ''
  if (kind === 'token') return t('misc.credentials.pinnedTo', { profile })
  return mode === 'switchable' ? t('misc.credentials.switchableFrom', { profile }) : t('misc.credentials.lockedTo', { profile })
}

export interface StateBadge { label: string; tone: 'success' | 'neutral' | 'error'; detail: string }

// The state, revoked over expired (data-model §2). A revoked credential names
// when; an ended lease is an outcome (neutral), not an error.
export function stateBadge(c: LifecycleFields, now: number = Date.now()): StateBadge {
  const t = i18n.global.t
  const revoked = c.revoked || c.credential_state === 'revoked'
  if (revoked) {
    const at = c.revoked_at ? formatDateTimeShort(c.revoked_at) : ''
    return { label: t('misc.credentials.revoked'), tone: 'error', detail: at ? t('misc.credentials.revokedAt', { at }) : t('misc.credentials.revoked') }
  }
  const expires = ms(c.expires_at, c.kind)
  if ((expires !== null && expires <= now) || c.credential_state === 'expired') {
    return isLease(c)
      ? { label: t('misc.credentials.leaseEnded'), tone: 'neutral', detail: t('misc.credentials.leaseEnded') }
      : { label: t('misc.credentials.expired'), tone: 'neutral', detail: t('misc.credentials.expired') }
  }
  return { label: t('misc.credentials.active'), tone: 'success', detail: t('misc.credentials.active') }
}

// Today's expiring-soon rule (72 h) applies to non-lease credentials only: a
// lease running out is the plan, never a warning (UI-005).
export function expiringSoon(c: LifecycleFields, now: number = Date.now()): boolean {
  if (isLease(c) || c.revoked) return false
  const expires = ms(c.expires_at, c.kind)
  if (expires === null || expires <= now) return false
  return expires - now < 72 * 60 * 60 * 1000
}

export const PURPOSE_LABEL = () => i18n.global.t('misc.credentials.purposeLabel')
