import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import api from '@/services/api'

// Spec 149 T116 (slice 5b): the rule route, suggest, and explain with sample
// arguments. Sample arguments travel only in a body (FR-023).

function stub(data: unknown, status = 200) {
  const fetchMock = vi.fn().mockResolvedValue({ ok: status < 400, status, json: async () => ({ success: status < 400, data }) })
  vi.stubGlobal('fetch', fetchMock)
  return fetchMock
}

describe('policy rule, suggest and explain API', () => {
  beforeEach(() => { api.setAPIKey('k') })
  afterEach(() => { vi.unstubAllGlobals(); api.clearAPIKey() })

  it('reads one rule, escaping the path and passing the revision', async () => {
    const f = stub({ rule: { id: 'r/1', effect: 'deny' }, yaml: 'x', lines: { start: 1, end: 1 }, revision: 3, current: false })
    const out = await api.getPolicyRule('my profile', 'r/1', { revision: 3 })
    expect(f.mock.calls[0][0]).toBe('/api/v1/policy/rules/my%20profile/r%2F1?revision=3')
    expect(out.current).toBe(false)
  })

  it('reads the rule at the head without a revision', async () => {
    const f = stub({ rule: { id: 'a', effect: 'deny' }, yaml: '', lines: { start: 0, end: 0 }, revision: 5, current: true })
    await api.getPolicyRule('p', 'a')
    expect(f.mock.calls[0][0]).toBe('/api/v1/policy/rules/p/a')
  })

  it('posts the decision id to suggest', async () => {
    const f = stub({ decision_id: 'act_1', base: 2, candidates: [] })
    const out = await api.suggestPolicy('act_1')
    expect(f.mock.calls[0][0]).toBe('/api/v1/policy/suggest')
    expect(f.mock.calls[0][1].method).toBe('POST')
    expect(JSON.parse(f.mock.calls[0][1].body)).toEqual({ decision_id: 'act_1' })
    expect(out.base).toBe(2)
  })

  it('sends sample arguments in the explain body, and an explicit {} as {}', async () => {
    const f = stub({ verdict: 'blocked', decision: 'refuse', rule: { id: 'a', effect: 'deny' } })
    await api.explainPolicy({ subject: 'profile:p', tool: 's:t', arguments: { path: '/etc' } })
    expect(JSON.parse(f.mock.calls[0][1].body)).toEqual({ subject: 'profile:p', tool: 's:t', arguments: { path: '/etc' } })
    expect(f.mock.calls[0][0]).toBe('/api/v1/policy/explain')
    await api.explainPolicy({ subject: 'profile:p', tool: 's:t', arguments: {} })
    expect(JSON.parse(f.mock.calls[1][1].body).arguments).toEqual({})
  })
})
