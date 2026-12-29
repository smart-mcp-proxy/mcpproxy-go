<template>
  <div class="space-y-6" data-test="usage-view">
    <!-- Controls: window + filters -->
    <div class="flex flex-wrap items-center gap-3">
      <div class="join" data-test="usage-window-selector">
        <button
          v-for="w in windows"
          :key="w.value"
          class="btn btn-sm join-item"
          :class="window === w.value ? 'btn-primary' : 'btn-ghost'"
          :data-test="`usage-window-${w.value}`"
          @click="setWindow(w.value)"
        >
          {{ w.label }}
        </button>
      </div>

      <!-- url-filter-contract.md `from`/`to` row, rule 5: a deep-linked range
           that is not one of the three Usage presets (24h/7d/all) is shown
           to the request as `window=all` (T113 — never silently omitted,
           which would ask the backend for its 24h default under a URL that
           promised something else) but rendered here as a disabled chip so
           the operator sees it was not actually honoured, rather than
           quietly getting "all" with no explanation. -->
      <span
        v-if="usageRangeNotApplied"
        class="badge badge-ghost badge-sm gap-1"
        data-test="usage-range-not-applied-chip"
        :title="t('usage.view.rangeNotAppliedTitle')"
      >
        {{ t('usage.view.rangeNotApplied') }}
      </span>

      <!--
        F30 (#1046): both selects carry their purpose only in their option
        text, so a screen reader announces "combo box" with no idea what it
        filters. They went unnoticed by the original audit because Usage had
        no route of its own then; #1044 made it the landing page and brought
        them onto "/", where the committed a11y sweep now reaches them.
      -->
      <select v-model="status" :aria-label="t('usage.view.filterStatusAria')" class="select select-sm select-bordered" data-test="usage-status-filter" @change="reload">
        <option value="">{{ t('usage.view.allStatuses') }}</option>
        <option value="success">{{ t('usage.view.statusSuccess') }}</option>
        <option value="error">{{ t('usage.view.statusErrors') }}</option>
        <option value="blocked">{{ t('usage.view.statusBlocked') }}</option>
        <option value="rejected">{{ t('usage.view.statusRejected') }}</option>
      </select>

      <select v-model="sort" :aria-label="t('usage.view.sortAria')" class="select select-sm select-bordered" data-test="usage-sort" @change="reload">
        <option value="resp_bytes">{{ t('usage.view.sortRespBytes') }}</option>
        <option value="calls">{{ t('usage.view.sortCalls') }}</option>
        <option value="error_rate">{{ t('usage.view.sortErrorRate') }}</option>
        <option value="p95">{{ t('usage.view.sortP95') }}</option>
      </select>

      <!--
        F9: `opacity-*` multiplies alpha on base-content and lands under AA
        (this one measured 3.16:1 on corporate). #1054 replaced the
        `text-base-content/NN` ramp and `.stat-*` with the AA-checked
        `--tone-muted`, but the raw opacity utility was never covered — and
        nothing caught it until #1044 moved this view onto "/", where the
        committed contrast sweep walks. Same visual intent, measured colour.
      -->
      <span v-if="data" class="text-xs text-base-content/60 ml-auto" data-test="usage-freshness">
        {{ t('usage.view.updated', { when: freshnessLabel }) }}
      </span>
    </div>

    <!-- Spec 108-j J4/J5 (FR-031): the profile/client/token this view is
         narrowed to, as removable chips, with the pickers that write them. -->
    <div class="empty:hidden" data-test="usage-view-as"><ViewAs /></div>
    <div
      v-if="scopeQuery && (scopeChipsVisible || scopePickersVisible)"
      class="flex flex-wrap items-end gap-3"
      data-test="usage-scope-chips"
    >
      <ScopeFilterSelects page="usage" :scope-query="scopeQuery" allow-unattributed />
      <ScopeChips page="usage" :scope-query="scopeQuery" :unavailable="scopeUnavailableNames" />
    </div>

    <!-- Tokens-saved headline (FR-007) -->
    <div v-if="data" class="stats stats-vertical sm:stats-horizontal shadow w-full" data-test="usage-tokens-saved">
      <!--
        Audit finding F23 (#1046): this tile "did not move" after 16 further
        tool calls. It is not supposed to. It is a STRUCTURAL estimate computed
        from the current tool catalog — the cost of putting every upstream tool
        in the agent's context versus what retrieve_tools returns for one query —
        so it moves when servers or tools change, never per call. The number was
        right; the label ("Tokens saved", beside per-window call counts) said
        cumulative-savings-so-far. It now says what it measures, and the tooltip
        says how it is derived.
      -->
      <!-- Spec 108-j J12: the tokens-saved figure is a structural property of the
           whole catalogue, so the backend zeroes it for a scoped read. Printing
           that 0 would read as "nothing saved". -->
      <div v-if="scopeApplied" class="stat" data-test="usage-tokens-saved-scoped">
        <div class="stat-title">{{ t('usage.view.tokensSaved') }}</div>
        <div class="stat-value text-base font-normal text-base-content/70">{{ t('usage.view.notComputedFiltered') }}</div>
        <div class="stat-desc">{{ t('usage.view.removeFilterHint') }}</div>
      </div>
      <div v-else class="stat" data-test="usage-tokens-saved-tile">
        <div class="stat-title flex items-center gap-1">
          {{ t('usage.view.tokensSavedPerRequest') }}
          <span
            class="cursor-help opacity-50"
            aria-hidden="true"
            :title="tokensSavedExplainer"
          >ⓘ</span>
        </div>
        <div class="stat-value text-success" :title="tokensSavedExplainer">
          {{ formatNumber(data.tokens_saved) }}
          <span
            v-if="data.tokens_saved_estimated"
            class="badge badge-ghost badge-sm align-middle ml-1"
            data-test="usage-tokens-saved-estimate-badge"
            :title="t('usage.view.estimateTitle')"
          >{{ t('usage.view.estimate') }}</span>
        </div>
        <div class="stat-desc">
          {{ t('usage.view.smallerContext', { percent: data.tokens_saved_percentage.toFixed(1) }) }} ·
          <span class="text-base-content/60">{{ t('usage.view.tracksCatalog') }}</span>
        </div>
      </div>
      <!--
        Calls and errors come from the response, which counts the same
        population as the Activity Log's own header — see usageHeadline for why
        summing `tools` here was wrong (F1, #1046).
      -->
      <div class="stat" data-test="usage-calls-tile">
        <div class="stat-title">{{ t('usage.view.calls') }}</div>
        <div class="stat-value">{{ formatNumber(headline.calls) }}</div>
        <!--
          "Active tools" counts the same population the charts below chart:
          names that have completed at least one call (F22, #1046). Counting the
          whole rollup here would print "6 active tools" over a histogram
          labelled "3 tools" on the same screen.
        -->
        <div class="stat-desc">
          {{ t('usage.view.activeTools', { count: activeToolCount }, activeToolCount) }}
          <!--
            The per-tool list is truncated to top-N server-side, so this count
            is of what is CHARTED, not of everything that ran. Say so rather
            than print a total that quietly excludes the tail.
          -->
          <span v-if="data.other" :title="t('usage.view.foldedTitle', { total: data.other.tools_folded })">
            {{ t('usage.view.folded', { total: data.other.tools_folded }) }}
          </span>
          ({{ windowLabel }})
        </div>
      </div>
      <div class="stat" data-test="usage-errors-tile">
        <div class="stat-title">{{ t('usage.view.errors') }}</div>
        <div class="stat-value" :class="headline.errors > 0 ? 'text-error' : ''">{{ formatNumber(headline.errors) }}</div>
        <div class="stat-desc">{{ t('usage.view.overallErrorRate', { rate: headline.errorRate }) }}</div>
      </div>
    </div>

    <!-- Loading -->
    <div v-if="loading && !data" class="flex justify-center py-16" data-test="usage-loading">
      <span class="loading loading-spinner loading-lg"></span>
    </div>

    <!-- Error -->
    <div v-else-if="error" class="alert alert-error" data-test="usage-error">
      <span>{{ error }}</span>
      <button class="btn btn-sm" @click="reload">{{ t('common.actions.retry') }}</button>
    </div>

    <!-- Contradictory server/tool (rule 8, zcode F1): no REST request can
         express both, so none is issued — never the unfiltered aggregate. -->
    <div
      v-else-if="filterConflict"
      class="card bg-base-200 border border-warning/40"
      data-test="usage-conflict-empty-state"
    >
      <div class="card-body items-center text-center py-12">
        <h3 class="font-semibold text-lg mt-2">{{ t('usage.view.conflictHeading') }}</h3>
        <p class="text-sm text-base-content/60 max-w-md">
          <i18n-t keypath="usage.view.conflictBody" scope="parent">
            <template #server><code>server={{ filterServer }}</code></template>
            <template #tool><code>tool={{ filterTool }}</code></template>
          </i18n-t>
        </p>
        <button class="btn btn-sm btn-primary mt-2" data-test="usage-conflict-clear" @click="clearScopeConflict">
          {{ t('usage.view.clearFilter') }}
        </button>
      </div>
    </div>

    <!-- Empty / low-data state (FR-009) -->
    <div
      v-else-if="data && isEmpty"
      class="card bg-base-200 border border-base-300"
      data-test="usage-empty-state"
    >
      <div class="card-body items-center text-center py-12">
        <svg class="w-12 h-12 opacity-40" fill="none" stroke="currentColor" viewBox="0 0 24 24">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d="M9 19v-6a2 2 0 00-2-2H5a2 2 0 00-2 2v6a2 2 0 002 2h2a2 2 0 002-2zm0 0V9a2 2 0 012-2h2a2 2 0 012 2v10m-6 0a2 2 0 002 2h2a2 2 0 002-2m0 0V5a2 2 0 012-2h2a2 2 0 012 2v14a2 2 0 01-2 2h-2a2 2 0 01-2-2z" />
        </svg>
        <h3 class="font-semibold text-lg mt-2">{{ scopeSummary ? t('usage.view.noCallsFor', { scope: scopeSummary, window: windowLabel }) : t('usage.view.noDataYet') }}</h3>
        <p v-if="scopeSummary" class="text-sm text-base-content/60 max-w-md" data-test="usage-scoped-empty">
          {{ t('usage.view.removeChipHint') }}
        </p>
        <p v-else class="text-sm text-base-content/60 max-w-md">
          {{ t('usage.view.emptyHint') }}
        </p>
        <button v-if="window !== 'all' || status" class="btn btn-sm btn-primary mt-2" data-test="usage-empty-widen" @click="resetFilters">
          {{ t('usage.view.showAllTime') }}
        </button>
      </div>
    </div>

    <!-- Charts grid -->
    <div v-else-if="data" class="grid grid-cols-1 lg:grid-cols-2 gap-6" data-test="usage-charts">
      <div class="card bg-base-100 shadow">
        <div class="card-body p-4">
          <CallHistogram :tools="data.tools" @select-tool="onSelectTool" />
        </div>
      </div>
      <div class="card bg-base-100 shadow">
        <div class="card-body p-4">
          <ResponseSizeRanking :tools="data.tools" />
        </div>
      </div>
      <div class="card bg-base-100 shadow">
        <div class="card-body p-4">
          <ErrorRateChart :tools="data.tools" />
        </div>
      </div>
      <div class="card bg-base-100 shadow">
        <div class="card-body p-4">
          <Timeline :buckets="data.timeline" :window="window" @select-bucket="onSelectBucket" />
        </div>
      </div>

      <!-- "other" fold note when the per-tool list was truncated -->
      <div v-if="data.other" class="lg:col-span-2 text-xs text-base-content/60 text-center" data-test="usage-other-note">
        {{ t('usage.view.otherNote', { count: data.other.tools_folded, calls: t('usage.view.callsCount', { count: data.other.calls }, data.other.calls) }, data.other.tools_folded) }}
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, onUnmounted, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRoute, useRouter } from 'vue-router'
import api from '@/services/api'
import { useAuthStore } from '@/stores/auth'
import { isScopeParamAvailable, useScopeQuery, splitScopeTool, usageWindowFor } from '@/composables/useScopeQuery'
import { useScopeLabels, type ScopeName } from '@/composables/useScopeLabels'
import { useSystemStore } from '@/stores/system'
import { useProfilesStore } from '@/stores/profiles'
import { pickScopeParams, scopeParamsKey } from '@/utils/scopeParams'
import ScopeChips from '@/components/scope/ScopeChips.vue'
import ViewAs from '@/components/ViewAs.vue'
import ScopeFilterSelects from '@/components/scope/ScopeFilterSelects.vue'
import type { UsageAggregateResponse, UsageWindow, UsageSort, UsageStatus, UsageToolStat } from '@/types'
import { formatNumber, partitionUsageTools, usageHeadline } from '@/utils/usageFormat'
import CallHistogram from '@/components/usage/CallHistogram.vue'
import ResponseSizeRanking from '@/components/usage/ResponseSizeRanking.vue'
import ErrorRateChart from '@/components/usage/ErrorRateChart.vue'
import Timeline from '@/components/usage/Timeline.vue'

const { t } = useI18n()

const windows: { value: UsageWindow; label: string }[] = [
  { value: '24h', label: t('usage.view.window24h') },
  { value: '7d', label: t('usage.view.window7d') },
  { value: 'all', label: t('usage.view.windowAll') },
]

const window = ref<UsageWindow>('24h')
const status = ref<UsageStatus | ''>('')
const sort = ref<UsageSort>('resp_bytes')

const data = ref<UsageAggregateResponse | null>(null)
const loading = ref(false)
const error = ref<string | null>(null)
let refreshTimer: ReturnType<typeof setInterval> | null = null

const authStore = useAuthStore()
// Undefined when the view is mounted without a router installed — several
// unit suites do exactly that (Tools.vue and Servers.vue guard the same way),
// and useScopeQuery() itself calls useRoute()/useRouter().
const route = useRoute() as ReturnType<typeof useRoute> | undefined
const router = useRouter() as ReturnType<typeof useRouter> | undefined
const scopeQuery = route ? useScopeQuery('usage') : undefined
const systemStore = useSystemStore()
const profilesStore = useProfilesStore()
const { chipLabel } = useScopeLabels()

// ---- Spec 108-j: profile / client / token scope ----------------------------
const SCOPE_URL_NAMES = ['profile', 'client', 'token'] as const
/** The three REST names the page applies right now, from useScopeQuery.toRest()
 * (rule 7: none while the build does not advertise them). */
const usageScopeParams = computed(() => pickScopeParams(scopeQuery?.toRest()))
const scopeApplied = computed(() => Object.keys(usageScopeParams.value).length > 0)
const scopeKey = computed(() => scopeParamsKey(usageScopeParams.value))
const scopeChipsVisible = computed(() =>
  Boolean(scopeQuery?.chips.value.some(chip => (SCOPE_URL_NAMES as readonly string[]).includes(chip.name))) ||
  scopeUnavailableNames.value.length > 0
)
// The pickers show whenever the build advertises a filter this page registers.
const scopePickersVisible = computed(() => SCOPE_URL_NAMES.some(name => isScopeParamAvailable(name)))
/** "Profile: Work Read-only": for the empty state. */
const scopeSummary = computed(() =>
  (scopeQuery?.chips.value ?? [])
    .filter(chip => (SCOPE_URL_NAMES as readonly string[]).includes(chip.name))
    .map(chip => chipLabel(chip.name as ScopeName, chip.value))
    .join(', ')
)
const scopeWaitTimedOut = ref(false)
const scopeUnavailableNames = computed(() => {
  if (!scopeWaitTimedOut.value || !route) return []
  return SCOPE_URL_NAMES.filter(name => {
    const raw = route.query[name]
    return typeof raw === 'string' && raw !== '' && !isScopeParamAvailable(name)
  })
})

// Spec 109-k (activity-scope-filters), T119: Usage had no `server`/`tool`
// deep-link support at all — a link built with `?server=<n>` (a server
// card's stats line, a future Clients-row link) landed on the unfiltered
// aggregate. Read once on mount: this page has no picker of its own for
// either, they only ever arrive as an incoming filter.
const filterServer = ref('')
const filterTool = ref('')
// T113: the raw `from`/`to` values, kept only to drive the "not applied on
// Usage" chip below — the actual request always goes through
// `usageWindowFor`, never these directly.
const rawFrom = ref('')
const rawTo = ref('')
function applyScopeQueryParams(): void {
  if (!route) return
  const server = route.query.server
  if (typeof server === 'string') filterServer.value = server
  const tool = route.query.tool
  if (typeof tool === 'string') filterTool.value = tool
  // url-filter-contract.md `from`/`to` row ("Usage: window"): a deep link
  // (a server card's "last 24h" stats line, a future Clients-row link, a
  // shared URL) carries `from`/`to`, not `window` — without this the window
  // picker ignored it entirely and Usage always opened on the default 24h
  // no matter what the URL said.
  const from = route.query.from
  rawFrom.value = typeof from === 'string' ? from : ''
  const to = route.query.to
  rawTo.value = typeof to === 'string' ? to : ''
  if (rawFrom.value || rawTo.value) {
    window.value = usageWindowFor(rawFrom.value || undefined, rawTo.value || undefined) as UsageWindow
  }
}
applyScopeQueryParams()

/** Rule 5: a `from`/`to` present in the URL that is not one of the three
 * named presets still issues `window=all` (T113), but the operator should
 * see that the exact range they linked to was not actually honoured. */
const usageRangeNotApplied = computed(() => {
  if (!rawFrom.value && !rawTo.value) return false
  if (rawTo.value) return true // an explicit end time is never one of the three presets
  return rawFrom.value !== '-24h' && rawFrom.value !== '-7d'
})

const windowLabel = computed(() => {
  switch (window.value) {
    case '24h': return t('usage.view.windowLast24h')
    case '7d': return t('usage.view.windowLast7d')
    default: return t('usage.view.windowAllTime')
  }
})

const headline = computed(() => usageHeadline(data.value))

/** Tools that have completed at least one call — what the charts below chart. */
const activeToolCount = computed(
  () => partitionUsageTools(data.value?.tools ?? []).completed.length
)

/**
 * How the tokens-saved figure is derived, in one sentence an operator can act
 * on. F23 (#1046): the chip and this tile carried the product's headline claim
 * with no explanation of what window it covered or why it never moved.
 */
const tokensSavedExplainer = t('usage.view.tokensSavedExplainer')

const isEmpty = computed(() => {
  if (!data.value) return false
  return data.value.tools.length === 0 && data.value.timeline.length === 0
})

const freshnessLabel = computed(() => {
  const ms = data.value?.freshness_ms ?? 0
  if (ms < 1000) return t('usage.view.justNow')
  if (ms < 60_000) return t('usage.view.secondsAgo', { count: Math.round(ms / 1000) }, Math.round(ms / 1000))
  return t('usage.view.minutesAgo', { count: Math.round(ms / 60_000) }, Math.round(ms / 60_000))
})

// Requests can overlap — the 30s auto-refresh, a window switch and a filter
// reset all call reload() and there is no cancellation. Without sequencing, a
// slower earlier response can land last and repaint the panel with data for a
// window the user already moved off. Only the newest request may write state.
let reloadSeq = 0

/** Rule 8: `server`/`tool` disagree on the server — no REST request can
 * express both. The page must issue no request and show the conflict empty
 * state instead of silently falling back to the unfiltered aggregate
 * (zcode review round 1, F1). */
const filterConflict = computed(
  () => splitScopeTool(filterTool.value || undefined, filterServer.value || undefined).conflict === true
)

function clearScopeConflict(): void {
  filterServer.value = ''
  filterTool.value = ''
  if (router) {
    const query = { ...route?.query }
    delete query.server
    delete query.tool
    router.replace({ query })
  }
  reload()
}

async function reload() {
  if (!scopeReady) await scopeReadyPromise
  // Spec 107 FR-041 / cross-review round 2, chunk 4 P1: GET /activity/usage
  // is an admin-only core door (named must-refuse, rest-endpoints.md §8).
  // Usage is the tenant dashboard's DEFAULT landing panel, so an unguarded
  // reload() here drew a 403 on every tenant page load and every 30s
  // refresh, regardless of entry point (mount, interval, window/filter
  // change) — guard the fetch itself rather than each caller.
  if (authStore.principalKind === 'tenant') return
  // Rule 8 (zcode F1): a conflicting server/tool pair issues no request at
  // all — never the window's unfiltered aggregate, which would silently
  // mislead the operator into thinking the URL's filters were honoured.
  if (filterConflict.value) {
    data.value = null
    error.value = null
    loading.value = false
    return
  }
  const seq = ++reloadSeq
  loading.value = true
  error.value = null
  try {
    const split = splitScopeTool(filterTool.value || undefined, filterServer.value || undefined)
    const resp = await api.getActivityUsage({
      ...usageScopeParams.value,
      window: window.value,
      status: status.value || undefined,
      sort: sort.value,
      server: split.server,
      tool: split.tool,
    })
    if (seq !== reloadSeq) return
    if (resp.success && resp.data) {
      data.value = resp.data
    } else {
      error.value = resp.error || t('usage.view.loadFailed')
    }
  } catch (e) {
    if (seq !== reloadSeq) return
    error.value = e instanceof Error ? e.message : t('usage.view.loadFailed')
  } finally {
    // A superseded request must not clear the spinner the newest one owns.
    if (seq === reloadSeq) {
      loading.value = false
    }
  }
}

function setWindow(w: UsageWindow) {
  window.value = w
  reload()
}

function resetFilters() {
  window.value = 'all'
  status.value = ''
  reload()
}

/** The active window as the `from`/`to` the link map's targets carry
 * (url-filter-contract.md `view` -> REST: "the calls behind the bar"). */
function windowToRange(w: UsageWindow): { from?: string; to?: string } {
  if (w === '24h') return { from: '-24h' }
  if (w === '7d') return { from: '-7d' }
  return {}
}

/** Link map "Usage chart bar (tool x bucket)": a CallHistogram bar is one
 * tool, over the whole active window. */
function onSelectTool(tool: UsageToolStat): void {
  if (!router || !scopeQuery) return
  const patch: Record<string, string> = { view: 'calls', tool: `${tool.server}:${tool.tool}` }
  const range = windowToRange(window.value)
  if (range.from) patch.from = range.from
  if (status.value) patch.status = status.value
  router.push(scopeQuery.linkTo('activity', patch))
}

/** Same link map row: a Timeline bar is one time bucket, across every tool. */
function onSelectBucket(range: { start: string; end: string }): void {
  if (!router || !scopeQuery) return
  const patch: Record<string, string> = { view: 'calls', from: range.start, to: range.end }
  if (status.value) patch.status = status.value
  router.push(scopeQuery.linkTo('activity', patch))
}

// Spec 108-j J3 (rule 1): a URL that names a profile/client/token waits for
// /status before the FIRST fetch, so that request carries it instead of
// flashing the unfiltered aggregate. Not armed before it, so the wait never
// double-fetches; after it, a changed scope (a chip removed, the header chip,
// a picker, the feature list arriving late) refetches.
// Rule-1 ready gate (F2.1/F3.1/F4.1): every loader waits for the startup
// /status wait to finish, so no control, refresh or SSE event can send an
// unfiltered request while the first filtered one is still pending.
let scopeReady = false
let releaseScopeReady: () => void = () => {}
const scopeReadyPromise = new Promise<void>(resolve => { releaseScopeReady = resolve })
let scopeWatchArmed = false
async function firstLoad() {
  const urlHasScope = Boolean(route && SCOPE_URL_NAMES.some(name => {
    const raw = route.query[name]
    return typeof raw === 'string' && raw !== ''
  }))
  if (urlHasScope) {
    await systemStore.waitForScopeFeatures()
    // The wait is over: any named param still unavailable gets the disabled
    // chip, including when /status answered but did not advertise it (F5.2).
    scopeWaitTimedOut.value = true
  }
  scopeReady = true
  releaseScopeReady()
  scopeWatchArmed = true
  await reload()
}

watch(scopeKey, () => {
  if (scopeWatchArmed) void reload()
})

onMounted(() => {
  void firstLoad()
  if (!profilesStore.loaded && !profilesStore.loading) void profilesStore.fetchProfiles()
  // Light auto-refresh so the page stays live without hammering the endpoint
  // (the backend already serves from a short-TTL cached snapshot).
  refreshTimer = setInterval(reload, 30_000)
})

onUnmounted(() => {
  if (refreshTimer) clearInterval(refreshTimer)
})
</script>
