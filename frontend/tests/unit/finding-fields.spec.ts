import { describe, it, expect } from 'vitest'
import { findingFields } from '@/utils/findingFields'

describe('findingFields (#2197)', () => {
  it('groups spans by path in first-seen order and skips spans without one', () => {
    expect(
      findingFields({
        spans: [
          { field: 'input_schema', path: 'input_schema:/properties/statusId/description', start: 9, end: 19, check_id: 'secret.embedded', tier: 'soft' },
          { field: 'description', path: 'description', start: 0, end: 4, check_id: 'tpa.x', tier: 'hard' },
          { field: 'input_schema', path: 'input_schema:/properties/statusId/description', start: 30, end: 34, check_id: 'padding.hidden', tier: 'soft' },
          { field: 'input_schema', start: 80, end: 90, check_id: 'old', tier: 'soft' },
        ],
      }),
    ).toEqual([
      { path: 'input_schema:/properties/statusId/description', checks: ['secret.embedded', 'padding.hidden'] },
      { path: 'description', checks: ['tpa.x'] },
    ])
  })

  it('is empty for a finding without spans', () => {
    expect(findingFields({})).toEqual([])
    expect(findingFields(null)).toEqual([])
  })
})

import { displayFieldPath } from '@/utils/findingFields'

describe('displayFieldPath (Sol r1 A4)', () => {
  it('spells control and format runes from upstream property names', () => {
    expect(displayFieldPath('input_schema:/properties/a\u001b[2Jb‮/description')).toBe(
      'input_schema:/properties/a\\u001b[2Jb\\u202e/description',
    )
    expect(displayFieldPath('description')).toBe('description')
  })
})
