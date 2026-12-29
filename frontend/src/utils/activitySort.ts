import { i18n } from '@/i18n'
import { activityDurationMs, type ActivityDurationFields } from './activity'

// The Activity sort keys, in both directions (Spec 134 FR-046). The table has
// always sorted by these five; the calls view no longer shows two of them as
// columns, so the control lists them all.
export type ActivitySortColumn = 'timestamp' | 'type' | 'server_name' | 'status' | 'duration_ms'
export type ActivitySortDirection = 'asc' | 'desc'

/**
 * Orders two rows by how long they ran. A sub-millisecond call sorts below
 * 1 ms; a row that was never measured sorts last in either direction.
 */
export const compareActivityDuration = (
  a: ActivityDurationFields,
  b: ActivityDurationFields,
  dir: ActivitySortDirection,
): number => {
  const am = activityDurationMs(a)
  const bm = activityDurationMs(b)
  if (am === undefined || bm === undefined) {
    if (am === bm) return 0
    return am === undefined ? 1 : -1
  }
  return dir === 'asc' ? am - bm : bm - am
}

export const ACTIVITY_SORT_OPTIONS: ReadonlyArray<{ value: string; label: string }> = [
  { value: 'timestamp:desc', get label() { return i18n.global.t('misc.activitySort.timeNewest') } },
  { value: 'timestamp:asc', get label() { return i18n.global.t('misc.activitySort.timeOldest') } },
  { value: 'type:asc', get label() { return i18n.global.t('misc.activitySort.typeAsc') } },
  { value: 'type:desc', get label() { return i18n.global.t('misc.activitySort.typeDesc') } },
  { value: 'server_name:asc', get label() { return i18n.global.t('misc.activitySort.serverAsc') } },
  { value: 'server_name:desc', get label() { return i18n.global.t('misc.activitySort.serverDesc') } },
  { value: 'status:asc', get label() { return i18n.global.t('misc.activitySort.statusAsc') } },
  { value: 'status:desc', get label() { return i18n.global.t('misc.activitySort.statusDesc') } },
  { value: 'duration_ms:desc', get label() { return i18n.global.t('misc.activitySort.durationLongest') } },
  { value: 'duration_ms:asc', get label() { return i18n.global.t('misc.activitySort.durationShortest') } },
]
