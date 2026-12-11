// Spec 144 FR-036 / FR-037: idle-sleep helpers shared by the server editor and
// the Settings form. They keep the raw config values as the user wrote them and
// derive, in one place, the effective timeout and the surface it comes from.
// The backend resolves the same thing and sends it as
// `idle_sleep_timeout_effective` + `idle_sleep_timeout_source`; those fields
// win whenever they are present (see backendIdleSleepResolution), and the
// local resolution is only the fallback for an older core or a payload that
// omits them.

export type IdleSleepSource = 'default' | 'global' | 'server'

export interface IdleSleepResolution {
  /** Effective duration string, e.g. "15m" or "0s" (never). */
  timeout: string
  /** Where that value came from: the server, the global setting or the default. */
  source: IdleSleepSource
  /** True when the effective value disables the timer (zero duration). */
  off: boolean
  /** Human label for the source ("this server", "the global setting", …). */
  sourceLabel: string
}

// Display mirror of internal/config.defaultIdleSleepTimeout (v1: off). The Go
// constant is the one source of truth; this copy exists only as the fallback
// when the backend's effective field is absent. The #2198 release rule applies:
// a release that changes the default updates both, with an upgrade note.
export const BUILT_IN_IDLE_SLEEP_TIMEOUT = '0s'

export function isIdleSleepSource(value: unknown): value is IdleSleepSource {
  return value === 'default' || value === 'global' || value === 'server'
}

// A JSON null and an absent key both mean "unset" (Spec 144 FR-033). "0" is a
// valid Go duration spelling of zero, so normalise it to "0s".
export function normalizeIdleSleepValue(value: unknown): string {
  if (value == null) return ''
  const s = String(value).trim()
  return s === '0' ? '0s' : s
}

// Zero in any unit spelling ("0", "0s", "0m"; "0h30m" is not zero).
function isZeroDuration(value: string): boolean {
  if (value === '') return true
  const parts = value.match(/\d+(?:\.\d+)?(?:ns|us|µs|ms|s|m|h)/g)
  if (!parts || parts.join('') !== value) return value === '0'
  return parts.every((p) => parseFloat(p) === 0)
}

function sourceLabel(source: IdleSleepSource): string {
  return source === 'server' ? 'this server' : source === 'global' ? 'the global setting' : 'the built-in default'
}

function resolution(timeout: string, source: IdleSleepSource): IdleSleepResolution {
  return { timeout, source, off: isZeroDuration(timeout), sourceLabel: sourceLabel(source) }
}

export function resolveIdleSleep(serverValue: unknown, globalValue: unknown): IdleSleepResolution {
  const server = normalizeIdleSleepValue(serverValue)
  const global = normalizeIdleSleepValue(globalValue)
  const source: IdleSleepSource = server ? 'server' : global ? 'global' : 'default'
  return resolution(server || global || BUILT_IN_IDLE_SLEEP_TIMEOUT, source)
}

// The backend's own resolution, when the payload carries it. Returns null for
// an older core (no source) or a missing effective value, so the caller falls
// back to resolveIdleSleep().
export function backendIdleSleepResolution(
  effective: unknown,
  source: unknown
): IdleSleepResolution | null {
  if (!isIdleSleepSource(source)) return null
  const timeout = normalizeIdleSleepValue(effective)
  if (!timeout) return null
  return resolution(timeout, source)
}

/** One-line rendering of a resolution: "15m · from the global setting". */
export function idleSleepResolutionLabel(resolutionValue: IdleSleepResolution): string {
  return `${resolutionValue.off ? 'Off' : resolutionValue.timeout} · from ${resolutionValue.sourceLabel}`
}

export interface IdleSleepDraftLike {
  timeout: string
  reconnectOnUse: '' | 'on' | 'off'
}

// The per-server PATCH body. `idle_sleep_timeout` is always present: a blank
// draft is the explicit JSON null that clears the override back to inherit
// (FR-002/FR-037), not an omitted key (which would keep the stored value).
// `reconnect_on_use` is a plain bool on the PATCH body, so it is sent only when
// the user picked on/off; REST cannot express "clear it back to unset".
export function buildIdleSleepPatch(draft: IdleSleepDraftLike): Record<string, unknown> {
  const timeout = draft.timeout.trim()
  const patch: Record<string, unknown> = {
    idle_sleep_timeout: timeout === '' ? null : timeout === '0' ? '0s' : timeout,
  }
  if (draft.reconnectOnUse === 'on') patch.reconnect_on_use = true
  else if (draft.reconnectOnUse === 'off') patch.reconnect_on_use = false
  return patch
}
