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
  return escapeControlRunes(path)
}

/**
 * Any upstream-derived text (a finding message quoting a property name) with
 * its control and format runes spelled as `\uXXXX`, like displayFieldPath.
 */
export function escapeControlRunes(text: string): string {
  let out = ''
  for (const ch of text) {
    out += isEscapedRune(ch) ? '\\u' + (ch.codePointAt(0) ?? 0).toString(16).padStart(4, '0') : ch
  }
  return out
}

/**
 * The string a span path names in a tool's input schema, or null when the
 * path is not an input-schema path, does not resolve, or resolves to something
 * other than a string. `path` is `input_schema:<RFC 6901 JSON pointer>`; the
 * output schema is not in the tool payload, so its fields cannot be shown.
 */
export function schemaFieldValue(inputSchema: unknown, path: string): string | null {
  const prefix = 'input_schema:'
  if (!path.startsWith(prefix)) return null
  const pointer = path.slice(prefix.length)
  if (pointer !== '' && !pointer.startsWith('/')) return null
  let node: unknown = inputSchema
  if (pointer !== '') {
    for (const raw of pointer.slice(1).split('/')) {
      const key = raw.replace(/~1/g, '/').replace(/~0/g, '~')
      if (Array.isArray(node)) {
        if (!/^(0|[1-9][0-9]*)$/.test(key)) return null
        node = node[Number(key)]
      } else if (node !== null && typeof node === 'object' && Object.prototype.hasOwnProperty.call(node, key)) {
        node = (node as Record<string, unknown>)[key]
      } else {
        return null
      }
    }
  }
  return typeof node === 'string' ? node : null
}

/**
 * A field path as a reader would say it: `input_schema:/properties/statusId/description`
 * becomes `inputSchema › properties › statusId › description`. Display only —
 * the exact path stays in the title and in the CLI.
 */
export function readableFieldPath(path: string): string {
  if (path === 'description') return 'description'
  const colon = path.indexOf(':')
  if (colon < 0) return path
  const root = path.slice(0, colon) === 'output_schema' ? 'outputSchema' : 'inputSchema'
  const parts = path
    .slice(colon + 1)
    .split('/')
    .filter((p) => p !== '')
    .map((p) => p.replace(/~1/g, '/').replace(/~0/g, '~'))
  return [root, ...parts].map(displayFieldPath).join(' › ')
}

/**
 * Route to one finding in the scan report: the report page, with the finding's
 * signals and its `server:tool` location so the report highlights exactly this
 * finding and not every tool that tripped the same rule.
 */
export function findingReportLink(
  jobId: string | null | undefined,
  finding: Pick<SecurityScanFinding, 'signals' | 'location'>,
): { path: string; query: Record<string, string | string[]> } | null {
  if (!jobId) return null
  const query: Record<string, string | string[]> = {}
  const signals = (finding.signals ?? []).filter((s) => typeof s === 'string' && s.trim() !== '')
  if (signals.length) query.signal = signals
  if (finding.location) query.location = finding.location
  return { path: `/security/scans/${encodeURIComponent(jobId)}`, query }
}
