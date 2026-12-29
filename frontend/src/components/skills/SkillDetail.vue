<template>
  <section class="space-y-4 border border-base-300 rounded-lg p-4" data-test="skill-detail">
    <header class="space-y-1">
      <div class="flex flex-wrap items-center gap-2">
        <h3 ref="heading" tabindex="-1" class="font-semibold text-lg break-all scroll-mt-4" data-test="skill-name" v-text="skill.name || skill.path"></h3>
        <StateTag :tone="skillStateTone(skill)" data-test="skill-detail-chip"><span v-text="chip.label"></span></StateTag>
      </div>
      <p class="text-xs text-base-content/60">{{ t('misc.skillsDetail.untrusted') }}</p>
      <!-- v-text: every string below was written by the upstream server. -->
      <p class="whitespace-pre-wrap break-words text-sm" data-test="skill-description" v-text="skill.description"></p>
      <p v-if="skill.unusable_reason" class="text-sm text-warning" data-test="skill-unusable-reason">
        {{ t('misc.skillsDetail.unusable', { reason: skill.unusable_reason }) }}
      </p>
      <p v-if="skill.approved_at" class="text-xs text-base-content/60">
        {{ t('misc.skillsDetail.approved', { date: formatDateTime(skill.approved_at) }) }}<span v-if="skill.approved_by"> {{ t('misc.skillsDetail.approvedBy', { name: skill.approved_by }) }}</span>
      </p>
    </header>

    <div class="space-y-1 text-sm" :class="scanAttentionClass" data-test="skill-scan">
      <p>
        <strong v-text="scanSummary"></strong>
        <span v-if="scan?.verdict && scan.scanned_at" class="text-xs text-base-content/60"> {{ t('misc.skillsDetail.at', { date: formatDateTime(scan.scanned_at) }) }}</span>
      </p>
      <p v-if="scan?.verdict && !scan.complete && (scan.verdict !== 'clean' || scan.incomplete)">
        <span v-if="scan.verdict !== 'clean'">{{ t('misc.skillsDetail.scanIncomplete') }} </span><code v-if="scan.incomplete" class="break-all" v-text="scan.incomplete"></code>
      </p>
      <ul v-if="scan?.findings?.length" class="space-y-1">
        <li v-for="(f, i) in scan.findings" :key="i" data-test="skill-finding" class="border-l-2 border-warning pl-2">
          <code class="break-all" v-text="f.file"></code> @ {{ f.offset }}
          <span class="badge badge-xs ml-1" v-text="f.severity"></span>
          <code class="ml-1 break-all" v-text="f.rule"></code>
          <pre class="whitespace-pre-wrap break-words text-xs text-base-content/70" v-text="f.evidence"></pre>
        </li>
      </ul>
      <p v-if="scan?.findings_truncated" class="text-xs text-base-content/60" data-test="skill-findings-truncated">{{ t('misc.skillsDetail.findingsTruncated') }}</p>
    </div>

    <div class="flex flex-wrap gap-2" data-test="skill-actions">
      <button v-if="hasCopy(SKILL_FILE, 'current')" type="button" class="btn btn-sm btn-outline" data-test="skill-view-SKILL.md" @click="openFile(SKILL_FILE, 'current', $event)">{{ t('misc.skillsDetail.readSkill') }}</button>
      <button v-if="canApprove" class="btn btn-sm btn-primary" data-test="skill-approve" :disabled="busy || stale" @click="emit('approve')">
        {{ skill.status === 'changed' ? t('misc.skillsDetail.approveChanges') : t('misc.skillsDetail.approve') }}
      </button>
      <button v-if="!skill.blocked" class="btn btn-sm btn-outline btn-error" data-test="skill-block" :disabled="busy" @click="emit('block')">{{ t('misc.skillsDetail.block') }}</button>
      <button v-else class="btn btn-sm btn-outline" data-test="skill-unblock" :disabled="busy" @click="emit('unblock')">{{ t('misc.skillsDetail.unblock') }}</button>
    </div>

    <div v-if="viewer" class="space-y-2" data-test="skill-viewer">
      <div class="flex flex-wrap items-center gap-2">
        <h4 ref="viewerHeading" tabindex="-1" class="text-sm break-all scroll-mt-4" data-test="skill-viewer-heading"><code v-text="viewer.file"></code></h4>
        <!-- A copy is offered only when the listing names the file in it as a text file (an added file has no approved copy, a removed one no current copy, and a binary copy cannot be read: 415). -->
        <div v-if="hasCopy(viewer.file, 'current') && hasCopy(viewer.file, 'approved')" class="join">
          <button class="btn btn-xs join-item" :class="viewer.copy === 'current' ? 'btn-active' : ''" data-test="skill-copy-current" @click="viewFile(viewer.file, 'current')">{{ t('misc.skillsDetail.current') }}</button>
          <button class="btn btn-xs join-item" :class="viewer.copy === 'approved' ? 'btn-active' : ''" data-test="skill-copy-approved" @click="viewFile(viewer.file, 'approved')">{{ t('misc.skillsDetail.approvedBtn') }}</button>
        </div>
        <span v-else class="badge badge-ghost badge-xs" data-test="skill-viewer-copy">{{ viewer.copy === 'approved' ? t('misc.skillsDetail.approvedCopy') : t('misc.skillsDetail.currentCopy') }}</span>
        <button type="button" class="btn btn-xs btn-ghost" data-test="skill-viewer-close" @click="closeViewer">{{ t('common.actions.close') }}</button>
      </div>
      <pre class="whitespace-pre-wrap break-words text-xs bg-base-200 rounded p-2 max-h-96 overflow-auto" data-test="skill-viewer-text" v-text="viewer.text"></pre>
      <div v-if="viewer.loading" class="loading loading-spinner loading-xs"></div>
      <p v-if="viewer.error" class="text-sm text-error" data-test="skill-viewer-error" v-text="viewer.error"></p>
      <button v-if="viewer.next !== undefined && !viewer.loading" class="btn btn-xs" data-test="skill-load-more" @click="loadMore">{{ t('misc.skillsDetail.loadMore') }}</button>
    </div>

    <div>
      <h4 class="font-medium text-sm mb-1">{{ t('misc.skillsDetail.filesHeading', { files: skill.files.length, size: formatSkillSize(skill.total_size) }) }}</h4>
      <ul class="text-sm divide-y divide-base-200">
        <li v-for="f in skill.files" :key="f.path" :data-test="`skill-file-${f.path}`" class="flex flex-wrap items-center gap-2 py-1">
          <code class="break-all" v-text="f.path"></code>
          <span class="text-xs text-base-content/60">{{ formatSkillSize(f.size) }}</span>
          <span v-if="!f.text" class="badge badge-ghost badge-xs">{{ t('misc.skillsDetail.binaryNotShown') }}</span>
          <button v-else-if="f.path !== SKILL_FILE" type="button" class="btn btn-xs btn-ghost" :data-test="`skill-view-${f.path}`" @click="openFile(f.path, 'current', $event)">{{ t('misc.skillsDetail.view') }}</button>
        </li>
      </ul>
      <details v-if="skill.files.length" :key="contentKey" class="mt-2 text-sm" data-test="skill-file-hashes">
        <summary class="cursor-pointer font-medium">{{ t('misc.skillsDetail.fileHashes') }}</summary>
        <dl class="mt-1 space-y-2 text-xs">
          <div v-for="f in skill.files" :key="f.path">
            <dt class="break-all font-medium" v-text="f.path"></dt>
            <dd><code class="break-all" :data-test="`skill-hash-${f.path}`" v-text="f.digest"></code></dd>
          </div>
        </dl>
      </details>
    </div>

    <div v-if="diffRows" class="space-y-2" data-test="skill-diff">
      <h4 class="font-medium text-sm">{{ t('misc.skillsDetail.changesSince') }}</h4>
      <p v-if="!changedFiles.length" class="text-sm text-base-content/70">{{ t('misc.skillsDetail.noFileChanges') }}</p>
      <ul v-else class="text-sm divide-y divide-base-200">
        <li v-for="r in changedFiles" :key="r.path" :data-test="`skill-diff-${r.path}`" :data-state="r.state" class="flex flex-wrap items-center gap-2 py-1">
          <span class="badge badge-xs" :class="diffBadge[r.state]">{{ r.state }}</span>
          <code class="break-all" v-text="r.path"></code>
          <button v-if="r.state === 'changed' && r.before?.text && r.after?.text" class="btn btn-xs btn-ghost" :data-test="`skill-line-diff-${r.path}`" @click="showLineDiff(r)">{{ t('misc.skillsDetail.showLineDiff') }}</button>
          <!-- Whenever the approved copy is text, whatever the current file is (removed, or replaced by a binary file). -->
          <button v-if="r.before?.text" type="button" class="btn btn-xs btn-ghost" :data-test="`skill-view-approved-${r.path}`" @click="openFile(r.path, 'approved', $event)">{{ t('misc.skillsDetail.viewApproved') }}</button>
        </li>
      </ul>
      <div v-if="lineDiffState" class="space-y-1" data-test="skill-line-diff">
        <code class="text-xs break-all" v-text="lineDiffState.path"></code>
        <div v-if="lineDiffState.loading" class="loading loading-spinner loading-xs"></div>
        <p v-if="lineDiffState.note" class="text-sm text-base-content/70" data-test="skill-line-diff-note" v-text="lineDiffState.note"></p>
        <pre v-if="lineDiffState.ops" class="text-xs bg-base-200 rounded p-2 max-h-96 overflow-auto"><template v-for="(l, i) in lineDiffState.ops" :key="i"><span data-test="skill-diff-line" :data-op="l.op" class="block whitespace-pre-wrap break-words" :class="lineClass[l.op]" v-text="l.text"></span></template></pre>
      </div>
      <details v-if="unchangedFiles.length" :key="contentKey" class="text-sm" data-test="skill-unchanged-files">
        <summary class="cursor-pointer font-medium">{{ t('misc.skillsDetail.unchangedFiles', { total: unchangedFiles.length }) }}</summary>
        <ul class="mt-1 space-y-1">
          <li v-for="r in unchangedFiles" :key="r.path" :data-test="`skill-diff-${r.path}`" :data-state="r.state"><code class="break-all" v-text="r.path"></code></li>
        </ul>
      </details>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed, nextTick, reactive, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import api from '@/services/api'
import type { SkillCopy, SkillEntry } from '@/types/api'
import { formatDateTime } from '@/utils/datetime'
import StateTag from '@/components/StateTag.vue'
import {
  skillStateChip, skillStateTone, skillFileDiff, lineDiff, readWholeSkillFile, skillFileDigest, skillPartMatches,
  SKILL_CONTENT_CHANGED, SKILL_CONTENT_CHANGED_MESSAGE, type FileDiffRow, type LineOp,
} from '@/utils/skills'

// `skill` is the version the reviewer opened (SkillsPanel keeps it fixed until
// the reviewer re-opens); `stale` says the listing has moved on since.
const props = defineProps<{ serverName: string; skill: SkillEntry; busy?: boolean; stale?: boolean }>()
const emit = defineEmits<{
  (e: 'approve'): void; (e: 'block'): void; (e: 'unblock'): void
  /** A part of another version came back: the listing on screen is out of date. */
  (e: 'content-changed'): void
}>()

const { t } = useI18n()

const heading = ref<HTMLHeadingElement | null>(null)
function focusHeading() {
  heading.value?.focus({ preventScroll: true })
  return heading.value
}
defineExpose({ focusHeading })

/** Files larger than this (either copy) are not line-diffed in the browser. */
const LINE_DIFF_MAX_BYTES = 256 * 1024
const SKILL_FILE = 'SKILL.md'

const chip = computed(() => skillStateChip(props.skill))
const scan = computed(() => props.skill.scan as SkillEntry['scan'] | undefined)
const scanSummary = computed(() => {
  const result = scan.value
  switch (result?.verdict) {
    case 'clean': return result.complete ? t('misc.skillsDetail.scanClean') : t('misc.skillsDetail.scanIncompleteSummary')
    case 'warnings': return t('misc.skillsDetail.scanWarnings')
    case 'dangerous': return t('misc.skillsDetail.scanDangerous')
    default: return result?.verdict ? t('misc.skillsDetail.scanVerdict', { verdict: result.verdict }) : t('misc.skillsDetail.notScanned')
  }
})
const scanAttentionClass = computed(() => {
  if (scan.value?.verdict === 'clean' && scan.value.complete) return 'text-base-content/70'
  return ['rounded-lg border px-3 py-2', scan.value?.verdict === 'dangerous' ? 'border-error/40 bg-error/10' : 'border-warning/40 bg-warning/10']
})
const canApprove = computed(() => !props.skill.blocked && (props.skill.status === 'pending' || props.skill.status === 'changed'))
const diffRows = computed<FileDiffRow[] | null>(() => props.skill.approved_files ? skillFileDiff(props.skill.approved_files, props.skill.files) : null)
const changedFiles = computed(() => diffRows.value?.filter(row => row.state !== 'same') ?? [])
const unchangedFiles = computed(() => diffRows.value?.filter(row => row.state === 'same') ?? [])
const diffBadge = { added: 'badge-success', removed: 'badge-error', changed: 'badge-warning', same: 'badge-ghost' } as const
const lineClass = { same: '', add: 'bg-success/20', del: 'bg-error/20', skip: 'text-base-content/50 italic' } as const

function formatSkillSize(n: number) {
  if (n < 1024) return `${n} B`
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KiB`
  return `${(n / 1024 / 1024).toFixed(1)} MiB`
}

// digest: the one the listing on screen names for this file and copy. Every
// part must carry it (and answer the offset asked for), or the text is dropped.
interface Viewer { file: string; copy: SkillCopy; digest: string; text: string; next?: number; loading: boolean; error: string }
const viewer = ref<Viewer | null>(null)
const viewerHeading = ref<HTMLHeadingElement | null>(null)
let viewerOpener: HTMLButtonElement | null = null
interface LineDiffState { path: string; loading: boolean; note: string; ops?: LineOp[] }
const lineDiffState = ref<LineDiffState | null>(null)

// A reload that moved the skill's content, or a different skill, drops every
// fetched text: it described a copy that is no longer the one on screen.
let generation = 0
// Watched as one string: a getter returning a fresh array would fire on every
// new `skill` object, even when the reload moved nothing (e.g. a skills.changed
// for another skill, or a block), and drop the pages the reviewer loaded.
const contentKey = computed(() => JSON.stringify([props.serverName, props.skill.path, props.skill.current_hash, props.skill.approved_hash]))
watch(contentKey, () => {
  generation++
  viewer.value = null
  viewerOpener = null
  lineDiffState.value = null
})

async function fetchPart(file: string, copy: SkillCopy, offset: number) {
  const gen = generation
  const res = await api.getSkillContent(props.serverName, { skill: props.skill.path, file, copy, offset })
  return { res, stale: gen !== generation }
}

function hasCopy(file: string, copy: SkillCopy) {
  const list = copy === 'approved' ? props.skill.approved_files : props.skill.files
  return list?.some(f => f.path === file && f.text === true) ?? false
}

function openFile(file: string, copy: SkillCopy, event: MouseEvent) {
  const opener = event.currentTarget as HTMLButtonElement
  viewerOpener = opener
  void viewFile(file, copy)
  void nextTick(() => {
    if (viewerOpener !== opener) return
    viewerHeading.value?.focus({ preventScroll: true })
    viewerHeading.value?.scrollIntoView?.({ block: 'start' })
  })
}

async function closeViewer() {
  const opener = viewerOpener
  viewer.value = null
  viewerOpener = null
  await nextTick()
  if (viewer.value) return
  const focusTarget = opener?.isConnected ? opener : heading.value
  focusTarget?.focus()
}

async function viewFile(file: string, copy: SkillCopy) {
  // reactive() so the identity checks below compare the proxy the template sees.
  const v = reactive<Viewer>({ file, copy, digest: skillFileDigest(props.skill, file, copy) ?? '', text: '', loading: true, error: '' })
  viewer.value = v
  if (!v.digest) { v.loading = false; v.error = t('misc.skillsDetail.copyNotListed'); return }
  await loadInto(v, 0)
}

async function loadMore() {
  const v = viewer.value
  if (v && v.next !== undefined) await loadInto(v, v.next)
}

async function loadInto(v: Viewer, offset: number) {
  v.loading = true
  v.error = ''
  const { res, stale } = await fetchPart(v.file, v.copy, offset)
  if (stale || viewer.value !== v) return
  v.loading = false
  if (!res.success || !res.data) { v.error = res.error || t('misc.skillsDetail.readFailed'); return }
  if (!skillPartMatches(res.data, v.digest, offset)) {
    // Never join parts of two versions, and never show a copy other than the one listed.
    v.text = ''
    v.next = undefined
    v.error = SKILL_CONTENT_CHANGED_MESSAGE()
    emit('content-changed')
    return
  }
  v.text += res.data.text
  v.next = res.data.next_offset ?? undefined
}

async function showLineDiff(r: FileDiffRow) {
  const gen = generation
  const state = reactive<LineDiffState>({ path: r.path, loading: true, note: '' })
  lineDiffState.value = state
  if ((r.before?.size ?? 0) > LINE_DIFF_MAX_BYTES || (r.after?.size ?? 0) > LINE_DIFF_MAX_BYTES) {
    state.loading = false
    state.note = t('misc.skillsDetail.tooLarge')
    return
  }
  const read = (copy: SkillCopy, digest: string) => readWholeSkillFile(offset =>
    api.getSkillContent(props.serverName, { skill: props.skill.path, file: r.path, copy, offset }), digest)
  const [before, after] = await Promise.all([read('approved', r.before?.digest ?? ''), read('current', r.after?.digest ?? '')])
  if (gen !== generation || lineDiffState.value !== state) return
  state.loading = false
  if (!before.success || !after.success) {
    state.note = (!before.success ? before.error : !after.success ? after.error : '') || t('misc.skillsDetail.readFailed')
    if ((!before.success && before.errorCode === SKILL_CONTENT_CHANGED) || (!after.success && after.errorCode === SKILL_CONTENT_CHANGED)) emit('content-changed')
    return
  }
  if (before.capped || after.capped) { state.note = 'This file is too large to compare in the browser. Open the approved and current copies in the viewer instead.'; return }
  const result = lineDiff(before.text, after.text)
  if (result.tooLarge) { state.note = 'This file is too large to compare in the browser. Open the approved and current copies in the viewer instead.'; return }
  state.ops = result.ops
}
</script>
