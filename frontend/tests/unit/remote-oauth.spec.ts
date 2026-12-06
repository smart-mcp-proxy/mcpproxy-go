import { describe, it, expect, vi, afterEach } from 'vitest'
import { allowRemoteFields, routeOAuthEvent, blockedReasonLabel, isRemoteView } from '../../src/utils/remoteOAuth'
import api from '../../src/services/api'

describe('allowRemoteFields (Spec 145 FR-020a)', () => {
  it('omits both fields when the checkbox did not change', () => {
    expect(allowRemoteFields(undefined, false)).toEqual({})
    expect(allowRemoteFields(false, false)).toEqual({})
    expect(allowRemoteFields(true, true)).toEqual({})
  })
  it('sends the new value with the loaded value as base when changed', () => {
    expect(allowRemoteFields(undefined, true)).toEqual({ allow_remote: true, allow_remote_base: false })
    expect(allowRemoteFields(true, false)).toEqual({ allow_remote: false, allow_remote_base: true })
  })
})

describe('routeOAuthEvent (Spec 145 FR-019)', () => {
  it('never sends a remote request to the loopback consent flow', () => {
    expect(routeOAuthEvent('oauth.authorization_pending', { request_id: 'r', remote: true })).toBe('remote')
    expect(routeOAuthEvent('oauth.authorization_decided', { request_id: 'r', remote: true })).toBe('remote')
  })
  it('keeps loopback frames on the loopback flow and ignores other events', () => {
    expect(routeOAuthEvent('oauth.authorization_pending', { request_id: 'r' })).toBe('loopback')
    expect(routeOAuthEvent('oauth.authorization_pending', { remote: false })).toBe('loopback')
    expect(routeOAuthEvent('servers.changed', { remote: true })).toBe('ignore')
    expect(routeOAuthEvent('oauth.authorization_pending', null)).toBe('loopback')
  })
})

describe('labels and view', () => {
  it('names the blocking reason', () => {
    expect(blockedReasonLabel('allow_remote_off')).toContain('Allow remote connection through the tunnel')
    expect(blockedReasonLabel('')).toBe('')
    expect(blockedReasonLabel('weird')).toContain('weird')
  })
  it('recognises ?view=remote', () => {
    expect(isRemoteView({ view: 'remote' })).toBe(true)
    expect(isRemoteView({ tab: 'remote' })).toBe(false)
  })
})

describe('approveRemoteSignIn', () => {
  afterEach(() => vi.restoreAllMocks())
  it('posts request_id and code to the remote approve route', async () => {
    const calls: Array<{ url: string; init: RequestInit }> = []
    vi.stubGlobal('fetch', vi.fn(async (url: string, init: RequestInit) => {
      calls.push({ url: String(url), init })
      return new Response(JSON.stringify({ success: true, data: { request_id: 'r1', status: 'approved' } }), { status: 200, headers: { 'Content-Type': 'application/json' } })
    }))
    await api.approveRemoteSignIn('r1', 'K7QM-4XTP')
    expect(calls).toHaveLength(1)
    expect(calls[0].url).toContain('/api/v1/oauth/remote/requests/approve')
    expect(calls[0].init.method).toBe('POST')
    expect(JSON.parse(String(calls[0].init.body))).toEqual({ request_id: 'r1', code: 'K7QM-4XTP' })
    vi.unstubAllGlobals()
  })
})
