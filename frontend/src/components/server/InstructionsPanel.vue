<template>
  <section class="space-y-4" data-test="instructions-panel">
    <div v-if="loading && !view" class="text-center py-8"><span class="loading loading-spinner"></span></div>
    <div v-else-if="error && !view" class="alert alert-error" data-test="instructions-error"><span v-text="error"></span><button type="button" class="btn btn-sm" @click="load()">{{ $t('common.actions.retry') }}</button></div>
    <template v-else-if="view">
      <header class="space-y-1">
        <div class="flex flex-wrap items-center gap-2">
          <h3 class="font-semibold text-lg">{{ $t('servers.instructions.title') }}</h3>
          <StateTag :tone="instructionsStatusTone(view.status)" data-test="instructions-status"><span v-text="instructionsStatusLabel(view.status)"></span></StateTag>
          <StateTag v-if="withheld" tone="review" data-test="instructions-withheld">{{ $t('servers.instructions.withheld') }}</StateTag>
        </div>
        <p class="text-sm text-base-content/70">{{ $t('servers.instructions.description') }}</p>
        <p class="text-sm font-medium" data-test="instructions-served" v-text="instructionsServedText(view)"></p>
        <p v-if="view.blocked && view.record_status && view.record_status !== 'approved'" class="text-xs text-base-content/70" data-test="instructions-record-status">{{ $t('servers.instructions.underneathBlock', { status: instructionsStatusLabel(view.record_status) }) }}</p>
      </header>

      <p v-if="notice" class="text-sm" :class="noticeKind === 'ok' ? 'text-success' : 'text-warning'" role="status" data-test="instructions-notice" v-text="notice"></p>
      <p v-if="error" class="text-sm text-error" role="alert" data-test="instructions-reload-error" v-text="error"></p>

      <!-- A text waiting for review: the newest handshake text, bound by its hash. -->
      <div v-if="approveHash" class="soft-banner-wrap tone-review rounded border p-3 space-y-3" data-test="instructions-held">
        <h4 class="font-medium">{{ heldHeading }}</h4>
        <p v-if="view.operator_review_required" class="text-sm" data-test="instructions-operator-required">{{ $t('servers.instructions.operatorRequired') }}</p>
        <InstructionsDiffView v-if="view.approved && view.current" :before="view.approved.text" :after="view.current.text" :before-label="$t('servers.instructions.diff.approvedLabel')" :after-label="$t('servers.instructions.diff.newLabel')" />
        <InstructionsText v-if="view.current" :text="view.current.text" test-id="instructions-current" />
        <p class="text-xs text-base-content/60">{{ $t('servers.instructions.hashLabel') }} <code v-text="hashPrefix(view.current?.hash)"></code> · {{ bytesText }}</p>
        <InstructionsScan :scan="currentScan" :title="$t('servers.instructions.currentScanTitle')" test-id="instructions-current-scan" />
        <div class="flex flex-wrap gap-2">
          <button type="button" class="btn btn-sm btn-primary" :disabled="busy" data-test="instructions-approve" @click="approve">{{ view.approved ? $t('servers.instructions.approveChange') : $t('servers.instructions.approveText') }}</button>
          <button v-if="!view.blocked" type="button" class="btn btn-sm btn-outline btn-error" :disabled="busy" data-test="instructions-block" @click="setBlocked(true)">{{ $t('servers.instructions.block') }}</button>
        </div>
      </div>

      <div v-else-if="view.status === 'unusable'" class="rounded border border-base-300 p-3 text-sm space-y-1" data-test="instructions-unusable">
        <p v-if="view.unusable_reason">{{ $t('servers.instructions.unusable.withReason', { reason: unusableReason, bytes: bytesText, hash: hashPrefix(view.current?.hash) }) }}</p>
        <p v-else>{{ $t('servers.instructions.unusable.withoutReason', { bytes: bytesText, hash: hashPrefix(view.current?.hash) }) }}</p>
      </div>
      <p v-else-if="view.status === 'absent'" class="text-sm text-base-content/70" data-test="instructions-absent">{{ $t('servers.instructions.absent') }}</p>

      <!-- The approved copy: what agents receive (unless blocked, withheld or the server is off). -->
      <div v-if="view.approved" class="rounded border border-base-300 p-3 space-y-2" data-test="instructions-approved">
        <h4 class="font-medium">{{ $t('servers.instructions.approvedText') }}</h4>
        <p class="text-xs text-base-content/60" data-test="instructions-approved-meta">
          {{ approvedMetaText }} · {{ $t('servers.instructions.hashLabel') }} <code v-text="hashPrefix(view.approved.hash)"></code>
        </p>
        <InstructionsText :text="view.approved.text" test-id="instructions-approved" />
        <InstructionsScan v-if="view.served_check && isAutomaticApproval(view.approved.approved_by)" :scan="view.served_check" :title="$t('servers.instructions.servedCheckTitle')" test-id="instructions-served-check" />
        <div v-if="withheld && !approveHash && view.current?.hash === view.approved.hash" class="flex flex-wrap gap-2">
          <!-- An operator approval of the same text makes the copy operator-approved, which the served-copy check does not withhold. -->
          <button type="button" class="btn btn-sm btn-primary" :disabled="busy" data-test="instructions-approve-withheld" @click="approveWithheld">{{ $t('servers.instructions.approveAnyway') }}</button>
        </div>
      </div>

      <!-- Spec 146 story 1a: the before-state of the last automatic approval. -->
      <details v-if="lastAutomaticChange" class="rounded border border-base-300 p-3" data-test="instructions-last-auto-change">
        <summary class="cursor-pointer text-sm font-medium">{{ $t('servers.instructions.lastAutoChange', { by: approvedByLabel(view.approved?.approved_by) }) }}</summary>
        <div class="mt-2"><InstructionsDiffView :before="lastAutomaticChange.before" :after="lastAutomaticChange.after" :before-label="$t('servers.instructions.diff.previouslyApproved')" :after-label="$t('servers.instructions.diff.approvedNow')" test-id="instructions-auto-diff" /></div>
      </details>

      <div v-if="view.status !== 'off'" class="flex flex-wrap gap-2" data-test="instructions-block-actions">
        <button v-if="view.blocked" type="button" class="btn btn-sm btn-outline" :disabled="busy" data-test="instructions-unblock" @click="setBlocked(false)">{{ $t('servers.instructions.unblock') }}</button>
        <button v-else-if="!approveHash && (view.approved || view.current)" type="button" class="btn btn-sm btn-outline btn-error" :disabled="busy" data-test="instructions-block-approved" @click="setBlocked(true)">{{ $t('servers.instructions.block') }}</button>
      </div>

      <details v-if="history.length > 1" class="text-sm" data-test="instructions-history">
        <summary class="cursor-pointer">{{ $t('servers.instructions.history', { total: history.length }) }}</summary>
        <ul class="mt-2 space-y-1">
          <li v-for="(h, i) in history" :key="`${h.hash}-${i}`" class="text-xs"><code v-text="hashPrefix(h.hash)"></code> · {{ approvedByLabel(h.approved_by) }}<span v-if="h.approved_at"> · <span v-text="formatDateTime(h.approved_at)"></span></span></li>
        </ul>
      </details>
    </template>
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import api from '@/services/api'
import type { InstructionsResponse } from '@/types'
import StateTag from '@/components/StateTag.vue'
import InstructionsText from '@/components/server/InstructionsText.vue'
import InstructionsDiffView from '@/components/server/InstructionsDiffView.vue'
import InstructionsScan from '@/components/server/InstructionsScan.vue'
import { formatDateTime } from '@/utils/datetime'
import {
  approvableInstructionsHash, approvedByLabel, hashPrefix, instructionsChangeIncludesServer, instructionsErrorNotice,
  instructionsServedText, instructionsStatusLabel, instructionsStatusTone, instructionsWithheld, isAutomaticApproval,
  type InstructionsAction,
} from '@/utils/instructions'

// Spec 146 PR-2 (FR-018): the Server Detail Instructions panel. Every decision
// is bound to what is on screen: approve sends the hash of the text shown and
// the incarnation of the server it was read for, so a text that changed (409
// review_out_of_date) or a server that was replaced (409 server_replaced)
// approves nothing and the panel reloads.
const props = defineProps<{ serverName: string }>()
const emit = defineEmits<{ changed: [] }>()

const { t } = useI18n()

const view = ref<InstructionsResponse | null>(null)
const loading = ref(false)
const error = ref('')
const busy = ref(false)
const notice = ref('')
const noticeKind = ref<'ok' | 'warn'>('ok')

const approveHash = computed(() => approvableInstructionsHash(view.value))
const withheld = computed(() => instructionsWithheld(view.value))
const currentScan = computed(() => (view.value?.scan && view.value.scan.hash === view.value.current?.hash ? view.value.scan : null))
const history = computed(() => view.value?.approved_history ?? [])
const heldHeading = computed(() => {
  const v = view.value
  if (v?.status === 'checking') return t('servers.instructions.heading.newScanRunning')
  return v?.approved ? t('servers.instructions.heading.changedWaiting') : t('servers.instructions.heading.newWaiting')
})
const bytesText = computed(() => t('servers.instructions.bytes', { count: view.value?.current?.bytes ?? 0 }))
const unusableReason = computed(() => (view.value?.unusable_reason === 'size' ? t('servers.instructions.unusable.tooLarge') : view.value?.unusable_reason))
const approvedMetaText = computed(() => {
  const approved = view.value?.approved
  const by = approvedByLabel(approved?.approved_by)
  return approved?.approved_at
    ? t('servers.instructions.approvedMeta.withDate', { by, date: formatDateTime(approved.approved_at) })
    : t('servers.instructions.approvedMeta.withoutDate', { by })
})
const lastAutomaticChange = computed(() => {
  const v = view.value
  if (!v?.approved || !v.previous_approved || !isAutomaticApproval(v.approved.approved_by)) return null
  if (v.previous_approved.hash === v.approved.hash) return null
  return { before: v.previous_approved.text, after: v.approved.text }
})

// Responses are applied only for the newest request of the server on screen.
let seq = 0
async function load(): Promise<void> {
  const name = props.serverName
  const mine = ++seq
  loading.value = true
  const res = await api.getServerInstructions(name)
  if (mine !== seq || name !== props.serverName) return
  loading.value = false
  if (!res.success || !res.data) { error.value = res.error || t('servers.instructions.failedToLoad'); return }
  error.value = ''
  view.value = res.data
}

async function decide(action: InstructionsAction, call: () => ReturnType<typeof api.approveServerInstructions>, okText: string) {
  const name = props.serverName
  busy.value = true; notice.value = ''
  const res = await call()
  if (name !== props.serverName) return
  busy.value = false
  if (!res.success) {
    noticeKind.value = 'warn'
    notice.value = instructionsErrorNotice(res.errorCode, res.error, action)
  } else {
    noticeKind.value = 'ok'
    notice.value = okText
    emit('changed')
  }
  await load()
}

function approve() {
  const v = view.value
  const hash = approveHash.value
  if (!v || !hash) return
  void decide('approve', () => api.approveServerInstructions(props.serverName, hash, v.incarnation || undefined), t('servers.instructions.notice.approved'))
}

function approveWithheld() {
  const v = view.value
  if (!v?.approved || v.current?.hash !== v.approved.hash) return
  void decide('approve', () => api.approveServerInstructions(props.serverName, v.approved!.hash, v.incarnation || undefined), t('servers.instructions.notice.approvedAgain'))
}

function setBlocked(blocked: boolean) {
  const v = view.value
  if (!v) return
  void decide(blocked ? 'block' : 'unblock', () => api.setServerInstructionsBlocked(props.serverName, blocked, v.incarnation || undefined),
    blocked ? t('servers.instructions.notice.blocked') : t('servers.instructions.notice.unblocked'))
}

function onChanged(event: Event) {
  if (instructionsChangeIncludesServer(event, props.serverName)) void load()
}

watch(() => props.serverName, () => { view.value = null; notice.value = ''; error.value = ''; busy.value = false; void load() })
onMounted(() => {
  void load()
  window.addEventListener('mcpproxy:instructions-changed', onChanged)
})
onUnmounted(() => {
  seq++
  window.removeEventListener('mcpproxy:instructions-changed', onChanged)
})
defineExpose({ load })
</script>
