<template>
  <div class="space-y-3">
    <!-- Page Header -->
    <div class="flex flex-wrap justify-between items-center gap-3">
      <div>
        <h1 class="text-3xl font-bold">{{ $t('servers.list.title') }}</h1>
        <p class="text-base-content/70 mt-1">{{ $t('servers.list.subtitle') }}</p>
      </div>
      <div class="flex items-center space-x-2">
        <button
          @click="refreshServers"
          :disabled="serversStore.loading.loading"
          class="btn btn-outline min-h-11 md:min-h-8"
          data-test="servers-refresh"
        >
          <UiIcon name="refresh" class="w-5 h-5" />
          <span v-if="serversStore.loading.loading" class="loading loading-spinner loading-sm"></span>
          {{ serversStore.loading.loading ? $t('servers.list.refreshing') : $t('common.actions.refresh') }}
        </button>
        <button
          v-if="hasEnabledScanners()"
          @click="scanAllServers"
          :disabled="scanAllRunning"
          class="btn btn-outline min-h-11 md:min-h-8"
          data-test="servers-scan-all"
        >
          <UiIcon name="shield" class="w-5 h-5" />
          <span v-if="scanAllRunning" class="loading loading-spinner loading-sm"></span>
          {{ scanAllRunning ? $t('servers.list.scanning') : $t('servers.list.scanAll') }}
        </button>
      </div>
    </div>

    <!-- Spec 134 FR-016/FR-023: one filter row. "View as" is the profile picker
         (maintainer decision 2026-11-25). Chips, More filters and search wait
         for the first server so a fresh install shows only the empty state. -->
    <div class="space-y-2" data-test="servers-scope-controls">
      <div class="flex flex-wrap items-center gap-x-4 gap-y-2">
        <ViewAs />
        <template v-if="hasServers">
          <!-- One row at every width; at phone width it scrolls sideways (a permitted
               container, SC-005) with "More filters" at its end, so the list stays
               in the first screen. -->
          <div class="flex items-center gap-2 w-full md:w-auto min-w-0" data-test="servers-chip-row">
          <div class="flex gap-2 min-w-0 overflow-x-auto md:overflow-visible md:flex-wrap pb-1 md:pb-0" role="group" :aria-label="$t('servers.list.filterAria')" data-test="servers-chips">
            <button
              v-for="chip in chips"
              :key="chip.value"
              type="button"
              :class="['btn btn-sm min-h-11 md:min-h-8 shrink-0 whitespace-nowrap', filter === chip.value ? 'btn-primary' : 'btn-outline']"
              :aria-pressed="filter === chip.value"
              :data-test="chip.value === 'all' ? 'kpi-card-total' : `servers-chip-${chip.value}`"
              @click="selectChip(chip.value)"
            >{{ chip.label }} ({{ chip.count }})</button>
          </div>
          <details ref="moreFilters" class="dropdown shrink-0" data-test="servers-more-filters">
            <summary class="btn btn-sm btn-outline min-h-11 md:min-h-8" data-test="servers-more-filters-toggle">
              {{ $t('servers.list.moreFilters') }}<span v-if="legacyActiveLabel"> ({{ legacyActiveLabel }})</span>
            </summary>
            <ul class="dropdown-content menu dropdown-end z-[var(--z-dropdown)] bg-base-100 rounded-box shadow-lg border border-base-300 w-64 p-2">
              <li v-for="item in legacyItems" :key="item.value">
                <button
                  type="button"
                  class="min-h-11 md:min-h-0"
                  :class="filter === item.value ? 'menu-active' : ''"
                  :aria-pressed="filter === item.value"
                  :data-test="`kpi-card-${item.value}`"
                  @click="selectLegacy(item.value)"
                >{{ item.label }} ({{ item.count }})<span v-if="item.note" class="block text-xs font-normal opacity-70 whitespace-normal">{{ item.note }}</span></button>
              </li>
            </ul>
          </details>
          </div>
          <input
            v-model="searchQuery"
            type="search"
            :placeholder="$t('servers.list.searchPlaceholder')"
            :aria-label="$t('servers.list.searchAria')"
            data-test="servers-search"
            class="input input-bordered input-sm min-h-11 md:min-h-8 w-full sm:w-64"
          />
        </template>
      </div>
      <ScopeChips page="servers" :scope-query="scopeQuery" :disabled="disabledScope" :unavailable="scopeUnavailableNames" />
      <p v-if="hasServers" class="text-sm text-base-content/70" data-test="servers-totals">
        <span data-test="servers-total-count">{{ $t('servers.list.totals.servers', { count: counts.total }) }}, {{ $t('servers.list.totals.enabled', { count: counts.enabled }) }}</span>
        <span> · </span>
        <span data-test="servers-connected-denominator">{{ connectedSummary }}</span>
        <span> · </span>
        <span data-test="kpi-card-total-tools">{{ $t('servers.list.toolsAvailable', { count: totalTools }) }}</span>
      </p>
    </div>

    <!-- A refresh failed but we still hold a list. Say so without throwing the
         servers away: the failure is about freshness, not about the servers. -->
    <div
      v-if="hasServers && serversStore.loading.error"
      class="alert alert-warning"
      data-test="servers-refresh-error"
    >
      <UiIcon name="alert" class="w-6 h-6" />
      <div class="flex-1 text-sm">
        {{ $t('servers.list.refreshError') }}
        <span class="opacity-70">{{ serversStore.loading.error }}</span>
      </div>
      <button @click="refreshServers" class="btn btn-sm min-h-11 md:min-h-8">{{ $t('common.actions.retry') }}</button>
    </div>

    <!-- Loading State -->
    <div v-if="serversStore.loading.loading || scopedBusy" class="text-center py-12">
      <span class="loading loading-spinner loading-lg"></span>
      <p class="mt-4">{{ $t('servers.list.loading') }}</p>
    </div>

    <!-- Spec 109-l: the viewed profile does not exist (404) or the scoped list
         failed. An inline message with a way out, never a blanked page. -->
    <div v-else-if="profileActive && scopedNotFound" class="alert alert-warning" role="alert" data-test="servers-profile-not-found">
      <div class="flex-1 text-sm">{{ $t('servers.list.profileNotFound') }}</div>
      <button type="button" class="btn btn-sm" data-test="servers-profile-clear" @click="clearProfile">{{ $t('servers.list.clear') }}</button>
    </div>
    <div v-else-if="profileActive && scopedError" class="alert alert-error" role="alert" data-test="servers-profile-error">
      <div class="flex-1 text-sm">{{ scopedError }}</div>
      <button type="button" class="btn btn-sm" @click="loadScoped(false)">{{ $t('servers.list.tryAgain') }}</button>
    </div>

    <!-- Error State: the load failed and we have nothing to fall back on.
         Audit F28: also suppressed while the Authentication Required modal is
         up — "Failed to load servers" is that modal's cause restated, and it
         has no fix of its own to offer. -->
    <div
      v-else-if="serversStore.loading.error && !hasServers && !systemStore.authRequired"
      class="alert alert-error"
    >
      <svg class="w-6 h-6" fill="none" stroke="currentColor" viewBox="0 0 24 24">
        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 8v4m0 4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
      </svg>
      <div>
        <h3 class="font-bold">{{ $t('servers.list.failedToLoad') }}</h3>
        <div class="text-sm">{{ serversStore.loading.error }}</div>
      </div>
      <button @click="refreshServers" class="btn btn-sm">
        {{ $t('servers.list.tryAgain') }}
      </button>
    </div>

    <!-- First-run empty state: no servers configured at all. This is the page a
         new user lands on after closing the setup wizard, so it has to offer
         the next action rather than restate that the list is empty. Kept
         distinct from the filter/search empty state below — "you have nothing
         yet" and "nothing matched" need different answers. -->
    <div v-else-if="isFirstRun" class="text-center py-12" data-test="servers-first-run-empty">
      <svg class="w-24 h-24 mx-auto mb-4 opacity-50" fill="none" stroke="currentColor" viewBox="0 0 24 24">
        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M5 12h14M5 12a2 2 0 01-2-2V6a2 2 0 012-2h14a2 2 0 012 2v4a2 2 0 01-2 2M5 12a2 2 0 00-2 2v4a2 2 0 002 2h14a2 2 0 002-2v-4a2 2 0 00-2-2" />
      </svg>
      <h3 class="text-xl font-semibold mb-2">{{ $t('servers.list.firstRun.title') }}</h3>
      <p class="text-base-content/70 mb-4 max-w-lg mx-auto">
        {{ $t('servers.list.firstRun.description') }}
      </p>
      <div class="flex flex-wrap gap-2 justify-center">
        <button
          @click="router.push('/add-server')"
          class="btn btn-primary"
          data-test="servers-empty-add"
        >
          <svg class="w-5 h-5" fill="none" stroke="currentColor" viewBox="0 0 24 24">
            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 4v16m8-8H4" />
          </svg>
          {{ $t('servers.addServer.title') }}
        </button>
        <router-link
          to="/add-server?tab=catalog"
          class="btn btn-outline"
          data-test="servers-empty-registry"
        >
          {{ $t('servers.list.firstRun.browseCatalog') }}
        </router-link>
      </div>
      <p class="mt-4 text-sm">
        <button
          type="button"
          class="link link-primary"
          data-test="servers-empty-import"
          @click="openImportWizard"
        >
          {{ $t('servers.list.firstRun.importFromConfigs') }}
        </button>
      </p>
    </div>

    <!-- Nothing to show and no list has arrived. This view does not fetch on
         mount — App.vue and the Dashboard do — so on a direct load there is a
         window where `loading` is still false and `servers` is still empty,
         and neither empty state is true yet. Say "not yet" rather than pick
         one of them and be wrong. Servers we already hold are a list by
         definition, so this never gates the grid below. -->
    <div
      v-else-if="!hasServers && !serversStore.loaded"
      class="text-center py-12"
      data-test="servers-pending"
    >
      <span class="loading loading-spinner loading-lg"></span>
    </div>

    <!-- Filter/search empty state: servers exist, none match the current view. -->
    <div v-else-if="filteredServers.length === 0" class="text-center py-12" data-test="servers-filter-empty">
      <svg class="w-24 h-24 mx-auto mb-4 opacity-50" fill="none" stroke="currentColor" viewBox="0 0 24 24">
        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M5 12h14M5 12a2 2 0 01-2-2V6a2 2 0 012-2h14a2 2 0 012 2v4a2 2 0 01-2 2M5 12a2 2 0 00-2 2v4a2 2 0 002 2h14a2 2 0 002-2v-4a2 2 0 00-2-2" />
      </svg>
      <h3 class="text-xl font-semibold mb-2">{{ profileActive && !searchQuery && filter === 'all' ? $t('servers.list.empty.profileTitle') : $t('servers.list.empty.notFoundTitle') }}</h3>
      <p class="text-base-content/70 mb-4">
        {{ searchQuery ? $t('servers.list.empty.searchNoMatch') : emptyFilterText }}
      </p>
      <button v-if="profileActive && !searchQuery && filter === 'all'" type="button" class="btn btn-outline" data-test="servers-profile-clear" @click="clearProfile">
        {{ $t('servers.list.clear') }}
      </button>
      <button v-else-if="searchQuery" @click="searchQuery = ''" class="btn btn-outline">
        {{ $t('servers.list.empty.clearSearch') }}
      </button>
      <button v-else @click="selectChip('all')" class="btn btn-outline" data-test="servers-show-all">
        {{ $t('servers.list.empty.showAll') }}
      </button>
    </div>

    <!-- Servers table: fixed row height, problems first (FR-024). -->
    <div
      v-else
      role="table"
      :aria-label="$t('servers.list.title')"
      class="servers-table bg-base-100 rounded-box shadow-sm"
      data-test="servers-table"
      :style="{ '--servers-cols': COLS }"
    >
      <div class="servers-table__head" role="row">
        <div role="columnheader">{{ $t('servers.list.columns.server') }}</div>
        <div role="columnheader">{{ $t('servers.list.columns.status') }}</div>
        <div role="columnheader">{{ $t('servers.list.columns.reason') }}</div>
        <div role="columnheader">{{ $t('servers.list.columns.tools') }}</div>
        <div role="columnheader">{{ $t('servers.list.columns.lastCall') }}</div>
        <div role="columnheader"><span class="sr-only">{{ $t('servers.list.columns.action') }}</span></div>
        <div role="columnheader"><span class="sr-only">{{ $t('servers.list.columns.more') }}</span></div>
      </div>
      <div role="rowgroup">
        <ServerRow
          v-for="server in filteredServers"
          :key="server.name"
          :server="server"
          :activity-stats="perServerActivity[server.name]"
          :now-ms="nowMs"
          v-memo="[
            nowMs,
            server.connected,
            server.connecting,
            server.enabled,
            server.quarantined,
            server.tool_count,
            server.last_error,
            server.authenticated,
            server.title,
            server.trust_mode,
            server.diagnostic?.code,
            server.diagnostic?.user_message,
            server.health?.status,
            server.health?.summary,
            server.health?.detail,
            server.health?.admin_state,
            server.health?.level,
            server.health?.action,
            server.health?.actions?.join(','),
            perServerActivity[server.name]?.errors,
            perServerActivity[server.name]?.last_call_at
          ]"
        />
      </div>
    </div>

    <!-- Hints Panel (Bottom of Page) -->
    <CollapsibleHintsPanel :hints="serversHints" />

  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, onBeforeUnmount, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRoute, useRouter } from 'vue-router'
import { isScopeParamAvailable, useScopeQuery } from '@/composables/useScopeQuery'
import { useServersStore } from '@/stores/servers'
import { useSystemStore } from '@/stores/system'
import { useProfilesStore, PROFILES_CHANGED_EVENT } from '@/stores/profiles'
import { useOnboardingStore } from '@/stores/onboarding'
import api from '@/services/api'
import type { Server } from '@/types'
import ServerRow from '@/components/ServerRow.vue'
import UiIcon from '@/components/UiIcon.vue'
import { countServers, matchesFilter, matchesSearch, resolveFilter, sortServers, type LegacyServerFilter, type ServerChip, type ServerFilter } from '@/utils/serversList'
import ScopeChips from '@/components/scope/ScopeChips.vue'
import ViewAs from '@/components/ViewAs.vue'
import CollapsibleHintsPanel from '@/components/CollapsibleHintsPanel.vue'
import type { Hint } from '@/components/CollapsibleHintsPanel.vue'
import { useSecurityScannerStatus } from '@/composables/useSecurityScannerStatus'
import type { ActivityPerServer } from '@/types'

// Grid columns shared by the table header and every row (ServerRow.vue).
// The reason takes what the fixed columns leave (FR-020); the name gets about a fifth.
const COLS = 'minmax(180px, 20%) 140px minmax(0, 1fr) 56px 176px 112px 44px'

const serversStore = useServersStore()
const systemStore = useSystemStore()
const profilesStore = useProfilesStore()
const onboardingStore = useOnboardingStore()
const route = useRoute()
const router = useRouter()
const { t } = useI18n()
const scopeQuery = useScopeQuery('servers')
const searchQuery = ref('')
const scanAllRunning = ref(false)
const { hasEnabledScanners } = useSecurityScannerStatus()

// Spec 109 FR-013: the server card's stats line (last call, 24h errors)
// reads this ONE per-page-load summary rather than issuing a request per
// card. Keyed by server name; a server absent from the map had no call in
// the period.
const perServerActivity = ref<Record<string, ActivityPerServer>>({})

async function loadActivitySummary() {
  try {
    const res = await api.getActivitySummary('24h')
    if (res.success && res.data) {
      const byName: Record<string, ActivityPerServer> = {}
      for (const entry of res.data.per_server ?? []) {
        byName[entry.name] = entry
      }
      perServerActivity.value = byName
    }
  } catch {
    // Best-effort: the card falls back to "never" / 0 errors, which is a
    // safe (if stale) default — a failed summary fetch must not block the
    // rest of the Servers page from rendering.
  }
}

// Spec 109-k (activity-scope-filters), T119: Servers wired to the URL filter
// contract (url-filter-contract.md — `status` and `q` are client-side only
// here, `GET /servers` takes no query string). Read on mount and on every
// route change, one-directional (URL -> local state), matching Tools.vue's
// existing `q` pattern — this is what makes the `/review` -> `/servers?status
// =needs_review` redirect (router T026a) actually filter the list instead of
// silently landing on the unfiltered one.
function applyScopeQueryParams() {
  const q = route.query.q
  const next = typeof q === 'string' ? q : ''
  if (next !== searchQuery.value) searchQuery.value = next
}

// ---------------------------------------------------------------------------
// Spec 109-l P10c: the `profile` scope. A profile in the URL asks
// GET /servers?profile=<p> for the servers (and tool counts) that profile
// admits. The result is page-local: the shared servers store keeps the full
// list (the sidebar, header and Dashboard read it), so a scoped view never
// leaks into them.
// ---------------------------------------------------------------------------
const profileScopeAvailable = computed(() => isScopeParamAvailable('profile'))
const profileValue = computed(() => scopeQuery.state.profile ?? '')
const profileChipVisible = computed(() => scopeQuery.chips.value.some(chip => chip.name === 'profile'))
const disabledScope = computed<Record<string, string>>(() => {
  const out: Record<string, string> = {}
  if (profileValue.value === '-' && profileScopeAvailable.value) out.profile = t('servers.list.unattributedNote')
  return out
})

// The profile the request will carry: `-` (unattributed) applies to Activity and
// Usage only, so it is a disabled chip here and never sent.
const appliedProfile = computed(() => {
  if (!profileScopeAvailable.value) return ''
  const value = scopeQuery.toRest()?.profile ?? ''
  return value === '-' ? '' : value
})
const profileActive = computed(() => appliedProfile.value !== '')

// Rule 1 (no flash): while the URL names a profile but /status has not yet said
// whether this build supports it, show the spinner, not the unfiltered list.
const scopeWaiting = ref(false)
const scopeWaitTimedOut = ref(false)
const scopeUnavailableNames = computed(() => {
  const value = route.query.profile
  return scopeWaitTimedOut.value && !profileScopeAvailable.value && typeof value === 'string' && value !== '' ? ['profile'] : []
})

const scopedServers = ref<Server[] | null>(null)
const scopedLoading = ref(false)
const scopedError = ref('')
const scopedNotFound = ref(false)
const scopedBusy = computed(() => scopeWaiting.value || (profileActive.value && scopedLoading.value && scopedServers.value === null))

let scopedSeq = 0
async function loadScoped(silent: boolean) {
  const profile = appliedProfile.value
  const seq = ++scopedSeq
  if (!profile) {
    scopedServers.value = null
    scopedLoading.value = false
    scopedError.value = ''
    scopedNotFound.value = false
    return
  }
  if (!silent) {
    scopedServers.value = null
    scopedLoading.value = true
  }
  scopedError.value = ''
  scopedNotFound.value = false
  try {
    const response = await api.getServers({ profile })
    if (seq !== scopedSeq) return
    if (response.success && response.data) {
      scopedServers.value = response.data.servers ?? []
    } else {
      scopedServers.value = []
      scopedError.value = response.error || t('servers.list.failedToLoad')
    }
  } catch (err) {
    if (seq !== scopedSeq) return
    scopedServers.value = []
    const status = (err as { status?: number } | null)?.status
    if (status === 404) scopedNotFound.value = true
    else scopedError.value = err instanceof Error ? err.message : t('servers.list.failedToLoad')
  } finally {
    if (seq === scopedSeq) scopedLoading.value = false
  }
}

function clearProfile() {
  scopeQuery.clear(['profile'])
}

// The applied profile changed (the select, a chip, a link, or the feature list
// arriving after mount): refetch under it.
watch(appliedProfile, () => { void loadScoped(false) })

// The shared list refreshes on SSE; keep a scoped view live (debounced).
let scopedRefreshTimer: ReturnType<typeof setTimeout> | null = null
watch(
  () => serversStore.servers.map(s => `${s.name}|${s.connected}|${s.enabled}|${s.quarantined}|${s.tool_count}|${s.health?.status ?? ''}|${s.security_scan?.status ?? ''}|${s.security_scan?.finding_counts?.warning ?? ''}`).join(','),
  () => {
    if (!profileActive.value) return
    if (scopedRefreshTimer) clearTimeout(scopedRefreshTimer)
    scopedRefreshTimer = setTimeout(() => { void loadScoped(true) }, 300)
  },
)
onBeforeUnmount(() => { if (scopedRefreshTimer) clearTimeout(scopedRefreshTimer) })

// A profile edited elsewhere (the editor, the Profiles page) changes which
// servers a scoped view lists; the server list itself did not change, so the
// fingerprint above would never notice.
function onProfilesChanged() {
  if (profileActive.value) void loadScoped(true)
}
onMounted(() => window.addEventListener(PROFILES_CHANGED_EVENT, onProfilesChanged))
onBeforeUnmount(() => window.removeEventListener(PROFILES_CHANGED_EVENT, onProfilesChanged))

// What the page displays: the profile's list when one is applied, otherwise the
// shared store. Every tile, pill and card below reads these, never the store.
const rows = computed<Server[]>(() => (profileActive.value ? (scopedServers.value ?? []) : serversStore.servers))
const counts = computed(() => countServers(rows.value))
// Only tools that are actually available count: enabled, not quarantined (#285, #1064).
const totalTools = computed(() =>
  rows.value.filter(s => s.enabled && !s.quarantined).reduce((sum, server) => sum + server.tool_count, 0))

onMounted(async () => {
  void loadActivitySummary()
  applyScopeQueryParams()
  if (profileScopeAvailable.value && !profilesStore.loaded && !profilesStore.loading) void profilesStore.fetchProfiles()
  const urlHasProfile = typeof route.query.profile === 'string' && route.query.profile !== ''
  if (urlHasProfile && !profileScopeAvailable.value) {
    scopeWaiting.value = true
    await systemStore.waitForScopeFeatures()
    scopeWaitTimedOut.value = true
    scopeWaiting.value = false
  }
  if (profileActive.value) await loadScoped(false)
})
watch(profileScopeAvailable, available => {
  if (available && !profilesStore.loaded && !profilesStore.loading) void profilesStore.fetchProfiles()
})
watch(() => route.query.q, applyScopeQueryParams)

// The filter lives in the URL (`filter`, legacy `status`) and is derived below;
// only the search box writes back (FR-023: a chip click keeps `q` and `profile`).
watch(searchQuery, value => {
  if ((typeof route.query.q === 'string' ? route.query.q : '') === value) return
  scopeQuery.set({ q: value || undefined })
})

// The page chrome (stat tiles, filter pills, search) only describes a list that
// exists. `servers.length` — not `loaded` — is the right gate: it is also false
// while the very first fetch is in flight, so a fresh install never flashes a
// row of zeroes before the empty state resolves.
const hasServers = computed(() => rows.value.length > 0)

// Telling the user "you have no servers" is a claim, and only a list that
// actually arrived can support it. `loaded` (set once any successful list has
// been applied) is what distinguishes "none configured" from "we don't know
// yet" — `servers` starts empty either way.
const isFirstRun = computed(() => serversStore.loaded && serversStore.servers.length === 0)

// The setup wizard is mounted by Dashboard.vue, so opening it from here means
// navigating there first; the store carries the tab request across the hop.
function openImportWizard() {
  onboardingStore.openWizard('servers')
  void router.push('/')
}
/**
 * The Connected tile's sub-line: "2 of 3 enabled online" (F27, #1046). The
 * denominator is the servers that are meant to be up — a disabled server is not
 * an outage — and it is stated rather than left to be inferred from a
 * percentage. With nothing enabled there is no ratio to report, only a fact.
 */
const connectedSummary = computed(() => {
  // "Online" is health.usable, the same measure as the Online chip and the header
  // (Spec 134 FR-012); the transport-connected count is the Connected filter.
  const { online, notOnline } = counts.value
  const enabled = online + notOnline
  if (enabled === 0) return t('servers.list.noServersEnabled')
  return t('servers.list.connectedRatio', { online, enabled })
})

// FR-023: the filter in force, from the URL (`status` legacy, `filter` chip) or
// the responsive default of a bare visit.
const wide = ref(true)
let mq: MediaQueryList | null = null
const onMq = () => { if (mq) wide.value = mq.matches }
onMounted(() => {
  if (typeof window === 'undefined' || !window.matchMedia) return
  mq = window.matchMedia('(min-width: 768px)')
  wide.value = mq.matches
  mq.addEventListener?.('change', onMq)
})
onBeforeUnmount(() => mq?.removeEventListener?.('change', onMq))

const filter = computed<ServerFilter>(() => resolveFilter({
  filter: route.query.filter,
  status: route.query.status,
  hasQ: route.query.q !== undefined,
  hasProfile: route.query.profile !== undefined,
  wide: wide.value,
  notOnlineCount: counts.value.notOnline,
}))

const chips = computed<{ value: ServerChip; label: string; count: number }[]>(() => [
  { value: 'not-online', label: t('servers.list.chips.notOnline'), count: counts.value.notOnline },
  { value: 'all', label: t('servers.list.chips.all'), count: counts.value.total },
  { value: 'online', label: t('servers.list.chips.online'), count: counts.value.online },
  { value: 'disabled', label: t('servers.list.chips.disabled'), count: counts.value.disabled },
])
const legacyItems = computed<{ value: LegacyServerFilter; label: string; count: number; note?: string }[]>(() => [
  { value: 'connected', label: t('servers.list.legacy.connected'), count: counts.value.connected },
  { value: 'enabled', label: t('servers.list.legacy.enabled'), count: counts.value.enabled },
  { value: 'quarantined', label: t('servers.list.legacy.quarantined'), count: counts.value.quarantined, note: t('servers.list.legacy.needSecurityReview') },
  { value: 'needs_review', label: t('servers.list.legacy.needsReview'), count: counts.value.needsReview },
])
const legacyActiveLabel = computed(() => legacyItems.value.find(i => i.value === filter.value)?.label ?? '')

const moreFilters = ref<HTMLDetailsElement | null>(null)
// A chip click clears `status` and keeps `q` and `profile`; All is written
// explicitly so it is not mistaken for the phone default.
function selectChip(value: ServerChip) {
  scopeQuery.set({ filter: value, status: undefined })
  if (moreFilters.value) moreFilters.value.open = false
}
function selectLegacy(value: LegacyServerFilter) {
  if (filter.value === value) { selectChip('all'); return }
  scopeQuery.set({ status: value, filter: undefined })
  if (moreFilters.value) moreFilters.value.open = false
}

const EMPTY_TEXT = computed<Record<ServerFilter, string>>(() => ({
  all: t('servers.list.emptyFilter.all'),
  'not-online': t('servers.list.emptyFilter.notOnline'),
  online: t('servers.list.emptyFilter.online'),
  disabled: t('servers.list.emptyFilter.disabled'),
  connected: t('servers.list.emptyFilter.connected'),
  enabled: t('servers.list.emptyFilter.enabled'),
  quarantined: t('servers.list.emptyFilter.quarantined'),
  needs_review: t('servers.list.emptyFilter.needsReview'),
}))
const emptyFilterText = computed(() => EMPTY_TEXT.value[filter.value])

// One shared clock for "last call" ages (a per-row timer would be 300 timers).
const nowMs = ref(Date.now())
let nowTimer: ReturnType<typeof setInterval> | undefined
onMounted(() => { nowTimer = setInterval(() => { nowMs.value = Math.floor(Date.now() / 30_000) * 30_000 }, 30_000) })
onBeforeUnmount(() => { if (nowTimer !== undefined) clearInterval(nowTimer) })

const filteredServers = computed(() =>
  sortServers(rows.value.filter(s => matchesFilter(s, filter.value) && matchesSearch(s, searchQuery.value))))

async function refreshServers() {
  await serversStore.fetchServers()
  if (profileActive.value) await loadScoped(true)
  void loadActivitySummary()
}

async function scanAllServers() {
  scanAllRunning.value = true
  try {
    const res = await api.scanAll()
    if (res.success) {
      systemStore.addToast({
        type: 'success',
        title: t('servers.list.toast.batchStartedTitle'),
        message: t('servers.list.toast.batchStartedMessage'),
      })
    } else {
      systemStore.addToast({
        type: 'error',
        title: t('servers.list.toast.scanFailedTitle'),
        message: res.error || t('servers.list.toast.batchScanStartFailed'),
      })
    }
  } catch (e: any) {
    systemStore.addToast({
      type: 'error',
      title: t('servers.list.toast.scanFailedTitle'),
      message: e.message || t('servers.list.toast.batchScanStartFailed'),
    })
  } finally {
    scanAllRunning.value = false
  }
}

// Servers hints
const serversHints = computed<Hint[]>(() => {
  return [
    {
      icon: 'plus',
      title: t('servers.list.hints.addServers.title'),
      description: t('servers.list.hints.addServers.description'),
      sections: [
        {
          title: t('servers.list.hints.addServers.httpTitle'),
          codeBlock: {
            language: 'bash',
            code: `# Add a remote MCP server\nmcpproxy call tool --tool-name=upstream_servers \\\n  --json_args='{"operation":"add","name":"my-server","url":"https://api.example.com/mcp","protocol":"http","enabled":true}'`
          }
        },
        {
          title: t('servers.list.hints.addServers.stdioNpxTitle'),
          codeBlock: {
            language: 'bash',
            code: `# Add an npm-based MCP server\nmcpproxy call tool --tool-name=upstream_servers \\\n  --json_args='{"operation":"add","name":"filesystem","command":"npx","args_json":"[\\"@modelcontextprotocol/server-filesystem\\"]","protocol":"stdio","enabled":true}'`
          }
        },
        {
          title: t('servers.list.hints.addServers.stdioUvxTitle'),
          codeBlock: {
            language: 'bash',
            code: `# Add a Python-based MCP server\nmcpproxy call tool --tool-name=upstream_servers \\\n  --json_args='{"operation":"add","name":"python-server","command":"uvx","args_json":"[\\"mcp-server-package\\"]","protocol":"stdio","enabled":true}'`
          }
        }
      ]
    },
    {
      icon: 'wrench',
      title: t('servers.list.hints.manage.title'),
      description: t('servers.list.hints.manage.description'),
      sections: [
        {
          title: t('servers.list.hints.manage.listTitle'),
          codeBlock: {
            language: 'bash',
            code: `# View all upstream servers\nmcpproxy upstream list`
          }
        },
        {
          title: t('servers.list.hints.manage.toggleTitle'),
          codeBlock: {
            language: 'bash',
            code: `# Disable a server\nmcpproxy call tool --tool-name=upstream_servers \\\n  --json_args='{"operation":"update","name":"server-name","enabled":false}'\n\n# Enable a server\nmcpproxy call tool --tool-name=upstream_servers \\\n  --json_args='{"operation":"update","name":"server-name","enabled":true}'`
          }
        },
        {
          title: t('servers.list.hints.manage.removeTitle'),
          codeBlock: {
            language: 'bash',
            code: `# Delete a server\nmcpproxy call tool --tool-name=upstream_servers \\\n  --json_args='{"operation":"delete","name":"server-name"}'`
          }
        }
      ]
    },
    {
      icon: 'bot',
      title: t('servers.list.hints.agents.title'),
      description: t('servers.list.hints.agents.description'),
      sections: [
        {
          title: t('servers.list.hints.agents.promptsTitle'),
          list: [
            t('servers.list.hints.agents.prompt1'),
            t('servers.list.hints.agents.prompt2'),
            t('servers.list.hints.agents.prompt3'),
            t('servers.list.hints.agents.prompt4')
          ]
        }
      ]
    }
  ]
})
</script>

<style scoped>
.servers-table__head {
  display: grid;
  grid-template-columns: var(--servers-cols);
  column-gap: 12px;
  padding: 8px 12px;
  font-size: 12px;
  line-height: 16px;
  text-transform: uppercase;
  letter-spacing: 0.04em;
  color: color-mix(in oklab, currentColor 60%, transparent);
  border-bottom: 1px solid var(--color-base-300, oklch(var(--b3)));
}
@media (max-width: 1199px) {
  .servers-table__head { display: none; }
}
</style>
