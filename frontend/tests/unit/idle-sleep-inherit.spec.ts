import { describe, it, expect } from 'vitest'
import {
  BUILT_IN_IDLE_SLEEP_TIMEOUT,
  backendIdleSleepResolution,
  buildIdleSleepPatch,
  idleSleepResolutionLabel,
  normalizeIdleSleepValue,
  resolveIdleSleep,
} from '@/utils/idleSleep'
import { buildPartial } from '@/views/settings/fields'

// Spec 144 FR-033/FR-036/FR-037: three states for idle_sleep_timeout, the
// effective value named with its source, and "inherit" expressed as a removed
// key (JSON null) instead of writing the current default.

describe('resolveIdleSleep (Spec 144 FR-036)', () => {
  it('falls back to the built-in default when nothing is set anywhere', () => {
    const r = resolveIdleSleep(undefined, undefined)
    expect(r.timeout).toBe(BUILT_IN_IDLE_SLEEP_TIMEOUT)
    expect(r.source).toBe('default')
    expect(r.off).toBe(true)
    expect(idleSleepResolutionLabel(r)).toBe('Off · from the built-in default')
  })

  it('reports the global value as source global', () => {
    const r = resolveIdleSleep(null, '30m')
    expect(r.timeout).toBe('30m')
    expect(r.source).toBe('global')
    expect(r.off).toBe(false)
    expect(idleSleepResolutionLabel(r)).toBe('30m · from the global setting')
  })

  it('lets a server override win over the global value', () => {
    const r = resolveIdleSleep('15m', '30m')
    expect(r.timeout).toBe('15m')
    expect(r.source).toBe('server')
  })

  it('keeps an explicit off on the server over a global duration', () => {
    const r = resolveIdleSleep('0s', '15m')
    expect(r.source).toBe('server')
    expect(r.off).toBe(true)
    expect(idleSleepResolutionLabel(r)).toBe('Off · from this server')
  })

  it('treats a JSON null exactly like an absent key', () => {
    expect(resolveIdleSleep(null, '10m').source).toBe('global')
    expect(resolveIdleSleep(undefined, undefined).source).toBe('default')
  })

  it('normalises the bare zero spelling', () => {
    expect(normalizeIdleSleepValue('0')).toBe('0s')
    expect(normalizeIdleSleepValue(null)).toBe('')
    expect(resolveIdleSleep('0', '15m').off).toBe(true)
  })
})

describe('backendIdleSleepResolution (Spec 144 FR-036)', () => {
  it('prefers the backend-resolved value and source', () => {
    const r = backendIdleSleepResolution('45m', 'global')
    expect(r).not.toBeNull()
    expect(r!.timeout).toBe('45m')
    expect(r!.source).toBe('global')
    expect(idleSleepResolutionLabel(r!)).toBe('45m · from the global setting')
  })

  it('returns null (fallback) when the payload has no source or no value', () => {
    expect(backendIdleSleepResolution('45m', undefined)).toBeNull()
    expect(backendIdleSleepResolution(undefined, 'default')).toBeNull()
    expect(backendIdleSleepResolution('45m', 'elsewhere')).toBeNull()
  })

  it('reads an explicit off as Off, not as a missing value', () => {
    const r = backendIdleSleepResolution('0s', 'default')
    expect(r).not.toBeNull()
    expect(r!.off).toBe(true)
    expect(idleSleepResolutionLabel(r!)).toBe('Off · from the built-in default')
  })
})

describe('buildIdleSleepPatch (Spec 144 FR-002/FR-037)', () => {
  it('sends an explicit null for a blank timeout (inherit)', () => {
    expect(buildIdleSleepPatch({ timeout: '', reconnectOnUse: '' })).toEqual({
      idle_sleep_timeout: null,
    })
  })

  it('sends the duration, with 0 normalised to 0s', () => {
    expect(buildIdleSleepPatch({ timeout: '15m', reconnectOnUse: '' })).toEqual({
      idle_sleep_timeout: '15m',
    })
    expect(buildIdleSleepPatch({ timeout: '0', reconnectOnUse: '' })).toEqual({
      idle_sleep_timeout: '0s',
    })
  })

  it('carries reconnect_on_use only when the user picked on/off', () => {
    expect(buildIdleSleepPatch({ timeout: '15m', reconnectOnUse: 'on' }).reconnect_on_use).toBe(true)
    expect(buildIdleSleepPatch({ timeout: '15m', reconnectOnUse: 'off' }).reconnect_on_use).toBe(false)
    expect('reconnect_on_use' in buildIdleSleepPatch({ timeout: '15m', reconnectOnUse: '' })).toBe(false)
  })
})

describe('the Settings save (Spec 144 FR-034)', () => {
  it('turns a cleared idle timeout into JSON null, never the resolved default', () => {
    expect(buildPartial({ idle_sleep_timeout: null }, ['idle_sleep_timeout'])).toEqual({
      idle_sleep_timeout: null,
    })
    expect(buildPartial({ idle_sleep_timeout: '' }, ['idle_sleep_timeout'])).toEqual({
      idle_sleep_timeout: null,
    })
  })
})
