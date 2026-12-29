// A line diff for the policy save dialog: what the operator is about to write,
// shown before anything is sent (Spec 149 FR-041). Longest common subsequence
// over lines; inputs too large for that show no line diff (the server's change
// list is still shown).

import { i18n } from '@/i18n'

export interface DiffLine { op: ' ' | '+' | '-'; text: string }

const MAX_CELLS = 4_000_000

export function lineDiff(before: string, after: string): DiffLine[] | null {
  const a = before === '' ? [] : before.split('\n')
  const b = after === '' ? [] : after.split('\n')
  const n = a.length
  const m = b.length
  if ((n + 1) * (m + 1) > MAX_CELLS) return null
  const width = m + 1
  const lcs = new Uint32Array((n + 1) * (m + 1))
  for (let i = n - 1; i >= 0; i--) {
    for (let j = m - 1; j >= 0; j--) {
      lcs[i * width + j] = a[i] === b[j] ? lcs[(i + 1) * width + j + 1] + 1 : Math.max(lcs[(i + 1) * width + j], lcs[i * width + j + 1])
    }
  }
  const out: DiffLine[] = []
  let i = 0
  let j = 0
  while (i < n && j < m) {
    if (a[i] === b[j]) { out.push({ op: ' ', text: a[i] }); i++; j++ }
    else if (lcs[(i + 1) * width + j] >= lcs[i * width + j + 1]) { out.push({ op: '-', text: a[i] }); i++ }
    else { out.push({ op: '+', text: b[j] }); j++ }
  }
  while (i < n) out.push({ op: '-', text: a[i++] })
  while (j < m) out.push({ op: '+', text: b[j++] })
  return out
}

/** Keeps `context` unchanged lines around each change; a run of more becomes one `…` line. */
export function withContext(lines: DiffLine[], context = 3): Array<DiffLine | { op: '…'; text: string }> {
  const keep = new Array(lines.length).fill(false)
  lines.forEach((l, i) => {
    if (l.op === ' ') return
    for (let k = Math.max(0, i - context); k <= Math.min(lines.length - 1, i + context); k++) keep[k] = true
  })
  const out: Array<DiffLine | { op: '…'; text: string }> = []
  let skipped = 0
  lines.forEach((l, i) => {
    if (keep[i]) {
      if (skipped) { out.push({ op: '…', text: i18n.global.t('policy.lineDiff.unchanged', { count: skipped }) }); skipped = 0 }
      out.push(l)
    } else skipped++
  })
  if (skipped) out.push({ op: '…', text: i18n.global.t('policy.lineDiff.unchanged', { count: skipped }) })
  return out
}

/** Stable JSON with sorted object keys, two-space indent: the text the line diff compares. */
export function stableJSON(value: unknown): string {
  const sort = (v: unknown): unknown => {
    if (Array.isArray(v)) return v.map(sort)
    if (v && typeof v === 'object') return Object.fromEntries(Object.keys(v as object).sort().map(k => [k, sort((v as Record<string, unknown>)[k])]))
    return v
  }
  return value === undefined ? '' : JSON.stringify(sort(value), null, 2)
}
