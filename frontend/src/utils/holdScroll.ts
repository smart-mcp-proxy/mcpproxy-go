// Keep an element at the top of its scroll container while content around it settles.
//
// A jump to an element (a scan-report link to a tool card, issue #2196) runs as soon as
// the element exists, but panels above it may still be loading. Each one that mounts
// pushes the element down, so a single scroll left it at the bottom edge of the
// viewport. While the hold lasts, every size change of `observed` scrolls `el` back
// to the top. The hold ends the moment the person takes over (wheel, touch, pointer,
// key), on release, and by itself after `ms`; `onRelease` then runs once, so a caller can
// drop its reference to the returned function (and through it to `el`).
const TAKEOVER_EVENTS = ['wheel', 'touchstart', 'pointerdown', 'keydown'] as const

export function holdAtStart(
  el: HTMLElement,
  observed: Element | null | undefined,
  ms = 10_000,
  onRelease?: () => void,
): () => void {
  const scroll = () => el.scrollIntoView?.({ block: 'start' })
  scroll()
  if (typeof ResizeObserver === 'undefined' || !observed) return () => {}
  const observer = new ResizeObserver(scroll)
  observer.observe(observed)
  let released = false
  const release = () => {
    if (released) return
    released = true
    observer.disconnect()
    clearTimeout(timer)
    for (const type of TAKEOVER_EVENTS) window.removeEventListener(type, release, true)
    onRelease?.()
  }
  const timer = setTimeout(release, ms)
  for (const type of TAKEOVER_EVENTS) window.addEventListener(type, release, { capture: true, passive: true })
  return release
}
