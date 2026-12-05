import { describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { useSystemStore } from '@/stores/system'
import api from '@/services/api'

;(globalThis as any).EventSource = { CONNECTING: 0, OPEN: 1, CLOSED: 2 }

vi.mock('@/services/api', () => ({
  default: { createEventSource: vi.fn(), hasAPIKey: vi.fn().mockReturnValue(true), reinitializeAPIKey: vi.fn() },
}))

describe('SSE instructions.changed', () => {
  // The core wraps every runtime event as {payload, timestamp};
  // the frame is re-dispatched whole, like servers.changed and attention.changed,
  // and consumers read detail.payload.
  it('is re-dispatched as mcpproxy:instructions-changed with the whole frame the core writes', () => {
    setActivePinia(createPinia())
    const listeners: Record<string, (ev: unknown) => void> = {}
    ;(api.createEventSource as any).mockReturnValue({
      onopen: null, onmessage: null, onerror: null, readyState: 1, close: vi.fn(),
      addEventListener: (type: string, cb: (ev: unknown) => void) => { listeners[type] = cb },
    })
    const seen: unknown[] = []
    const on = (e: Event) => seen.push((e as CustomEvent).detail)
    window.addEventListener('mcpproxy:instructions-changed', on)
    useSystemStore().connectEventSource()
    const frame = { payload: { server: "weather", status: "changed" }, timestamp: 1763300000 }
    listeners['instructions.changed']({ data: JSON.stringify(frame) })
    listeners['instructions.changed']({ data: 'not json' })
    window.removeEventListener('mcpproxy:instructions-changed', on)
    expect(seen).toEqual([frame])
  })
})
