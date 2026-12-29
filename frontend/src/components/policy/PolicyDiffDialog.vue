<template>
  <BaseDialog :open="open" :title="dialogTitle" test-id="policy-diff-dialog" wide @close="emit('close')">
    <p v-if="loading" class="flex items-center gap-2 text-sm" aria-busy="true" data-test="policy-diff-loading"><span class="loading loading-spinner loading-sm" /> {{ $t('policy.policyDiff.working') }}</p>
    <div v-else-if="loadError" role="alert" class="alert alert-error text-sm" data-test="policy-diff-error">{{ loadError }}</div>
    <template v-else-if="preview">
      <div v-if="preview.stale" role="alert" class="alert alert-warning text-sm flex flex-wrap items-center gap-2" data-test="policy-diff-stale">
        <span>{{ $t('policy.policyDiff.stale', { base, baseRevision: preview.view.base_revision }) }}</span>
        <button type="button" class="btn btn-sm" data-test="policy-diff-reload" @click="emit('reload')">{{ $t('policy.policyDiff.reload') }}</button>
      </div>

      <div class="flex flex-wrap items-center gap-2 text-sm" data-test="policy-diff-label">
        <span v-if="preview.view.label" class="badge" :class="preview.view.label === 'widening' ? 'badge-warning' : 'badge-ghost'">{{ LABEL_TEXT[preview.view.label] ?? preview.view.label }}</span>
        <span v-if="preview.view.guard_changed" class="badge badge-ghost">{{ $t('policy.policyDiff.guardChanged') }}</span>
        <span v-if="!changes.length" data-test="policy-diff-nochange">{{ $t('policy.policyDiff.noChange') }}</span>
      </div>

      <ul v-if="changes.length" class="text-sm list-disc list-inside" data-test="policy-diff-changes">
        <li v-for="(c, i) in changes" :key="i">{{ changeText(c) }}</li>
      </ul>

      <div v-if="!preview.view.valid" role="alert" class="alert alert-error text-sm block" data-test="policy-diff-invalid">
        <p class="font-medium">{{ $t('policy.policyDiff.invalid') }}</p>
        <ul class="list-disc list-inside">
          <li v-for="(issue, i) in preview.view.errors" :key="i"><code class="text-xs">{{ issue.path || '/' }}</code> {{ issue.message }}</li>
        </ul>
      </div>
      <div v-if="preview.view.warnings?.length" role="status" class="alert alert-warning text-sm block" data-test="policy-diff-warnings">
        <ul class="list-disc list-inside">
          <li v-for="(issue, i) in preview.view.warnings" :key="i">{{ issue.message }}</li>
        </ul>
      </div>

      <details v-if="diffLines" class="rounded-box border border-base-300" open data-test="policy-diff-lines">
        <summary class="cursor-pointer px-3 py-2 text-sm font-medium">{{ diffHeading }}</summary>
        <pre class="text-xs overflow-x-auto px-3 pb-3 leading-5"><span v-for="(line, i) in diffLines" :key="i" class="block whitespace-pre" :class="lineClass(line.op)">{{ line.op === '…' ? `  … ${line.text}` : `${line.op} ${line.text}` }}</span></pre>
      </details>
    </template>

    <!-- FR-041: the backup notice sits above the confirm button. -->
    <p class="text-xs opacity-80" data-test="policy-diff-backup">
      {{ backupText }}
    </p>

    <template #actions>
      <button type="button" class="btn btn-ghost btn-sm" data-test="policy-diff-cancel" @click="emit('close')">{{ $t('policy.policyDiff.cancel') }}</button>
      <button type="button" class="btn btn-primary btn-sm" :disabled="!canConfirm" data-test="policy-diff-confirm" @click="emit('confirm')">
        <span v-if="busy" class="loading loading-spinner loading-xs" />
        {{ confirmLabel }}
      </button>
    </template>
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import BaseDialog from '@/components/BaseDialog.vue'
import { describeError } from '@/utils/profiles'
import { lineDiff, stableJSON, withContext } from '@/utils/lineDiff'
import { LABEL_TEXT, previewPolicyDocument, previewPolicyOps, type PolicyPreview } from '@/utils/policySave'
import type { PolicyChange, PolicyDocument, PolicyRuleOp } from '@/types/policy'

// Spec 149 FR-041: a policy write is shown before it is sent. The dialog asks
// the server for the diff of the candidate against the head (labelled
// narrowing / widening, validation errors and warnings), shows the line diff
// of what changes, and the backup notice, all above the confirm button. A head
// that moved since `base` is reported here, before a doomed write.
const props = withDefaults(defineProps<{
  open: boolean
  candidate: PolicyDocument | null
  // Per-rule ops in place of a whole document (Fix this, FR-046): diffed
  // with POST /policy/diff {ops} against the head.
  ops?: PolicyRuleOp[] | null
  base: number
  // What the line diff compares; defaults to the whole documents.
  before?: unknown
  after?: unknown
  title?: string
  confirmLabel?: string
  busy?: boolean
  diffHeading?: string
}>(), { ops: null, confirmLabel: 'Save', busy: false, diffHeading: 'What changes' })
const emit = defineEmits<{ (e: 'close'): void; (e: 'confirm'): void; (e: 'reload'): void }>()

const { t } = useI18n()
const dialogTitle = computed(() => props.title ?? t('policy.policyDiff.reviewTitle'))

const loading = ref(false)
const loadError = ref('')
const preview = ref<PolicyPreview | null>(null)
let ticket = 0

async function load() {
  const mine = ++ticket
  preview.value = null
  loadError.value = ''
  if (!props.candidate && !props.ops?.length) return
  loading.value = true
  try {
    const p = props.candidate ? await previewPolicyDocument(props.candidate, props.base) : await previewPolicyOps(props.ops ?? [], props.base)
    if (mine === ticket) preview.value = p
  } catch (err) {
    if (mine === ticket) loadError.value = describeError(err, 'Could not compare the change with the policy in force')
  } finally {
    if (mine === ticket) loading.value = false
  }
}
watch(() => [props.open, props.candidate, props.ops] as const, ([open]) => { if (open) void load() }, { immediate: true })

const changes = computed<PolicyChange[]>(() => preview.value?.view.changes ?? [])
const canConfirm = computed(() => Boolean(preview.value && preview.value.view.valid && !preview.value.stale && !props.busy && changes.value.length))

const diffLines = computed(() => {
  const before = stableJSON(props.before)
  const after = stableJSON(props.after ?? props.candidate)
  const lines = lineDiff(before, after)
  if (!lines || !lines.some(l => l.op !== ' ')) return null
  return withContext(lines)
})

const backupText = computed(() =>
  `Saving writes a new revision of the policy file. Revision ${props.base} stays in the history (the last 50 revisions are kept), so you can roll back to it from Policy history on the Profiles page.`)

function lineClass(op: string): string {
  if (op === '+') return 'bg-success/15'
  if (op === '-') return 'bg-error/15'
  if (op === '…') return 'opacity-70 italic'
  return ''
}

const OPS: Record<string, string> = { add: 'Adds', remove: 'Removes', replace: 'Changes', change: 'Changes' }
function changeText(c: PolicyChange): string {
  const verb = OPS[c.op] ?? c.op
  switch (c.kind) {
    case 'rule': return `${verb} rule ${c.rule_id} in profile ${c.profile}`
    case 'profile': return `${verb} profile ${c.profile}`
    case 'profile_field': return `${verb} ${c.field} of profile ${c.profile}`
    case 'binding': return `${verb} the binding of ${c.subject}`
    case 'requires': return `${verb} the features the policy requires`
    case 'version': return `${verb} the document version`
    default: return `${verb} ${c.path}`
  }
}
</script>
