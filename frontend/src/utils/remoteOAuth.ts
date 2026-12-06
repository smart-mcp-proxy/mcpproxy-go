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
  if (detail && typeof detail === 'object' && (detail as { remote?: unknown }).remote === true) return 'remote'
  return 'loopback'
}

const BLOCKED_LABELS: Record<string, string> = {
  not_remote_client: 'This client is not a remote client.',
  no_binding: 'No profile is bound to this client.',
  profile_missing: 'The bound profile no longer exists.',
  allow_remote_off: 'The bound profile has "Allow remote connection through the tunnel" switched off.',
  remote_disabled: 'Remote mode is off.',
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
