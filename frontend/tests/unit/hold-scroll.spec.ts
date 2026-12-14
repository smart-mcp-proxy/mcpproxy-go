import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { holdAtStart } from '@/utils/holdScroll'

// Issue #2196: a jump to a tool card ran one scroll while the content above it
// was still loading, so the card was pushed down to the bottom of the viewport.
// holdAtStart keeps the target at the top while that content settles.

type Callback = () => void
let observers: Array<{ cb: Callback; targets: Element[]; disconnected: boolean }>

class FakeResizeObserver {
  private rec: { cb: Callback; targets: Element[]; disconnected: boolean }
  constructor(cb: Callback) {
    this.rec = { cb, targets: [], disconnected: false }
    observers.push(this.rec)
  }
  observe(el: Element) { this.rec.targets.push(el) }
  disconnect() { this.rec.disconnected = true }
}

function grow() { for (const o of observers) if (!o.disconnected) o.cb() }

beforeEach(() => {
  observers = []
  vi.useFakeTimers()
  vi.stubGlobal('ResizeObserver', FakeResizeObserver)
})
afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

describe('holdAtStart', () => {
  it('scrolls the target to the top at once and again whenever the observed content resizes', () => {
    const target = document.createElement('div')
    const content = document.createElement('div')
    const spy = vi.fn()
    target.scrollIntoView = spy
    const release = holdAtStart(target, content)
    expect(spy).toHaveBeenCalledTimes(1)
    expect(spy).toHaveBeenLastCalledWith({ block: 'start' })
    expect(observers[0].targets).toEqual([content])
    grow()
    grow()
    expect(spy).toHaveBeenCalledTimes(3)
    release()
  })

  it('lets go when the person takes over', () => {
    const target = document.createElement('div')
    const spy = vi.fn()
    target.scrollIntoView = spy
    holdAtStart(target, document.createElement('div'))
    window.dispatchEvent(new Event('wheel'))
    grow()
    expect(spy).toHaveBeenCalledTimes(1)
    expect(observers[0].disconnected).toBe(true)
  })

  it('lets go by itself after the hold time, and on release', () => {
    const target = document.createElement('div')
    const spy = vi.fn()
    target.scrollIntoView = spy
    holdAtStart(target, document.createElement('div'), 1000)
    vi.advanceTimersByTime(1001)
    grow()
    expect(spy).toHaveBeenCalledTimes(1)

    const release = holdAtStart(target, document.createElement('div'))
    release()
    grow()
    expect(spy).toHaveBeenCalledTimes(2)
  })

  it('calls onRelease once, whichever way the hold ends', () => {
    const target = document.createElement('div')
    target.scrollIntoView = vi.fn()
    const onRelease = vi.fn()
    const release = holdAtStart(target, document.createElement('div'), 1000, onRelease)
    window.dispatchEvent(new Event('keydown'))
    release()
    vi.advanceTimersByTime(1001)
    expect(onRelease).toHaveBeenCalledTimes(1)
  })

  it('still scrolls once where ResizeObserver is missing', () => {
    vi.stubGlobal('ResizeObserver', undefined)
    const target = document.createElement('div')
    const spy = vi.fn()
    target.scrollIntoView = spy
    const release = holdAtStart(target, document.createElement('div'))
    expect(spy).toHaveBeenCalledTimes(1)
    release()
  })
})
