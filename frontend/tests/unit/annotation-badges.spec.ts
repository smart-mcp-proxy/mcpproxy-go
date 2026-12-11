import { describe, it, expect } from 'vitest'
import { mount } from '@vue/test-utils'
import AnnotationBadges from '@/components/AnnotationBadges.vue'

// Issue #2231: destructiveHint is meaningful only when readOnlyHint is false
// (MCP schema), so a read-only tool must not wear a Destructive risk badge,
// whatever its (default-true) destructiveHint says.
describe('AnnotationBadges destructive badge', () => {
  const cases: Array<[string, Record<string, boolean>, boolean]> = [
    ['readOnly=true destructive=true', { readOnlyHint: true, destructiveHint: true }, false],
    ['readOnly=true destructive=false', { readOnlyHint: true, destructiveHint: false }, false],
    ['readOnly=false destructive=true', { readOnlyHint: false, destructiveHint: true }, true],
    ['readOnly unset destructive=true', { destructiveHint: true }, true],
  ]
  for (const [name, annotations, wantDestructive] of cases) {
    it(name, () => {
      const w = mount(AnnotationBadges, { props: { annotations } })
      expect(w.text().includes('Destructive')).toBe(wantDestructive)
    })
  }
})
