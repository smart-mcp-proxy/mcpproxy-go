<template>
  <section class="space-y-2" aria-labelledby="policy-proposals-heading" data-test="policy-proposals">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <h2 id="policy-proposals-heading" class="text-xl font-semibold">Proposals <span v-if="open.length" class="badge badge-warning align-middle" data-test="policy-proposals-count">{{ open.length }}</span></h2>
      <label class="label cursor-pointer gap-2 py-0">
        <input v-model="showClosed" type="checkbox" class="checkbox checkbox-xs" data-test="policy-proposals-show-closed" />
        <span class="label-text text-sm">Show approved and rejected</span>
      </label>
    </div>
    <p class="text-sm opacity-70">An agent whose profile may propose changes, or a change that widens access, waits here for an administrator.</p>
    <p v-if="loading && !proposals.length" class="text-sm" aria-busy="true"><span class="loading loading-spinner loading-xs" /> Loading&hellip;</p>
    <p v-else-if="error" role="alert" class="text-sm text-error" data-test="policy-proposals-error">{{ error }}</p>
    <p v-if="result" :role="resultKind === 'error' ? 'alert' : 'status'" class="text-sm" :class="resultKind === 'error' ? 'text-error' : resultKind === 'warning' ? 'text-warning' : 'text-success'" data-test="policy-proposals-result">{{ result }}</p>
    <p v-if="linkMissing" role="status" class="text-sm text-warning" data-test="policy-proposal-link-missing">Proposal {{ linkMissing }} is not in the list: it may have been removed when the policy history was trimmed.</p>
    <p v-if="!loading && !error && !shown.length" class="text-sm opacity-70" data-test="policy-proposals-empty">{{ showClosed ? 'No proposals.' : 'No pending proposals.' }}</p>
    <ul class="space-y-2">
      <li v-for="p in shown" :key="p.id" class="rounded-lg border border-base-300" :data-test="`policy-proposal-${p.id}`">
        <div class="flex flex-wrap items-center gap-2 px-3 py-2 text-sm">
          <code class="text-xs font-semibold">{{ p.id }}</code>
          <span class="badge badge-sm" :class="stateClass(p.state)" :data-test="`policy-proposal-state-${p.id}`">{{ p.state }}</span>
          <span v-if="p.label" class="badge badge-sm" :class="p.label === 'widening' ? 'badge-warning' : 'badge-ghost'">{{ LABEL_TEXT[p.label] ?? p.label }}</span>
          <span data-test="policy-proposal-proposer">from {{ proposer(p) }}</span>
          <span v-if="p.proposer_revoked" class="badge badge-error badge-sm">credential revoked</span>
          <span class="opacity-80">· {{ p.door }} · {{ when(p.created) }}</span>
          <span class="flex-1" />
          <button type="button" class="btn btn-ghost btn-xs" :aria-expanded="reviewId === p.id ? 'true' : 'false'" :data-test="`policy-proposal-review-${p.id}`" @click="toggleReview(p.id)">{{ reviewId === p.id ? 'Close' : p.state === 'pending' || p.state === 'stale' ? 'Review' : 'Details' }}</button>
        </div>
        <p v-if="p.reason" class="px-3 pb-1 text-sm">&ldquo;{{ p.reason }}&rdquo;</p>
        <p v-if="summaryText(p.summary)" class="px-3 pb-2 text-xs opacity-80">{{ summaryText(p.summary) }}</p>
        <div v-if="reviewId === p.id" class="border-t border-base-300 px-3 py-3 space-y-2" :data-test="`policy-proposal-body-${p.id}`">
          <p v-if="detailLoading" aria-busy="true"><span class="loading loading-spinner loading-xs" /></p>
          <p v-else-if="detailError" role="alert" class="text-sm text-error">{{ detailError }}</p>
          <template v-else-if="detail">
            <p class="text-xs opacity-80">Made against revision {{ detail.base }}<template v-if="detail.whole_document"> as a whole document</template>.<template v-if="detail.state === 'stale'"> The policy changed since: approve is refused until it is rebased onto the current revision.</template></p>
            <ul v-if="detail.changes?.length" class="list-disc list-inside text-xs" :data-test="`policy-proposal-changes-${p.id}`">
              <li v-for="(c, i) in detail.changes" :key="i">{{ c.op }} {{ c.kind }} <code>{{ c.path }}</code></li>
            </ul>
            <p v-if="detail.whole_document" class="text-xs text-warning" :data-test="`policy-proposal-whole-${p.id}`">This proposal replaces the whole document. This version lists only the places it changes, not the proposed values; review them with the proposer before approving.</p>
            <details v-if="detail.ops?.length" class="text-xs" open>
              <summary class="cursor-pointer font-medium">Rule operations</summary>
              <pre class="overflow-x-auto mt-1" :data-test="`policy-proposal-ops-${p.id}`">{{ JSON.stringify(detail.ops, null, 2) }}</pre>
            </details>
            <template v-if="detail.state === 'pending' || detail.state === 'stale'">
              <p class="text-xs opacity-80" data-test="policy-proposal-backup">Approving writes a new revision of the policy file; revision {{ head }} stays in the history (the last 50 are kept) and can be rolled back.</p>
              <div class="flex flex-wrap items-end gap-2">
                <button v-if="detail.state === 'pending'" type="button" class="btn btn-primary btn-sm" :disabled="busy" :data-test="`policy-proposal-approve-${p.id}`" @click="approve(p.id)">Approve</button>
                <button v-if="detail.state === 'stale' && !detail.whole_document" type="button" class="btn btn-outline btn-sm" :disabled="busy" :data-test="`policy-proposal-rebase-${p.id}`" @click="rebase(p.id)">Rebase onto revision {{ head }}</button>
                <label class="form-control">
                  <span class="label-text text-xs">Reason for rejecting (optional)</span>
                  <input v-model="rejectReason" maxlength="500" class="input input-bordered input-sm" :data-test="`policy-proposal-reject-reason-${p.id}`" />
                </label>
                <button type="button" class="btn btn-outline btn-error btn-sm" :disabled="busy" :data-test="`policy-proposal-reject-${p.id}`" @click="reject(p.id)">Reject</button>
              </div>
            </template>
            <p v-else-if="detail.applied" class="text-xs">Applied as revision {{ detail.applied }}.</p>
          </template>
        </div>
      </li>
    </ul>
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import api from '@/services/api'
import type { ApiError } from '@/services/api'
import { describeError } from '@/utils/profiles'
import { LABEL_TEXT, errorToResult, outcomeToResult, summaryText } from '@/utils/policySave'
import type { PolicyProposal } from '@/types/policy'

// Spec 149 T121 / FR-043: pending proposals with their diff and proposer, and
// Approve (If-Match = the head, which must equal the proposal's base), Reject
// and Rebase. The diff and the backup notice sit above the Approve button.
// openProposal (Spec 149 T124): a proposal id from a link (?proposal=): its
// review opens once, closed proposals included.
const props = withDefaults(defineProps<{ head: number; refreshKey?: number; openProposal?: string }>(), { refreshKey: 0, openProposal: '' })
const emit = defineEmits<{ (e: 'changed'): void; (e: 'count', n: number): void }>()

const proposals = ref<PolicyProposal[]>([])
const loading = ref(false)
const error = ref('')
const showClosed = ref(false)
const reviewId = ref<string | null>(null)
const detail = ref<PolicyProposal | null>(null)
const detailLoading = ref(false)
const detailError = ref('')
const rejectReason = ref('')
const busy = ref(false)
const result = ref('')
const resultKind = ref<'ok' | 'warning' | 'error'>('ok')

const open = computed(() => proposals.value.filter(p => p.state === 'pending' || p.state === 'stale'))
const shown = computed(() => (showClosed.value ? proposals.value : open.value))
watch(open, list => emit('count', list.length))

function when(t: string): string {
  const d = new Date(t)
  return Number.isNaN(d.getTime()) ? t : d.toLocaleString()
}
function proposer(p: PolicyProposal): string {
  return [p.proposer_kind, p.proposer_name].filter(Boolean).join(' ') || 'unknown'
}
function stateClass(state: string): string {
  if (state === 'pending') return 'badge-warning'
  if (state === 'approved') return 'badge-success'
  if (state === 'rejected') return 'badge-error'
  return 'badge-ghost'
}

async function load() {
  loading.value = true
  error.value = ''
  try {
    proposals.value = (await api.listPolicyProposals()).proposals ?? []
  } catch (err) {
    error.value = describeError(err, 'Failed to load the proposals')
  } finally {
    loading.value = false
  }
}

async function loadDetail(id: string) {
  detail.value = null
  detailError.value = ''
  detailLoading.value = true
  try {
    const d = await api.getPolicyProposal(id)
    if (reviewId.value === id) detail.value = d
  } catch (err) {
    if (reviewId.value === id) detailError.value = describeError(err, 'Failed to load the proposal')
  } finally {
    detailLoading.value = false
  }
}

function toggleReview(id: string) {
  if (reviewId.value === id) { reviewId.value = null; return }
  reviewId.value = id
  rejectReason.value = ''
  void loadDetail(id)
}

async function after(message: string, kind: 'ok' | 'warning' | 'error', changed: boolean) {
  result.value = message
  resultKind.value = kind
  if (changed) emit('changed')
  await load()
  if (reviewId.value) await loadDetail(reviewId.value)
}

async function approve(id: string) {
  busy.value = true
  try {
    // If-Match is the base of the proposal as reviewed here: approving after the
    // policy moved (or the proposal was rebased) is refused, never applied unseen.
    const base = detail.value?.id === id ? detail.value.base : null
    if (base === null) return
    const r = outcomeToResult(await api.approvePolicyProposal(id, base))
    await after(r.kind === 'applied' ? `Approved ${id}: the policy is now revision ${r.revision?.id ?? ''}.` : `Approved ${id}.`, 'ok', true)
  } catch (err) {
    const r = errorToResult(err)
    if (r.kind === 'conflict') await after(`${r.message}. Rebase it onto the current revision, or reload.`, 'warning', true)
    else if (r.kind === 'invalid') await after(`${r.message}: ${r.errors.map(e => e.message).join('; ')}`, 'error', false)
    else await after(describeError((r as { error: ApiError }).error, 'The approval was refused'), 'error', false)
  } finally {
    busy.value = false
  }
}

async function reject(id: string) {
  busy.value = true
  try {
    await api.rejectPolicyProposal(id, rejectReason.value.trim())
    await after(`Rejected ${id}.`, 'ok', false)
  } catch (err) {
    await after(describeError(err, 'The rejection was refused'), 'error', false)
  } finally {
    busy.value = false
  }
}

async function rebase(id: string) {
  busy.value = true
  try {
    const p = await api.rebasePolicyProposal(id)
    await after(`Rebased ${id} onto revision ${p.base}; review it again before approving.`, 'ok', false)
  } catch (err) {
    const e = err as ApiError
    const issues = e.errors?.length ? `: ${e.errors.map(i => i.message).join('; ')}` : ''
    await after(`${describeError(err, 'The rebase was refused')}${issues}`, 'error', false)
  } finally {
    busy.value = false
  }
}

const linkMissing = ref('')
let openedFromLink = ''
function openLinked() {
  const id = props.openProposal
  // A failed list says nothing: the link is tried again after a reload.
  if (!id || openedFromLink === id || error.value) return
  openedFromLink = id
  const p = proposals.value.find(x => x.id === id)
  if (!p) { linkMissing.value = id; return }
  linkMissing.value = ''
  if (p.state !== 'pending' && p.state !== 'stale') showClosed.value = true
  if (reviewId.value !== id) toggleReview(id)
}
onMounted(async () => { await load(); openLinked() })
watch(() => props.openProposal, () => { if (!loading.value) openLinked() })
watch(() => [props.refreshKey, props.head], () => {
  void load().then(openLinked)
  // The open review follows the proposal (a rebase changes its base and diff).
  if (reviewId.value) void loadDetail(reviewId.value)
})
</script>
