<template>
  <section class="space-y-5 touch-44" data-test="review-screen">
    <div v-if="loading" class="text-center py-8"><span class="loading loading-spinner"></span></div>
    <div v-else-if="error" class="alert alert-error"><span>{{ error }}</span><button class="btn btn-sm" @click="load">Retry</button></div>
    <template v-else-if="review">
      <header class="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h2 class="text-2xl font-bold" data-test="review-heading">{{ headline.title }}</h2>
          <p class="text-sm text-base-content/70" data-test="review-subtitle">{{ headline.subtitle }}</p>
        </div>
        <router-link v-if="review.server.scan?.report_id" :to="scanReportPath(review.server.scan.report_id)" class="btn btn-ghost btn-sm">Scan report</router-link>
      </header>

      <div class="grid grid-cols-2 sm:grid-cols-3 md:grid-cols-5 gap-2" data-test="review-tier-counts">
        <div v-for="tier in tiers" :key="tier" class="min-w-0 rounded border border-base-300 bg-base-100 px-3 py-2"><div class="text-xs capitalize text-base-content/70 truncate">{{ tier }}</div><div class="text-xl font-semibold">{{ tierCounts[tier] }}</div></div>
      </div>
      <div v-if="banner" class="soft-banner-wrap flex flex-wrap items-center justify-between gap-2 rounded px-4 py-3 text-sm" :class="bannerClass" data-test="review-scan-summary">
        <span>{{ banner.text }}</span>
        <button v-if="banner.action !== 'none'" class="btn btn-sm" data-test="review-scan-action" @click="rescan">{{ banner.action === 'scan-now' ? 'Scan now' : 'Rescan' }}</button>
      </div>
      <div v-if="changedNames.length > 0 && !review.server.quarantined" class="soft-banner-wrap tone-review flex flex-wrap items-center gap-2 rounded px-4 py-3" data-test="review-held-changes">
        <p class="min-w-0 flex-1 basis-60 text-sm" data-test="review-held-hint">{{ HELD_CHANGE_HINT }} <a :href="HELD_CHANGE_DOCS" target="_blank" rel="noopener" class="link">Learn more</a></p>
        <button type="button" class="btn btn-primary btn-sm" :disabled="approving || refreshing" data-test="review-approve-update" @click="approveUpdate">{{ approveUpdateLabel(changedNames.length) }}</button>
      </div>
      <div v-if="waitingTitles.length > 0" class="soft-banner-wrap tone-review flex flex-wrap items-center gap-2 rounded px-4 py-3 text-sm" data-test="review-titles-banner">
        <p class="min-w-0 flex-1 basis-60">{{ titlesWaitingText(waitingTitles.length) }} {{ waitingTitles.length === 1 ? 'waits' : 'wait' }} for review. The tools keep their own state; agents do not see a waiting title.<template v-if="offscreenTicks > 0"> {{ offscreenTicks }} ticked {{ offscreenTicks === 1 ? 'title is' : 'titles are' }} not on screen (another page or a filter) and will not be approved with the tools.</template></p>
        <button v-if="pageTitlesToSelect.length > 0" type="button" class="btn btn-sm" :disabled="approving || refreshing" data-test="review-titles-select-page" @click="pageTitlesToSelect.forEach(t => selectTitle(t, true))">Tick the titles on this page ({{ pageTitlesToSelect.length }})</button>
        <button v-if="pageTitlesToApprove.length > 1" type="button" class="btn btn-sm" :disabled="approving || refreshing" data-test="review-titles-approve-page" @click="approveTitles(pageTitlesToApprove)">Approve the titles on this page ({{ pageTitlesToApprove.length }})</button>
      </div>
      <div class="rounded border border-base-300 p-3 text-sm space-y-1 min-w-0" data-test="review-server-identity">
        <div><span class="font-medium">Transport:</span> {{ review.server.transport }}</div>
        <template v-if="review.server.command">
          <div class="min-w-0" data-test="review-identity-command"><span class="font-medium">Command:</span> <code class="break-all whitespace-pre-wrap">{{ review.server.command }}</code></div>
          <div v-if="review.server.args?.length" class="min-w-0" data-test="review-identity-args">
            <span class="font-medium">Arguments:</span>
            <ol class="mt-1 flex flex-col gap-1">
              <li v-for="(arg, i) in review.server.args" :key="i" class="min-w-0"><code class="break-all whitespace-pre-wrap" data-test="review-identity-arg">{{ arg }}</code></li>
            </ol>
          </div>
          <div v-if="review.server.working_dir" class="min-w-0" data-test="review-identity-workdir"><span class="font-medium">Working directory:</span> <code class="break-all whitespace-pre-wrap">{{ review.server.working_dir }}</code></div>
          <div class="min-w-0" data-test="review-identity-launch">
            <span class="font-medium">Launch line:</span>
            <div class="mt-1 flex flex-wrap items-start gap-2">
              <code class="min-w-0 flex-1 basis-60 break-all whitespace-pre-wrap rounded bg-base-200 px-2 py-1" data-test="review-identity-launch-line">{{ launchLine }}</code>
              <button type="button" class="btn btn-xs" data-test="review-identity-copy" @click="copyLaunchLine">{{ copied ? 'Copied' : 'Copy' }}</button>
            </div>
          </div>
        </template>
        <div v-else-if="review.server.url" class="min-w-0"><span class="font-medium">URL:</span> <code class="break-all">{{ review.server.url }}</code></div>
        <div v-if="review.server.trust_mode"><span class="font-medium">Trust mode:</span> {{ review.server.trust_mode }}</div>
        <div v-if="review.server.source_registry_id"><span class="font-medium">Origin:</span> {{ review.server.source_registry_id }}<template v-if="review.server.source_registry_provenance"> · {{ review.server.source_registry_provenance }}</template></div>
      </div>

      <div v-if="!review.server.definitions_captured" class="soft-banner-wrap tone-review flex flex-wrap items-center justify-between gap-2 rounded px-4 py-3" data-test="review-no-definitions">
        <span>Tool definitions have not been captured yet.</span>
        <button class="btn btn-sm min-h-11" :class="review.server.quarantined ? 'btn-primary' : ''" :disabled="scanning" data-test="review-fetch-definitions" @click="fetchDefinitions">{{ scanning ? 'Fetching…' : 'Fetch tool definitions' }}</button>
      </div>
      <p v-if="fetchOutcome" class="text-sm" :class="fetchOutcome.kind === 'ok' ? 'text-success' : 'text-warning'" role="status" data-test="review-fetch-outcome">{{ fetchOutcome.text }}</p>

      <p v-if="review.server.quarantined && review.server.definitions_captured && review.tools.length > 0" class="text-sm text-base-content/70" data-test="review-selection-hint">{{ selectionHint(review.tools) }}</p>

      <div v-if="review.tools.length > 0" class="space-y-2" data-test="review-toolbar">
        <div class="flex flex-wrap items-end gap-2">
          <input v-model="searchQuery" type="search" class="input input-bordered input-sm min-w-0 flex-1 basis-48" placeholder="Search tool name or description" aria-label="Search tools by name or description" data-test="review-search">
          <select v-model="tierFilter" class="select select-bordered select-sm" aria-label="Filter by tier" data-test="review-filter-tier">
            <option value="all">All tiers</option>
            <option v-for="tier in tiers" :key="tier" :value="tier">{{ tier }}</option>
          </select>
          <select v-model="stateFilter" class="select select-bordered select-sm" aria-label="Filter by approval state" data-test="review-filter-state">
            <option value="all">All states</option>
            <option value="pending">Pending</option>
            <option value="changed">Changed</option>
            <option value="approved">Approved</option>
            <option v-if="waitingTitles.length > 0 || stateFilter === 'title'" value="title">Title waiting</option>
          </select>
          <select v-if="review.server.quarantined" v-model="selectionFilter" class="select select-bordered select-sm" aria-label="Filter by decision" data-test="review-filter-selection">
            <option value="all">Allowed and blocked</option>
            <option value="allowed">Allowed only</option>
            <option value="blocked">Blocked only</option>
          </select>
          <label class="flex items-center gap-1 text-sm"><span class="text-base-content/70">Sort</span>
            <select v-model="sortOrder" class="select select-bordered select-sm" aria-label="Sort tools" data-test="review-sort">
              <option v-for="option in REVIEW_SORT_OPTIONS" :key="option.value" :value="option.value">{{ option.label }}</option>
            </select>
          </label>
          <button v-if="filtersActive" type="button" class="btn btn-ghost btn-sm" data-test="review-clear-filters" @click="clearFilters">Clear filters</button>
        </div>
        <div v-if="review.server.quarantined && review.server.definitions_captured" class="flex flex-wrap items-center gap-2">
          <button type="button" class="btn btn-outline btn-sm" :disabled="approving || !filtersActive || filteredTools.length === 0" :title="filtersActive ? '' : 'Narrow the list with a search or filter first. Use Approve all to allow everything.'" data-test="review-bulk-allow" @click="bulkSet(true)">Allow all filtered ({{ filteredTools.length }})</button>
          <button type="button" class="btn btn-outline btn-sm" :disabled="approving || filteredTools.length === 0" data-test="review-bulk-block" @click="bulkSet(false)">Block all filtered ({{ filteredTools.length }})</button>
        </div>
        <p class="text-sm text-base-content/70" data-test="review-range" aria-live="polite">{{ rangeText }}</p>
      </div>
      <p v-if="notice && !review.server.quarantined" class="text-sm text-warning" role="status" data-test="review-stale-notice">{{ notice }}</p>
      <p v-if="toolNotice" class="text-sm text-error" role="alert" data-test="review-tool-notice">{{ toolNotice }}</p>
      <div v-if="review.tools.length > 0 && filteredTools.length === 0" class="rounded border border-base-300 p-4 text-sm" data-test="review-no-match">
        No tools match. <button type="button" class="link" @click="clearFilters">Clear filters</button>
      </div>

      <article v-for="tool in pagedTools" :key="tool.name" tabindex="-1" class="card bg-base-100 border border-base-300" :data-test="`review-tool-${tool.name}`">
        <div class="card-body gap-3 p-4">
          <div class="flex flex-wrap justify-between gap-2">
            <div class="min-w-0"><h3 class="font-mono font-semibold break-all">{{ tool.name }}</h3><div v-if="toolTitle(tool)" class="text-sm break-words" data-test="review-tool-title" v-text="toolTitle(tool)"></div><span class="badge badge-outline mt-1">{{ tool.tier }}</span> <span class="badge badge-ghost mt-1">{{ tool.scan_verdict }}</span></div>
            <label v-if="toolState(tool, review.server.quarantined) === 'allow-toggle'" class="label cursor-pointer gap-2"><span class="label-text">Allow this tool</span><input v-model="allowedTools" class="checkbox checkbox-primary" type="checkbox" :value="tool.name" :disabled="approving" :data-test="`review-allow-${tool.name}`" @change="recordChoice(tool, ($event.target as HTMLInputElement).checked)"></label>
            <div v-else-if="toolState(tool, review.server.quarantined) === 'approve-reject'" class="join"><button class="btn btn-sm" @click="approveTool(tool.name)">Approve</button><button class="btn btn-sm btn-outline btn-error" @click="blockTool(tool.name)">Reject</button></div>
            <span v-else class="badge" :class="toolState(tool, review.server.quarantined) === 'blocked' ? 'badge-error badge-outline' : 'badge-success badge-outline'" :data-test="`review-tool-state-${tool.name}`">{{ toolState(tool, review.server.quarantined) === 'blocked' ? 'Blocked' : 'Approved' }}</span>
          </div>
          <ToolDefinitionText :text="tool.description" />
          <ToolTitleReview :tool="tool" :quarantined="review.server.quarantined" :selected="titleSelected(tool)" :disabled="approving || refreshing" @select="selectTitle(tool, $event)" @approve="approveTitles([tool])" />
          <details v-if="tool.annotations || tool.input_schema || tool.output_schema"><summary class="cursor-pointer text-sm">Definition</summary><pre class="mt-2 text-xs whitespace-pre-wrap break-words" v-text="definitionText(tool)"></pre></details>
          <div v-if="summarizeToolChange(tool).length > 0" class="space-y-2 rounded border border-warning/50 bg-warning/10 p-3 text-sm" data-test="review-change-summary">
            <div v-for="sec in summarizeToolChange(tool)" :key="sec.section" :data-test="`review-change-${sec.section}`">
              <div class="font-medium">{{ sec.title }}</div>
              <ul class="mt-1 space-y-1">
                <li v-for="(line, i) in sec.lines" :key="i" class="min-w-0">
                  <span class="badge badge-sm mr-1" :class="line.kind === 'added' ? 'badge-success' : line.kind === 'removed' ? 'badge-error' : 'badge-warning'">{{ line.kind }}</span><span class="break-words">{{ line.text }}</span>
                  <div v-if="line.before !== undefined" class="mt-1 grid gap-1 sm:grid-cols-2">
                    <div class="min-w-0 rounded bg-error/10 p-2"><div class="text-xs text-base-content/70">Approved</div><div class="whitespace-pre-wrap break-words" v-text="line.before"></div></div>
                    <div class="min-w-0 rounded bg-success/10 p-2"><div class="text-xs text-base-content/70">Now</div><div class="whitespace-pre-wrap break-words" v-text="line.after"></div></div>
                  </div>
                </li>
              </ul>
            </div>
          </div>
          <details v-if="tool.diff || tool.previous" open data-test="review-tool-diff"><summary class="cursor-pointer text-sm font-medium">Changed definition</summary><pre class="mt-2 text-xs whitespace-pre-wrap break-words" v-text="diffText(tool)"></pre></details>
        </div>
      </article>

      <nav v-if="filteredTools.length > 0 && (totalPages > 1 || filteredTools.length > REVIEW_PAGE_SIZES[0])" class="flex flex-wrap items-center justify-between gap-2" aria-label="Review pages" data-test="review-pager">
        <div class="join">
          <button type="button" class="btn btn-sm join-item" :disabled="currentPage <= 1" aria-label="First page" data-test="review-page-first" @click="page = 1">«</button>
          <button type="button" class="btn btn-sm join-item" :disabled="currentPage <= 1" aria-label="Previous page" data-test="review-page-prev" @click="page = currentPage - 1">‹</button>
          <span class="btn btn-sm join-item pointer-events-none" data-test="review-page-label">Page {{ currentPage }} of {{ totalPages }}</span>
          <button type="button" class="btn btn-sm join-item" :disabled="currentPage >= totalPages" aria-label="Next page" data-test="review-page-next" @click="page = currentPage + 1">›</button>
          <button type="button" class="btn btn-sm join-item" :disabled="currentPage >= totalPages" aria-label="Last page" data-test="review-page-last" @click="page = totalPages">»</button>
        </div>
        <label class="flex items-center gap-2 text-sm">Rows per page
          <select v-model.number="pageSize" class="select select-bordered select-sm" aria-label="Rows per page" data-test="review-page-size">
            <option v-for="size in REVIEW_PAGE_SIZES" :key="size" :value="size">{{ size }}</option>
          </select>
        </label>
      </nav>

      <!-- Spec 146 FR-009: the server's upstream instructions are reviewed with the server. Approving the
           server approves exactly the text shown here (its hash is sent); a text that changed since answers
           "out of date" and nothing is approved. Administrators only (the door is administrator-only). -->
      <div v-if="instructions && instructionsShown" class="rounded border border-base-300 p-3 space-y-2" data-test="review-instructions">
        <div class="flex flex-wrap items-center gap-2">
          <h3 class="font-semibold">Server instructions</h3>
          <StateTag :tone="instructionsStatusTone(instructions.status)" data-test="review-instructions-status"><span v-text="instructionsStatusLabel(instructions.status)"></span></StateTag>
          <router-link :to="`/servers/${encodeURIComponent(serverName)}?tab=instructions`" class="link text-sm" data-test="review-instructions-link">Open the Instructions tab</router-link>
        </div>
        <template v-if="instructionsBoundHash">
          <p class="text-sm text-base-content/70" data-test="review-instructions-binding">{{ review.server.quarantined ? 'Approving the server also approves this text, exactly as shown.' : 'Approve it on the Instructions tab.' }}</p>
          <InstructionsDiffView v-if="instructions.approved && instructions.current" :before="instructions.approved.text" :after="instructions.current.text" before-label="Approved" after-label="New" test-id="review-instructions-diff" />
          <InstructionsText v-if="instructions.current" :text="instructions.current.text" test-id="review-instructions-current" />
          <InstructionsScan :scan="instructions.scan && instructions.scan.hash === instructions.current?.hash ? instructions.scan : null" title="Scan of this text" test-id="review-instructions-scan" />
        </template>
        <p v-else-if="instructions.status === 'off'" class="text-sm text-base-content/70">Review is switched off for this server; nothing is sent to agents.</p>
        <p v-else-if="instructions.status === 'blocked'" class="text-sm text-base-content/70">Blocked: the server approval does not approve them. Review them on the Instructions tab.</p>
        <InstructionsText v-else-if="instructions.approved" :text="instructions.approved.text" test-id="review-instructions-approved" />
      </div>

      <p v-if="instructionsLoadError" class="text-sm text-warning" role="status" data-test="review-instructions-load-error">The server instructions could not be loaded (<span v-text="instructionsLoadError"></span>). Approving the server does not approve them; review them on the Instructions tab.</p>

      <div v-if="review.server.quarantined" class="sticky bottom-0 z-10 -mx-4 sm:-mx-6 border-t border-base-300 bg-base-100 px-4 sm:px-6 py-2 space-y-2" data-test="review-decision-bar">
        <p class="text-sm" data-test="review-decision-summary" aria-live="polite"><span class="font-medium" data-test="review-allowed-count">Allowed {{ allowedTools.length }}</span> · <span class="font-medium" data-test="review-blocked-count">Blocked {{ blockedCount }}</span> of {{ review.tools.length }}</p>
        <p v-if="notice" class="text-sm text-warning" role="status" data-test="review-stale-force-notice">{{ notice }}</p>
        <p v-if="approveNotice" class="text-sm text-warning w-full" role="alert" data-test="review-approve-notice">{{ approveNotice }}</p>
        <div class="flex flex-wrap gap-2">
          <button class="btn btn-sm sm:btn-md min-h-11" :class="review.server.definitions_captured ? 'btn-primary' : 'btn-outline'" :disabled="approving || refreshing || instructionsLoading" data-test="review-approve-server" @click="requestApprove(false)">{{ primaryLabel }}</button>
          <button v-if="showApproveAll" class="btn btn-outline btn-sm sm:btn-md" :disabled="approving || refreshing || instructionsLoading" :title="APPROVE_ALL_HINT" data-test="review-approve-all" @click="requestApprove(true)">{{ approveAllLabel(review.tools.length) }}</button>
          <button class="btn btn-outline btn-error btn-sm sm:btn-md" :disabled="approving" @click="rejectServer">Reject server</button>
        </div>
      </div>
      <div v-if="headline.state === 'approved'" class="flex flex-wrap items-center gap-2" data-test="review-approved-actions">
        <router-link :to="`/servers/${encodeURIComponent(review.server.name)}?tab=tools`" class="btn btn-sm" data-test="review-manage-tools">Manage tools</router-link>
        <button class="btn btn-sm btn-outline" :disabled="requarantining" data-test="review-requarantine" @click="requestRequarantine">Quarantine to review again…</button>
      </div>
      <ScanHistory />
    </template>

    <dialog ref="confirmDialog" class="modal" @close="confirmOpen = false"><div class="modal-box"><h3 class="font-bold text-lg" data-test="review-blind-title">Approve without seeing tools?</h3><p class="py-3" data-test="review-blind-server">Approve {{ serverName }} without seeing its tools. No tool definitions were captured. Fetch them before approval whenever possible. Any tools the server lists later will wait for review.</p><div class="modal-action"><button class="btn" @click="closeConfirm">Cancel</button><button class="btn btn-warning" data-test="review-blind-confirm" @click="confirmBlindApprove">Approve {{ serverName }} without seeing tools</button></div></div></dialog>
    <dialog ref="forceDialog" class="modal"><div class="modal-box"><h3 class="font-bold text-lg">Dangerous findings detected</h3><p class="py-3">The baseline scan found dangerous findings. Force approval activates this server despite that warning.</p><div class="modal-action"><button class="btn" @click="forceDialog?.close()">Cancel</button><button class="btn btn-error" @click="approve(true)">Force approve server</button></div></div></dialog>
      <dialog ref="requarantineDialog" class="modal" data-test="review-requarantine-dialog"><div class="modal-box"><h3 class="font-bold text-lg">Quarantine {{ serverName }} to review again?</h3><p class="py-3">Agents lose access to every tool on {{ serverName }} until you approve it again.</p><div class="modal-action"><button class="btn" data-test="review-requarantine-cancel" @click="requarantineDialog?.close?.()">Cancel</button><button class="btn btn-warning" :disabled="requarantining" data-test="review-requarantine-confirm" @click="requarantine">Quarantine</button></div></div></dialog>
  </section>
</template>

<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import api from '@/services/api'
import { incarnationArgs } from '@/utils/incarnation'
import type { ReviewTool, ServerReviewResponse } from '@/types'
import ToolDefinitionText from '@/components/ToolDefinitionText.vue'
import StateTag from '@/components/StateTag.vue'
import ToolTitleReview from '@/components/tools/ToolTitleReview.vue'
import { titleApprovable, titleReviewKey, titlesWaitingText, toolTitle } from '@/utils/toolListing'
import InstructionsText from '@/components/server/InstructionsText.vue'
import InstructionsDiffView from '@/components/server/InstructionsDiffView.vue'
import InstructionsScan from '@/components/server/InstructionsScan.vue'
import { instructionsChangeIncludesServer, instructionsStatusLabel, instructionsStatusTone, serverApprovalInstructionsHash } from '@/utils/instructions'
import { useAuthStore } from '@/stores/auth'
import type { InstructionsResponse } from '@/types'
import ScanHistory from '@/components/ScanHistory.vue'
import { scanReportPath } from '@/utils/serverRoute'
import { HELD_CHANGE_DOCS, HELD_CHANGE_HINT, approveUpdateLabel, changedToolNames, summarizeToolChange, APPROVE_ALL_HINT, REVIEW_PAGE_SIZES, selectionHint, sortReviewTools, REVIEW_SORT_OPTIONS, type ReviewSortOrder, REVIEW_SELECTION_HINT, approveAllLabel, approveLabel, clampPage, expectedHashes, filterReviewTools, formatLaunchCommand, hasActiveFilters, isStaleReviewError, mergeSelection, reviewHeadline, scanBanner, toolState, type SelectionChoice } from '@/utils/reviewPresentation'

const props = defineProps<{ serverName: string; change?: string }>()
const emit = defineEmits<{ approved: []; refreshed: [] }>()
const review = ref<ServerReviewResponse | null>(null)
// Spec 146: the server's upstream instructions as the core reports them now. Read with every review load and
// on instructions.changed; null when the door is unavailable (an older core, a scoped session).
const instructions = ref<InstructionsResponse | null>(null)
const instructionsShown = computed(() => !!instructions.value && instructions.value.status !== 'none')
const instructionsBoundHash = computed(() => serverApprovalInstructionsHash(instructions.value))
let instructionsSeq = 0
// instructionsLoading holds the approval (like refreshing) until the instructions on screen are the newest: an
// approval sent before they load would carry no hash and leave a pending text unapproved.
const instructionsLoading = ref(false)
const instructionsLoadError = ref('')
async function loadInstructions() {
  const server = props.serverName
  const mine = ++instructionsSeq
  if (typeof api.getServerInstructions !== 'function' || useAuthStore().principalKind === 'tenant') { instructions.value = null; instructionsLoading.value = false; return }
  instructionsLoading.value = true
  const res = await api.getServerInstructions(server)
  if (mine !== instructionsSeq || server !== props.serverName) return
  instructionsLoading.value = false
  instructions.value = res.success && res.data ? res.data : null
  instructionsLoadError.value = res.success ? '' : (res.error || 'request failed')
}
// The instructions load is part of load(): approval waits for both (refreshing), and a change that arrives while the
// blind-approval confirmation is open closes it, so the approval never carries a text the operator did not see.
function refreshAfterInstructionsChange(event: Event) { if (instructionsChangeIncludesServer(event, props.serverName)) void load() }
// refreshing: a load is in flight. The list on screen may predate a tool the server just added, and the
// block list is the complement of what is on screen, so approval waits for the newest load to settle.
const STALE_FORCE_NOTICE = 'The review changed after the approval attempt. Review the updated list and approve again.'
const notice = ref('')
// An approval the core refused for a reason the operator can fix on this screen. It sits beside the approve
// button; the review stays where it is.
// Set when the core refused an approval because no scan exists. The sentence is computed from the review on
// screen, so it names the step that is available now (fetch first, or scan).
const noScanRefused = ref(false)
const approveNotice = computed(() => (!noScanRefused.value ? '' : review.value?.server.definitions_captured ? NO_SCAN_NOTICE : NO_SCAN_NOT_CAPTURED_NOTICE))
const NO_SCAN_NOTICE = 'This server has not been scanned yet, so it cannot be approved. Run the scan above, then approve.'
const NO_SCAN_NOT_CAPTURED_NOTICE = 'This server has not been scanned yet, so it cannot be approved. Fetch its tool definitions above and scan it, then approve.'
// Counts scans that settled on this screen, so a refusal that answers after one is not shown over the new state.
let scanSettledCount = 0
// A failed per-tool approve or reject (e.g. 409 server_replaced). Rendered above
// the tool list on every server, quarantined or not: `notice` lives in the
// decision bar, which only a quarantined server shows.
const toolNotice = ref('')
const loading = ref(false); const refreshing = ref(false); const scanning = ref(false); const approving = ref(false); const error = ref('')
// The last fetch attempt of this visit. Its sentence is derived from the review on screen, not frozen at the
// moment the attempt returned: the core may capture the definitions a moment after the call answers, and the
// reload that shows them must not leave "no tool definitions were captured" standing above the tool list.
const fetchAttempt = ref<{ failure: string } | null>(null)
const fetchOutcome = computed<{ kind: 'ok' | 'none' | 'failed'; text: string } | null>(() => {
  const attempt = fetchAttempt.value; const current = review.value
  if (!attempt || !current) return null
  const captured = current.server.definitions_captured
  if (attempt.failure) return { kind: 'failed', text: `The fetch attempt failed: ${attempt.failure}.${captured ? ' The definitions are captured now: review them before approving.' : ' Nothing was enabled or approved.'}` }
  if (captured) return { kind: 'ok', text: 'Tool definitions were captured. Review them before approving.' }
  if (current.server.enabled === false) return { kind: 'none', text: 'The server is disabled, so its tools could not be fetched. Nothing was enabled or approved.' }
  return { kind: 'none', text: 'The attempt finished but no tool definitions were captured. Nothing was enabled or approved.' }
})
const rescanning = ref(false); const requarantining = ref(false); const requarantineDialog = ref<HTMLDialogElement | null>(null)
const allowedTools = ref<string[]>([]); const choices = new Map<string, SelectionChoice>(); const lastBlock = ref<string[] | null>(null); const confirmDialog = ref<HTMLDialogElement | null>(null); const forceDialog = ref<HTMLDialogElement | null>(null); const confirmOpen = ref(false)
// The review binding (Spec 117 PR-2) of the attempt the force retry belongs to: the retry re-sends it with lastBlock.
let lastExpected: Record<string, string> | undefined
let lastInstructionsHash: string | undefined
let lastTitles: string[] = []
// Spec 137 FR-012: a title is approved only when the operator ticked it (or pressed Approve title) on this screen.
// A tick is bound to the titles it was given for, so a title that changed since is not ticked any more.
const titleTicks = ref(new Map<string, string>())
const titleSelected = (tool: ReviewTool) => titleApprovable(tool, review.value?.server.quarantined === true) && titleTicks.value.get(tool.name) === titleReviewKey(tool)
function selectTitle(tool: ReviewTool, on: boolean) { if (on) titleTicks.value.set(tool.name, titleReviewKey(tool)); else titleTicks.value.delete(tool.name) }
/**
 * After a (re)load: a tick is kept only for the same server and the same titles, so a value that
 * changed and came back is not ticked either.
 */
function pruneTitleTicks(data: ServerReviewResponse, sameServer: boolean) {
  const keys = new Map(data.tools.map(t => [t.name, titleReviewKey(t)]))
  for (const [name, key] of [...titleTicks.value]) if (!sameServer || keys.get(name) !== key) titleTicks.value.delete(name)
}
/** The ticked titles on screen among the tools an approval covers (FR-012: never one on another page or hidden by a filter), as trailing arguments ([] sends no title intent). */
const tickedTitles = (names: string[]) => pagedTools.value.filter(t => names.includes(t.name) && titleSelected(t)).map(t => t.name)
const titleArgs = (titles: string[]): [] | [string[]] => (titles.length > 0 ? [titles] : [])
// The blind confirmation is bound to the (empty) review that opened it and to the choice made at click time.
let blindReview: ServerReviewResponse | null = null; let blindEverything = false; let blindInstructionsHash = ''
const tiers = ['read', 'write', 'destructive', 'unannotated', 'unknown']
const headline = computed(() => review.value ? reviewHeadline(review.value) : { state: 'review', title: '', subtitle: '' })
const banner = computed(() => {
  if (!review.value) return null
  const computedBanner = scanBanner(review.value.server.scan, review.value.server.definitions_captured)
  // A rescan the operator just started reads as in progress until it settles.
  if (computedBanner && rescanning.value) return { severity: 'info' as const, text: 'Scan in progress…', action: 'none' as const }
  return computedBanner
})
// Soft status tones (Spec 134 FR-001): never a solid block with white text.
const bannerClass = computed(() => `soft-banner tone-${({ success: 'ok', warning: 'review', error: 'error', info: 'busy' } as Record<string, string>)[banner.value?.severity ?? 'info'] ?? 'busy'}`)
// Filters and paging decide which rows are drawn. allowedTools and the block list
// in approve() always come from the FULL review.tools, never from these.
// The route's ?change= restriction is just the initial value of the visible state dropdown, so All states / Clear filters really clear it.
function initialStateFilter(c?: string) { return c && ['pending', 'changed', 'approved'].includes(c) ? c : 'all' }
const searchQuery = ref(''); const tierFilter = ref('all'); const stateFilter = ref(initialStateFilter(props.change)); const selectionFilter = ref('all')
const page = ref(1); const pageSize = ref<number>(REVIEW_PAGE_SIZES[0])
const filters = computed(() => ({ query: searchQuery.value, tier: tierFilter.value, state: stateFilter.value, selection: selectionFilter.value }))
const filtersActive = computed(() => hasActiveFilters(filters.value))
const allowedSet = computed(() => new Set(allowedTools.value))
// Sorting is not a filter: it never changes which tools the bulk actions touch or whether "Clear filters" shows.
const sortOrder = ref<ReviewSortOrder>('review')
const filteredTools = computed(() => sortReviewTools(filterReviewTools(review.value?.tools ?? [], filters.value, allowedSet.value), sortOrder.value))
const totalPages = computed(() => Math.max(1, Math.ceil(filteredTools.value.length / pageSize.value)))
const currentPage = computed(() => clampPage(page.value, filteredTools.value.length, pageSize.value))
const pagedTools = computed(() => filteredTools.value.slice((currentPage.value - 1) * pageSize.value, currentPage.value * pageSize.value))
const waitingTitles = computed(() => (review.value?.tools ?? []).filter(t => t.title_pending))
// The page actions name only titles that are on screen: an approval covers what the operator was shown.
const pageTitles = computed(() => pagedTools.value.filter(t => titleApprovable(t, review.value?.server.quarantined === true)))
const offscreenTicks = computed(() => waitingTitles.value.filter(t => titleSelected(t) && !pagedTools.value.includes(t)).length)
const pageTitlesToApprove = computed(() => (review.value?.server.quarantined ? [] : pageTitles.value.filter(t => t.approval_status === 'approved')))
const pageTitlesToSelect = computed(() => pageTitles.value.filter(t => !titleSelected(t) && !pageTitlesToApprove.value.includes(t)))
const blockedCount = computed(() => (review.value?.tools.length ?? 0) - allowedTools.value.length)
const rangeText = computed(() => {
  const n = filteredTools.value.length; const total = review.value?.tools.length ?? 0
  if (n === 0) return `Showing 0 of ${total}`
  const from = (currentPage.value - 1) * pageSize.value + 1; const to = Math.min(n, currentPage.value * pageSize.value)
  return `Showing ${from}\u2013${to} of ${n}${n !== total ? ` (filtered from ${total})` : ''}`
})
const launchLine = computed(() => review.value?.server.command ? formatLaunchCommand(review.value.server.command, review.value.server.args ?? []) : '')
const copied = ref(false)
async function copyLaunchLine() {
  const text = launchLine.value
  try { await navigator.clipboard.writeText(text) } catch {
    const ta = document.createElement('textarea'); ta.value = text; ta.style.position = 'fixed'; ta.style.opacity = '0'; document.body.appendChild(ta); ta.select()
    try { document.execCommand('copy') } finally { document.body.removeChild(ta) }
  }
  copied.value = true; setTimeout(() => { copied.value = false }, 1500)
}
// Spec 134 FR-035: a summary line on server detail points at the first held tool. Following it clears every
// filter that could hide that tool, moves to its page and focuses it. Asked before the review loaded, it waits.
let revealPending = false
const HELD = ['pending', 'changed']
async function revealHeld() { revealPending = true; await tryReveal() }
async function tryReveal() {
  if (!revealPending || !review.value) return
  revealPending = false
  // The page is counted in the order on screen (the Sort control), not the order the core sent.
  const all = sortReviewTools(review.value.tools, sortOrder.value)
  const index = all.findIndex(t => HELD.includes(t.approval_status))
  // Nothing held any more (resolved since the line was drawn): leave the operator's filters alone.
  if (index < 0) return
  clearFilters()
  await nextTick()
  page.value = Math.floor(index / pageSize.value) + 1
  await nextTick()
  const el = document.querySelector<HTMLElement>(`[data-test="${CSS.escape(`review-tool-${all[index].name}`)}"]`)
  el?.scrollIntoView?.({ block: 'center' })
  el?.focus?.({ preventScroll: true })
}
watch(review, () => { void tryReveal() })
defineExpose({ revealHeld })
function clearFilters() { searchQuery.value = ''; tierFilter.value = 'all'; stateFilter.value = 'all'; selectionFilter.value = 'all'; page.value = 1 }
// Bulk actions touch exactly the filtered set (all pages); everything else keeps its decision.
function bulkSet(allow: boolean) {
  if (!review.value || !review.value.server.quarantined) return
  const names = new Set(allowedTools.value)
  for (const tool of filteredTools.value) {
    if (allow) names.add(tool.name); else names.delete(tool.name)
    recordChoice(tool, allow)
  }
  allowedTools.value = review.value.tools.filter(t => names.has(t.name)).map(t => t.name)
}
watch(() => props.change, c => { stateFilter.value = initialStateFilter(c) })
watch([searchQuery, tierFilter, stateFilter, selectionFilter, pageSize, sortOrder], () => { page.value = 1 })
const primaryLabel = computed(() => approveLabel(allowedTools.value.length, review.value?.tools.length ?? 0, review.value?.server.definitions_captured ?? false))
const showApproveAll = computed(() => !!review.value && review.value.server.quarantined && review.value.server.definitions_captured && review.value.tools.length > 0 && allowedTools.value.length < review.value.tools.length)
const tierCounts = computed(() => Object.fromEntries(tiers.map(t => [t, (review.value?.tools ?? []).filter(x => x.tier === t).length])))
// An explicit click is remembered with the payload the user saw, so a reload keeps it (D43.4).
function recordChoice(tool: ReviewTool, allowed: boolean) { choices.set(tool.name, { allowed, tool }) }
function definitionText(tool: ReviewTool) { return JSON.stringify({ input_schema: tool.input_schema, output_schema: tool.output_schema, annotations: tool.annotations }, null, 2) }
function diffText(tool: ReviewTool) { return Object.values(tool.diff ?? {}).filter(Boolean).join('\n\n') || JSON.stringify(tool.previous, null, 2) }
// A force retry is bound to the snapshot its failed attempt reviewed. Once the review is replaced the block list no longer describes it, so the retry is dropped and a fresh approval decision is required.
function invalidateForceRetry() { if (lastBlock.value === null) return; lastBlock.value = null; if (forceDialog.value?.open) { forceDialog.value.close?.(); notice.value = STALE_FORCE_NOTICE } }
// Explicit choices are bound to the reviewed incarnation (Spec 116 FR-017, review round 2): a refresh onto a same-name replacement drops them, so the replacement starts from its own defaults.
// Each load takes a generation; only the newest response may replace the review, so an older refresh that resolves late cannot resurrect an allow the newer definitions invalidated.
let loadGeneration = 0
let readinessTimer: ReturnType<typeof setTimeout> | null = null
let readinessEventTimer: ReturnType<typeof setTimeout> | null = null
let readinessChecks = 0
let readinessRequestGeneration = 0
let active = true
function scheduleReadinessRefresh() {
  if (readinessTimer) { clearTimeout(readinessTimer); readinessTimer = null }
  if (!active || review.value?.server.readiness !== 'connecting' || readinessChecks >= 15) return
  readinessTimer = setTimeout(() => {
    readinessTimer = null
    readinessChecks++
    void refreshReadiness()
  }, 2000)
}
async function refreshReadiness() {
  if (!review.value || refreshing.value || approving.value) { scheduleReadinessRefresh(); return }
  const server = props.serverName
  const visit = visitGeneration
  const request = ++readinessRequestGeneration
  const incarnation = review.value.server.incarnation
  let res
  try { res = await api.getServerReview(server) }
  catch { if (isCurrent(server, visit) && request === readinessRequestGeneration) scheduleReadinessRefresh(); return }
  if (!isCurrent(server, visit) || request !== readinessRequestGeneration || !review.value) return
  if (!res.success || !res.data) { scheduleReadinessRefresh(); return }
  // Poll only the connection hint. Never replace the reviewed tool definitions
  // or an operator's pending selection with a background response.
  if (res.data.server.incarnation !== incarnation) return
  review.value = { ...review.value, server: { ...review.value.server, readiness: res.data.server.readiness, connected: res.data.server.connected } }
  scheduleReadinessRefresh()
}
// Each visit (a serverName change) takes a generation too: a response that started in an earlier visit is dropped even when the screen is back on the same server name (A -> B -> A).
let visitGeneration = 0
async function load() { if (typeof api.getServerReview !== 'function') return; readinessChecks = 0; readinessRequestGeneration++; const server = props.serverName; const generation = ++loadGeneration; if (!review.value) loading.value = true; refreshing.value = true; invalidateForceRetry(); if (confirmOpen.value) { closeConfirm(); notice.value = STALE_FORCE_NOTICE }; error.value = ''; void loadInstructions(); const res = await api.getServerReview(server); if (server !== props.serverName || generation !== loadGeneration) return; loading.value = false; refreshing.value = false; if (!res.success || !res.data) { error.value = res.error || 'Failed to load review'; return }; if (review.value && review.value.server.incarnation !== res.data.server.incarnation) { choices.clear(); fetchAttempt.value = null; fetchSeq++; noScanRefused.value = false }; pruneTitleTicks(res.data, review.value?.server.incarnation === res.data.server.incarnation); review.value = res.data; allowedTools.value = mergeSelection(res.data.tools, choices); invalidateForceRetry(); if (confirmOpen.value && blindReview !== res.data) { closeConfirm(); notice.value = STALE_FORCE_NOTICE }; scheduleReadinessRefresh(); emit('refreshed') }
async function rescan() {
  const server = props.serverName
  const visit = visitGeneration
  rescanning.value = true; noScanRefused.value = false
  const res = await api.startScan(server)
  if (!isCurrent(server, visit)) return // late response for a server the screen no longer shows
  if (!res.success) { rescanning.value = false; error.value = res.error || 'Failed to start scan' }
}
function requestRequarantine() { requarantineDialog.value?.showModal?.() }
// A response belongs to the screen only while it is still on the server and visit that started it (A -> B -> A included).
const isCurrent = (server: string, visit: number) => server === props.serverName && visit === visitGeneration
async function requarantine() {
  const server = props.serverName; const visit = visitGeneration
  requarantining.value = true
  const res = await api.quarantineServer(server)
  if (!isCurrent(server, visit)) return
  requarantining.value = false
  requarantineDialog.value?.close?.()
  if (!res.success) { error.value = res.error || 'Quarantine failed'; return }
  await load()
}
let fetchSeq = 0
async function fetchDefinitions() {
  const server = props.serverName; const visit = visitGeneration; const attempt = ++fetchSeq
  scanning.value = true; fetchAttempt.value = null
  const res = await api.discoverServerTools(server)
  if (!isCurrent(server, visit)) return
  scanning.value = false
  const failure = res.success ? '' : (res.error || 'Failed to capture tool definitions')
  // A trusted server keeps today's handling: a failed attempt is the error panel with Retry.
  if (failure && review.value && !review.value.server.quarantined) { error.value = failure; return }
  await load()
  // Only the newest attempt of this visit reports, and only against the review that load just applied.
  if (!isCurrent(server, visit) || attempt !== fetchSeq || !review.value) return
  // The attempt's outcome is reported on its own line. It never replaces the review (a failed attempt leaves
  // the screen in the state the last successful load put it in) and it never decides the branch: only the
  // reloaded `definitions_captured` does (Spec 134 FR-032).
  fetchAttempt.value = { failure }
}
function requestApprove(everything: boolean) { if (refreshing.value || instructionsLoading.value) return; if (!review.value?.server.definitions_captured) { blindReview = review.value; blindInstructionsHash = instructionsBoundHash.value; blindEverything = everything; confirmOpen.value = true; confirmDialog.value?.showModal(); return }; void approve(false, everything ? [] : undefined) }
function closeConfirm() { confirmOpen.value = false; blindReview = null; confirmDialog.value?.close?.() }
// Confirming a blind approval only counts for the review that opened the dialog; a refresh in between may have captured tools the operator has not seen.
function confirmBlindApprove() {
  if (refreshing.value || instructionsLoading.value) return
  if (blindReview === null || blindReview !== review.value || blindInstructionsHash !== instructionsBoundHash.value) { closeConfirm(); notice.value = STALE_FORCE_NOTICE; return }
  const everything = blindEverything
  void approve(false, everything ? [] : undefined)
}
// The force retry re-sends the block list of the attempt that triggered it (D43.5).
async function approve(force: boolean, block?: string[]) {
  if (refreshing.value || instructionsLoading.value) return // never derive a block list from a list a refresh is about to replace
  if (force && !lastBlock.value) { notice.value = STALE_FORCE_NOTICE; return } // stale force retry: needs a fresh decision
  const server = props.serverName // a response for a server the screen no longer shows is dropped below
  const visit = visitGeneration
  closeConfirm(); forceDialog.value?.close?.(); approving.value = true; notice.value = ''; noScanRefused.value = false
  const scansAtStart = scanSettledCount
  const tools = review.value?.tools ?? []
  const all = tools.map(t => t.name)
  const retry = force && lastBlock.value !== null
  const blocked = block ?? (retry && lastBlock.value ? lastBlock.value : all.filter(name => !allowedTools.value.includes(name)))
  // Spec 117 PR-2 (#1566): bind the approval to the review on screen at click time (every reviewed tool's
  // fingerprint, {} for an empty review); a force retry re-sends the binding of the attempt that triggered it.
  const expected = retry ? lastExpected : expectedHashes(tools)
  lastBlock.value = blocked
  lastExpected = expected
  // Both bindings travel together: the incarnation of the review on screen (Spec 116 FR-017: a remove and
  // re-add of the name since it rendered answers 409 server_replaced) and, unless the review has no
  // fingerprints (an older core), the reviewed definitions (Spec 117 PR-2: 409 review_out_of_date).
  const inc = review.value?.server.incarnation
  // Spec 146 FR-009: the instructions text shown on this screen travels with the approval (its hash), so the
  // server approval approves exactly that text; nothing is sent when no text waits for review.
  // A force retry re-sends the instructions binding of the attempt that triggered it, like the tool binding.
  const instructionsHash = retry ? lastInstructionsHash : (instructionsBoundHash.value || undefined)
  lastInstructionsHash = instructionsHash
  // A blocked tool's title cannot be approved; naming it would refuse the whole request.
  const titles = retry ? lastTitles : expected ? tickedTitles(all.filter(name => !blocked.includes(name))) : []
  lastTitles = titles
  const res = expected
    ? await (instructionsHash ? api.securityApprove(server, force, blocked, inc, expected, instructionsHash, ...titleArgs(titles)) : titles.length > 0 ? api.securityApprove(server, force, blocked, inc, expected, undefined, titles) : api.securityApprove(server, force, blocked, inc, expected))
    : await (instructionsHash ? api.securityApprove(server, force, blocked, inc, undefined, instructionsHash) : api.securityApprove(server, force, blocked, ...incarnationArgs(inc)))
  if (!isCurrent(server, visit)) return // the watcher on serverName already reset approving and the force state
  approving.value = false
  if (!res.success) {
    const message = res.error || 'Approval failed'
    // The review changed since it was shown: nothing was approved. Reload it (explicit choices that still apply are
    // kept by mergeSelection) and show the core's message beside the controls, never the error panel or the force dialog.
    if (isStaleReviewError(message)) { lastBlock.value = null; lastExpected = undefined; await reloadAfterStaleReview(server, visit, message); return }
    // A refresh that began while this attempt was in flight dropped its block list (lastBlock was cleared): the force retry is bound to a snapshot that is gone, so do not offer it and do not replace the refreshed review with an error panel; show the stale notice beside the fresh approval controls instead.
    if (!force && /dangerous/i.test(message) && lastBlock.value === null) { notice.value = STALE_FORCE_NOTICE; return }
    // No scan result yet: nothing was approved and nothing is wrong with the review. Keep it on screen and say
    // what to do here; the core's sentence names a CLI flag this screen does not have.
    if (/no scan results found/i.test(message)) {
      lastBlock.value = null; lastExpected = undefined
      // A scan settled while this attempt was in flight: the refusal describes the state before it...
      // ...and so does a refusal for a server that was replaced under the same name meanwhile.
      if (scansAtStart === scanSettledCount && review.value?.server.incarnation === inc) noScanRefused.value = true
      return
    }
    error.value = message
    if (!force && /dangerous/i.test(message)) forceDialog.value?.showModal?.()
    return
  }
  choices.clear(); titleTicks.value.clear(); emit('approved'); await load()
}
async function rejectServer() {
  const server = props.serverName; const visit = visitGeneration
  approving.value = true
  const res = await api.securityReject(server)
  if (!isCurrent(server, visit)) return
  approving.value = false
  if (!res.success) error.value = res.error || 'Reject failed'; else await load()
}
// Per-tool decisions are bound to the incarnation of the review on screen (Spec 116 FR-017) and, for an approve,
// to that tool's fingerprint (Spec 117 PR-2). A stale review (409 review_out_of_date) reloads and says why in the
// stale notice; any other refusal (409 server_replaced) reloads and says why beside the tool list.
async function approveTool(name: string) {
  const server = props.serverName; const visit = visitGeneration; toolNotice.value = ''
  const tools = review.value?.tools ?? []
  const inc = review.value?.server.incarnation
  // A per-tool approve sends that tool's fingerprint ({} when it has none in a fingerprinted review).
  const expected = expectedHashes(tools.filter(t => t.name === name), tools)
  const res = expected ? await api.approveTools(server, [name], inc, expected, ...titleArgs(tickedTitles([name]))) : await api.approveTools(server, [name], ...incarnationArgs(inc))
  if (!isCurrent(server, visit)) return
  if (res && !res.success && isStaleReviewError(res.error)) { await reloadAfterStaleReview(server, visit, res.error as string); return }
  await load()
  if (res && !res.success && isCurrent(server, visit)) toolNotice.value = res.error || 'Approval failed'
}
// One click approves the server's update: exactly the changed tools on screen, bound to their fingerprints (Spec 117 PR-2)
// and the incarnation (Spec 116 FR-017), so a further change or a replacement answers 409 and approves nothing.
const changedNames = computed(() => changedToolNames(review.value?.tools ?? []))
async function approveUpdate() {
  if (refreshing.value || approving.value) return
  const server = props.serverName; const visit = visitGeneration; toolNotice.value = ''; notice.value = ''
  const tools = review.value?.tools ?? []
  const names = changedToolNames(tools)
  if (names.length === 0) return
  const inc = review.value?.server.incarnation
  const expected = expectedHashes(tools.filter(t => names.includes(t.name)), tools)
  approving.value = true
  const res = expected ? await api.approveTools(server, names, inc, expected, ...titleArgs(tickedTitles(names))) : await api.approveTools(server, names, ...incarnationArgs(inc))
  if (!isCurrent(server, visit)) return
  approving.value = false
  if (res && !res.success && isStaleReviewError(res.error)) { await reloadAfterStaleReview(server, visit, res.error as string); return }
  await load()
  if (res && !res.success && isCurrent(server, visit)) toolNotice.value = res.error || 'Approval failed'
}
// The titles of tools that are already approved: a bound approval that names both writes the titles alone.
async function approveTitles(tools: ReviewTool[]) {
  if (refreshing.value || approving.value) return
  const server = props.serverName; const visit = visitGeneration; toolNotice.value = ''; notice.value = ''
  const names = tools.map(t => t.name)
  const expected = expectedHashes(tools, review.value?.tools ?? [])
  if (names.length === 0 || !expected) return
  approving.value = true
  const res = await api.approveTools(server, names, review.value?.server.incarnation, expected, names)
  if (!isCurrent(server, visit)) return
  approving.value = false
  if (res && !res.success && isStaleReviewError(res.error)) { await reloadAfterStaleReview(server, visit, res.error as string); return }
  await load()
  if (res && !res.success && isCurrent(server, visit)) toolNotice.value = res.error || 'Approval failed'
}
async function reloadAfterStaleReview(server: string, visit: number, message: string) {
  await load()
  if (isCurrent(server, visit)) notice.value = message
}
async function blockTool(name: string) { const server = props.serverName; const visit = visitGeneration; toolNotice.value = ''; const res = await api.blockTools(server, [name], ...incarnationArgs(review.value?.server.incarnation)); if (!isCurrent(server, visit)) return; await load(); if (!res.success && isCurrent(server, visit)) toolNotice.value = res.error || 'Block failed' }
// Spec 125: only a review change about this server's tools reloads the open
// review. A frame for another server, or one a skills change caused (marked
// `skills`), leaves the review and its scanning state alone. A frame with no
// detail (an older core, a local dispatch) still reloads.
function refreshAfterReviewChange(event: Event) {
  const payload = (event as CustomEvent<{ payload?: { server?: string; servers?: string[]; skills?: boolean } }>).detail?.payload
  if (payload?.skills) return
  if (payload?.servers && !payload.servers.includes(props.serverName)) return
  if (payload?.server && payload.server !== props.serverName) return
  scanning.value = false; rescanning.value = false; void load()
}
function refreshAfterServersChange() {
  if (readinessEventTimer) clearTimeout(readinessEventTimer)
  readinessEventTimer = setTimeout(() => {
    readinessEventTimer = null
    readinessChecks = 0
    void refreshReadiness()
  }, 150)
}
async function refreshAfterScanSettled(event: Event) {
  const serverName = (event as CustomEvent<{ server_name?: string }>).detail?.server_name
  if (serverName && serverName !== props.serverName) return
  scanning.value = false
  rescanning.value = false
  noScanRefused.value = false; scanSettledCount++ // the scan it asked for has run
  void load()
}
// Component reuse across /review/A -> /review/B: scan state and any pending force retry belong to the old server.
watch(() => props.serverName, () => { visitGeneration++; instructions.value = null; instructionsLoadError.value = ''; readinessChecks = 0; if (readinessTimer) clearTimeout(readinessTimer); readinessTimer = null; choices.clear(); titleTicks.value.clear(); review.value = null; allowedTools.value = []; clearFilters(); stateFilter.value = initialStateFilter(props.change); lastBlock.value = null; notice.value = ''; toolNotice.value = ''; approving.value = false; requarantining.value = false; refreshing.value = false; forceDialog.value?.close?.(); closeConfirm(); scanning.value = false; rescanning.value = false; fetchAttempt.value = null; noScanRefused.value = false; error.value = ''; void load() })
onMounted(() => {
  void load()
  window.addEventListener('mcpproxy:review-changed', refreshAfterReviewChange)
  window.addEventListener('mcpproxy:scan-settled', refreshAfterScanSettled)
  window.addEventListener('mcpproxy:servers-changed', refreshAfterServersChange)
  window.addEventListener('mcpproxy:instructions-changed', refreshAfterInstructionsChange)
})
onUnmounted(() => {
  active = false
  visitGeneration++ // invalidate a readiness request already in flight
  readinessRequestGeneration++
  if (readinessTimer) clearTimeout(readinessTimer)
  if (readinessEventTimer) clearTimeout(readinessEventTimer)
  window.removeEventListener('mcpproxy:review-changed', refreshAfterReviewChange)
  window.removeEventListener('mcpproxy:scan-settled', refreshAfterScanSettled)
  window.removeEventListener('mcpproxy:servers-changed', refreshAfterServersChange)
  window.removeEventListener('mcpproxy:instructions-changed', refreshAfterInstructionsChange)
})
</script>
