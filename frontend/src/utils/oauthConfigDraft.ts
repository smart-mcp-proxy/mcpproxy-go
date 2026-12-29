import type { ServerOAuthConfig } from '@/types/api'
import { i18n } from '@/i18n'

// The editable form of a server's `oauth` block. Text fields hold what the
// user types; scopes are space separated and extra parameters are one
// `name=value` per line, as an operator would write them. A parameter value
// with a line break, edge spaces or a leading quote is shown as a JSON string
// (`claims="{\n  ...}"`), and so is a name that has `=` or edge spaces, so
// every parameter can be read and typed back exactly.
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

// The endpoint overrides a stored secret is bound to: the core never sends
// the stored (masked) secret to an endpoint on a new origin.
type EndpointField = 'authorization_endpoint' | 'token_endpoint' | 'registration_endpoint' | 'auth_server_metadata_url'

const endpoints = (): ReadonlyArray<readonly [EndpointField, string]> => [
  ['authorization_endpoint', i18n.global.t('misc.serverOAuthCard.authorizationEndpoint')],
  ['token_endpoint', i18n.global.t('misc.serverOAuthCard.tokenEndpoint')],
  ['registration_endpoint', i18n.global.t('misc.serverOAuthCard.registrationEndpoint')],
  ['auth_server_metadata_url', i18n.global.t('misc.serverOAuthCard.metadataUrl')],
]

function origin(v?: string): string {
  try {
    const u = new URL(v ?? '')
    return `${u.protocol}//${u.host}`
  } catch {
    return v ?? ''
  }
}

function quoteParam(v: string): string {
  return /[\r\n]/.test(v) || v !== v.trim() || v.startsWith('"') ? JSON.stringify(v) : v
}

function quoteName(k: string): string {
  return !k || k.includes('=') ? JSON.stringify(k) : quoteParam(k)
}

// parseParamLine reads one trimmed `name=value` line, where the name may be a
// JSON string. It returns undefined for a line it cannot read. A line that
// starts with a quote is a quoted name (a stored name starting with a quote is
// always shown quoted), so an unclosed quote is an error, not part of a name.
function parseParamLine(line: string): [string, string] | undefined {
  const quoted = /^"(?:[^"\\]|\\.)*"/.exec(line)
  let name: string
  let rest: string
  if (line.startsWith('"') && !quoted) return undefined
  if (quoted) {
    try {
      name = JSON.parse(quoted[0])
    } catch {
      return undefined
    }
    rest = line.slice(quoted[0].length).trimStart()
  } else {
    const eq = line.indexOf('=')
    name = eq > 0 ? line.slice(0, eq).trim() : ''
    if (!name) return undefined
    rest = line.slice(eq)
  }
  if (!rest.startsWith('=')) return undefined
  return [name, unquoteParam(rest.slice(1).trim())]
}

function sameParams(a: Record<string, string>, b: Record<string, string>): boolean {
  const keys = Object.keys(a)
  return keys.length === Object.keys(b).length && keys.every((k) => Object.hasOwn(b, k) && a[k] === b[k])
}

function unquoteParam(v: string): string {
  if (!v.startsWith('"')) return v
  try {
    const parsed = JSON.parse(v)
    return typeof parsed === 'string' ? parsed : v
  } catch {
    return v
  }
}

export function draftFromOAuth(o?: ServerOAuthConfig): OAuthDraft {
  return {
    client_id: o?.client_id ?? '',
    client_secret: o?.client_secret ?? '',
    scopes: (o?.scopes ?? []).join(' '),
    redirect_uri: o?.redirect_uri ?? '',
    callback_base_url: o?.callback_base_url ?? '',
    extra_params: Object.entries(o?.extra_params ?? {})
      .map(([k, v]) => `${quoteName(k)}=${quoteParam(v)}`)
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
// out (cleared). A field the user did not touch is carried exactly as stored,
// so saving one change never rewrites another value. The two policy switches
// are tri-state on the server (unset is not the same as false for a server's
// identity), so an untouched switch keeps the value it was read with.
export function buildOAuthBlock(
  base: ServerOAuthConfig | undefined,
  d: OAuthDraft,
): { block?: ServerOAuthConfig; error?: string } {
  const read = draftFromOAuth(base)
  const block: ServerOAuthConfig = {}
  for (const f of TEXT_FIELDS) {
    const v = d[f] === read[f] ? base?.[f] : d[f].trim()
    if (v) block[f] = v
  }
  // RFC 6749 §3.3: scopes are space separated, and a scope token may itself
  // contain a comma.
  const scopes = d.scopes === read.scopes ? (base?.scopes ?? []) : d.scopes.split(/\s+/).filter(Boolean)
  if (scopes.length) block.scopes = scopes

  if (d.extra_params === read.extra_params) {
    if (base?.extra_params && Object.keys(base.extra_params).length) block.extra_params = base.extra_params
  } else {
    // No prototype, so a parameter named __proto__ is kept like any other.
    const params: Record<string, string> = Object.create(null)
    const lines = d.extra_params.split('\n')
    for (let i = 0; i < lines.length; i++) {
      const line = lines[i].trim()
      if (!line) continue
      const param = parseParamLine(line)
      if (!param) {
        return {
          error: i18n.global.t('misc.oauthConfigDraft.extraLineInvalid', { line: i + 1 }),
        }
      }
      if (Object.hasOwn(params, param[0])) {
        return { error: i18n.global.t('misc.oauthConfigDraft.extraLineDuplicate', { line: i + 1, name: JSON.stringify(param[0]) }) }
      }
      params[param[0]] = param[1]
    }
    // The same parameters in another order are no change: keep the stored map.
    if (base?.extra_params && sameParams(params, base.extra_params)) {
      if (Object.keys(params).length) block.extra_params = base.extra_params
    } else if (Object.keys(params).length) {
      block.extra_params = params
    }
  }

  if (d.pkce_enabled) block.pkce_enabled = true
  for (const f of ['refresh_replay_enabled', 'skip_issuer_validation'] as const) {
    const was = base?.[f]
    const value = d[f] === !!was ? was : d[f]
    if (value !== undefined) block[f] = value
  }

  // An untouched secret is the read mask (a ${keyring:…} reference is shown
  // as itself), which the core restores only while the endpoints keep their
  // origin.
  const maskKept = !!block.client_secret && d.client_secret === read.client_secret && !block.client_secret.startsWith('${')
  const moved = endpoints().find(([f]) => origin(block[f]) !== origin(base?.[f]))
  if (maskKept && moved) {
    return {
      error: i18n.global.t('misc.oauthConfigDraft.hostChanged', { endpoint: moved[1] }),
    }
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

// oauthSaveValue decides what saving the draft sends as `oauth`: the block,
// or `undefined` when nothing changes. Save never deletes the block: an
// emptied form saves an empty block (which still forces OAuth), and switching
// a policy off saves an explicit false. Only Remove settings, behind its
// confirm step, sends null, so one action deletes settings and it always asks.
export function oauthSaveValue(
  base: ServerOAuthConfig | undefined,
  d: OAuthDraft,
): { value?: ServerOAuthConfig; error?: string } {
  const built = buildOAuthBlock(base, d)
  if (built.error) return { error: built.error }
  return oauthDraftChanged(base, d) ? { value: built.block ?? {} } : {}
}
