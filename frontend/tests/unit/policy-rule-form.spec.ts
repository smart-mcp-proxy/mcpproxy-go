import { describe, expect, it } from 'vitest'
import {
  MATCHER_KINDS, RULE_EFFECTS, documentWith, draftToRule, fieldsFromProfile, formToRule, issuesByField,
  nextRuleId, profileFromDraft, ruleToDraft, simpleList, toggleTool, withRequires, type FormProblem,
} from '@/utils/policyRules'
import type { PolicyDocument, PolicyMatcher, PolicyProfile, PolicyRule } from '@/types/policy'

// Spec 149 T113: rule <-> form mapping for every effect and matcher kind, and
// a save that keeps every construct the form does not understand unchanged.

const OPERAND: Record<string, unknown> = {
  equals: 'main', not_equals: 3, one_of: ['a', 'b'], not_one_of: [1, 2], subset_of: [true, false],
  prefix: 'feat/', suffix: '.md', glob: 'src/**', matches: '^acme/[a-z]+$', not_matches: 'secret',
  path_prefix: ['/work', '/tmp'], min: 0.5, max: 10, max_length: 64, min_length: 1, present: true, forbid: true,
}

function roundTrip(rule: PolicyRule): PolicyRule {
  const d = ruleToDraft(rule)
  expect(d.readOnly, `rule ${rule.id} should be editable`).toBeUndefined()
  return formToRule(d.form)
}

describe('policy rule form mapping (T113)', () => {
  it.each(RULE_EFFECTS.map(e => [e]))('round-trips a %s rule through the form', effect => {
    const rule: PolicyRule = effect === 'limit'
      ? { id: 'lim', effect, description: 'Five a minute', tools: ['github:*'], limit: { per_hour: 5 } }
      : effect === 'require'
        ? { id: 'req', effect, match: { tier: 'write' }, args: { path: { path_prefix: ['/work'] } } }
        : { id: `${effect}-1`, effect, tools: ['fs:write_file', 'fs:*'], when: "args.mode == 'x'" }
    expect(roundTrip(rule)).toEqual(rule)
  })

  it.each(MATCHER_KINDS.map(k => [k]))('round-trips the %s matcher kind, optional included', kind => {
    const rule: PolicyRule = { id: 'm', effect: 'deny', tools: ['s:t'], args: { 'opts.x': { [kind]: OPERAND[kind] } as PolicyMatcher, y: { optional: true, [kind]: OPERAND[kind] } as PolicyMatcher } }
    expect(roundTrip(rule)).toEqual(rule)
  })

  it('keeps scalar operand types (text, number, boolean, null)', () => {
    for (const v of ['1', 1, true, false, null]) {
      const rule: PolicyRule = { id: 'x', effect: 'deny', tools: ['s:t'], args: { a: { equals: v } } }
      expect(roundTrip(rule).args!.a.equals).toStrictEqual(v)
    }
  })

  it('shows a rule it cannot represent as read-only and writes it back byte for byte', () => {
    const cases: PolicyRule[] = [
      { id: 'u1', effect: 'deny', tools: ['s:t'], args: { a: { future_kind: 1 } as PolicyMatcher } },
      { id: 'u2', effect: 'deny', tools: ['s:t'], args: { a: { equals: 1, prefix: 'x' } } },
      { id: 'u3', effect: 'deny', tools: ['s:t'], args: { a: { one_of: ['a', 1] } } },
      { id: 'u4', effect: 'escalate', tools: ['s:t'] },
      { id: 'u5', effect: 'deny', tools: ['s:t'], future_field: { x: 1 } },
      { id: 'u6', effect: 'limit', tools: ['s:t'], limit: { per_minute: 1, per_hour: 2 } },
      { id: 'u7', effect: 'deny', match: { tier: 'write', extra: true } },
    ]
    for (const rule of cases) {
      const d = ruleToDraft(rule)
      expect(d.readOnly, rule.id).toBeTruthy()
      expect(draftToRule(d)).toBe(rule)
    }
  })

  it('writes an unchanged rule back as loaded, whatever order its keys come in', () => {
    const rule = { tools: ['s:t'], effect: 'deny', id: 'k' } as PolicyRule
    expect(draftToRule(ruleToDraft(rule))).toBe(rule)
  })

  it('reports values the form cannot send instead of sending them', () => {
    const d = ruleToDraft({ id: 'n', effect: 'deny', tools: ['s:t'], args: { a: { max: 3 } } })
    d.form.args[0].value = 'three'
    const problems: FormProblem[] = []
    formToRule(d.form, problems)
    expect(problems).toEqual([{ field: 'args.0', message: 'a: enter a number' }])
  })

  it('the tool table toggles edit simple rules only', () => {
    const conditional = ruleToDraft({ id: 'deny-1', effect: 'deny', tools: ['s:a'], args: { x: { equals: 1 } } })
    let drafts = [conditional, ruleToDraft({ id: 'allow-1', effect: 'allow', tools: ['s:a', 's:b'] })]
    expect(simpleList(drafts, 'deny')).toEqual([])
    drafts = toggleTool(drafts, 'deny', 's:a')
    expect(drafts.map(d => draftToRule(d))).toEqual([conditional.original, { id: 'allow-1', effect: 'allow', tools: ['s:a', 's:b'] }, { id: 'deny-2', effect: 'deny', tools: ['s:a'] }])
    drafts = toggleTool(drafts, 'allow', 's:a')
    expect(draftToRule(drafts[1])).toEqual({ id: 'allow-1', effect: 'allow', tools: ['s:b'] })
    drafts = toggleTool(drafts, 'allow', 's:b')
    expect(drafts.map(d => draftToRule(d).id)).toEqual(['deny-1', 'deny-2'])
    expect(nextRuleId(drafts, 'deny')).toBe('deny-3')
  })
})

const DOC: PolicyDocument = {
  version: 'mcpproxy.policy/v1',
  requires: ['args', 'cel'],
  profiles: {
    work: {
      title: 'Work',
      servers: ['github', 'fs'],
      max_tier: 'read',
      capabilities: { code_execution: false, policy: 'propose' },
      classify: { 'github:search': 'read' },
      allow_remote: false,
      future_profile_key: { keep: 'me' },
      rules: [
        { id: 'deny-1', effect: 'deny', tools: ['github:*secret*'] },
        { id: 'ws', effect: 'require', tools: ['fs:*'], args: { path: { path_prefix: ['/work'] } } },
        { id: 'branch', effect: 'deny', tools: ['github:push'], when: "args.branch == 'main'" },
        { id: 'future', effect: 'deny', tools: ['github:x'], args: { a: { not_yet_a_kind: 1 } as PolicyMatcher } },
        { id: 'askme', effect: 'ask', tools: ['github:delete_*'] },
        { id: 'rate', effect: 'limit', tools: ['github:create_*'], limit: { per_minute: 5 } },
      ],
    },
    other: { servers: ['x'], rules: [{ id: 'o', effect: 'allow', tools: ['x:y'] }] },
  },
  bindings: [{ subject: { client: 'cursor' }, profile: 'work', mode: 'locked' }],
}

describe('saving a profile through the form keeps what it does not show (T113, FR-042)', () => {
  function edit(profile: PolicyProfile, change: (f: ReturnType<typeof fieldsFromProfile>) => void, rules = (profile.rules ?? []).map(ruleToDraft)) {
    const base = fieldsFromProfile(profile)
    const fields = fieldsFromProfile(profile)
    change(fields)
    return profileFromDraft(profile, base, fields, rules)
  }

  it('an untouched form writes the profile back exactly', () => {
    expect(edit(DOC.profiles.work, () => {})).toEqual(DOC.profiles.work)
    expect(JSON.stringify(edit(DOC.profiles.work, () => {}))).toBe(JSON.stringify(DOC.profiles.work))
  })

  it('a title change touches the title only: CEL, require, ask, limit, unknown kinds and keys are kept', () => {
    const out = edit(DOC.profiles.work, f => { f.title = 'Work 2' })
    expect(out).toEqual({ ...DOC.profiles.work, title: 'Work 2' })
    const doc = documentWith(DOC, 'work', out)
    expect(doc.profiles.other).toEqual(DOC.profiles.other)
    expect(doc.bindings).toEqual(DOC.bindings)
    expect(doc.requires).toEqual(['args', 'cel', 'ask', 'limit'])
  })

  it('editing one rule rewrites that rule only', () => {
    const rules = DOC.profiles.work.rules!.map(ruleToDraft)
    rules[0].form.tools = 'github:*secret*\ngithub:*token*'
    const out = edit(DOC.profiles.work, () => {}, rules)
    expect(out.rules![0]).toEqual({ id: 'deny-1', effect: 'deny', tools: ['github:*secret*', 'github:*token*'] })
    expect(out.rules!.slice(1)).toEqual(DOC.profiles.work.rules!.slice(1))
    expect(out.rules![3]).toBe(DOC.profiles.work.rules![3])
  })

  it('a capability change keeps capabilities.policy', () => {
    const out = edit(DOC.profiles.work, f => { f.code_execution = 'inherit'; f.management_tools = 'on' })
    expect(out.capabilities).toEqual({ policy: 'propose', management_tools: true })
  })

  it('keeps an absent rules key absent and an empty list empty', () => {
    const legacy: PolicyProfile = { servers: ['a'] }
    expect('rules' in edit(legacy, f => { f.title = 'x' })).toBe(false)
    const empty: PolicyProfile = { servers: ['a'], rules: [] }
    expect(edit(empty, f => { f.title = 'x' }).rules).toEqual([])
  })

  it('withRequires adds the features rules use and never removes one', () => {
    const doc: PolicyDocument = { version: 'v', requires: ['users'], profiles: { p: { servers: [], rules: [{ id: 'a', effect: 'deny', tools: ['s:t'], args: { x: { equals: 1 } } }] } } }
    expect(withRequires(doc).requires).toEqual(['users', 'args'])
  })

  it('places validation issues next to the rule field, and a requires issue on the rules that use it', () => {
    const doc = documentWith(DOC, 'work', DOC.profiles.work)
    const map = issuesByField([
      { path: '/profiles/work/rules/2/when', code: 'x', message: 'bad CEL' },
      { path: '/profiles/work/title', code: 'x', message: 'too long' },
      { path: '/requires/0', code: 'unsupported_feature', message: 'feature "args" is not supported' },
      { path: '/bindings/0', code: 'x', message: 'elsewhere' },
    ], 'work', doc)
    expect(map.get('rules.2.when')?.[0].message).toBe('bad CEL')
    expect(map.get('title')?.[0].message).toBe('too long')
    expect(map.get('rules.1.args')?.[0].message).toContain('args')
    expect(map.get('rules.3.args')?.[0].message).toContain('args')
    expect(map.get('')?.[0].message).toBe('elsewhere')
  })
})

// Review round 1 (#2274).
describe('round-1 review fixes', () => {
  it('editing another field of a rule writes an untouched matcher back exactly', () => {
    const rule: PolicyRule = { id: 'r', effect: 'deny', tools: ['a:b'], args: { name: { one_of: [' x', '  y  '] }, path: { path_prefix: [' /tmp '] } } }
    const draft = ruleToDraft(rule)
    draft.form = { ...draft.form, description: 'now described' }
    expect(draftToRule(draft)).toEqual({ ...rule, description: 'now described' })
  })

  it('a tool switched off and on again brings back the loaded rule, not a new one', () => {
    const loaded = [
      { id: 'keep', effect: 'allow', tools: ['a:x'] },
      { id: 'named', effect: 'deny', description: 'why', tools: ['a:b'] },
    ].map(r => ruleToDraft(r as PolicyRule))
    const off = toggleTool(loaded, 'deny', 'a:b', loaded)
    expect(simpleList(off, 'deny')).toEqual([])
    const on = toggleTool(off, 'deny', 'a:b', loaded)
    expect(on.map(d => draftToRule(d))).toEqual([
      { id: 'keep', effect: 'allow', tools: ['a:x'] },
      { id: 'named', effect: 'deny', description: 'why', tools: ['a:b'] },
    ])
  })

  it('removing the last rule drops the key, so a servers-only profile stays servers-only', () => {
    const profile: PolicyProfile = { servers: ['a'], rules: [{ id: 'deny-1', effect: 'deny', tools: ['a:b'] }] }
    const fields = fieldsFromProfile(profile)
    expect(profileFromDraft(profile, fields, fieldsFromProfile(profile), [])).toEqual({ servers: ['a'] })
    // An explicit empty list that nobody touched stays as it was.
    const empty: PolicyProfile = { servers: ['a'], rules: [] }
    expect(profileFromDraft(empty, fieldsFromProfile(empty), fieldsFromProfile(empty), [])).toEqual(empty)
  })
})

describe('round-2 review fixes', () => {
  it('toggling optional keeps an untouched operand as loaded', () => {
    const rule: PolicyRule = { id: 'r', effect: 'deny', tools: ['a:b'], args: { name: { one_of: [' x ', '  y'] } } }
    const draft = ruleToDraft(rule)
    draft.form.args[0].optional = true
    expect(draftToRule(draft).args).toEqual({ name: { optional: true, one_of: [' x ', '  y'] } })
  })

  it('a tool of a multi-tool rule switched off and on goes back into that rule', () => {
    const loaded = [{ id: 'named', effect: 'deny', description: 'why', tools: ['a:x', 'a:y'] }].map(r => ruleToDraft(r as PolicyRule))
    const on = toggleTool(toggleTool(loaded, 'deny', 'a:x', loaded), 'deny', 'a:x', loaded)
    expect(on.map(d => draftToRule(d))).toEqual([{ id: 'named', effect: 'deny', description: 'why', tools: ['a:x', 'a:y'] }])
  })

  it('two loaded rules naming the same tool both come back', () => {
    const loaded = [
      { id: 'one', effect: 'deny', description: 'first', tools: ['a:x'] },
      { id: 'two', effect: 'deny', description: 'second', tools: ['a:x'] },
    ].map(r => ruleToDraft(r as PolicyRule))
    const on = toggleTool(toggleTool(loaded, 'deny', 'a:x', loaded), 'deny', 'a:x', loaded)
    expect(on.map(d => draftToRule(d))).toEqual(loaded.map(d => d.original))
  })
})
