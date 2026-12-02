import { describe, it, expect } from 'vitest'
import { activityDurationMs, formatDuration, formatRunDuration } from '@/utils/activity'
import { compareActivityDuration } from '@/utils/activitySort'

// A dispatched call that took under a millisecond has no duration_ms (whole
// milliseconds, 0 is omitted) but a duration_us. It must read "<1ms", not look
// like a row that was never measured.
describe('sub-millisecond durations', () => {
  it('activityDurationMs keeps duration_ms and fills in sub-millisecond calls', () => {
    expect(activityDurationMs({ duration_us: 300 })).toBe(0.3)
    expect(activityDurationMs({ duration_us: 0 })).toBe(0)
    // Whole milliseconds win, so the Web UI says what the CLI and REST say.
    expect(activityDurationMs({ duration_ms: 4, duration_us: 4690 })).toBe(4)
    expect(activityDurationMs({ duration_ms: 7 })).toBe(7) // stored before duration_us
    expect(activityDurationMs({})).toBeUndefined() // never measured
  })

  it('formatDuration renders under a millisecond as <1ms', () => {
    expect(formatDuration(0)).toBe('<1ms')
    expect(formatDuration(0.3)).toBe('<1ms')
    expect(formatDuration(0.999)).toBe('<1ms')
    expect(formatDuration(1)).toBe('1ms')
    expect(formatDuration(4.2)).toBe('4ms')
    expect(formatDuration(1500)).toBe('1.50s')
  })

  it('a run of fast calls reads <1ms', () => {
    expect(formatRunDuration([{ duration_us: 200 }, { duration_us: 400 }])).toBe('<1ms')
    expect(formatRunDuration([{ duration_us: 200 }, { duration_ms: 9, duration_us: 9000 }])).toBe('<1ms–9ms')
  })

  it('sorts sub-millisecond rows below 1 ms and unmeasured rows last', () => {
    const rows = [
      { id: 'none' },
      { id: '5ms', duration_ms: 5, duration_us: 5000 },
      { id: 'fast', duration_us: 300 },
      { id: 'old1ms', duration_ms: 1 },
      { id: 'none2' },
    ]
    const asc = [...rows].sort((a, b) => compareActivityDuration(a, b, 'asc')).map(r => r.id)
    expect(asc).toEqual(['fast', 'old1ms', '5ms', 'none', 'none2'])
    const desc = [...rows].sort((a, b) => compareActivityDuration(a, b, 'desc')).map(r => r.id)
    expect(desc).toEqual(['5ms', 'old1ms', 'fast', 'none', 'none2'])
  })
})
