// Spec 149 FR-040 / FR-042: the rule form's model, and the mapping between a
// policy rule and that form. The form is lossless for what it shows; a rule
// it cannot show exactly is read-only and is written back byte for byte. An
// unchanged rule is also written back as it was loaded, so a save never
// rewrites a rule the operator did not touch.

import type { PolicyDocument, PolicyIssue, PolicyMatcher, PolicyProfile, PolicyRule, PolicyScalar } from '@/types/policy'
import { i18n } from '@/i18n'

export const RULE_EFFECTS = ['allow', 'deny', 'require', 'ask', 'limit'] as const
export type RuleEffect = (typeof RULE_EFFECTS)[number]

export const EFFECT_LABELS: Record<RuleEffect, string> = {
  allow: 'Allow',
  deny: 'Deny',
  require: 'Require',
  ask: 'Ask a person',
  limit: 'Limit',
}

export const TIERS = ['read', 'write', 'destructive'] as const

// Every v1 matcher kind, grouped by the shape of its operand.
export const SCALAR_KINDS = ['equals', 'not_equals'] as const
export const SCALAR_LIST_KINDS = ['one_of', 'not_one_of', 'subset_of'] as const
export const STRING_KINDS = ['prefix', 'suffix', 'glob', 'matches', 'not_matches'] as const
export const STRING_LIST_KINDS = ['path_prefix'] as const
export const NUMBER_KINDS = ['min', 'max'] as const
export const INTEGER_KINDS = ['max_length', 'min_length'] as const
export const BOOLEAN_KINDS = ['present', 'forbid'] as const
export const MATCHER_KINDS = [
  ...SCALAR_KINDS, ...SCALAR_LIST_KINDS, ...STRING_KINDS, ...STRING_LIST_KINDS,
  ...NUMBER_KINDS, ...INTEGER_KINDS, ...BOOLEAN_KINDS,
] as const
export type MatcherKind = (typeof MATCHER_KINDS)[number]

export const MATCHER_KIND_LABELS: Record<MatcherKind, string> = {
  equals: 'equals',
  not_equals: 'does not equal',
  one_of: 'is one of',
  not_one_of: 'is not one of',
  subset_of: 'is a subset of',
  prefix: 'starts with',
  suffix: 'ends with',
  glob: 'matches glob',
  matches: 'matches regex',
  not_matches: 'does not match regex',
  path_prefix: 'path is under',
  min: 'at least',
  max: 'at most',
  max_length: 'length at most',
  min_length: 'length at least',
  present: 'is present',
  forbid: 'is forbidden',
}

export type ScalarType = 'string' | 'number' | 'boolean' | 'null'

export type MatcherShape = 'scalar' | 'scalar_list' | 'string' | 'string_list' | 'number' | 'integer' | 'boolean'

export function matcherShape(kind: MatcherKind): MatcherShape {
  if ((SCALAR_KINDS as readonly string[]).includes(kind)) return 'scalar'
  if ((SCALAR_LIST_KINDS as readonly string[]).includes(kind)) return 'scalar_list'
  if ((STRING_KINDS as readonly string[]).includes(kind)) return 'string'
  if ((STRING_LIST_KINDS as readonly string[]).includes(kind)) return 'string_list'
  if ((NUMBER_KINDS as readonly string[]).includes(kind)) return 'number'
  if ((INTEGER_KINDS as readonly string[]).includes(kind)) return 'integer'
  return 'boolean'
}

/** One argument matcher row: `args.<path>: {<kind>: <value>, optional}`. */
export interface MatcherRow {
  key: string
  path: string
  kind: MatcherKind
  optional: boolean
  /** Operand text: a scalar, a number, or one list value per line. */
  value: string
  /** The operand's type for the scalar kinds (all values of a list share it). */
  valueType: ScalarType
  /**
   * The row as loaded and the matcher it came from. A row left as loaded is
   * written back as that matcher, byte for byte: the text fields trim and
   * split list values, which must never rewrite an operand nobody touched.
   */
  source?: { path: string; kind: MatcherKind; optional: boolean; value: string; valueType: ScalarType; matcher: PolicyMatcher }
}

export interface RuleForm {
  id: string
  effect: RuleEffect
  description: string
  selector: 'tools' | 'match'
  /** One tool glob per line. */
  tools: string
  tier: string
  args: MatcherRow[]
  when: string
  limitWindow: 'per_minute' | 'per_hour'
  limitValue: string
}

/** A rule in the editor's draft. */
export interface RuleDraft {
  key: string
  /** The rule as loaded; absent for a rule added in this editor. */
  original?: PolicyRule
  /** Set when the form cannot show the rule exactly: it is kept unchanged. */
  readOnly?: string
  form: RuleForm
}

let keySeq = 0
export function nextKey(prefix = 'r'): string {
  keySeq += 1
  return `${prefix}${keySeq}`
}

function emptyForm(): RuleForm {
  return { id: '', effect: 'deny', description: '', selector: 'tools', tools: '', tier: 'write', args: [], when: '', limitWindow: 'per_minute', limitValue: '' }
}

const RULE_KEYS = new Set(['id', 'effect', 'description', 'tools', 'match', 'args', 'when', 'limit'])
const MATCHER_KEY_SET = new Set<string>(['optional', ...MATCHER_KINDS])

function scalarType(v: unknown): ScalarType | null {
  if (v === null) return 'null'
  if (typeof v === 'string') return 'string'
  if (typeof v === 'number' && Number.isFinite(v)) return 'number'
  if (typeof v === 'boolean') return 'boolean'
  return null
}

function scalarText(v: PolicyScalar): string {
  return v === null ? '' : String(v)
}

/** matcherToRow maps one matcher, or explains why the form cannot show it. */
export function matcherToRow(path: string, m: PolicyMatcher): MatcherRow | string {
  const row = matcherToRowOf(path, m)
  if (typeof row === 'string') return row
  row.source = { path: row.path, kind: row.kind, optional: row.optional, value: row.value, valueType: row.valueType, matcher: m }
  return row
}

function clone<T>(v: T): T {
  return JSON.parse(JSON.stringify(v)) as T
}

function rowUnchanged(row: MatcherRow): boolean {
  const src = row.source
  return Boolean(src && src.path === row.path && src.kind === row.kind && src.optional === row.optional && src.value === row.value && src.valueType === row.valueType)
}

function matcherToRowOf(path: string, m: PolicyMatcher): MatcherRow | string {
  if (!m || typeof m !== 'object' || Array.isArray(m)) return `argument ${path}: not a matcher object`
  const unknown = Object.keys(m).filter(k => !MATCHER_KEY_SET.has(k))
  if (unknown.length) return `argument ${path}: unknown matcher kind ${unknown.join(', ')}`
  const kinds = MATCHER_KINDS.filter(k => k in m)
  if (kinds.length !== 1) return `argument ${path}: ${kinds.length ? 'several matcher kinds' : 'no matcher kind'}`
  if ('optional' in m && typeof m.optional !== 'boolean') return `argument ${path}: optional is not a boolean`
  const kind = kinds[0]
  const raw = m[kind]
  const row: MatcherRow = { key: nextKey('m'), path, kind, optional: m.optional === true, value: '', valueType: 'string' }
  switch (matcherShape(kind)) {
    case 'scalar': {
      const t = scalarType(raw)
      if (!t) return `argument ${path}: ${kind} is not a scalar`
      row.valueType = t
      row.value = scalarText(raw as PolicyScalar)
      return row
    }
    case 'scalar_list': {
      if (!Array.isArray(raw)) return `argument ${path}: ${kind} is not a list`
      const types = new Set(raw.map(scalarType))
      if (types.has(null) || types.has('null') || types.size > 1) return `argument ${path}: ${kind} mixes value types`
      // A value with a line break cannot be one line of the list.
      if (raw.some(v => typeof v === 'string' && (v.includes('\n') || v.includes('\r') || v === ''))) return `argument ${path}: ${kind} has a value the one-per-line list cannot hold`
      row.valueType = (types.values().next().value as ScalarType | undefined) ?? 'string'
      row.value = raw.map(v => String(v)).join('\n')
      return row
    }
    case 'string':
      if (typeof raw !== 'string') return `argument ${path}: ${kind} is not a string`
      row.value = raw
      return row
    case 'string_list':
      if (!Array.isArray(raw) || raw.some(v => typeof v !== 'string' || v.includes('\n') || v === '')) return `argument ${path}: ${kind} is not a list of strings`
      row.value = raw.join('\n')
      return row
    case 'number':
    case 'integer':
      if (typeof raw !== 'number' || !Number.isFinite(raw)) return `argument ${path}: ${kind} is not a number`
      row.value = String(raw)
      return row
    case 'boolean':
      if (typeof raw !== 'boolean') return `argument ${path}: ${kind} is not a boolean`
      row.value = String(raw)
      return row
  }
}

/** ruleToDraft maps a loaded rule to the editor; unknown constructs make it read-only. */
export function ruleToDraft(rule: PolicyRule): RuleDraft {
  const draft: RuleDraft = { key: nextKey(), original: rule, form: emptyForm() }
  const reason = formFromRule(rule, draft.form)
  if (reason) draft.readOnly = reason
  return draft
}

function formFromRule(rule: PolicyRule, form: RuleForm): string {
  if (!rule || typeof rule !== 'object') return 'not a rule object'
  const unknown = Object.keys(rule).filter(k => !RULE_KEYS.has(k))
  if (unknown.length) return `unknown field ${unknown.join(', ')}`
  if (typeof rule.id !== 'string') return 'the id is not text'
  form.id = rule.id
  if (!(RULE_EFFECTS as readonly string[]).includes(rule.effect)) return `effect ${String(rule.effect)} is not known to this editor`
  form.effect = rule.effect as RuleEffect
  if (rule.description !== undefined && typeof rule.description !== 'string') return 'the description is not text'
  form.description = rule.description ?? ''
  if (rule.tools !== undefined && rule.match !== undefined) return 'both tools and match are set'
  if (rule.match !== undefined) {
    const keys = Object.keys(rule.match ?? {})
    if (!rule.match || keys.length !== 1 || keys[0] !== 'tier' || typeof rule.match.tier !== 'string') return 'match is not {tier}'
    form.selector = 'match'
    form.tier = rule.match.tier
  } else if (rule.tools !== undefined) {
    if (!Array.isArray(rule.tools) || rule.tools.some(t => typeof t !== 'string' || t === '' || t.includes('\n'))) return 'tools is not a list of globs'
    form.selector = 'tools'
    form.tools = rule.tools.join('\n')
  }
  if (rule.args !== undefined) {
    if (!rule.args || typeof rule.args !== 'object' || Array.isArray(rule.args)) return 'args is not a map'
    for (const [path, matcher] of Object.entries(rule.args)) {
      const row = matcherToRow(path, matcher)
      if (typeof row === 'string') return row
      form.args.push(row)
    }
  }
  if (rule.when !== undefined) {
    if (typeof rule.when !== 'string') return 'when is not text'
    form.when = rule.when
  }
  if (rule.limit !== undefined) {
    const l = rule.limit
    const keys = l && typeof l === 'object' ? Object.keys(l) : []
    if (rule.effect !== 'limit') return 'a limit block on a rule that is not a limit rule'
    if (keys.length !== 1 || !['per_minute', 'per_hour'].includes(keys[0])) return 'limit sets no window, several windows or an unknown field'
    const value = (l as Record<string, unknown>)[keys[0]]
    if (typeof value !== 'number' || !Number.isFinite(value)) return 'the limit is not a number'
    form.limitWindow = keys[0] as RuleForm['limitWindow']
    form.limitValue = String(value)
  }
  return ''
}

export function newRuleDraft(form: Partial<RuleForm>): RuleDraft {
  return { key: nextKey(), form: { ...emptyForm(), ...form } }
}

/** Splits a one-per-line field, trimming and dropping blank lines. */
export function lines(text: string): string[] {
  return text.split(/\r?\n/).map(s => s.trim()).filter(Boolean)
}

/** A problem the form catches before anything is sent (not a validation rule). */
export interface FormProblem { field: string; message: string }

function parseScalar(text: string, type: ScalarType, label: string, problems: FormProblem[], field: string): PolicyScalar {
  switch (type) {
    case 'null': return null
    case 'boolean':
      if (text !== 'true' && text !== 'false') problems.push({ field, message: i18n.global.t('policy.validation.chooseTrueFalse', { label }) })
      return text === 'true'
    case 'number': {
      const n = Number(text)
      if (text.trim() === '' || !Number.isFinite(n)) problems.push({ field, message: i18n.global.t('policy.validation.enterNumber', { label }) })
      return n
    }
    default: return text
  }
}

export function rowToMatcher(row: MatcherRow, problems: FormProblem[] = [], field = ''): PolicyMatcher {
  if (rowUnchanged(row)) return clone(row.source!.matcher)
  const m: Record<string, unknown> = {}
  const src = row.source
  if (src && src.kind === row.kind && src.value === row.value && src.valueType === row.valueType) {
    // Only the path or `optional` changed: the operand stays as loaded.
    if (row.optional) m.optional = true
    m[row.kind] = clone((src.matcher as Record<string, unknown>)[row.kind])
    return m as PolicyMatcher
  }
  if (row.optional) m.optional = true
  const label = row.path || 'argument'
  switch (matcherShape(row.kind)) {
    case 'scalar':
      m[row.kind] = parseScalar(row.value, row.valueType, label, problems, field)
      break
    case 'scalar_list':
      m[row.kind] = lines(row.value).map(v => parseScalar(v, row.valueType === 'null' ? 'string' : row.valueType, label, problems, field))
      break
    case 'string':
      m[row.kind] = row.value
      break
    case 'string_list':
      m[row.kind] = lines(row.value)
      break
    case 'number':
    case 'integer': {
      const n = Number(row.value)
      if (row.value.trim() === '' || !Number.isFinite(n) || (matcherShape(row.kind) === 'integer' && !Number.isInteger(n))) {
        const noun = matcherShape(row.kind) === 'integer' ? i18n.global.t('policy.validation.wholeNumber') : i18n.global.t('policy.validation.number')
        problems.push({ field, message: i18n.global.t('policy.validation.enterValue', { label, noun }) })
      }
      m[row.kind] = n
      break
    }
    case 'boolean':
      m[row.kind] = row.value !== 'false'
      break
  }
  return m as PolicyMatcher
}

/** formToRule builds the rule a form describes, in the document's key order. */
export function formToRule(form: RuleForm, problems: FormProblem[] = []): PolicyRule {
  const rule: PolicyRule = { id: form.id.trim(), effect: form.effect }
  if (form.description.trim()) rule.description = form.description
  if (form.selector === 'match') rule.match = { tier: form.tier }
  else {
    const tools = lines(form.tools)
    if (tools.length) rule.tools = tools
  }
  if (form.args.length) {
    const args: Record<string, PolicyMatcher> = {}
    form.args.forEach((row, i) => {
      const path = row.path.trim()
      const field = `args.${i}`
      if (!path) problems.push({ field, message: i18n.global.t('policy.validation.enterArgumentPath') })
      else if (path in args) problems.push({ field, message: i18n.global.t('policy.validation.twoMatchers', { path }) })
      args[path] = rowToMatcher(row, problems, field)
    })
    rule.args = args
  }
  if (form.when.trim()) rule.when = form.when
  if (form.effect === 'limit') {
    const n = Number(form.limitValue)
    if (form.limitValue.trim() === '' || !Number.isInteger(n)) problems.push({ field: 'limit', message: i18n.global.t('policy.validation.enterWholeNumberCalls') })
    rule.limit = { [form.limitWindow]: n }
  }
  return rule
}

function same(a: unknown, b: unknown): boolean {
  return JSON.stringify(a) === JSON.stringify(b)
}

/** draftToRule is the rule a draft writes: the loaded rule itself when unchanged or read-only. */
export function draftToRule(d: RuleDraft, problems: FormProblem[] = []): PolicyRule {
  if (d.readOnly && d.original) return d.original
  if (d.original) {
    const pristine = ruleToDraft(d.original)
    if (!pristine.readOnly && same(formToRule(pristine.form), formToRule(d.form))) return d.original
  }
  return formToRule(d.form, problems)
}

/** A rule the tool table's Allow and Deny toggles own: one effect, tool globs, no condition. */
export function isSimpleRule(d: RuleDraft, effect?: 'allow' | 'deny'): boolean {
  if (d.readOnly) return false
  const f = d.form
  if (f.effect !== 'allow' && f.effect !== 'deny') return false
  if (effect && f.effect !== effect) return false
  return f.selector === 'tools' && f.args.length === 0 && !f.when.trim()
}

/** The tool globs the simple allow or deny rules name, in order, without repeats. */
export function simpleList(drafts: RuleDraft[], effect: 'allow' | 'deny'): string[] {
  const out: string[] = []
  for (const d of drafts) if (isSimpleRule(d, effect)) for (const t of lines(d.form.tools)) if (!out.includes(t)) out.push(t)
  return out
}

export function usedRuleIds(drafts: RuleDraft[]): Set<string> {
  return new Set(drafts.map(d => (d.readOnly && d.original ? d.original.id : d.form.id.trim())).filter(Boolean))
}

/** nextRuleId is `<effect>-<n>`, the converter's own pattern, with the first free n. */
export function nextRuleId(drafts: RuleDraft[], effect: string): string {
  const used = usedRuleIds(drafts)
  for (let n = 1; ; n++) if (!used.has(`${effect}-${n}`)) return `${effect}-${n}`
}

/**
 * toggleTool is the tool table's Allow / Deny toggle on the rule list: a key a
 * simple rule names is taken out of every simple rule of that effect (a rule
 * left with no tool is removed); otherwise a new one-tool rule is added.
 */
export function toggleTool(drafts: RuleDraft[], effect: 'allow' | 'deny', key: string, loaded: RuleDraft[] = []): RuleDraft[] {
  if (simpleList(drafts, effect).includes(key)) {
    const out: RuleDraft[] = []
    for (const d of drafts) {
      if (!isSimpleRule(d, effect) || !lines(d.form.tools).includes(key)) { out.push(d); continue }
      const rest = lines(d.form.tools).filter(t => t !== key)
      if (rest.length) out.push({ ...d, form: { ...d.form, tools: rest.join('\n') } })
    }
    return out
  }
  // Switched off and on again: every loaded rule that listed this tool gets it
  // back in its own place (id, description, position kept), not a new
  // generated rule. A rule edited since keeps its edits.
  const used = usedRuleIds(drafts)
  const out = [...drafts]
  loaded.forEach((l, at) => {
    if (!isSimpleRule(l, effect)) return
    const ltools = lines(l.form.tools)
    if (!ltools.includes(key)) return
    const id = l.form.id.trim()
    const i = out.findIndex(d => !d.readOnly && d.form.id.trim() === id)
    if (i >= 0) {
      if (!isSimpleRule(out[i], effect)) return
      const cur = lines(out[i].form.tools)
      if (cur.includes(key)) return
      const merged = [...ltools.filter(t => t === key || cur.includes(t)), ...cur.filter(t => !ltools.includes(t))]
      const form = { ...out[i].form, tools: merged.join('\n') }
      out[i] = JSON.stringify(form) === JSON.stringify(l.form) ? l : { ...out[i], form }
    } else if (!used.has(id)) {
      const restored = ltools.length === 1 ? l : { ...l, form: { ...l.form, tools: key } }
      out.splice(Math.min(at, out.length), 0, restored)
    }
  })
  if (simpleList(out, effect).includes(key)) return out
  return [...drafts, newRuleDraft({ id: nextRuleId(drafts, effect), effect, selector: 'tools', tools: key })]
}

/** The features a rule uses that the document must list in `requires` (data-model §1). */
export function ruleFeatures(rule: PolicyRule): string[] {
  const out: string[] = []
  if (rule.args && Object.keys(rule.args).length) out.push('args')
  if (rule.when) out.push('cel')
  if (rule.effect === 'ask') out.push('ask')
  if (rule.effect === 'limit') out.push('limit')
  return out
}

/** The one `servers` entry meaning every server, present and future (issue #2315). */
export const ALL_SERVERS = '*'
/** The feature a profile on the all-servers scope needs in `requires`. */
export const FEATURE_ALL_SERVERS = 'all_servers'

/** Whether a servers list is the all-servers scope: exactly ["*"]. */
export function isAllServers(servers: readonly string[] | null | undefined): boolean {
  return Array.isArray(servers) && servers.length === 1 && servers[0] === ALL_SERVERS
}

/** withRequires lists every feature the document uses; it never removes an entry. */
export function withRequires(doc: PolicyDocument): PolicyDocument {
  const needed = new Set<string>()
  for (const p of Object.values(doc.profiles ?? {})) {
    for (const r of p.rules ?? []) ruleFeatures(r).forEach(f => needed.add(f))
    if ((p.servers ?? []).includes(ALL_SERVERS)) needed.add(FEATURE_ALL_SERVERS)
  }
  const have = doc.requires ?? []
  const missing = [...needed].filter(f => !have.includes(f)).sort()
  if (!missing.length) return doc
  return { ...doc, requires: [...have, ...missing] }
}

// --- issues -> fields ----------------------------------------------------------

function unescapePointer(seg: string): string {
  return seg.replace(/~1/g, '/').replace(/~0/g, '~')
}

/**
 * unsafeIntegerPaths lists the JSON pointers of integers the browser cannot
 * hold exactly (outside ±(2^53 − 1)). JSON.parse has already rounded them, so
 * a whole-document write from here would change them: the editor refuses it.
 */
export function unsafeIntegerPaths(value: unknown, path = ''): string[] {
  // 1e309 parses to Infinity and is sent as null: as wrong as a rounded integer.
  if (typeof value === 'number') return !Number.isFinite(value) || (Number.isInteger(value) && !Number.isSafeInteger(value)) ? [path || '/'] : []
  if (Array.isArray(value)) return value.flatMap((v, i) => unsafeIntegerPaths(v, `${path}/${i}`))
  if (value && typeof value === 'object') {
    return Object.entries(value as Record<string, unknown>).flatMap(([k, v]) => unsafeIntegerPaths(v, `${path}/${k.replace(/~/g, '~0').replace(/\//g, '~1')}`))
  }
  return []
}

export function pointerSegments(path: string): string[] {
  return path.split('/').slice(1).map(unescapePointer)
}

/**
 * issuesForProfile sorts validation issues of one profile by where the form
 * shows them: `rules.<index>` (and `rules.<index>.<field>`), a profile field
 * name, or `''` for the rest. A `/requires/<n>` issue about a feature goes to
 * every rule that uses the feature, since the form writes `requires` itself.
 */
export function issuesByField(issues: PolicyIssue[], profile: string, doc: PolicyDocument | null): Map<string, PolicyIssue[]> {
  const out = new Map<string, PolicyIssue[]>()
  const add = (k: string, i: PolicyIssue) => { const list = out.get(k) ?? []; list.push(i); out.set(k, list) }
  for (const issue of issues) {
    const seg = pointerSegments(issue.path)
    if (seg[0] === 'profiles' && seg[1] === profile) {
      if (seg[2] === 'rules' && seg[3] !== undefined) {
        add(`rules.${seg[3]}`, issue)
        if (seg[4]) add(`rules.${seg[3]}.${seg[4]}`, issue)
      } else if (seg[2]) add(seg[2], issue)
      else add('', issue)
    } else if (seg[0] === 'requires' && seg[1] !== undefined && doc) {
      const feature = doc.requires?.[Number(seg[1])]
      const rules = doc.profiles?.[profile]?.rules ?? []
      let placed = false
      rules.forEach((r, i) => {
        if (feature && ruleFeatures(r).includes(feature)) {
          placed = true
          const field = feature === 'args' ? 'args' : feature === 'cel' ? 'when' : feature === 'limit' ? 'limit' : 'effect'
          // Shown on the rule field that needs the feature; the message is the server's.
          const placedIssue = { ...issue, path: `/profiles/${profile.replace(/~/g, '~0').replace(/\//g, '~1')}/rules/${i}/${field}` }
          add(`rules.${i}`, placedIssue)
          add(`rules.${i}.${field}`, placedIssue)
        }
      })
      if (!placed) add('', issue)
    } else add('', issue)
  }
  return out
}

// --- the profile ----------------------------------------------------------------

/** The editor's draft of a profile's fields (the Spec 108 form, unchanged). */
export interface ProfileFields {
  title: string
  description: string
  servers: string[]
  max_tier: string
  unannotated: string
  classify: Record<string, string>
  code_execution: 'inherit' | 'on' | 'off'
  management_tools: 'inherit' | 'on' | 'off'
  switch_mode: 'unset' | 'none' | 'list'
  switchable_to: string[]
  response_limit_mode: 'inherit' | 'none' | 'custom'
  response_limit: number
  allow_remote: boolean
}

function tri(v: boolean | undefined): 'inherit' | 'on' | 'off' {
  return v === undefined ? 'inherit' : v ? 'on' : 'off'
}

export function fieldsFromProfile(p: PolicyProfile, defaultResponseLimit = 20000): ProfileFields {
  return {
    title: p.title ?? '',
    description: p.description ?? '',
    servers: [...(p.servers ?? [])],
    max_tier: p.max_tier ?? '',
    unannotated: p.unannotated ?? '',
    classify: { ...(p.classify ?? {}) },
    code_execution: tri(p.capabilities?.code_execution),
    management_tools: tri(p.capabilities?.management_tools),
    switch_mode: p.switchable_to === undefined ? 'unset' : p.switchable_to.length === 0 ? 'none' : 'list',
    switchable_to: [...(p.switchable_to ?? [])],
    response_limit_mode: p.tool_response_limit === undefined ? 'inherit' : p.tool_response_limit === 0 ? 'none' : 'custom',
    response_limit: p.tool_response_limit || defaultResponseLimit,
    allow_remote: p.allow_remote === true,
  }
}

function setOrDelete(target: Record<string, unknown>, key: string, value: unknown) {
  if (value === undefined) delete target[key]
  else target[key] = value
}

/**
 * profileFromDraft writes the draft onto a copy of the loaded profile. A field
 * the operator did not change keeps its loaded value exactly (including keys
 * this build does not know); the rules list keeps every unchanged rule as it
 * was loaded and keeps an absent `rules` absent while nothing changed.
 */
export function profileFromDraft(base: PolicyProfile, baseFields: ProfileFields, fields: ProfileFields, rules: RuleDraft[], problems: FormProblem[] = []): PolicyProfile {
  const out: PolicyProfile = JSON.parse(JSON.stringify(base))
  const o = out as Record<string, unknown>
  const changed = (k: keyof ProfileFields) => !same(baseFields[k], fields[k])
  if (changed('title')) setOrDelete(o, 'title', fields.title.trim() || undefined)
  if (changed('description')) setOrDelete(o, 'description', fields.description.trim() || undefined)
  if (changed('servers')) out.servers = [...fields.servers]
  if (changed('max_tier')) setOrDelete(o, 'max_tier', fields.max_tier || undefined)
  if (changed('unannotated')) setOrDelete(o, 'unannotated', fields.unannotated || undefined)
  if (changed('classify')) setOrDelete(o, 'classify', Object.keys(fields.classify).length ? { ...fields.classify } : undefined)
  if (changed('code_execution') || changed('management_tools')) {
    const caps: Record<string, unknown> = { ...(base.capabilities ?? {}) }
    if (changed('code_execution')) setOrDelete(caps, 'code_execution', fields.code_execution === 'inherit' ? undefined : fields.code_execution === 'on')
    if (changed('management_tools')) setOrDelete(caps, 'management_tools', fields.management_tools === 'inherit' ? undefined : fields.management_tools === 'on')
    setOrDelete(o, 'capabilities', Object.keys(caps).length ? caps : undefined)
  }
  if (changed('switch_mode') || changed('switchable_to')) {
    setOrDelete(o, 'switchable_to', fields.switch_mode === 'unset' ? undefined : fields.switch_mode === 'none' ? [] : [...fields.switchable_to])
  }
  if (changed('response_limit_mode') || (fields.response_limit_mode === 'custom' && changed('response_limit'))) {
    let v: number | undefined
    if (fields.response_limit_mode === 'none') v = 0
    else if (fields.response_limit_mode === 'custom') {
      const n = Number(fields.response_limit)
      v = Number.isInteger(n) && n >= 1 ? n : -1
      if (v === -1) problems.push({ field: 'tool_response_limit', message: i18n.global.t('policy.validation.enterWholeNumberChars') })
    }
    setOrDelete(o, 'tool_response_limit', v)
  }
  if (changed('allow_remote')) setOrDelete(o, 'allow_remote', fields.allow_remote ? true : (base.allow_remote === undefined ? undefined : false))
  const ruleList = rules.map((d, i) => draftToRuleAt(d, i, problems))
  const baseRules = base.rules
  if (baseRules === undefined && ruleList.length === 0) delete o.rules
  else if (baseRules && ruleList.length === baseRules.length && ruleList.every((r, i) => same(r, baseRules[i]))) out.rules = baseRules
  // No rules left: the key goes, as a profile that never had rules (a
  // servers-only profile stays servers-only).
  else if (ruleList.length === 0) delete o.rules
  else out.rules = ruleList
  return out
}

function draftToRuleAt(d: RuleDraft, i: number, problems: FormProblem[]): PolicyRule {
  const local: FormProblem[] = []
  const rule = draftToRule(d, local)
  for (const p of local) problems.push({ field: `rules.${i}.${p.field}`, message: p.message })
  return rule
}

/** documentWith replaces one profile in a copy of the document and lists the features it now uses. */
export function documentWith(doc: PolicyDocument, name: string, profile: PolicyProfile): PolicyDocument {
  const out: PolicyDocument = JSON.parse(JSON.stringify(doc))
  out.profiles = { ...out.profiles, [name]: profile }
  return withRequires(out)
}

/** A one-line summary of what a rule selects and when, for the list. */
export function ruleSummary(rule: PolicyRule): string {
  const parts: string[] = []
  if (rule.match?.tier) parts.push(`${rule.match.tier}-tier tools`)
  else if (rule.tools?.length) parts.push(rule.tools.join(', '))
  else parts.push('no tools')
  const args = Object.keys(rule.args ?? {})
  if (args.length) parts.push(`when ${args.join(', ')} match`)
  if (rule.when) parts.push('if condition holds')
  if (rule.limit) {
    const l = rule.limit
    if (l.per_minute) parts.push(`${l.per_minute} per minute`)
    if (l.per_hour) parts.push(`${l.per_hour} per hour`)
  }
  return parts.join(' · ')
}
