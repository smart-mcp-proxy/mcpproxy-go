<!--
  Spec 124 PR-3 (FR-060, FR-061, FR-065): the Activity page's "Sessions" view.

  It lists WORK sessions, one row per agent run, from GET /api/v1/work-sessions:
  the filter ("Failed only", with or without policy blocks), the order and the
  paging are the door's own, so the list is exact however long the log is.
  With a session in the address (`?ws=<id>`) it shows that session's failure
  timeline (SessionTimeline.vue) in place of the list.

  The table of MCP connections this view used to be (GET /sessions) is kept one
  level down, in the collapsed "Client connections" section: SessionConnections.
  The parent still fetches that list and passes it in.
-->
<template>
  <SessionTimeline v-if="timelineId" :key="timelineId" @open-calls="emit('open-calls', $event)" />

  <div v-else class="space-y-4" data-test="work-sessions">
    <div class="card bg-base-100 shadow-sm">
      <div class="card-body py-3 gap-3 max-sm:p-3">
        <div class="flex flex-wrap items-center gap-x-4 gap-y-2">
          <label class="label cursor-pointer gap-2 p-0 max-sm:min-h-11">
            <input
              type="checkbox"
              class="toggle toggle-sm toggle-primary"
              data-test="work-sessions-failed-toggle"
              :checked="failedOnly"
              @change="setFailedOnly(($event.target as HTMLInputElement).checked)"
            />
            <span class="label-text text-sm">Failed only</span>
          </label>
          <label
            v-if="failedOnly"
            class="label cursor-pointer gap-2 p-0 max-sm:min-h-11"
            title="A call MCPProxy itself refused (quarantine, a profile, a rate limit) is a policy block. Off: only sessions with another kind of failure."
          >
            <input
              type="checkbox"
              class="checkbox checkbox-sm"
              data-test="work-sessions-include-blocked"
              :checked="includeBlocked"
              @change="setIncludeBlocked(($event.target as HTMLInputElement).checked)"
            />
            <span class="label-text text-sm">Include blocked</span>
          </label>

          <div class="flex-1"></div>

          <label class="flex items-center gap-2 text-sm">
            <span class="text-base-content/70">Sort</span>
            <select
              class="select select-bordered select-sm max-sm:min-h-11"
              aria-label="Sort sessions"
              data-test="work-sessions-sort"
              :value="sortBy"
              @change="setSort(($event.target as HTMLSelectElement).value)"
            >
              <option value="last_activity">Last activity</option>
              <option value="last_failure">Last failure</option>
            </select>
          </label>
          <button
            type="button"
            class="btn btn-sm btn-outline gap-2 max-sm:min-h-11 border-[var(--ds-border)]"
            data-test="work-sessions-refresh"
            :aria-disabled="loading ? 'true' : undefined"
            :class="{ 'btn-disabled': loading }"
            @click="refresh()"
          >
            <UiIcon name="refresh" class="w-4 h-4" :class="{ 'animate-spin': loading }" />
            Refresh
          </button>
        </div>

        <p v-if="unattributedNote" class="text-xs text-base-content/70" data-test="work-sessions-unattributed-note">
          {{ unattributedNote }}
        </p>

        <p class="sr-only" role="status" aria-live="polite" aria-atomic="true">
          {{ (loading || (!loaded && !error)) ? 'Loading sessions' : error ? `Could not load the sessions: ${error}` : sessions.length === 0 ? 'No sessions to show' : `Showing sessions ${rangeText}` }}
        </p>

        <div v-if="error" class="alert alert-error" data-test="work-sessions-error">
          <UiIcon name="alert" class="w-5 h-5" />
          <span>{{ error }}</span>
          <button
            type="button"
            class="btn btn-sm btn-ghost gap-2 max-sm:min-h-11"
            data-test="work-sessions-retry"
            :aria-disabled="loading ? 'true' : undefined"
            :class="{ 'btn-disabled': loading }"
            @click="refresh()"
          >
            <span v-if="loading" class="loading loading-spinner loading-xs" aria-hidden="true"></span>
            {{ loading ? 'Retrying' : 'Retry' }}
          </button>
        </div>

        <div v-else-if="!loaded" class="flex justify-center py-12" data-test="work-sessions-loading">
          <span class="loading loading-spinner loading-lg"></span>
        </div>

        <div v-else-if="sessions.length === 0" class="text-center py-10 text-base-content/70" data-test="work-sessions-empty">
          <p class="text-lg">{{ shownEmpty.title }}</p>
          <p class="text-sm mt-1">{{ shownEmpty.hint }}</p>
        </div>

        <!-- While another filter, order or page is on its way the rows shown
             belong to the previous one: they are dimmed and cannot be opened. -->
        <div
          v-else
          class="overflow-x-auto transition-opacity"
          :class="stale ? 'opacity-50' : ''"
          :inert="stale || undefined"
          :aria-busy="stale ? 'true' : undefined"
          data-test="work-sessions-table-wrap"
        >
          <table class="table table-sm w-full table-fixed max-sm:[&_td]:px-1.5 max-sm:[&_th]:px-1.5" data-test="work-sessions-table">
            <caption class="sr-only">
              Work sessions: one row per agent run, with its calls, failures and the last failure.
            </caption>
            <!-- Nine facts in cells of two lines, and the table never scrolls
                 sideways (Spec 134 SC-006). The page's sidebar takes 16rem, so
                 a column appears only where there is room to read it: the last
                 failure from xl (below it, its facts fold into the client
                 cell), the agent token from 2xl. Below sm the two counts fold
                 into that cell as well, so it has the width for a run name.
                 Fixed widths go to the cells whose content has a known size. -->
            <thead>
              <tr>
                <th class="hidden 2xl:table-cell 2xl:w-[13%]">Agent token</th>
                <th class="xl:w-[22%] 2xl:w-[18%]"><span class="2xl:hidden">Agent · Client</span><span class="max-2xl:hidden">Client · Project</span></th>
                <th class="hidden md:table-cell md:w-[10rem]">Started · Duration</th>
                <th class="hidden sm:table-cell sm:w-[4rem] text-right">Calls</th>
                <th class="hidden sm:table-cell sm:w-[5.5rem] text-right">Failures</th>
                <th class="hidden xl:table-cell">Last failure · Reason</th>
                <th class="w-[5.75rem] sm:w-[6.5rem]"><span class="sr-only">Open timeline</span></th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="ws in sessions" :key="ws.id" data-test="work-sessions-row" :data-session="ws.id">
                <td class="hidden 2xl:table-cell" data-test="ws-token">
                  <router-link
                    v-if="sessionTokenName(ws)"
                    :to="tokenLink(sessionTokenName(ws))"
                    class="link link-hover text-sm break-words"
                  >{{ sessionTokenName(ws) }}</router-link>
                  <span v-else class="text-base-content/60" title="No agent token: the call used the API key or a client credential">—</span>
                </td>
                <td>
                  <!-- Below 2xl the token column folds into this cell. -->
                  <div v-if="sessionTokenName(ws)" class="2xl:hidden text-sm break-words" data-test="ws-token-narrow">
                    <router-link :to="tokenLink(sessionTokenName(ws))" class="link link-hover">{{ sessionTokenName(ws) }}</router-link>
                  </div>
                  <div data-test="ws-client">
                    <router-link
                      v-if="ws.client_id && !isTenant"
                      :to="scopeQuery.linkTo('clients', { client: ws.client_id, profile: '', token: '' })"
                      class="link link-hover text-sm font-medium break-words"
                    >{{ clientLabel(ws.client_id) }}</router-link>
                    <span v-else class="text-sm font-medium break-words">{{ ws.client_id ? clientLabel(ws.client_id) : ws.client_name ? `~${ws.client_name} (reported)` : (ws.surface || '—') }}</span>
                    <div v-if="clientNote(ws)" class="text-xs text-base-content/70 break-words">{{ clientNote(ws) }}</div>
                  </div>
                  <!-- The project, when the client disclosed one. -->
                  <div v-if="ws.project_name" class="text-xs text-base-content/70 break-words">
                    project: <span data-test="ws-project">{{ ws.project_name }}</span>
                  </div>
                  <!-- Below md the Started cell folds into this one. -->
                  <div class="md:hidden text-xs text-base-content/70 break-words mt-0.5" data-test="ws-started-narrow">
                    <span class="whitespace-nowrap">{{ formatDateTime(ws.started_at) }}</span> · <span class="whitespace-nowrap">{{ formatSessionDuration(ws.duration_ms) }} · {{ ws.status === 'active' ? 'active' : 'ended' }}</span>
                  </div>
                  <!-- Below sm the Calls and Failures cells fold into this one.
                       The count stays the FR-065 link to the session's calls. -->
                  <div class="sm:hidden text-xs flex flex-wrap items-center gap-x-3" data-test="ws-counts-narrow">
                    <router-link
                      :to="callsLink(ws)"
                      @click="onCallsClick($event, ws.id)"
                      class="link inline-flex min-h-11 items-center whitespace-nowrap"
                      :aria-label="`${ws.attempts} calls: open the Tool calls of session ${sessionLabel(ws)}`"
                      :data-test="`ws-narrow-calls-link-${ws.id}`"
                    >{{ ws.attempts }} {{ ws.attempts === 1 ? 'call' : 'calls' }}</router-link>
                    <span class="whitespace-nowrap" data-test="ws-failures-narrow"><span :class="failureClass(ws)">{{ ws.failures }} {{ ws.failures === 1 ? 'failure' : 'failures' }}</span><template v-if="ws.policy_blocks > 0"> · {{ ws.policy_blocks }} blocked</template></span>
                  </div>
                  <!-- Below xl the last-failure cell folds into this one. -->
                  <div v-if="ws.last_failure" class="xl:hidden text-xs mt-0.5" data-test="ws-reason-narrow">
                    <div class="break-words">{{ reasonText(ws) }}</div>
                    <div v-if="reasonWhere(ws)" class="text-base-content/70 break-words">{{ reasonWhere(ws) }}</div>
                    <div class="text-base-content/70 whitespace-nowrap">{{ formatDateTimeMillis(ws.last_failure.at) }}</div>
                    <div v-if="firstFailure(ws)" class="text-base-content/70 break-words">first failure <span class="whitespace-nowrap">{{ firstFailure(ws) }}</span></div>
                  </div>
                  <!-- FR-061: in the cell that shows at every width. -->
                  <div v-if="ws.truncated_start_at" class="mt-0.5">
                    <StateTag
                      tone="review"
                      data-test="ws-truncated"
                      :title="`Rows before ${formatDateTime(ws.truncated_start_at)} are no longer in the timeline of this session: retention dropped them from it`"
                    >Start trimmed</StateTag>
                  </div>
                  <!-- FR-014: the token above is one of several on this id. -->
                  <div v-if="ws.ownerless" class="mt-0.5">
                    <StateTag
                      tone="off"
                      data-test="ws-ownerless"
                      :title="OWNERLESS_NOTE"
                    >No single owner</StateTag>
                  </div>
                  <!-- The one case where the counts are not lifetime facts. -->
                  <div v-if="ws.rebuilt" class="mt-0.5">
                    <StateTag
                      tone="off"
                      data-test="ws-rebuilt"
                      title="The summary of this session was lost and rebuilt from the rows still in the log: its counts cover those rows only"
                    >Rebuilt from rows</StateTag>
                  </div>
                </td>
                <td class="hidden md:table-cell">
                  <div class="text-sm whitespace-nowrap" data-test="ws-started">{{ formatDateTime(ws.started_at) }}</div>
                  <div class="text-xs text-base-content/70 whitespace-nowrap">
                    <span class="sr-only">Duration: </span><span data-test="ws-duration">{{ formatSessionDuration(ws.duration_ms) }}</span>
                    · {{ ws.status === 'active' ? 'active' : 'ended' }}
                  </div>
                </td>
                <!-- FR-065: the count is the link to the session's rows in the
                     Tool calls view, at every width. -->
                <td class="hidden sm:table-cell text-right">
                  <router-link
                    :to="callsLink(ws)"
                    @click="onCallsClick($event, ws.id)"
                    class="link font-mono"
                    :title="`Tool calls of this session`"
                    :aria-label="`${ws.attempts} calls: open the Tool calls of session ${sessionLabel(ws)}`"
                    :data-test="`ws-calls-link-${ws.id}`"
                  ><span data-test="ws-calls">{{ ws.attempts }}</span></router-link>
                </td>
                <td class="hidden sm:table-cell text-right" data-test="ws-failures">
                  <span class="font-mono" :class="failureClass(ws)">{{ ws.failures }}</span>
                  <div v-if="ws.policy_blocks > 0" class="text-xs text-base-content/70 whitespace-nowrap">{{ ws.policy_blocks }} blocked</div>
                </td>
                <td class="hidden xl:table-cell">
                  <template v-if="ws.last_failure">
                    <!-- The plain reason first, then the class and the tool,
                         as the timeline's summary has them. A reason line
                         wraps: it is never cut. -->
                    <div data-test="ws-reason">
                      <div class="text-sm break-words" data-test="ws-reason-text">{{ reasonText(ws) }}</div>
                      <div v-if="reasonWhere(ws)" class="text-xs text-base-content/70 break-words" data-test="ws-reason-where"><span
                        v-if="reasonClass(ws)" class="font-medium" data-test="ws-error-class">{{ reasonClass(ws) }}</span><template
                        v-if="reasonClass(ws) && reasonTool(ws)"> · </template>{{ reasonTool(ws) }}</div>
                    </div>
                    <div class="text-xs text-base-content/70 break-words" data-test="ws-last-failure">
                      <span class="whitespace-nowrap">{{ formatDateTimeMillis(ws.last_failure.at) }}</span> · <span class="whitespace-nowrap">{{ formatRelative(ws.last_failure.at) }}</span>
                    </div>
                    <!-- With more than one failure, when the first one happened. -->
                    <div v-if="firstFailure(ws)" class="text-xs text-base-content/70 break-words" data-test="ws-first-failure">
                      first failure <span class="whitespace-nowrap">{{ firstFailure(ws) }}</span>
                    </div>
                  </template>
                  <span v-else class="text-base-content/60" data-test="ws-last-failure">—</span>
                </td>
                <td class="text-right">
                  <router-link
                    :to="timelineLink(ws)"
                    class="btn btn-sm btn-primary whitespace-nowrap max-sm:min-h-11"
                    :aria-label="`Open the timeline of session ${sessionLabel(ws)}`"
                    :data-test="`ws-open-${ws.id}`"
                  >Timeline</router-link>
                </td>
              </tr>
            </tbody>
          </table>
        </div>

        <div v-if="loaded && !error && total > 0" class="flex flex-wrap items-center justify-between gap-2">
          <span class="text-sm text-base-content/70" data-test="work-sessions-range">{{ rangeText }}</span>
          <div class="join">
            <button
              type="button"
              class="btn btn-sm join-item max-sm:min-h-11"
              data-test="work-sessions-prev"
              :aria-disabled="loading || atFirstPage ? 'true' : undefined"
              :class="{ 'btn-disabled': loading || atFirstPage }"
              @click="atFirstPage || goTo(shownOffset - PAGE_SIZE)"
            >Previous</button>
            <button
              type="button"
              class="btn btn-sm join-item max-sm:min-h-11"
              data-test="work-sessions-next"
              :aria-disabled="loading || atLastPage ? 'true' : undefined"
              :class="{ 'btn-disabled': loading || atLastPage }"
              @click="atLastPage || goTo(shownOffset + PAGE_SIZE)"
            >Next</button>
          </div>
        </div>

        <p class="text-xs text-base-content/70 max-w-[68ch]" data-test="work-sessions-note">
          A work session is one agent's run of work: one credential, one client, one project, until it has been idle for 30 minutes.
          <template v-if="isTenant">Counts are of the whole session, but only the calls to servers you can use, and are not reduced when retention removes rows.</template>
          <template v-else>Counts cover the whole session and are not reduced when retention removes rows.</template> Three kinds of session count only the rows they
          still know of: one marked "Rebuilt from rows", one that resumed after it had left this list, and one recorded before the upgrade
          that added this list, which was summarised then from the rows still in the log.
        </p>
      </div>
    </div>

    <details class="card bg-base-100 shadow-sm" data-test="sessions-connections">
      <summary class="cursor-pointer px-4 py-3 text-sm font-medium max-sm:min-h-11">
        Client connections ({{ props.sessions.length }})
      </summary>
      <div class="px-4 pb-4">
        <SessionConnections :sessions="props.sessions" />
      </div>
    </details>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onUnmounted, ref, watch } from 'vue'
import { useRoute, type RouteLocationRaw } from 'vue-router'
import api from '@/services/api'
import type { MCPSession, WorkSession, WorkSessionListParams } from '@/types/api'
import { useScopeQuery } from '@/composables/useScopeQuery'
import { useScopeLabels, type ScopeName } from '@/composables/useScopeLabels'
import { useAuthStore } from '@/stores/auth'
import { useSystemStore } from '@/stores/system'
import { formatDateTime, formatDateTimeMillis, formatRelative } from '@/utils/datetime'
import { OWNERLESS_NOTE, formatSessionDuration, sessionCallsPatch, sessionTokenName } from '@/utils/workSessions'
import SessionConnections from '@/components/activity/SessionConnections.vue'
import SessionTimeline from '@/components/activity/SessionTimeline.vue'
import StateTag from '@/components/StateTag.vue'
import UiIcon from '@/components/UiIcon.vue'

/** `open-calls`: the Tool calls link of that session was followed in this tab. */
const emit = defineEmits<{ (e: 'open-calls', session: string): void }>()
function onCallsClick(event: MouseEvent, session: string): void {
  // A click that opens another tab or window leaves this page as it is.
  if (event.button === 0 && !event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey) emit('open-calls', session)
}

const props = withDefaults(defineProps<{
  /** MCP connections (GET /sessions), fetched by the parent. */
  sessions: MCPSession[]
  /** The page's Auto-refresh switch: the list is read again every 30 s. */
  autoRefresh?: boolean
}>(), { autoRefresh: false })

const PAGE_SIZE = 25
const REFRESH_MS = 30_000

const route = useRoute()
const scopeQuery = useScopeQuery('activity')
const { valueLabel, chipLabel } = useScopeLabels()
const authStore = useAuthStore()
const systemStore = useSystemStore()

// ---- address ---------------------------------------------------------------

/** The session whose timeline the address names, if any. */
const timelineId = computed(() => scopeQuery.state.ws || '')
const failedOnly = computed(() => scopeQuery.state.failed === 'true')
/** The door's default is to count policy blocks as failures. */
const includeBlocked = computed(() => scopeQuery.state.include_blocked !== 'false')
type SortKey = 'last_activity' | 'last_failure'
/** "Failed only" reads newest failure first (User Story 1); the whole list, newest activity first. */
const defaultSort = computed<SortKey>(() => (failedOnly.value ? 'last_failure' : 'last_activity'))
/** The address names the order only when it is not the default of the current filter. */
const sortBy = computed<SortKey>(() => {
  const value = scopeQuery.state.sort
  return value === 'last_failure' || value === 'last_activity' ? value : defaultSort.value
})

function setFailedOnly(on: boolean): void {
  // "Include blocked" belongs to "Failed only": it leaves the address with it.
  scopeQuery.set({ failed: on ? 'true' : undefined, include_blocked: on ? scopeQuery.state.include_blocked : undefined })
}
function setIncludeBlocked(on: boolean): void {
  scopeQuery.set({ include_blocked: on ? undefined : 'false' })
}
function setSort(value: string): void {
  const key: SortKey = value === 'last_failure' ? 'last_failure' : 'last_activity'
  scopeQuery.set({ sort: key === defaultSort.value ? undefined : key })
}

/**
 * The same address with this session's timeline open: at its first failure
 * (the door's default), or at its most recent row when it never failed.
 */
function timelineLink(ws: WorkSession): RouteLocationRaw {
  const query: Record<string, string | string[] | null> = {}
  for (const [key, value] of Object.entries(route.query)) {
    if (value === undefined || key === 'at') continue
    query[key] = value as string | string[] | null
  }
  query.view = 'sessions'
  query.ws = ws.id
  if (ws.failures === 0) query.at = 'end'
  return { path: route.path, query }
}

// ---- scope (profile / client / token) --------------------------------------

/** Only the filters the build advertises: `chips` already applies that rule. */
const scopeChips = computed(() =>
  scopeQuery.chips.value.filter(chip => chip.name === 'profile' || chip.name === 'client' || chip.name === 'token'))

/**
 * A filter the work-session door cannot apply for this caller is not sent:
 * `-` (unattributed) has no meaning there, and the profile is not part of what
 * a signed-in user of the server edition may read, so the door would answer a
 * profile filter with nothing at all.
 */
function notApplied(chip: { name: string; value: string }): boolean {
  return chip.value === '-' || (chip.name === 'profile' && authStore.principalKind === 'tenant')
}
const scopeParams = computed(() => {
  const out: Pick<WorkSessionListParams, 'profile' | 'client' | 'token'> = {}
  for (const chip of scopeChips.value) {
    if (!notApplied(chip)) out[chip.name as ScopeName] = chip.value
  }
  return out
})
const unattributedNote = computed(() => {
  const skipped = scopeChips.value.filter(notApplied).map(chip => chipLabel(chip.name as ScopeName, chip.value))
  return skipped.length > 0
    ? `Not applied to work sessions: ${skipped.join(', ')}. The list below is not narrowed by ${skipped.length === 1 ? 'it' : 'them'}.`
    : ''
})
const scopeSummary = computed(() =>
  scopeChips.value
    .filter(chip => !notApplied(chip))
    .map(chip => chipLabel(chip.name as ScopeName, chip.value))
    .join(', '))

// ---- list ------------------------------------------------------------------

const sessions = ref<WorkSession[]>([])
const total = ref(0)
// The page of the list is not part of the address (a page number of a list
// that is ordered by time names other sessions a minute later). It is kept
// with the browser's history entry instead, so that coming back to the list
// (Back from the Tool calls of a session, a reload) opens the page that was
// left. The entry of a timeline opened from the list gets the same record, so
// a reload there does not forget the page either. A new visit has no such
// record and starts at the first page.
/** What the address says about WHICH sessions are listed, as it is written. */
function addressKey(): string {
  return JSON.stringify(['failed', 'include_blocked', 'sort', 'profile', 'client', 'token'].map(name => {
    const raw = route.query[name]
    const value = Array.isArray(raw) ? raw[0] : raw
    return typeof value === 'string' ? value : ''
  }))
}
/** The page this history entry has for the list its address names, if any. */
function rememberedOffset(): number | null {
  try {
    const saved = window.history.state?.wsList
    if (saved && saved.k === addressKey() && Number.isInteger(saved.o) && saved.o >= 0) return saved.o
  } catch { /* no history state to read */ }
  return null
}
function rememberOffset(value: number): void {
  try {
    window.history.replaceState({ ...window.history.state, wsList: { k: addressKey(), o: value } }, '')
  } catch { /* the page still works without the record */ }
}

/** The page asked for, and the page the rows on screen belong to. */
const offset = ref(rememberedOffset() ?? 0)
const shownOffset = ref(0)
const shownKey = ref('')
/** The empty-state text of the answer on screen. */
const shownEmpty = ref({ title: '', hint: '' })
const loading = ref(false)
const loaded = ref(false)
const error = ref('')
let loadSeq = 0

// url-filter-contract.md rule 1: with profile, client or token in the address,
// the first request waits until the build has said which of them it accepts.
// Otherwise it would go out unfiltered and list every session.
let scopeReady = false
let waitingForScope = false
const urlNamesScope = (): boolean =>
  ['profile', 'client', 'token'].some(name => {
    // The first value of a repeated parameter counts, as the filter reads it.
    const raw = route.query[name]
    const value = Array.isArray(raw) ? raw[0] : raw
    return typeof value === 'string' && value !== ''
  })

let unmounted = false
async function load(): Promise<void> {
  if (timelineId.value || unmounted) return
  if (!scopeReady) {
    // One wait: a call that arrives meanwhile (the filters becoming known
    // changes what is asked) is served by the request this one sends.
    if (waitingForScope) return
    waitingForScope = true
    if (urlNamesScope()) await systemStore.waitForScopeFeatures()
    waitingForScope = false
    scopeReady = true
    // The view may have been left, or a timeline opened, during the wait.
    if (timelineId.value || unmounted) return
  }
  const seq = ++loadSeq
  const key = listKey.value
  // What an empty answer to THIS request means; the filters may move on
  // before it arrives.
  const empty = emptyText()
  const params: WorkSessionListParams = { limit: PAGE_SIZE, offset: offset.value, sort: sortBy.value, ...scopeParams.value }
  if (failedOnly.value) {
    params.failed = true
    if (!includeBlocked.value) params.include_blocked = false
  }
  loading.value = true
  try {
    const response = await api.getWorkSessions(params)
    if (seq !== loadSeq) return
    const rows = response?.sessions ?? []
    const count = response?.total ?? rows.length
    // The page is past the end (sessions were removed since it was opened):
    // show the last page that exists instead of an empty one.
    if (rows.length === 0 && count > 0 && offset.value > 0) {
      offset.value = Math.floor((count - 1) / PAGE_SIZE) * PAGE_SIZE
      void load()
      return
    }
    // Retry goes away with the error, and the keyboard focus with it.
    const recovered = !!error.value
    sessions.value = rows
    total.value = count
    // The door clamps an offset past the end; follow it so the range is true.
    offset.value = response?.offset ?? offset.value
    shownOffset.value = offset.value
    rememberOffset(offset.value)
    shownKey.value = key
    shownEmpty.value = empty
    error.value = ''
    loaded.value = true
    if (recovered) {
      void nextTick(() => {
        const active = document.activeElement
        if (!active || active === document.body || !active.isConnected) focusFirst(['[data-test="work-sessions-refresh"]'])
      })
    }
  } catch (err) {
    if (seq !== loadSeq) return
    error.value = err instanceof Error && err.message ? err.message : 'Failed to load sessions'
  } finally {
    if (seq === loadSeq) loading.value = false
  }
}

// The paging buttons, Refresh and Retry are never `disabled`: that would take
// the keyboard focus away from the button that was just pressed (while its
// page is read, or when the page it opened is the first or the last one).
// They say `aria-disabled`, and a press then asks for nothing.
const atFirstPage = computed(() => shownOffset.value === 0)
const atLastPage = computed(() => shownOffset.value + sessions.value.length >= total.value)
function goTo(next: number): void {
  if (loading.value) return
  offset.value = Math.max(0, next)
  void load()
}

function refresh(): void {
  if (loading.value) return
  void load()
}

/** Everything that selects WHICH sessions are listed: a change starts at page one. */
const listKey = computed(() => JSON.stringify([
  failedOnly.value, includeBlocked.value, sortBy.value,
  scopeParams.value.profile ?? '', scopeParams.value.client ?? '', scopeParams.value.token ?? '',
]))
let listedAddress = addressKey()
/**
 * Another filter or order in the address is another list: its first page.
 * (The list key also changes when the build says which filters it accepts;
 * the address is the same then, and so is the page.)
 */
function followAddress(listChanged: boolean): boolean {
  const now = addressKey()
  if (now === listedAddress) return false
  listedAddress = now
  if (!listChanged) {
    // A filter this list does not apply ("unattributed", a profile for a
    // signed-in user) came or went: the same list under another address. The
    // page stays, and its record is written again under the address as it is.
    if (!timelineId.value && loaded.value) rememberOffset(offset.value)
    return false
  }
  offset.value = 0
  return true
}
void load()
/** Another filter, order or page was asked for and has not arrived. */
const stale = computed(() => loading.value && (shownKey.value !== listKey.value || shownOffset.value !== offset.value))

// Opening a timeline replaces the list, and with it the link that had the
// focus. Focus follows: to the timeline's heading, and on the way back to the
// row the timeline was opened from (or to the first control of the list).
let lastOpened = timelineId.value // a page reloaded at a timeline returns to that row too
function focusFirst(selectors: string[]): void {
  for (const selector of selectors) {
    const el = document.querySelector<HTMLElement>(selector)
    if (el) {
      el.focus()
      return
    }
  }
}
// One watcher for the two things the address decides: WHICH sessions are
// listed, and whether a timeline is shown instead of the list. The browser's
// Back can change both at once, and the list is then read once.
watch([listKey, timelineId, () => addressKey()], async ([key, id], [keyBefore, before]) => {
  const moved = followAddress(key !== keyBefore)
  // Only the address changed: the list on screen is the list it names.
  if (key === keyBefore && id === before) return
  if (id) {
    // A filter that changed under an open timeline reads nothing.
    if (id === before) return
    loadSeq++ // a list answer still on its way belongs to a view that is gone
    lastOpened = id
    // A timeline is a history entry of its own, and it keeps the list page
    // too. An entry that is come back to has its record: that one stands (the
    // list on screen a moment ago may be another one). A timeline opened from
    // the list gets the page of that list.
    const saved = rememberedOffset()
    if (saved !== null) offset.value = saved
    else if (!before && loaded.value) rememberOffset(offset.value)
    await nextTick()
    focusFirst(['[data-test="timeline-heading"]'])
    return
  }
  if (!before) {
    // From one list to another. A filter switched on this entry starts at the
    // first page; the browser's Back to another list entry opens the page
    // that entry was left on, which its record names.
    const saved = moved ? rememberedOffset() : null
    if (saved !== null) offset.value = saved
    void load()
    return
  }
  // Back from a timeline: the same page of the list, read again. The entry
  // returned to says which page that is, when it has a record (the browser's
  // Back to the list entry); the panel may be a new one that never showed it
  // (the timeline was reloaded, or opened in a tab of its own). Focus goes
  // to the row that was opened, unless the user has put it somewhere else
  // while the answer was on its way.
  const saved = rememberedOffset()
  if (saved !== null) offset.value = saved
  const held = document.activeElement
  await load()
  await nextTick()
  const now = document.activeElement
  if (now && now !== document.body && now !== held && now.isConnected) return
  focusFirst([`[data-test="ws-open-${lastOpened}"]`, '[data-test="work-sessions-failed-toggle"]'])
})

let timer: ReturnType<typeof setInterval> | null = null
watch(() => props.autoRefresh, on => {
  if (timer) clearInterval(timer)
  timer = on ? setInterval(() => { if (!loading.value) void load() }, REFRESH_MS) : null
}, { immediate: true })
onUnmounted(() => {
  unmounted = true
  if (timer) clearInterval(timer)
  loadSeq++
})

const rangeText = computed(() => {
  if (sessions.value.length === 0) return `0 of ${total.value}`
  return `${shownOffset.value + 1}–${shownOffset.value + sessions.value.length} of ${total.value}`
})

/** What an empty answer means under the filters as they are now. */
function emptyText(): { title: string; hint: string } {
  if (scopeSummary.value && failedOnly.value) {
    // The filters may match sessions that did not fail: the switch first.
    return {
      title: `No failed sessions for ${scopeSummary.value}`,
      hint: includeBlocked.value
        ? 'Switch off "Failed only" to see every session of these filters, or remove a filter chip above.'
        : 'Switch on "Include blocked" to count policy blocks, switch off "Failed only", or remove a filter chip above.',
    }
  }
  if (scopeSummary.value) {
    return { title: `No sessions for ${scopeSummary.value}`, hint: 'Remove a filter chip above to see more.' }
  }
  if (failedOnly.value) {
    return {
      title: 'No failed sessions',
      hint: includeBlocked.value
        ? 'No session in the log has a failure. Switch off "Failed only" to see every session.'
        : 'No session has a failure other than a policy block. Switch on "Include blocked" to count those.',
    }
  }
  return { title: 'No work sessions yet', hint: 'A session appears here when an agent or a script calls a tool.' }
}

// ---- row text --------------------------------------------------------------

const clientLabel = (id: string): string => valueLabel('client', id)

/** The second line of the client cell: what the client reported, and the run name. */
function clientNote(ws: WorkSession): string {
  const parts: string[] = []
  if (ws.client_id && ws.client_name) parts.push(`~${ws.client_name} (reported)`)
  if (ws.run_name) parts.push(`run: ${ws.run_name}`)
  return parts.join(' · ')
}

function sessionName(ws: WorkSession): string {
  return ws.run_name || sessionTokenName(ws) || (ws.client_id ? clientLabel(ws.client_id) : '') || ws.client_name || ws.surface || ws.id
}
/**
 * The name a link carries. A work session is one credential, one client and
 * one project from one start, so the name says all four: two runs of one token
 * differ by the project or the client, or by when they started (to the
 * millisecond: parallel runs start within the same second).
 */
function sessionLabel(ws: WorkSession): string {
  const name = sessionName(ws)
  const token = sessionTokenName(ws)
  const client = ws.client_id ? clientLabel(ws.client_id) : (ws.client_name || '')
  const parts = [name]
  if (token && token !== name) parts.push(`token ${token}`)
  if (client && client !== name) parts.push(`client ${client}`)
  if (ws.project_name) parts.push(`project ${ws.project_name}`)
  parts.push(`started ${formatDateTimeMillis(ws.started_at)}`)
  return parts.join(', ')
}

/** When the first failure happened, if the session had more than one. */
function firstFailure(ws: WorkSession): string {
  if (!ws.first_failure_at || !ws.last_failure || ws.failures <= 1) return ''
  return formatDateTimeMillis(ws.first_failure_at)
}

/** A signed-in user of the server edition has a token page of their own; the
 * administrator's list answers them 403. */
function tokenLink(name: string): RouteLocationRaw {
  return isTenant.value ? { path: '/my/tokens' } : scopeQuery.linkTo('tokens', { token: name, profile: '', client: '' })
}
/** The client roster, like the token list, is the administrator's. */
const isTenant = computed(() => authStore.principalKind === 'tenant')

/**
 * FR-065: the session's rows in the Tool calls view. A page filter that this
 * list did not apply is not carried along: the list showed the session without
 * it, and the calls view would apply it and could come up empty.
 */
function callsLink(ws: WorkSession): RouteLocationRaw {
  // The profile is the session's latest one, not a fact of each call: the
  // list counts the whole session, so the calls are not narrowed by it.
  const patch: Record<string, string> = { ...sessionCallsPatch(ws.id), profile: '' }
  // FR-014: a session with no single owner counts the calls of every
  // credential in it, and the token filter would hide all but one's.
  if (ws.ownerless) patch.token = ''
  for (const chip of scopeChips.value) if (notApplied(chip)) patch[chip.name] = ''
  return scopeQuery.linkTo('activity', patch)
}

/** Red for a failure that is not a policy block, amber when blocks are all there is. */
function failureClass(ws: WorkSession): string {
  if (ws.failures - ws.policy_blocks > 0) return 'ws-failures-real font-semibold'
  return ws.failures > 0 ? 'ws-failures-blocked font-semibold' : 'text-base-content/60'
}

function reasonText(ws: WorkSession): string {
  const failure = ws.last_failure
  if (!failure) return ''
  if (failure.reason) return failure.reason
  if (failure.policy_block) return 'Blocked by MCPProxy'
  return failure.error_class || failure.error_code || 'Failed'
}

/** The error class, unless the reason line is that class already. */
function reasonClass(ws: WorkSession): string {
  const errorClass = ws.last_failure?.error_class ?? ''
  return errorClass && errorClass !== reasonText(ws) ? errorClass : ''
}

function reasonTool(ws: WorkSession): string {
  const failure = ws.last_failure
  if (!failure) return ''
  return failure.server && failure.tool ? `${failure.server}:${failure.tool}` : (failure.tool || failure.server || '')
}

/** The second line of a failure: its class and where it happened. */
function reasonWhere(ws: WorkSession): string {
  return [reasonClass(ws), reasonTool(ws)].filter(Boolean).join(' · ')
}
</script>

<style scoped>
/* The --status-* tokens exist for the two default themes only. */
.ws-failures-real { color: var(--status-error, var(--tone-error)); }
.ws-failures-blocked { color: var(--status-review, var(--tone-warning)); }
</style>
