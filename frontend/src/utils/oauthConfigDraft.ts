import type { ServerOAuthConfig } from '@/types/api'

// The editable form of a server's `oauth` block. Text fields hold what the
// user types; scopes are space separated and extra parameters are one
// `name=value` per line, as an operator would write them.
export interface OAuthDraft {
  client_id: string
  client_secret: string
  scopes: string
  redirect_uri: string
  callback_base_url: string
  extra_params: string
  authorization_endpoint: string
  token_endpoint: string
  registration_endpoint: string
  auth_server_metadata_url: string
  pkce_enabled: boolean
  refresh_replay_enabled: boolean
  skip_issuer_validation: boolean
}

const TEXT_FIELDS = [
  'client_id',
  'client_secret',
  'redirect_uri',
  'callback_base_url',
  'authorization_endpoint',
  'token_endpoint',
  'registration_endpoint',
  'auth_server_metadata_url',
] as const

export function draftFromOAuth(o?: ServerOAuthConfig): OAuthDraft {
  return {
    client_id: o?.client_id ?? '',
    client_secret: o?.client_secret ?? '',
    scopes: (o?.scopes ?? []).join(' '),
    redirect_uri: o?.redirect_uri ?? '',
    callback_base_url: o?.callback_base_url ?? '',
    extra_params: Object.entries(o?.extra_params ?? {})
      .map(([k, v]) => `${k}=${v}`)
      .join('\n'),
    authorization_endpoint: o?.authorization_endpoint ?? '',
    token_endpoint: o?.token_endpoint ?? '',
    registration_endpoint: o?.registration_endpoint ?? '',
    auth_server_metadata_url: o?.auth_server_metadata_url ?? '',
    pkce_enabled: !!o?.pkce_enabled,
    refresh_replay_enabled: !!o?.refresh_replay_enabled,
    skip_issuer_validation: !!o?.skip_issuer_validation,
  }
}

// buildOAuthBlock turns a draft into the block PATCH stores. The block
// replaces the stored one, so every field is carried; an empty field is left
// out (cleared). The two policy switches are tri-state on the server (unset is
// not the same as false for a server's identity), so an untouched switch keeps
// the value it was read with.
export function buildOAuthBlock(
  base: ServerOAuthConfig | undefined,
  d: OAuthDraft,
): { block?: ServerOAuthConfig; error?: string } {
  const block: ServerOAuthConfig = {}
  for (const f of TEXT_FIELDS) {
    const v = d[f].trim()
    if (v) block[f] = v
  }
  const scopes = d.scopes.split(/[\s,]+/).filter(Boolean)
  if (scopes.length) block.scopes = scopes

  const params: Record<string, string> = {}
  const lines = d.extra_params.split('\n')
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i].trim()
    if (!line) continue
    const eq = line.indexOf('=')
    const key = eq > 0 ? line.slice(0, eq).trim() : ''
    if (!key) return { error: `Extra parameter line ${i + 1}: write it as name=value` }
    params[key] = line.slice(eq + 1).trim()
  }
  if (Object.keys(params).length) block.extra_params = params

  if (d.pkce_enabled) block.pkce_enabled = true
  for (const f of ['refresh_replay_enabled', 'skip_issuer_validation'] as const) {
    const read = base?.[f]
    const value = d[f] === !!read ? read : d[f]
    if (value !== undefined) block[f] = value
  }
  return { block }
}

// oauthDraftChanged reports whether saving the draft would change anything,
// by comparing it with the block the unedited draft would produce. A server
// with no oauth block and an empty draft is unchanged, so opening and saving
// the editor never writes an empty block (which would sign the server out).
export function oauthDraftChanged(base: ServerOAuthConfig | undefined, d: OAuthDraft): boolean {
  const before = buildOAuthBlock(base, draftFromOAuth(base)).block
  const after = buildOAuthBlock(base, d)
  return after.error !== undefined || JSON.stringify(before) !== JSON.stringify(after.block)
}
