#!/usr/bin/env node
// Static i18n guard (Spec 147 D11).
//
// Passes:
//   a. raw template text outside {{ }} and UI-copy string literals inside
//      {{ }} expressions (ignored nodes/markers respected)
//   b. static translatable attributes
//   c. catalog parity / placeholders / CLDR plural form count, identical-to-EN warnings
//   d. ownership map completeness (every src .vue/.ts owned exactly once)
//   e. message hygiene (entities, unescaped | @ { })
//   f. script-side UI literals (addToast first argument, UI object properties)
//
// It is expected to report thousands of raw-text findings before extraction:
// that is the tracking mechanism, not a bug. Exit 1 on any violation.

import { readFileSync, readdirSync } from 'node:fs'
import { dirname, join, relative, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { parse as parseSFC } from '@vue/compiler-sfc'
import ts from 'typescript'
import { SUPPORTED_LOCALES } from '../src/i18n/supported-locales.ts'

const ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '..')
const SRC = join(ROOT, 'src')
const LOCALES = join(SRC, 'locales')

// compiler-core NodeTypes (stable numeric enum).
const NODE_ELEMENT = 1
const NODE_TEXT = 2
const NODE_COMMENT = 3
const NODE_INTERPOLATION = 5
const NODE_ATTRIBUTE = 6
const NODE_COMPOUND_EXPRESSION = 8

const SKIP_TAGS = new Set(['script', 'style', 'pre', 'code', 'kbd', 'samp'])
const TRANSLATABLE_ATTRS = new Set(['title', 'aria-label', 'placeholder', 'alt', 'label'])
const UI_PROPERTY_NAMES = new Set([
  'label',
  'message',
  'title',
  'placeholder',
  'help',
  'description',
  'error',
  'hint',
  'text',
])

const findings = []
function report(kind, file, line, detail) {
  findings.push({ kind, file, line: line || 1, detail })
}

const hasLetters = (value) => /\p{L}/u.test(value)

// Translators' functions: their string arguments are keys or placeholder
// values, never rendered copy.
const TRANSLATION_CALLEES = new Set(['t', '$t', 'te', '$te', 'tm', '$tm', 'rt', '$rt'])
const isTranslationCallee = (callee) =>
  ts.isIdentifier(callee)
    ? TRANSLATION_CALLEES.has(callee.text)
    : ts.isPropertyAccessExpression(callee)
      ? TRANSLATION_CALLEES.has(callee.name.text)
      : false

// Literals that read as human copy rather than a token: multi-word text, or a
// capitalized word. Lowercase identifiers ('active', 'api_key'), ALLCAPS
// fragments ('NAME') and symbols are status values, not UI copy.
const looksLikeCopy = (value) => {
  if (!hasLetters(value)) return false
  return /\s/.test(value.trim()) || (/^[A-Z]/.test(value) && /[a-z]/.test(value))
}

const DISCRIMINATOR_TOKENS = new Set([
  ts.SyntaxKind.EqualsEqualsEqualsToken,
  ts.SyntaxKind.ExclamationEqualsEqualsToken,
  ts.SyntaxKind.EqualsEqualsToken,
  ts.SyntaxKind.ExclamationEqualsToken,
  ts.SyntaxKind.LessThanToken,
  ts.SyntaxKind.GreaterThanToken,
  ts.SyntaxKind.LessThanEqualsToken,
  ts.SyntaxKind.GreaterThanEqualsToken,
  ts.SyntaxKind.InKeyword,
  ts.SyntaxKind.InstanceOfKeyword,
])

// Expressions are code, but their string literals are often UI copy:
// `{{ ok ? 'Approved' : 'Rejected' }}`. Walk the expression and report
// copy-looking literals that are not translation keys, discriminators
// (comparison operands, conditional tests) or property names.
function checkInterpolation(node, file) {
  const expression = node.content?.loc?.source ?? ''
  if (!expression) return
  const sourceFile = ts.createSourceFile(`${file}.expr.ts`, expression, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS)
  const baseLine = node.loc?.start?.line ?? 1

  const flag = (text, pos) => {
    if (!looksLikeCopy(text)) return
    const { line } = sourceFile.getLineAndCharacterOfPosition(pos)
    report('template-expression-literal', file, baseLine + line, `{{ ${text.trim().slice(0, 80)} }}`)
  }

  const visit = (n, context) => {
    if (ts.isCallExpression(n)) {
      const inner = context === 'message' || isTranslationCallee(n.expression) ? 'message' : context
      visit(n.expression, context)
      for (const argument of n.arguments) visit(argument, inner)
      return
    }
    if (ts.isBinaryExpression(n)) {
      const inner = DISCRIMINATOR_TOKENS.has(n.operatorToken.kind) ? 'discriminator' : context
      visit(n.left, inner)
      visit(n.right, inner)
      return
    }
    if (ts.isConditionalExpression(n)) {
      visit(n.condition, 'discriminator')
      visit(n.whenTrue, context)
      visit(n.whenFalse, context)
      return
    }
    if (ts.isTemplateExpression(n)) {
      flag(n.head.text, n.head.getStart(sourceFile))
      for (const span of n.templateSpans) {
        flag(span.literal.text, span.literal.getStart(sourceFile))
        visit(span.expression, context)
      }
      return
    }
    if (context !== 'message' && context !== 'discriminator') {
      if (ts.isStringLiteral(n) || ts.isNoSubstitutionTemplateLiteral(n)) {
        flag(n.text, n.getStart(sourceFile))
        return
      }
    }
    ts.forEachChild(n, (child) => visit(child, context))
  }

  visit(sourceFile, 'root')
}

// ---------------------------------------------------------------------------
// Source discovery
// ---------------------------------------------------------------------------

function collectFiles(dir, out = []) {
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const full = join(dir, entry.name)
    if (entry.isDirectory()) collectFiles(full, out)
    else if (/\.(vue|ts)$/.test(entry.name)) out.push(full)
  }
  return out
}

const sourceFiles = collectFiles(SRC).sort()
const relativeFile = (file) => relative(ROOT, file).split('\\').join('/')

// ---------------------------------------------------------------------------
// (a)(b) Template pass
// ---------------------------------------------------------------------------

function attributeValue(prop) {
  if (!prop.value) return ''
  return prop.value.content ?? ''
}

function checkAttributes(node, file) {
  for (const prop of node.props ?? []) {
    if (prop.type !== NODE_ATTRIBUTE) continue
    if (!TRANSLATABLE_ATTRS.has(prop.name)) continue
    const value = attributeValue(prop)
    if (hasLetters(value)) {
      report('static-attribute', file, prop.loc?.start?.line, `${prop.name}="${value}"`)
    }
  }
}

function walkTemplate(node, file, ignored) {
  if (!node || typeof node !== 'object') return

  if (node.type === NODE_ELEMENT) {
    const skip = ignored || SKIP_TAGS.has(node.tag) || hasIgnoreAttr(node)
    if (!skip) checkAttributes(node, file)
    let pendingIgnore = false
    for (const child of node.children ?? []) {
      if (child.type === NODE_COMMENT) {
        pendingIgnore = String(child.content ?? '').trim() === 'i18n-ignore'
        continue
      }
      if (child.type === NODE_TEXT && !/\S/.test(child.content ?? '')) continue
      walkTemplate(child, file, skip || pendingIgnore)
      pendingIgnore = false
    }
    return
  }

  if (node.type === NODE_TEXT) {
    if (!ignored) {
      const text = String(node.content ?? '').replace(/\{\{[\s\S]*?\}\}/g, '')
      if (hasLetters(text)) report('raw-template-text', file, node.loc?.start?.line, text.trim().slice(0, 80))
    }
    return
  }

  if (node.type === NODE_INTERPOLATION) {
    if (!ignored) checkInterpolation(node, file)
    return
  }

  if (node.type === NODE_COMPOUND_EXPRESSION) {
    if (ignored) return
    for (const child of node.children ?? []) {
      if (typeof child === 'string') {
        if (hasLetters(child)) report('raw-template-text', file, node.loc?.start?.line, child.trim().slice(0, 80))
      } else if (child?.type === NODE_INTERPOLATION) {
        // expression: not UI copy
      } else {
        walkTemplate(child, file, ignored)
      }
    }
    return
  }

  for (const child of node.children ?? []) walkTemplate(child, file, ignored)
}

function hasIgnoreAttr(node) {
  return (node.props ?? []).some((prop) => prop.type === NODE_ATTRIBUTE && prop.name === 'data-i18n-ignore')
}

function checkTemplate(descriptor, file, source) {
  const template = descriptor.template
  if (!template?.ast) return
  if (source.includes('<!-- i18n-ignore-file -->')) return
  walkTemplate(template.ast, file, false)
}

// ---------------------------------------------------------------------------
// (f) Script pass
// ---------------------------------------------------------------------------

function checkScript(source, offsetLine, file) {
  const sourceFile = ts.createSourceFile(file, source, ts.ScriptTarget.Latest, true, ts.ScriptKind.TS)
  const lines = source.split('\n')

  const lineHasIgnore = (pos) => {
    const { line } = sourceFile.getLineAndCharacterOfPosition(pos)
    return (lines[line] ?? '').includes('// i18n-ignore')
  }

  const isIgnored = (node) => {
    if (lineHasIgnore(node.getStart(sourceFile))) return true
    const leading = ts.getLeadingCommentRanges(source, node.getFullStart()) ?? []
    if (leading.some((range) => source.slice(range.pos, range.end).includes('i18n-ignore'))) return true
    let statement = node
    while (statement.parent && !ts.isStatement(statement)) statement = statement.parent
    return statement !== node && lineHasIgnore(statement.getStart(sourceFile))
  }

  const literalText = (node) => {
    if (ts.isStringLiteral(node) || ts.isNoSubstitutionTemplateLiteral(node)) return node.text
    if (ts.isTemplateExpression(node)) {
      return [node.head.text, ...node.templateSpans.map((span) => span.literal.text)].join(' ')
    }
    if (ts.isParenthesizedExpression(node)) return literalText(node.expression)
    return null
  }

  const flagLiteral = (node, detail) => {
    if (!node || isIgnored(node)) return
    const text = literalText(node)
    if (text !== null && hasLetters(text)) {
      const { line } = sourceFile.getLineAndCharacterOfPosition(node.getStart(sourceFile))
      report('script-ui-literal', file, offsetLine + line, `${detail}: "${text.trim().slice(0, 80)}"`)
    }
  }

  const visit = (node) => {
    if (ts.isCallExpression(node)) {
      const callee = node.expression
      const name = ts.isIdentifier(callee)
        ? callee.text
        : ts.isPropertyAccessExpression(callee)
          ? callee.name.text
          : ''
      if (name === 'addToast' && node.arguments.length > 0) flagLiteral(node.arguments[0], 'addToast')
    }
    if (ts.isPropertyAssignment(node)) {
      const name = ts.isIdentifier(node.name) || ts.isStringLiteral(node.name) ? node.name.text : null
      if (name && UI_PROPERTY_NAMES.has(name)) flagLiteral(node.initializer, `property ${name}`)
    }
    ts.forEachChild(node, visit)
  }

  visit(sourceFile)
}

// ---------------------------------------------------------------------------
// (c)(e) Catalog pass
// ---------------------------------------------------------------------------

function readCatalog(locale) {
  const dir = join(LOCALES, locale)
  const tree = {}
  let files = []
  try {
    files = readdirSync(dir).filter((name) => name.endsWith('.json')).sort()
  } catch {
    return tree
  }
  for (const name of files) {
    const namespace = name.slice(0, -'.json'.length)
    tree[namespace] = JSON.parse(readFileSync(join(dir, name), 'utf8'))
  }
  return tree
}

function flatten(node, prefix, out) {
  for (const [key, value] of Object.entries(node)) {
    const full = prefix ? `${prefix}.${key}` : key
    if (value && typeof value === 'object' && !Array.isArray(value)) flatten(value, full, out)
    else out.set(full, String(value))
  }
  return out
}

const splitForms = (value) => value.split(/(?<!\\)\|/)
const placeholderMultiset = (value) =>
  [...value.matchAll(/\{([a-zA-Z0-9_]+)\}/g)].map((match) => match[1]).sort()
const sameMultiset = (a, b) => a.length === b.length && a.every((item, index) => item === b[index])

const pluralCategories = (locale) =>
  new Intl.PluralRules(locale).resolvedOptions().pluralCategories

function catalogFiles(locale) {
  try {
    return readdirSync(join(LOCALES, locale)).filter((name) => name.endsWith('.json')).sort()
  } catch {
    return null
  }
}

const IDENTICAL_ALLOWLIST = (() => {
  try {
    return JSON.parse(readFileSync(join(ROOT, 'i18n-identical-allow.json'), 'utf8'))
  } catch {
    return {}
  }
})()

function identicalAllowed(locale, key) {
  return [IDENTICAL_ALLOWLIST['*'], IDENTICAL_ALLOWLIST[locale]].some(
    (list) => Array.isArray(list) && list.includes(key),
  )
}

function checkPlaceholders(key, enValue, value, locale) {
  const enMultisets = splitForms(enValue).map(placeholderMultiset)
  const localeMultisets = splitForms(value).map(placeholderMultiset)
  const reference = enMultisets[0] ?? []
  // The form count differs per language, so compare the placeholders every
  // form carries, not the raw multiset of the whole value.
  if (!enMultisets.every((item) => sameMultiset(item, reference))) {
    report('catalog-placeholder', 'locales/en', 1, `${key}: EN forms disagree`)
  }
  if (!localeMultisets.every((item) => sameMultiset(item, reference))) {
    report(
      'catalog-placeholder',
      `locales/${locale}`,
      1,
      `${key}: expected {${reference}} in every form, got ${localeMultisets.map((item) => `{${item}}`).join(' | ')}`,
    )
  }
}

function checkHygiene(key, value, source) {
  if (/&[a-z]+;/i.test(value)) report('catalog-entity', source, 1, `${key}: ${value.slice(0, 80)}`)
  const withoutEscapes = value.replace(/\{'[^']*'\}/g, '')
  const withoutPlaceholders = withoutEscapes.replace(/\{[a-zA-Z0-9_]+\}/g, '')
  if (/[{}]/.test(withoutPlaceholders)) report('catalog-syntax', source, 1, `${key}: unescaped brace`)
  if (/(^|[^\\])@/.test(withoutEscapes)) report('catalog-syntax', source, 1, `${key}: unescaped @`)
  if (!value.includes('{count}') && /(^|[^\\])\|/.test(withoutEscapes)) {
    report('catalog-syntax', source, 1, `${key}: unescaped |`)
  }
  if (value.includes('{count}')) {
    for (const form of splitForms(value)) {
      const bare = form.replace(/\{'[^']*'\}/g, '').replace(/\{[a-zA-Z0-9_]+\}/g, '')
      if (/[{}]/.test(bare)) report('catalog-syntax', source, 1, `${key}: unescaped brace in plural form`)
    }
  }
}

function checkCatalogs() {
  const enFiles = catalogFiles('en') ?? []
  const en = flatten(readCatalog('en'), '', new Map())
  const warnings = []

  for (const [key, value] of en) checkHygiene(key, value, 'locales/en')

  for (const { code } of SUPPORTED_LOCALES) {
    if (code === 'en') continue
    const files = catalogFiles(code)
    // Registered but not translated yet: the per-language runs add the
    // catalog directory. Nothing to compare until then.
    if (!files) continue

    for (const name of enFiles) {
      if (!files.includes(name)) report('catalog-namespace', `locales/${code}`, 1, `missing namespace file: ${name}`)
    }
    for (const name of files) {
      if (!enFiles.includes(name)) report('catalog-namespace', `locales/${code}`, 1, `unexpected namespace file: ${name}`)
    }

    const catalog = flatten(readCatalog(code), '', new Map())

    for (const key of en.keys()) {
      if (!catalog.has(key)) report('catalog-parity', `locales/${code}`, 1, `missing key: ${key}`)
    }
    for (const key of catalog.keys()) {
      if (!en.has(key)) report('catalog-parity', `locales/${code}`, 1, `key not in EN: ${key}`)
    }

    const expectedForms = pluralCategories(code).length
    for (const [key, enValue] of en) {
      if (!catalog.has(key)) continue
      const value = catalog.get(key)
      if (value.trim() === '') report('catalog-empty', `locales/${code}`, 1, `empty value: ${key}`)
      checkPlaceholders(key, enValue, value, code)
      // Plural when any locale provides several forms: EN can stay single-form
      // when its wording does not inflect.
      if (splitForms(enValue).length > 1 || splitForms(value).length > 1) {
        const forms = splitForms(value).length
        if (forms !== expectedForms) {
          report('catalog-plural', `locales/${code}`, 1, `${key}: expected ${expectedForms} forms, got ${forms}`)
        }
      }
      if (value === enValue && !identicalAllowed(code, key)) warnings.push(`${code}: ${key}`)
    }

    for (const [key, value] of catalog) checkHygiene(key, value, `locales/${code}`)
  }

  return warnings
}

// ---------------------------------------------------------------------------
// (d) Ownership pass
// ---------------------------------------------------------------------------

function globToRegExp(glob) {
  let re = ''
  for (let i = 0; i < glob.length; i++) {
    const char = glob[i]
    if (char === '*') {
      if (glob[i + 1] === '*') {
        i++
        if (glob[i + 1] === '/') {
          i++
          re += '(?:.*/)?'
        } else {
          re += '.*'
        }
      } else {
        re += '[^/]*'
      }
    } else if (char === '?') {
      re += '[^/]'
    } else {
      re += char.replace(/[.+^${}()|[\]\\]/g, '\\$&')
    }
  }
  return new RegExp('^' + re + '$')
}

function checkOwnership() {
  let ownership
  try {
    ownership = JSON.parse(readFileSync(join(ROOT, 'i18n-ownership.json'), 'utf8'))
  } catch {
    report('ownership', 'i18n-ownership.json', 1, 'missing or unreadable')
    return
  }
  const entries = Object.entries(ownership).map(([glob, namespace]) => [glob, namespace, globToRegExp(glob)])
  for (const file of sourceFiles) {
    const name = relativeFile(file)
    const matches = entries.filter(([, , re]) => re.test(name))
    if (matches.length === 0) report('ownership-unassigned', name, 1, 'no namespace')
    else if (matches.length > 1) {
      report('ownership-double', name, 1, matches.map(([glob, ns]) => `${glob}=>${ns}`).join(', '))
    }
  }
}

// ---------------------------------------------------------------------------
// Run
// ---------------------------------------------------------------------------

for (const file of sourceFiles) {
  const source = readFileSync(file, 'utf8')
  const name = relativeFile(file)
  if (file.endsWith('.vue')) {
    const { descriptor, errors } = parseSFC(source, { filename: file })
    if (errors.length) {
      report('parse-error', name, 1, errors[0].message ?? String(errors[0]))
      continue
    }
    checkTemplate(descriptor, name, source)
    const script = descriptor.scriptSetup ?? descriptor.script
    if (script) checkScript(script.content, (script.loc?.start?.line ?? 1) - 1, name)
  } else {
    checkScript(source, 0, name)
  }
}

const warnings = checkCatalogs()
checkOwnership()

if (warnings.length > 0) {
  console.log(`\nidentical-to-EN warnings (${warnings.length})`)
  for (const warning of warnings.slice(0, 20)) console.log(`  ${warning}`)
  if (warnings.length > 20) console.log(`  ... ${warnings.length - 20} more`)
}

if (findings.length === 0) {
  console.log('i18n-check: clean')
  process.exit(0)
}

const byKind = new Map()
for (const finding of findings) {
  if (!byKind.has(finding.kind)) byKind.set(finding.kind, [])
  byKind.get(finding.kind).push(finding)
}

console.log(`i18n-check: ${findings.length} findings`)
for (const [kind, items] of [...byKind].sort((a, b) => b[1].length - a[1].length)) {
  console.log(`\n${kind} (${items.length})`)
  for (const item of items.slice(0, 8)) {
    console.log(`  ${item.file}:${item.line}  ${item.detail}`)
  }
  if (items.length > 8) console.log(`  ... ${items.length - 8} more`)
}
process.exit(1)
