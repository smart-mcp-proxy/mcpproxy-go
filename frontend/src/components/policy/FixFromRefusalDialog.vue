<template>
  <BaseDialog :open="open" title="Fix this refusal" test-id="fix-dialog" wide @close="close">
    <p v-if="loading" class="flex items-center gap-2 text-sm" aria-busy="true" data-test="fix-loading"><span class="loading loading-spinner loading-sm" /> Finding changes that would let this call pass&hellip;</p>
    <p v-else-if="loadError" role="alert" class="alert alert-error text-sm" data-test="fix-error">{{ loadError }}</p>

    <template v-else-if="suggestion && !chosen">
      <p class="text-xs opacity-80">Each change below was checked: with it, the same call would pass every gate. Nothing is changed until you review the diff and save.</p>
      <p v-if="!suggestion.candidates.length" role="status" class="text-sm" data-test="fix-none">No change to the policy would let this call pass{{ suggestion.note ? `: ${suggestion.note}` : '.' }}</p>
      <ul v-else class="space-y-2">
        <li v-for="(c, i) in suggestion.candidates" :key="i" class="flex flex-wrap items-center gap-2 rounded-lg border border-base-300 px-3 py-2 text-sm" :data-test="`fix-candidate-${i}`">
          <span class="badge badge-sm" :class="c.label === 'widening' ? 'badge-warning' : 'badge-ghost'">{{ LABEL_TEXT[c.label] ?? c.label }}</span>
          <span class="flex-1 min-w-0 break-words">{{ c.description }}</span>
          <button type="button" class="btn btn-xs btn-outline" :data-test="`fix-choose-${i}`" @click="choose(c)">Use this&hellip;</button>
        </li>
      </ul>
      <p v-if="suggestion.candidates.length && suggestion.note" class="text-xs opacity-80" data-test="fix-note">{{ suggestion.note }}</p>
    </template>

    <template v-else-if="chosen">
      <p class="text-sm" data-test="fix-chosen">{{ chosen.description }} <span class="badge badge-sm" :class="chosen.label === 'widening' ? 'badge-warning' : 'badge-ghost'">{{ LABEL_TEXT[chosen.label] ?? chosen.label }}</span></p>
      <p v-if="edited" class="text-xs text-warning" data-test="fix-edited">You changed the suggested rule, so it is no longer the checked fix. The diff still validates it before anything is saved.</p>
      <div v-for="(item, i) in items" :key="i" class="rounded-lg border border-base-300 p-3 space-y-2" :data-test="`fix-op-${i}`">
        <p class="text-xs font-medium">{{ opText(item.op) }}</p>
        <template v-if="item.draft">
          <pre v-if="item.draft.readOnly" class="text-xs overflow-x-auto">{{ JSON.stringify(item.draft.original, null, 2) }}</pre>
          <RuleForm v-else v-model="item.draft.form" :problems="problemsFor(i)" :disabled="done" :test-prefix="`fix-rule-${i}`" />
        </template>
      </div>
      <p v-if="unsafePaths.length" role="alert" class="text-xs text-error" data-test="fix-unsafe">This change holds a number the browser cannot keep exactly ({{ unsafePaths.join(', ') }}), so saving it from here would change it. Apply it with <code>mcpproxy policy suggest --from {{ decisionId }} --apply {{ chosenNumber }}</code> instead.</p>
      <p v-if="formProblems.length" role="alert" class="text-xs text-error" data-test="fix-problems">Fix the marked fields first.</p>
      <p v-if="result" :role="resultKind === 'error' ? 'alert' : 'status'" class="text-sm" :class="resultKind === 'error' ? 'text-error' : resultKind === 'warning' ? 'text-warning' : 'text-success'" data-test="fix-result">{{ result }}</p>
      <ul v-if="resultIssues.length" class="text-xs text-error list-disc list-inside" data-test="fix-result-issues">
        <li v-for="(issue, k) in resultIssues" :key="k"><code>{{ issue.path || '/' }}</code> {{ issue.message }}</li>
      </ul>
    </template>

    <template #actions>
      <button type="button" class="btn btn-ghost btn-sm" data-test="fix-close" @click="close">{{ done ? 'Close' : 'Cancel' }}</button>
      <button v-if="chosen && !done" type="button" class="btn btn-ghost btn-sm" data-test="fix-back" @click="back">Other changes</button>
      <button v-if="conflict" type="button" class="btn btn-sm" data-test="fix-reload" @click="reload">Suggest again</button>
      <button v-if="chosen && !done && !conflict" type="button" class="btn btn-primary btn-sm" :disabled="unsafePaths.length > 0 || reviewing" data-test="fix-review" @click="review">Review and save&hellip;</button>
    </template>
  </BaseDialog>

  <PolicyDiffDialog
    :open="diffOpen"
    :candidate="null"
    :ops="reviewOps"
    :base="suggestion?.base ?? 0"
    :before="before"
    :after="after"
    :busy="saving"
    title="Review the fix"
    diff-heading="The rules before and after"
    @close="diffOpen = false"
    @reload="reloadFromDiff"
    @confirm="save"
  />
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import api from '@/services/api'
import type { ApiError } from '@/services/api'
import BaseDialog from '@/components/BaseDialog.vue'
import RuleForm from '@/components/policy/RuleForm.vue'
import PolicyDiffDialog from '@/components/policy/PolicyDiffDialog.vue'
import { describeError } from '@/utils/profiles'
import { conflictText, LABEL_TEXT, proposalText, savePolicyOps } from '@/utils/policySave'
import { draftToRule, ruleToDraft, unsafeIntegerPaths, type FormProblem, type RuleDraft } from '@/utils/policyRules'
import type { PolicyCandidate, PolicyIssue, PolicyRule, PolicyRuleOp, PolicySuggestion } from '@/types/policy'

// Spec 149 T124 / FR-046: "Fix this" on a refused call. The candidates come
// from POST /policy/suggest (each checked by the server against the whole
// access evaluation). The chosen one opens in the rule form already filled in
// and is saved through the normal path: the diff and the backup notice first,
// then PATCH /policy/rules with the suggestion's base revision in If-Match.
// A widening change from a caller who may only propose becomes a proposal.
const props = defineProps<{ open: boolean; decisionId: string }>()
const emit = defineEmits<{ (e: 'close'): void; (e: 'applied'): void }>()

interface OpItem { op: PolicyRuleOp; draft: RuleDraft | null; start: string }

const loading = ref(false)
const loadError = ref('')
const suggestion = ref<PolicySuggestion | null>(null)
const chosen = ref<PolicyCandidate | null>(null)
const items = ref<OpItem[]>([])
const formProblems = ref<FormProblem[]>([])
const diffOpen = ref(false)
const reviewOps = ref<PolicyRuleOp[] | null>(null)
const before = ref<Record<string, PolicyRule | null>>({})
const after = ref<Record<string, PolicyRule | null>>({})
const saving = ref(false)
const done = ref(false)
const conflict = ref(false)
const result = ref('')
const resultKind = ref<'ok' | 'warning' | 'error'>('ok')
const resultIssues = ref<PolicyIssue[]>([])
let ticket = 0
const reviewing = ref(false)
let reviewTicket = 0

async function load() {
  const mine = ++ticket
  loading.value = true
  loadError.value = ''
  suggestion.value = null
  back()
  try {
    const s = await api.suggestPolicy(props.decisionId)
    if (mine === ticket) suggestion.value = { ...s, candidates: s.candidates ?? [] }
  } catch (err) {
    if (mine !== ticket) return
    if ((err as ApiError)?.status === 404) suggestion.value = { decision_id: props.decisionId, base: 0, candidates: [], note: 'there is no fix for this refusal (it was not refused by a rule you can change, or the row is no longer stored)' }
    else loadError.value = describeError(err, 'Could not ask for a fix')
  } finally {
    if (mine === ticket) loading.value = false
  }
}
watch(() => [props.open, props.decisionId] as const, ([open]) => { if (open) void load() }, { immediate: true })

function back() {
  reviewTicket++
  reviewing.value = false
  chosen.value = null
  items.value = []
  formProblems.value = []
  result.value = ''
  resultIssues.value = []
  done.value = false
  conflict.value = false
}

// The CLI's --apply takes the candidate's 1-based number.
const chosenNumber = computed(() => (chosen.value && suggestion.value ? suggestion.value.candidates.indexOf(chosen.value) + 1 : 1))

function choose(c: PolicyCandidate) {
  chosen.value = c
  items.value = c.ops.map(op => {
    const draft = op.rule ? ruleToDraft(op.rule) : null
    return { op, draft, start: draft ? JSON.stringify(draft.form) : '' }
  })
}

// JSON.parse has already rounded an integer beyond ±(2^53 − 1): a patch from
// here would write the rounded value, unseen in the diff (review round 1).
const unsafePaths = computed(() => items.value.flatMap((it, i) => (it.op.rule ? unsafeIntegerPaths(it.op.rule).map(p => `ops/${i}/rule${p}`) : [])))

const edited = computed(() => items.value.some(it => it.draft && !it.draft.readOnly && JSON.stringify(it.draft.form) !== it.start))

function problemsFor(i: number): FormProblem[] {
  const prefix = `ops.${i}.`
  return formProblems.value.filter(p => p.field.startsWith(prefix)).map(p => ({ field: p.field.slice(prefix.length), message: p.message }))
}

function opText(op: PolicyRuleOp): string {
  if (op.op === 'remove') return `Remove rule ${op.id} from profile ${op.profile}`
  if (op.op === 'add') return `Add rule ${op.id} to profile ${op.profile}`
  return `Change rule ${op.id} in profile ${op.profile}`
}

function buildOps(): PolicyRuleOp[] | null {
  const problems: FormProblem[] = []
  const ops = items.value.map((it, i) => {
    if (!it.draft) return it.op
    const local: FormProblem[] = []
    const rule = draftToRule(it.draft, local)
    problems.push(...local.map(p => ({ field: `ops.${i}.${p.field}`, message: p.message })))
    // An added rule is sent under the id it has in the form; a changed rule
    // keeps the id the server named (the op addresses the rule by it).
    if (it.op.op === 'add') return { ...it.op, id: rule.id, rule }
    if (rule.id !== it.op.id) problems.push({ field: `ops.${i}.id`, message: `This change edits rule ${it.op.id}; its id cannot be changed here.` })
    return { ...it.op, rule }
  })
  formProblems.value = problems
  return problems.length ? null : ops
}

async function review() {
  const ops = buildOps()
  if (!ops) return
  const mine = ++reviewTicket
  reviewing.value = true
  result.value = ''
  resultIssues.value = []
  const b: Record<string, PolicyRule | null> = {}
  const a: Record<string, PolicyRule | null> = {}
  await Promise.all(ops.map(async op => {
    const key = `${op.profile}/${op.id}`
    a[key] = op.op === 'remove' ? null : op.rule ?? null
    if (op.op === 'add') { b[key] = null; return }
    try {
      b[key] = (await api.getPolicyRule(op.profile, op.id))?.rule ?? null
    } catch {
      b[key] = null
    }
  }))
  // Cancelled, or another candidate chosen, while the rules were read: the
  // review in flight (if any) owns the busy flag.
  if (mine !== reviewTicket) return
  reviewing.value = false
  if (!chosen.value) return
  before.value = b
  after.value = a
  reviewOps.value = ops
  diffOpen.value = true
}

async function save() {
  if (!reviewOps.value || !suggestion.value) return
  saving.value = true
  try {
    const r = await savePolicyOps(reviewOps.value, suggestion.value.base, { decision_id: props.decisionId })
    diffOpen.value = false
    resultIssues.value = []
    switch (r.kind) {
      case 'applied':
        done.value = true
        resultKind.value = 'ok'
        result.value = r.noChange ? 'Nothing changed: the policy already reads like this.' : `Saved as policy revision ${r.revision?.id ?? '?'}. Retry the call to check it now passes.`
        emit('applied')
        break
      case 'proposal':
        done.value = true
        resultKind.value = 'warning'
        result.value = proposalText(r.proposal)
        emit('applied')
        break
      case 'conflict':
        conflict.value = true
        resultKind.value = 'error'
        result.value = `${conflictText(r.current)} Ask for the fix again to get one made against the current policy.`
        break
      case 'invalid':
        resultKind.value = 'error'
        result.value = 'The change would make the policy invalid; nothing was saved.'
        resultIssues.value = r.errors
        break
      default:
        resultKind.value = 'error'
        result.value = describeError(r.error, 'The change was refused')
    }
  } finally {
    saving.value = false
  }
}

function reloadFromDiff() {
  diffOpen.value = false
  void load()
}
function reload() { void load() }

function close() {
  reviewTicket++
  diffOpen.value = false
  emit('close')
}
</script>
