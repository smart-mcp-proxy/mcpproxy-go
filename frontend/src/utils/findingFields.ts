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
