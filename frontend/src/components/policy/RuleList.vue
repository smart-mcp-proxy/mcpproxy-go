<template>
  <section class="space-y-2" aria-labelledby="policy-rules-heading" data-test="policy-rules">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <h2 id="policy-rules-heading" class="font-semibold">Rules</h2>
      <button v-if="!disabled" type="button" class="btn btn-outline btn-xs" data-test="policy-rule-add" @click="addRule">Add rule</button>
    </div>
    <p class="text-xs opacity-70">Deny rules are checked first, then require rules; allow rules admit tools above the tier cap. The Allow and Deny switches in the tool table edit the simple rules here.</p>
    <p v-if="!modelValue.length" class="text-sm opacity-70" data-test="policy-rules-empty">No rules. The servers and the tier cap decide.</p>
    <ul class="space-y-2">
      <li v-for="(draft, i) in modelValue" :key="draft.key" class="rounded-lg border border-base-300" :class="issueCount(i) ? 'border-error' : ''" :data-test="`policy-rule-${i}`">
        <div class="flex flex-wrap items-center gap-2 px-3 py-2">
          <code class="text-xs font-semibold" :data-test="`policy-rule-id-${i}`">{{ ruleId(draft) || '(no id)' }}</code>
          <span class="badge badge-sm" :class="effectClass(effectOf(draft))" :data-test="`policy-rule-effect-${i}`">{{ effectOf(draft) }}</span>
          <span class="text-xs opacity-80 break-all min-w-0 flex-1" :data-test="`policy-rule-summary-${i}`">{{ summaryOf(draft) }}</span>
          <span v-if="draft.readOnly" class="badge badge-ghost badge-sm" :title="draft.readOnly" :data-test="`policy-rule-readonly-${i}`">Shown as source</span>
          <span v-if="issueCount(i)" class="badge badge-error badge-sm" :data-test="`policy-rule-issue-count-${i}`">{{ issueCount(i) }} {{ issueCount(i) === 1 ? 'problem' : 'problems' }}</span>
          <button type="button" class="btn btn-ghost btn-xs" :aria-expanded="isOpen(draft) ? 'true' : 'false'" :aria-controls="`policy-rule-body-${draft.key}`" :data-test="`policy-rule-toggle-${i}`" @click="toggle(draft)">{{ isOpen(draft) ? 'Close' : draft.readOnly || disabled ? 'View' : 'Edit' }}</button>
          <button v-if="hasSource" type="button" class="btn btn-ghost btn-xs" :data-test="`policy-rule-show-source-${i}`" @click="emit('show-source', ruleId(draft))">Show in source</button>
          <button v-if="!disabled" type="button" class="btn btn-ghost btn-xs text-error" :aria-label="`Remove rule ${ruleId(draft) || i + 1}`" :data-test="`policy-rule-remove-${i}`" @click="remove(i)">Remove</button>
        </div>
        <div v-if="isOpen(draft)" :id="`policy-rule-body-${draft.key}`" class="border-t border-base-300 px-3 py-3">
          <template v-if="draft.readOnly">
            <p class="text-xs mb-2" :data-test="`policy-rule-readonly-note-${i}`">This rule uses something this editor cannot show ({{ draft.readOnly }}). It is shown as source and saved unchanged; edit it in the policy file or with <code>mcpproxy policy rule</code>.</p>
            <PolicySource :source="readOnlySource(draft)" :test-id="`policy-rule-source-${i}`" max-height="max-h-48" />
          </template>
          <RuleForm
            v-else
            :model-value="draft.form"
            :issues="issuesFor(i)"
            :problems="problemsFor(i)"
            :validating="validating"
            :validated="validated"
            :disabled="disabled"
            :test-prefix="`policy-rule-${i}`"
            @update:model-value="updateForm(i, $event)"
          />
        </div>
        <ul v-else-if="issueCount(i)" class="px-3 pb-2 text-xs text-error list-disc list-inside" :data-test="`policy-rule-issues-${i}`">
          <li v-for="(m, k) in collapsedMessages(i)" :key="k">{{ m }}</li>
        </ul>
      </li>
    </ul>
  </section>
</template>

<script setup lang="ts">
import { nextTick, reactive, watch } from 'vue'
import RuleForm from './RuleForm.vue'
import PolicySource from './PolicySource.vue'
import { formToRule, newRuleDraft, nextRuleId, ruleSummary, type FormProblem, type RuleDraft, type RuleForm as RuleFormModel } from '@/utils/policyRules'
import { ruleRange, sliceLines } from '@/utils/policySource'
import type { PolicyIssue } from '@/types/policy'

// Spec 149 T117: the profile's rules in document order, each with its form.
// A rule the form cannot show (FR-042) opens as read-only source and is kept
// unchanged; its Remove still works.
const props = withDefaults(defineProps<{
  modelValue: RuleDraft[]
  // Server issues per rule index of the candidate (issuesByField `rules.<i>`).
  issues?: Map<string, PolicyIssue[]>
  // Local problems with fields `rules.<i>.<field>`.
  problems?: FormProblem[]
  validating?: boolean
  validated?: boolean
  disabled?: boolean
  // The saved document's YAML and the profile name: source of read-only rules.
  yaml?: string
  profile?: string
  hasSource?: boolean
  // Spec 149 T123: a rule id from a link (?rule=): that rule opens once.
  focusRule?: string
}>(), { issues: () => new Map(), problems: () => [], validating: false, validated: false, disabled: false, yaml: '', profile: '', hasSource: false, focusRule: '' })
const emit = defineEmits<{ (e: 'update:modelValue', drafts: RuleDraft[]): void; (e: 'show-source', id: string): void }>()

const open = reactive(new Set<string>())
function isOpen(d: RuleDraft): boolean { return open.has(d.key) }
function toggle(d: RuleDraft) { if (open.has(d.key)) open.delete(d.key); else open.add(d.key) }

// The linked rule opens once per draft it appears in (a reload makes new
// drafts, so it opens again); closing it afterwards is the user's choice.
const focused = new Set<string>()
watch(() => [props.focusRule, props.modelValue] as const, async ([id, drafts]) => {
  if (!id) return
  const d = drafts.find(x => ruleId(x) === id)
  if (!d || focused.has(d.key)) return
  focused.add(d.key)
  open.add(d.key)
  await nextTick()
  document.getElementById(`policy-rule-body-${d.key}`)?.scrollIntoView?.({ block: 'nearest' })
}, { immediate: true })

function ruleId(d: RuleDraft): string { return d.readOnly && d.original ? String(d.original.id ?? '') : d.form.id }
function effectOf(d: RuleDraft): string { return d.readOnly && d.original ? String(d.original.effect ?? '') : d.form.effect }
function summaryOf(d: RuleDraft): string { return ruleSummary(d.readOnly && d.original ? d.original : formToRule(d.form)) }
function effectClass(effect: string): string {
  if (effect === 'deny') return 'badge-error'
  if (effect === 'allow') return 'badge-success'
  if (effect === 'require' || effect === 'ask' || effect === 'limit') return 'badge-warning'
  return 'badge-ghost'
}

function issuesFor(i: number): PolicyIssue[] { return props.issues.get(`rules.${i}`) ?? [] }
function problemsFor(i: number): FormProblem[] {
  const prefix = `rules.${i}.`
  return props.problems.filter(p => p.field.startsWith(prefix)).map(p => ({ field: p.field.slice(prefix.length), message: p.message }))
}
function issueCount(i: number): number { return issuesFor(i).length + problemsFor(i).length }
function collapsedMessages(i: number): string[] { return [...issuesFor(i).map(x => x.message), ...problemsFor(i).map(p => p.message)] }

function readOnlySource(d: RuleDraft): string {
  const id = ruleId(d)
  const range = props.yaml && props.profile ? ruleRange(props.yaml, props.profile, id) : null
  return range ? sliceLines(props.yaml, range) : JSON.stringify(d.original, null, 2)
}

function updateForm(i: number, form: RuleFormModel) {
  emit('update:modelValue', props.modelValue.map((d, k) => (k === i ? { ...d, form } : d)))
}
function addRule() {
  const d = newRuleDraft({ id: nextRuleId(props.modelValue, 'deny'), effect: 'deny', selector: 'tools' })
  open.add(d.key)
  emit('update:modelValue', [...props.modelValue, d])
}
function remove(i: number) {
  emit('update:modelValue', props.modelValue.filter((_, k) => k !== i))
}
</script>
