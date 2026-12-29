/**
 * Health status utility functions
 * Extracted for consistent health checks across the application
 */

import { i18n } from '@/i18n'
import type { HealthStatus, Server } from '@/types'
import { HEALTH_STATUS_LABELS, HEALTH_ACTION_LABELS, type HealthStatusValue } from '@/types/contracts'

// The status/action words below are the Spec 109 label table
// (internal/health/constants.go) rendered for the Web UI. The table in
// types/contracts.ts stays the cross-surface EN reference (R1: byte-identical);
// the render helpers speak it through the servers.health.* catalog keys so the
// RU UI localizes the same vocabulary.

/**
 * Health level constants matching Go backend (internal/health/constants.go)
 */
export const HealthLevel = {
  Healthy: 'healthy',
  Degraded: 'degraded',
  Unhealthy: 'unhealthy',
} as const

/**
 * Admin state constants matching Go backend (internal/health/constants.go)
 */
export const AdminState = {
  Enabled: 'enabled',
  Disabled: 'disabled',
  Quarantined: 'quarantined',
} as const

/**
 * Action constants matching Go backend (internal/health/constants.go)
 */
export const HealthAction = {
  None: '',
  Login: 'login',
  Restart: 'restart',
  Enable: 'enable',
  Approve: 'approve',
  ViewLogs: 'view_logs',
  SetSecret: 'set_secret',
  Configure: 'configure',
  EditURL: 'edit_url',
} as const

/**
 * Check if a health status indicates a healthy server.
 * Uses health.level as the source of truth.
 *
 * @param health - The health status object (may be undefined)
 * @param legacyConnected - Fallback value when health is not available
 * @returns true if the server is considered healthy
 */
export function isHealthy(health: HealthStatus | undefined, legacyConnected: boolean): boolean {
  if (health) {
    return health.level === HealthLevel.Healthy
  }
  // Fallback to legacy connected field if health is not available
  return legacyConnected
}

/**
 * Check if a server is actually connected and operational.
 * Uses the server.connected field (actual connection state) rather than
 * health level, since health.level='healthy' includes transient states
 * like 'connecting' and disabled servers.
 *
 * @param server - The server object
 * @returns true if the server has an active connection
 */
export function isServerConnected(server: Server): boolean {
  return server.connected
}

/**
 * Status vocabulary constants matching Go backend (internal/health/constants.go).
 * The ONE vocabulary every surface renders as text (Spec 109 FR-010/FR-011).
 * `HealthLevel` above stays a severity signal for badge/tray coloring only —
 * no renderer may print it as text.
 */
export const HealthStatusValues = {
  Ready: 'ready',
  Connecting: 'connecting',
  SignInRequired: 'sign_in_required',
  NeedsReview: 'needs_review',
  NeedsSecret: 'needs_secret',
  NeedsConfig: 'needs_config',
  Error: 'error',
  Disabled: 'disabled',
} as const

/**
 * Cross-surface label for a `health.status` value (Spec 109 FR-014,
 * internal/health.StatusLabels).
 * Falls back to the raw value for forward-compat with a status this build
 * does not yet know (never crashes on an unrecognized value).
 *
 * @param status - health.status
 * @returns the label text (e.g. "Sign-in required")
 */
export function healthStatusLabel(status: string | undefined | null): string {
  if (!status) return ''
  if (!Object.prototype.hasOwnProperty.call(HEALTH_STATUS_LABELS, status)) return status
  return i18n.global.t(`servers.health.status.${status}`)
}

/**
 * Resolves the status TEXT for a server carrying a `health` object: summary
 * first, then the shared status label — the ONE precedence order every
 * surface must use (a Spec 109 review finding: AdminServers.vue/UserServers.vue
 * carried an inline `statusLabel()`/`healthLabel()` that checked `status`
 * BEFORE `summary`, the reverse order, so the same payload rendered
 * different text there than on ServerCard.vue/ServerDetail.vue). Returns ''
 * — never `health.level` (FR-011) — when a version-skew payload carries
 * neither; the caller supplies its own final fallback (e.g. a
 * connected/disconnected word), since that fallback's wording/casing is a
 * per-surface convention, not part of the shared precedence.
 *
 * Structural rather than `HealthStatus` itself so surfaces carrying a
 * narrower local health shape (AdminServers.vue/UserServers.vue's inline
 * `health?: {...}` field types, which predate the full contract) can share
 * this one helper without an unsafe cast — this reads only `summary` and
 * `status`.
 *
 * @param health - the server's health object (caller handles the no-health case)
 */
export function healthStatusTextOrEmpty(health: { summary?: string | null; status?: string | null }): string {
  return health.summary || healthStatusLabel(health.status) || ''
}

/**
 * Same precedence as {@link healthStatusTextOrEmpty}, with the
 * ServerCard.vue/ServerDetail.vue connected/disconnected fallback baked in
 * (round-4 review finding — AdminServers.vue/UserServers.vue already had a
 * fallback for a payload carrying neither `status` nor `summary`;
 * ServerCard.vue/ServerDetail.vue did not, which was an asymmetric guard
 * against the same gap). Never falls back to `health.level` as text
 * (FR-011).
 *
 * @param health - the server's health object (caller handles the no-health case)
 * @param connected - the server's legacy `connected` field, for the last-resort fallback
 */
export function healthStatusText(
  health: { summary?: string | null; status?: string | null; usable?: boolean | null },
  connected: boolean
): string {
  const text = healthStatusTextOrEmpty(health)
  if (text) return text
  // SC-003: a server the core reported as not usable never reads "Connected",
  // even when the legacy `connected` field is true (a version-skew payload that
  // carries neither status nor summary).
  if (health.usable === false && connected) return i18n.global.t('servers.health.unavailable')
  return connected ? i18n.global.t('servers.row.status.connected') : i18n.global.t('servers.row.status.disconnected')
}

/**
 * Cross-surface button label for a `health.actions[]` entry (Spec 109
 * FR-014, internal/health.ActionLabels). Returns '' for HealthAction.None or
 * an unrecognized value.
 *
 * @param action - one entry of health.actions (or health.action)
 * @returns the button label text (e.g. "Sign in"), or '' when none
 */
export function healthActionLabel(action: string | undefined | null): string {
  if (!action) return ''
  if (!Object.prototype.hasOwnProperty.call(HEALTH_ACTION_LABELS, action)) return ''
  return i18n.global.t(`servers.health.action.${action}`)
}

/**
 * Get the appropriate badge class for a health level
 *
 * @param level - The health level
 * @returns DaisyUI badge class
 */
export function getHealthBadgeClass(level: string): string {
  switch (level) {
    case HealthLevel.Healthy:
      return 'badge-success'
    case HealthLevel.Degraded:
      return 'badge-warning'
    case HealthLevel.Unhealthy:
      return 'badge-error'
    default:
      return 'badge-ghost'
  }
}

/**
 * MCP-1821 — OAuth sign-in CTA helpers.
 *
 * An OAuth-protected upstream that has no usable token surfaces as
 * health.action==="login". Rather than render it as a red "Server Error"
 * with a file-a-bug CTA, the UI renders a calm "Sign in" panel.
 *
 * Two flavours:
 *   - 'login'  — first-time / no-session-yet. Calm amber tone, "Log in".
 *   - 'reauth' — a prior session expired or was revoked. Error tone, "Re-login".
 */

/**
 * Diagnostic codes that mean an existing OAuth session expired / was revoked
 * and the user must re-authenticate. These keep an error tone (vs. the calm
 * amber of a first-time login).
 */
export const OAuthReauthCodes = [
  'MCPX_OAUTH_REAUTH_REQUIRED',
  'MCPX_OAUTH_REFRESH_EXPIRED',
  'MCPX_OAUTH_REFRESH_403',
] as const

/**
 * True for any diagnostic code in the OAuth domain (MCPX_OAUTH_*). Used to
 * suppress the generic "file a bug" CTA — OAuth faults are actionable via
 * sign-in, not a bug report.
 */
export function isOAuthDiagnosticCode(code: string | undefined | null): boolean {
  if (!code) return false
  return code.toUpperCase().includes('OAUTH')
}

export type OAuthSignInState = 'login' | 'reauth'

/**
 * Classify a server's OAuth sign-in state for the calm Sign-in CTA.
 *
 * @returns 'reauth' when a prior session expired (error tone, "Re-login"),
 *          'login' for a first-time login-required state (calm amber, "Log in"),
 *          or null when no sign-in is required.
 */
export function oauthSignInState(server: Server): OAuthSignInState | null {
  const code = server.diagnostic?.code
  if (code && (OAuthReauthCodes as readonly string[]).includes(code)) {
    return 'reauth'
  }
  if (server.health?.action === HealthAction.Login) return 'login'
  if (code === 'MCPX_OAUTH_LOGIN_REQUIRED') return 'login'
  return null
}

/**
 * Get the appropriate badge class for an admin state
 *
 * @param state - The admin state
 * @returns DaisyUI badge class
 */
export function getAdminStateBadgeClass(state: string): string {
  switch (state) {
    case AdminState.Enabled:
      return 'badge-success'
    case AdminState.Disabled:
      return 'badge-ghost'
    case AdminState.Quarantined:
      return 'badge-warning'
    default:
      return 'badge-ghost'
  }
}
