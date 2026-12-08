import { isEscapedRune } from '@/utils/spanSnippet'
import type { SecurityScanFinding } from '@/types/api'

/** One string of a tool a finding matched in, and the checks that matched there. */
export interface FindingField {
  /** `description`, or a schema field as `input_schema:/properties/x/description`. */
  path: string
  checks: string[]
}

/**
 * The fields a finding's spans point into, in first-seen order (#2197). It is
 * the same grouping the CLI prints as `Field:` lines
 * (cmd/mcpproxy/security_cmd.go findingFieldLines). A span without `path` was
 * recorded before #2197 and names no field.
 */
export function findingFields(finding: Pick<SecurityScanFinding, 'spans'> | null | undefined): FindingField[] {
  const byPath = new Map<string, FindingField>()
  for (const span of finding?.spans ?? []) {
    const path = typeof span?.path === 'string' ? span.path : ''
    if (!path) continue
    let field = byPath.get(path)
    if (!field) {
      field = { path, checks: [] }
      byPath.set(path, field)
    }
    if (span.check_id && !field.checks.includes(span.check_id)) field.checks.push(span.check_id)
  }
  return [...byPath.values()]
}

/**
 * A field path for display: control and format runes (bidi overrides,
 * zero-width characters) that an upstream property name may carry are spelled
 * as `\uXXXX`, so two different keys never render alike and none reorders the
 * text around it. The exact path is still what the code compares.
 */
export function displayFieldPath(path: string): string {
  let out = ''
  for (const ch of path) {
    out += isEscapedRune(ch) ? '\\u' + (ch.codePointAt(0) ?? 0).toString(16).padStart(4, '0') : ch
  }
  return out
}
