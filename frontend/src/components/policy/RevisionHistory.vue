<template>
  <section class="space-y-2" aria-labelledby="policy-history-heading" data-test="policy-history">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <h2 id="policy-history-heading" class="text-xl font-semibold">Policy history</h2>
      <button type="button" class="btn btn-ghost btn-xs" data-test="policy-history-refresh" @click="refresh">Refresh</button>
    </div>
    <p class="text-sm opacity-70">Every change to the policy is a revision; the last 50 are kept. Roll back to make an earlier one current again (that is a new revision too).</p>
    <p v-if="loading && !revisions.length" class="text-sm" aria-busy="true" data-test="policy-history-loading"><span class="loading loading-spinner loading-xs" /> Loading&hellip;</p>
    <p v-else-if="error" role="alert" class="text-sm text-error" data-test="policy-history-error">{{ error }}</p>
    <p v-if="result" :role="resultKind === 'error' ? 'alert' : 'status'" class="text-sm" :class="resultKind === 'error' ? 'text-error' : resultKind === 'warning' ? 'text-warning' : 'text-success'" data-test="policy-history-result">{{ result }}</p>
    <p v-if="linkMissing" role="status" class="text-sm text-warning" data-test="policy-revision-link-missing">Revision {{ linkMissing }} is no longer kept (the last 50 revisions are), so its diff cannot be shown.</p>
    <ul v-if="revisions.length" class="space-y-2">
      <li v-for="rev in revisions" :key="rev.id" class="rounded-lg border border-base-300" :data-test="`policy-revision-${rev.id}`">
        <div class="flex flex-wrap items-center gap-2 px-3 py-2 text-sm">
          <span class="font-semibold">Revision {{ rev.id }}</span>
          <span v-if="rev.id === head" class="badge badge-primary badge-sm" data-test="policy-revision-current">current</span>
          <span v-if="rev.label" class="badge badge-sm" :class="rev.label === 'widening' ? 'badge-warning' : 'badge-ghost'">{{ LABEL_TEXT[rev.label] ?? rev.label }}</span>
          <span class="opacity-80">{{ when(rev.time) }}</span>
          <span class="opacity-80">· {{ rev.source }}<template v-if="rev.actor?.name"> by {{ rev.actor.name }}</template><template v-else-if="rev.actor?.kind"> by {{ rev.actor.kind }}</template></span>
          <span class="flex-1" />
          <button type="button" class="btn btn-ghost btn-xs" :aria-expanded="openId === rev.id ? 'true' : 'false'" :data-test="`policy-revision-diff-${rev.id}`" @click="toggleDiff(rev.id)">{{ openId === rev.id ? 'Hide' : 'Diff' }}</button>
          <button type="button" class="btn btn-ghost btn-xs" :data-test="`policy-revision-source-${rev.id}`" @click="toggleSource(rev.id)">{{ sourceId === rev.id ? 'Hide source' : 'Source' }}</button>
          <button v-if="rev.id !== head && editable" type="button" class="btn btn-outline btn-xs" :data-test="`policy-revision-rollback-${rev.id}`" @click="startRollback(rev.id)">Roll back to this&hellip;</button>
        </div>
        <p v-if="summaryText(rev.summary)" class="px-3 pb-2 text-xs opacity-80">{{ summaryText(rev.summary) }}</p>
        <div v-if="openId === rev.id" class="border-t border-base-300 px-3 py-2 text-sm" :data-test="`policy-revision-diff-body-${rev.id}`">
          <p v-if="diffLoading" aria-busy="true"><span class="loading loading-spinner loading-xs" /></p>
          <p v-else-if="diffError" role="alert" class="text-error">{{ diffError }}</p>
          <template v-else-if="diff">
            <p v-if="!diff.base_kept" class="text-xs opacity-80">Its base revision {{ diff.base }} is no longer kept; this is the summary stored with it.</p>
            <p v-else class="text-xs opacity-80">Compared with revision {{ diff.base || 'none (the first revision)' }}.</p>
            <ul v-if="diff.changes?.length" class="list-disc list-inside text-xs">
              <li v-for="(c, i) in diff.changes" :key="i">{{ c.op }} {{ c.kind }} <code>{{ c.path }}</code></li>
            </ul>
            <p v-else class="text-xs">{{ summaryText(diff.summary) || 'No change.' }}</p>
          </template>
        </div>
        <div v-if="sourceId === rev.id" class="border-t border-base-300 p-2">
          <p v-if="sourceError" role="alert" class="text-sm text-error">{{ sourceError }}</p>
          <PolicySource v-else-if="sourceText" :source="sourceText" :caption="`policy.yaml — revision ${rev.id}`" :test-id="`policy-revision-yaml-${rev.id}`" />
        </div>
      </li>
    </ul>
    <p v-else-if="!loading && !error" class="text-sm opacity-70" data-test="policy-history-empty">No revisions yet.</p>

    <PolicyDiffDialog
      :open="rollbackTo !== null"
      :candidate="rollbackDoc"
      :base="rollbackBase"
      :before="rollbackBefore"
      :after="rollbackDoc"
      :title="`Roll back to revision ${rollbackTo}?`"
      confirm-label="Roll back"
      diff-heading="The whole policy, now and after the rollback"
      :busy="rolling"
      @close="rollbackTo = null"
      @confirm="confirmRollback"
      @reload="rollbackTo = null; emit('changed')"
    />
  </section>
</template>

<script setup lang="ts">
import { onMounted, ref, watch } from 'vue'
import api from '@/services/api'
import PolicySource from './PolicySource.vue'
import PolicyDiffDialog from './PolicyDiffDialog.vue'
import { describeError } from '@/utils/profiles'
import { LABEL_TEXT, conflictText, rollbackPolicyTo, summaryText } from '@/utils/policySave'
import type { PolicyDocument, PolicyRevision, PolicyRevisionDiff } from '@/types/policy'

// Spec 149 T121 / FR-043: the revision history with its diffs, source and
// rollback. A rollback is shown as a diff of the whole document (now → the
// chosen revision) with the backup notice before it is sent, and carries the
// head revision in If-Match.
const props = withDefaults(defineProps<{
  head: number
  headDocument?: PolicyDocument | null
  editable?: boolean
  // Bumped by the page when the policy changed (SSE), to reload the list.
  refreshKey?: number
  // Spec 149 T124: a revision from a link (?revision=N): its diff opens once.
  openRevision?: number
}>(), { headDocument: null, editable: true, refreshKey: 0, openRevision: 0 })
const emit = defineEmits<{ (e: 'changed'): void }>()

const revisions = ref<PolicyRevision[]>([])
const loading = ref(false)
const error = ref('')
const openId = ref<number | null>(null)
const diff = ref<PolicyRevisionDiff | null>(null)
const diffLoading = ref(false)
const diffError = ref('')
const sourceId = ref<number | null>(null)
const sourceText = ref('')
const sourceError = ref('')
const rollbackTo = ref<number | null>(null)
const rollbackDoc = ref<PolicyDocument | null>(null)
// The head the rollback diff was opened against: the write carries it, so a
// change committed while the dialog is open is a conflict, not undone unseen.
const rollbackBase = ref(0)
const rollbackBefore = ref<PolicyDocument | null>(null)
const rolling = ref(false)
const result = ref('')
const resultKind = ref<'ok' | 'warning' | 'error'>('ok')

function when(t: string): string {
  const d = new Date(t)
  return Number.isNaN(d.getTime()) ? t : d.toLocaleString()
}

async function load() {
  loading.value = true
  error.value = ''
  try {
    revisions.value = (await api.listPolicyRevisions()).revisions ?? []
  } catch (err) {
    error.value = describeError(err, 'Failed to load the policy history')
  } finally {
    loading.value = false
  }
}

async function toggleDiff(id: number) {
  if (openId.value === id) { openId.value = null; return }
  openId.value = id
  diff.value = null
  diffError.value = ''
  diffLoading.value = true
  try {
    const d = await api.getPolicyRevisionDiff(id)
    if (openId.value === id) diff.value = d
  } catch (err) {
    if (openId.value === id) diffError.value = describeError(err, 'Failed to load the diff')
  } finally {
    diffLoading.value = false
  }
}

async function toggleSource(id: number) {
  if (sourceId.value === id) { sourceId.value = null; return }
  sourceId.value = id
  sourceText.value = ''
  sourceError.value = ''
  try {
    const data = await api.getPolicy({ revision: id })
    if (sourceId.value === id) sourceText.value = data.yaml ?? ''
  } catch (err) {
    if (sourceId.value === id) sourceError.value = describeError(err, 'Failed to load the source')
  }
}

async function startRollback(id: number) {
  result.value = ''
  const base = props.head
  const before = props.headDocument
  try {
    rollbackDoc.value = (await api.getPolicyRevision(id)).document
    rollbackBase.value = base
    rollbackBefore.value = before
    rollbackTo.value = id
  } catch (err) {
    resultKind.value = 'error'
    result.value = describeError(err, 'Failed to load the revision')
  }
}

async function confirmRollback() {
  const to = rollbackTo.value
  if (to === null || rolling.value) return
  rolling.value = true
  try {
    const r = await rollbackPolicyTo(to, rollbackBase.value)
    rollbackTo.value = null
    switch (r.kind) {
      case 'applied':
        resultKind.value = 'ok'
        result.value = r.noChange ? 'Nothing to roll back: the policy already matches that revision.' : `Rolled back to revision ${to}: the policy is now revision ${r.revision?.id ?? ''}.`
        emit('changed')
        await load()
        break
      case 'proposal':
        resultKind.value = 'warning'
        result.value = `Stored as proposal ${r.proposal.id}; it waits for approval.`
        break
      case 'conflict':
        resultKind.value = 'warning'
        result.value = conflictText(r.current)
        emit('changed')
        break
      case 'invalid':
        resultKind.value = 'error'
        result.value = `${r.message}: ${r.errors.map(e => e.message).join('; ')}`
        break
      case 'refused':
        resultKind.value = 'error'
        result.value = describeError(r.error, 'The rollback was refused')
        break
    }
  } finally {
    rolling.value = false
  }
}

let openedFromLink = 0
const linkMissing = ref(0)
async function openLinked() {
  const id = props.openRevision
  if (!id || openedFromLink === id || error.value) return
  openedFromLink = id
  if (!revisions.value.some(r => r.id === id)) { linkMissing.value = id; return }
  linkMissing.value = 0
  if (openId.value !== id) await toggleDiff(id)
  document.querySelector(`[data-test="policy-revision-${id}"]`)?.scrollIntoView?.({ block: 'nearest' })
}
// Refresh also retries a link a failed first load could not open.
async function refresh() { await load(); await openLinked() }
onMounted(refresh)
watch(() => [props.refreshKey, props.head], refresh)
watch(() => props.openRevision, () => { void openLinked() })
</script>
