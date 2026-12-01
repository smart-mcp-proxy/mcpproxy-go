import { describe, expect, it } from 'vitest'
import { buildOAuthBlock, draftFromOAuth, oauthDraftChanged, oauthSaveValue } from '@/utils/oauthConfigDraft'

describe('oauthConfigDraft', () => {
  const stored = {
    client_id: 'my-client',
    client_secret: '••••ef (19 chars)',
    scopes: ['read', 'write'],
    extra_params: { resource: 'https://mcp.example.com' },
    skip_issuer_validation: false,
  }

  it('round-trips an unedited block unchanged, echoing the masked secret', () => {
    const d = draftFromOAuth(stored)
    expect(oauthDraftChanged(stored, d)).toBe(false)
    expect(buildOAuthBlock(stored, d).block).toEqual(stored)
  })

  it('never writes an empty block for a server that has none', () => {
    expect(oauthDraftChanged(undefined, draftFromOAuth(undefined))).toBe(false)
    // Runtime-only state (an autodiscovered server) is not a configured block.
    const discovered = { autodiscovery: true, discovery: { issuer: 'https://as.example' }, registered_client_id: 'dcr' } as any
    expect(oauthDraftChanged(discovered, draftFromOAuth(discovered))).toBe(false)
  })

  it('parses scopes and extra params, and clears emptied fields', () => {
    const d = { ...draftFromOAuth(stored), client_secret: '', scopes: 'a  b,c\td', extra_params: 'audience = api\n\nresource=x=y' }
    expect(buildOAuthBlock(stored, d).block).toEqual({
      client_id: 'my-client',
      scopes: ['a', 'b,c', 'd'], // a scope token may contain a comma
      extra_params: { audience: 'api', resource: 'x=y' },
      skip_issuer_validation: false,
    })
  })

  it('refuses an extra param line without a name', () => {
    const d = { ...draftFromOAuth(stored), extra_params: 'ok=1\nnovalue' }
    expect(buildOAuthBlock(stored, d).error).toMatch(/line 2/)
    expect(oauthDraftChanged(stored, d)).toBe(true)
  })

  it('keeps an untouched policy switch unset and writes a toggled one', () => {
    const d = draftFromOAuth({ client_id: 'x' })
    expect(buildOAuthBlock({ client_id: 'x' }, d).block).toEqual({ client_id: 'x' })
    d.refresh_replay_enabled = true
    expect(buildOAuthBlock({ client_id: 'x' }, d).block?.refresh_replay_enabled).toBe(true)
  })

  describe('oauthSaveValue', () => {
    const empty = draftFromOAuth(undefined)
    it('sends null when a configured block is emptied, so the server stops forcing OAuth', () => {
      expect(oauthSaveValue(stored, true, empty)).toEqual({ value: null })
    })
    it('sends nothing for an unchanged draft or an empty one on a server with no block', () => {
      expect(oauthSaveValue(stored, true, draftFromOAuth(stored))).toEqual({})
      expect(oauthSaveValue(undefined, false, empty)).toEqual({})
      expect(oauthSaveValue({ autodiscovery: true }, false, empty)).toEqual({})
    })
    it('sends the block when something changed', () => {
      expect(oauthSaveValue(undefined, false, { ...empty, client_id: 'x' })).toEqual({ value: { client_id: 'x' } })
    })
    it('keeps a block that only turns a switch on', () => {
      expect(oauthSaveValue(stored, true, { ...empty, skip_issuer_validation: true })).toEqual({ value: { skip_issuer_validation: true } })
    })
  })
})
