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

  it('carries untouched fields exactly as stored, edge spaces included', () => {
    const base = { client_id: ' spaced ', redirect_uri: 'http://127.0.0.1:9/cb', scopes: ['a'] }
    const d = { ...draftFromOAuth(base), redirect_uri: ' http://127.0.0.1:8/cb ' }
    expect(buildOAuthBlock(base, d).block).toEqual({ client_id: ' spaced ', redirect_uri: 'http://127.0.0.1:8/cb', scopes: ['a'] })
  })

  it('round-trips a multi-line extra param and accepts one typed as a JSON string', () => {
    const claims = '{\n  "id_token": {}\n}'
    const base = { extra_params: { claims, padded: ' x ' } }
    const d = draftFromOAuth(base)
    expect(d.extra_params).toBe(`claims=${JSON.stringify(claims)}\npadded=" x "`)
    expect(oauthDraftChanged(base, d)).toBe(false)
    // Editing another line re-parses the text and still yields the same values.
    const edited = { ...d, extra_params: d.extra_params + '\naudience=api' }
    expect(buildOAuthBlock(base, edited).block?.extra_params).toEqual({ claims, padded: ' x ', audience: 'api' })
    // A quote that is not a whole JSON string is kept as typed.
    const odd = { ...d, extra_params: 'q="half' }
    expect(buildOAuthBlock(base, odd).block?.extra_params).toEqual({ q: '"half' })
  })

  it('treats reordered parameter lines as no change', () => {
    const base = { extra_params: { a: '1', b: '2' } }
    const d = { ...draftFromOAuth(base), extra_params: 'b=2\na = 1' }
    expect(oauthDraftChanged(base, d)).toBe(false)
    expect(oauthSaveValue(base, d)).toEqual({})
    expect(oauthDraftChanged(base, { ...d, extra_params: 'b=2\na=3' })).toBe(true)
  })

  it('round-trips parameter names with =, edge spaces or __proto__', () => {
    const base = { extra_params: { 'custom=name': 'v', ' api_key ': '••••ab (8 chars)', '': 'e' } }
    const d = draftFromOAuth(base)
    expect(d.extra_params).toBe('"custom=name"=v\n" api_key "=••••ab (8 chars)\n""=e')
    const edited = { ...d, extra_params: d.extra_params + '\n__proto__=x' }
    const params = buildOAuthBlock(base, edited).block?.extra_params ?? {}
    expect(Object.hasOwn(params, '__proto__')).toBe(true)
    expect(JSON.parse(JSON.stringify(params))).toEqual({ ...base.extra_params, ['__proto__']: 'x' })
    expect(buildOAuthBlock(base, { ...d, extra_params: '"a" x=1' }).error).toMatch(/line 1/)
  })

  it('refuses an unclosed quoted name and a name set twice', () => {
    const base = { extra_params: { a: '1' } }
    const d = draftFromOAuth(base)
    expect(buildOAuthBlock(base, { ...d, extra_params: '"a=b' }).error).toMatch(/line 1/)
    expect(buildOAuthBlock(base, { ...d, extra_params: 'a=2\na=1' }).error).toMatch(/line 2: "a" is already set/)
    expect(buildOAuthBlock(base, { ...d, extra_params: 'a=2\n"a"=1' }).error).toMatch(/line 2/)
    expect(oauthDraftChanged(base, { ...d, extra_params: 'a=2\na=1' })).toBe(true)
    expect(oauthSaveValue(base, { ...d, extra_params: 'a=2\na=1' }).error).toBeDefined()
  })

  it('asks for the secret again when an endpoint moves to another host', () => {
    const withToken = { ...stored, token_endpoint: 'https://auth.example.com/token' }
    const moved = { ...draftFromOAuth(withToken), token_endpoint: 'https://other.example/token' }
    expect(buildOAuthBlock(withToken, moved).error).toMatch(/Token endpoint .* type the client secret again/)

    const added = { ...draftFromOAuth(withToken), registration_endpoint: 'https://other.example/register' }
    expect(buildOAuthBlock(withToken, added).error).toMatch(/Registration endpoint/)

    const samehost = { ...draftFromOAuth(withToken), token_endpoint: 'https://auth.example.com/v2/token' }
    expect(buildOAuthBlock(withToken, samehost).error).toBeUndefined()

    expect(buildOAuthBlock(withToken, { ...moved, client_secret: 'typed-again' }).error).toBeUndefined()
    const ref = { ...withToken, client_secret: '${keyring:oauth-secret}' }
    expect(buildOAuthBlock(ref, { ...draftFromOAuth(ref), token_endpoint: 'https://other.example/token' }).error).toBeUndefined()
  })

  describe('oauthSaveValue', () => {
    const empty = draftFromOAuth(undefined)
    it('saves an empty block when a configured block is emptied; only Remove deletes it', () => {
      expect(oauthSaveValue(stored, empty)).toEqual({ value: { skip_issuer_validation: false } })
      expect(oauthSaveValue({ client_id: 'x' }, empty)).toEqual({ value: {} })
    })
    it('switching the only policy off saves an explicit false, never null', () => {
      const base = { skip_issuer_validation: true }
      const d = { ...draftFromOAuth(base), skip_issuer_validation: false }
      expect(oauthSaveValue(base, d)).toEqual({ value: { skip_issuer_validation: false } })
    })
    it('sends nothing for an unchanged draft or an empty one on a server with no block', () => {
      expect(oauthSaveValue(stored, draftFromOAuth(stored))).toEqual({})
      expect(oauthSaveValue(undefined, empty)).toEqual({})
      expect(oauthSaveValue({ autodiscovery: true }, empty)).toEqual({})
    })
    it('sends the block when something changed', () => {
      expect(oauthSaveValue(undefined, { ...empty, client_id: 'x' })).toEqual({ value: { client_id: 'x' } })
    })
  })
})
