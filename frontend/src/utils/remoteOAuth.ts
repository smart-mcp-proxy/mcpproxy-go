// Spec 145: pure helpers for remote browser sign-in. Nothing here touches the
// DOM; every string that came from a client is rendered by the caller as text.

/** The two fields a profile save carries for the remote switch (FR-020a). */
export interface AllowRemoteFields { allow_remote?: boolean; allow_remote_base?: boolean }

/**
 * The remote switch of a save payload. Unchanged -> nothing (the server leaves
 * the stored value alone, so an editor that never touched it cannot drop or
 * restore it). Changed -> the new value plus the value the editor loaded
 * (`loaded`; false for a new profile) as `allow_remote_base`.
 */
export function allowRemoteFields(loaded: boolean | undefined, current: boolean): AllowRemoteFields {
  const base = loaded === true
  if (current === base) return {}
  return { allow_remote: current, allow_remote_base: base }
}

export type OAuthEventRoute = 'remote' | 'loopback' | 'ignore'

/**
 * Where an oauth.authorization_pending / _decided SSE frame goes. A remote
 * request (remote:true) is never in /api/v1/oauth/authorizations/{id}, so it
 * must not reach the loopback consent flow; it refreshes the remote list.
 */
export function routeOAuthEvent(type: string, detail: unknown): OAuthEventRoute {
  if (type !== 'oauth.authorization_pending' && type !== 'oauth.authorization_decided') return 'ignore'
  return oauthEventPayload(detail).remote === true ? 'remote' : 'loopback'
}

/**
 * The runtime payload of an SSE frame. The core sends
 * {"payload": {...}, "timestamp": n}; a bare top-level object is accepted too.
 */
export function oauthEventPayload(detail: unknown): Record<string, unknown> {
  if (!detail || typeof detail !== 'object') return {}
  const inner = (detail as { payload?: unknown }).payload
  if (inner && typeof inner === 'object') return inner as Record<string, unknown>
  return detail as Record<string, unknown>
}

/** The switch a profile save carries: nothing unless the user toggled it (seen = the value before the toggle). */
export function remoteSwitchPayload(seen: boolean | null, current: boolean): AllowRemoteFields {
  return seen === null ? {} : allowRemoteFields(seen, current)
}

/** A timestamp for display: empty or the zero time (year 1) reads as null. */
export function realTimestamp(iso: string | undefined | null): Date | null {
  if (!iso) return null
  const d = new Date(iso)
  if (Number.isNaN(d.getTime()) || d.getUTCFullYear() <= 1) return null
  return d
}

const BLOCKED_LABELS: Record<string, string> = {
  not_remote_client: 'This client is not a remote client.',
  no_binding: 'No profile is bound to this client.',
  profile_missing: 'The bound profile no longer exists.',
  allow_remote_off: 'The bound profile has "Allow remote connection through the tunnel" switched off.',
  remote_disabled: 'Remote mode is off.',
  not_desktop_client: 'This sign-in returns to a loopback address, but the client is not marked as a desktop app.',
}

/** Plain-words reason a remote client or request cannot sign in now. */
export function blockedReasonLabel(reason: string | undefined): string {
  if (!reason) return ''
  return BLOCKED_LABELS[reason] ?? `Blocked: ${reason}`
}

/** The Clients tab id a route selects: ?view=remote is the Remote view. */
export function isRemoteView(query: Record<string, unknown>): boolean {
  return query.view === 'remote'
}
