import { schemaFieldValue, readableFieldPath, findingReportLink } from '@/utils/findingFields'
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

describe('schemaFieldValue (#2197)', () => {
  const schema = {
    type: 'object',
    properties: {
      statusId: { type: 'string', description: 'Read status.key first.' },
      'a/b~c': { description: 'odd key' },
      tags: { items: { enum: ['x', 'y'] } },
    },
  }
  it('resolves an input-schema JSON pointer to its string', () => {
    expect(schemaFieldValue(schema, 'input_schema:/properties/statusId/description')).toBe('Read status.key first.')
    expect(schemaFieldValue(schema, 'input_schema:/properties/a~1b~0c/description')).toBe('odd key')
    expect(schemaFieldValue(schema, 'input_schema:/properties/tags/items/enum/1')).toBe('y')
  })
  it('returns null for anything it cannot show', () => {
    expect(schemaFieldValue(schema, 'output_schema:/description')).toBeNull()
    expect(schemaFieldValue(schema, 'input_schema:/properties/missing/description')).toBeNull()
    expect(schemaFieldValue(schema, 'input_schema:/properties/statusId')).toBeNull()
    expect(schemaFieldValue(schema, 'input_schema:/properties/tags/items/enum/01')).toBeNull()
    expect(schemaFieldValue(schema, 'input_schema:/properties/__proto__/x')).toBeNull()
    expect(schemaFieldValue(undefined, 'input_schema:/description')).toBeNull()
  })
})

describe('readableFieldPath (#2197)', () => {
  it('reads like the issue example', () => {
    expect(readableFieldPath('input_schema:/properties/statusId/description')).toBe('inputSchema › properties › statusId › description')
    expect(readableFieldPath('output_schema:/description')).toBe('outputSchema › description')
    expect(readableFieldPath('description')).toBe('description')
  })
  it('escapes control runes in each segment', () => {
    expect(readableFieldPath('input_schema:/properties/a\u202eb/description')).toBe('inputSchema › properties › a\\u202eb › description')
  })
})

describe('findingReportLink (#2197)', () => {
  it('points at the report with the finding signals and location', () => {
    expect(findingReportLink('job 1', { signals: ['secret.embedded'], location: 'srv:tool' })).toEqual({
      path: '/security/scans/job%201',
      query: { signal: ['secret.embedded'], location: 'srv:tool' },
    })
  })
  it('is null without a report', () => {
    expect(findingReportLink('', { signals: ['x'] })).toBeNull()
  })
})
