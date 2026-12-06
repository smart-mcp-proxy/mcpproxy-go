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

describe('setRemoteClientNative (desktop clients)', () => {
  afterEach(() => vi.restoreAllMocks())
  it('puts the flag on the client native route', async () => {
    const calls: Array<{ url: string; init: RequestInit }> = []
    vi.stubGlobal('fetch', vi.fn(async (url: string, init: RequestInit) => {
      calls.push({ url: String(url), init })
      return new Response(JSON.stringify({ success: true, data: { client_id: 'codex', native: true } }), { status: 200, headers: { 'Content-Type': 'application/json' } })
    }))
    const v = await api.setRemoteClientNative('codex', true)
    expect(v.native).toBe(true)
    expect(calls[0].url).toContain('/api/v1/oauth/remote/clients/codex/native')
    expect(calls[0].init.method).toBe('PUT')
    expect(JSON.parse(String(calls[0].init.body))).toEqual({ native: true })
    vi.unstubAllGlobals()
  })
})

import { oauthEventPayload, remoteSwitchPayload, realTimestamp } from '../../src/utils/remoteOAuth'

describe('core-shaped SSE frames', () => {
  const frame = { payload: { request_id: 'r1', client_id: 'chatgpt', client_label: 'ChatGPT', remote: true }, timestamp: 1 }
  it('reads remote and client_label from the payload', () => {
    expect(routeOAuthEvent('oauth.authorization_pending', frame)).toBe('remote')
    expect(oauthEventPayload(frame).client_label).toBe('ChatGPT')
  })
  it('keeps a loopback frame on the loopback flow', () => {
    expect(routeOAuthEvent('oauth.authorization_pending', { payload: { request_id: 'r' }, timestamp: 1 })).toBe('loopback')
  })
  it('still accepts a bare top-level object', () => {
    expect(routeOAuthEvent('oauth.authorization_decided', { remote: true })).toBe('remote')
  })
})

describe('remoteSwitchPayload (stale toggles are never silent)', () => {
  it('sends nothing when the user never toggled it', () => {
    expect(remoteSwitchPayload(null, true)).toEqual({})
    expect(remoteSwitchPayload(null, false)).toEqual({})
  })
  it('sends the toggled value with the value seen at toggle time as base', () => {
    expect(remoteSwitchPayload(false, true)).toEqual({ allow_remote: true, allow_remote_base: false })
  })
  it('sends nothing when toggled back to the seen value', () => {
    expect(remoteSwitchPayload(true, true)).toEqual({})
  })
})

describe('realTimestamp', () => {
  it('treats empty and the zero time as no time', () => {
    expect(realTimestamp('')).toBeNull()
    expect(realTimestamp(undefined)).toBeNull()
    expect(realTimestamp('0001-01-01T00:00:00Z')).toBeNull()
    expect(realTimestamp('not a date')).toBeNull()
    expect(realTimestamp('2026-12-06T10:00:00Z')).not.toBeNull()
  })
})
