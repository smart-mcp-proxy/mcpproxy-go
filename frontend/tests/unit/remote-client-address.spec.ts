import { describe, it, expect, vi, afterEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import RemoteClientAddress from '../../src/components/clients/RemoteClientAddress.vue'

// Spec 145: the address a user pastes into ChatGPT, Codex or claude.ai comes
// from the core (mcp_url = public origin + /mcp/oauth/<client-id>).
describe('RemoteClientAddress', () => {
  afterEach(() => { vi.useRealTimers() })

  it('shows the full URL and copies it, with feedback and an accessible label', async () => {
    vi.useFakeTimers()
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true })
    const w = mount(RemoteClientAddress, { props: { clientId: 'chatgpt', url: 'https://mcp.example.com/mcp/oauth/chatgpt', path: '/mcp/oauth/chatgpt' } })
    const code = w.get('[data-test="remote-url-chatgpt"]')
    expect(code.text()).toBe('https://mcp.example.com/mcp/oauth/chatgpt')
    expect(code.attributes('title')).toBe('https://mcp.example.com/mcp/oauth/chatgpt')
    const btn = w.get('[data-test="remote-url-copy-chatgpt"]')
    expect(btn.attributes('aria-label')).toBe('Copy MCP address of chatgpt')
    expect(btn.text()).toBe('Copy')
    await btn.trigger('click')
    await flushPromises()
    expect(writeText).toHaveBeenCalledWith('https://mcp.example.com/mcp/oauth/chatgpt')
    expect(btn.text()).toBe('Copied')
    expect(w.get('[data-test="remote-url-status-chatgpt"]').text()).toContain('copied')
    vi.advanceTimersByTime(2100)
    await flushPromises()
    expect(btn.text()).toBe('Copy')
  })

  it('a changed URL drops the Copied state', async () => {
    Object.defineProperty(navigator, 'clipboard', { value: { writeText: vi.fn().mockResolvedValue(undefined) }, configurable: true })
    const w = mount(RemoteClientAddress, { props: { clientId: 'c', url: 'https://a.example/mcp/oauth/c', path: '/mcp/oauth/c' } })
    await w.get('[data-test="remote-url-copy-c"]').trigger('click')
    await flushPromises()
    expect(w.get('[data-test="remote-url-copy-c"]').text()).toBe('Copied')
    await w.setProps({ url: 'https://b.example/mcp/oauth/c' })
    expect(w.get('[data-test="remote-url-copy-c"]').text()).toBe('Copy')
  })

  it('a missing clipboard is not an error and leaves the URL selectable', async () => {
    Object.defineProperty(navigator, 'clipboard', { value: { writeText: vi.fn().mockRejectedValue(new Error('denied')) }, configurable: true })
    const w = mount(RemoteClientAddress, { props: { clientId: 'codex', url: 'https://mcp.example.com/mcp/oauth/codex', path: '/mcp/oauth/codex' } })
    await w.get('[data-test="remote-url-copy-codex"]').trigger('click')
    await flushPromises()
    expect(w.get('[data-test="remote-url-copy-codex"]').text()).toBe('Copy')
    expect(w.get('[data-test="remote-url-codex"]').classes()).toContain('select-all')
  })

  it('without a URL shows a hint and the path, never a half-built address or a copy button', () => {
    const w = mount(RemoteClientAddress, { props: { clientId: 'codex', url: '', path: '/mcp/oauth/codex' } })
    expect(w.find('[data-test="remote-url-copy-codex"]').exists()).toBe(false)
    const hint = w.get('[data-test="remote-url-hint-codex"]')
    expect(hint.text()).toContain('Turn on remote mode')
    expect(hint.text()).toContain('/mcp/oauth/codex')
    expect(w.text()).not.toContain('https://')
  })
})
