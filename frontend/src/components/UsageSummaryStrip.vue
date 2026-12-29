<template>
  <!-- Spec 109 FR-051: a compact usage summary — "calls today / blocked /
       errors" — each linking to the full Activity log with a filter. Sits
       below the topology normally; Home.vue renders it above instead when
       the attention list is empty. -->
  <div data-test="usage-summary-strip">
  <div class="flex flex-wrap gap-3">
    <router-link
      :to="scope.linkTo('activity', { view: 'calls', from: '-24h' })"
      style="border-color: var(--ds-border)" class="card card-compact bg-base-100 border hover:shadow-md transition-shadow flex-1 min-w-[140px]"
      data-test="usage-strip-calls"
    >
      <div class="card-body py-2 px-4 gap-0">
        <div class="text-xl font-bold leading-none">{{ loaded ? summary.call_count : '—' }}</div>
        <div class="text-xs text-base-content/70 mt-1">{{ t('misc.usageSummaryStrip.calls') }}</div>
      </div>
    </router-link>
    <router-link
      :to="scope.linkTo('activity', { view: 'calls', from: '-24h', status: 'blocked' })"
      style="border-color: var(--ds-border)" class="card card-compact bg-base-100 border hover:shadow-md transition-shadow flex-1 min-w-[140px]"
      data-test="usage-strip-blocked"
    >
      <div class="card-body py-2 px-4 gap-0">
        <div class="text-xl font-bold leading-none">{{ loaded ? summary.blocked_count : '—' }}</div>
        <div class="text-xs text-base-content/70 mt-1">{{ t('misc.usageSummaryStrip.blocked') }}</div>
      </div>
    </router-link>
    <router-link
      :to="scope.linkTo('activity', { view: 'calls', from: '-24h', status: 'error' })"
      style="border-color: var(--ds-border)" class="card card-compact bg-base-100 border hover:shadow-md transition-shadow flex-1 min-w-[140px]"
      data-test="usage-strip-errors"
    >
      <div class="card-body py-2 px-4 gap-0">
        <div class="text-xl font-bold leading-none">{{ loaded ? callErrors : '—' }}</div>
        <div class="text-xs text-base-content/70 mt-1">{{ t('misc.usageSummaryStrip.errors') }}</div>
      </div>
    </router-link>
    <!-- Review finding F3: Home keeps its own way into the full Usage page
         (the sidebar's Monitor -> Usage entry, Spec 109-i, is a second one). -->
    <router-link
      :to="scope.linkTo('usage')"
      style="border-color: var(--ds-border)" class="card card-compact bg-base-100 border hover:shadow-md transition-shadow flex items-center justify-center min-w-[100px]"
      data-test="usage-strip-view-usage"
    >
      <div class="card-body py-3 px-4 flex-row items-center gap-1">
        <span class="text-sm font-medium">{{ t('misc.usageSummaryStrip.viewUsage') }}</span>
        <svg class="w-4 h-4 shrink-0" fill="none" stroke="currentColor" viewBox="0 0 24 24" aria-hidden="true">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M9 5l7 7-7 7" />
        </svg>
      </div>
    </router-link>
  </div>
  <!-- The three figures cover a rolling 24 hours, not the calendar day. -->
  <p class="text-xs text-base-content/70 mt-1" data-test="usage-strip-window">{{ t('misc.usageSummaryStrip.window') }}</p>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, reactive, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { useAuthStore } from '@/stores/auth'
import { useScopeQuery } from '@/composables/useScopeQuery'
import api from '@/services/api'
import { activityViewTypes } from '@/utils/activity'

const { t } = useI18n()
const authStore = useAuthStore()
// Spec 109 FR-058: links go through linkTo so sticky scope (from/to and, once
// available, profile/client/token) carries from Home into Activity.
const scope = useScopeQuery('home')
const loaded = ref(false)
const summary = reactive({ call_count: 0, blocked_count: 0, call_error_count: 0 })
// "errors" is the number of rows its link lists: Tool calls with status error in the last 24 hours, asked from
// the same list door with the same filters (exactErrors). The summary has no field for it: call_error_count
// also counts blocked calls, which have their own tile here, blocked_count also counts blocked rows that are
// not calls, and error_count also counts rows that are not calls (a failed security scan). Until the list
// answers, or if it fails, the tile shows the closest the summary gives.
const exactErrors = ref<number | null>(null)
const callErrors = computed(() => exactErrors.value ?? Math.max(0, summary.call_error_count - summary.blocked_count))
const DAY_MS = 24 * 60 * 60 * 1000

const load = async () => {
  // Spec 107 FR-041: /activity/summary is an admin-only core door — a
  // tenant principal has no fleet-wide usage strip to fill in.
  if (authStore.principalKind === 'tenant') return
  try {
    const response = await api.getActivitySummary('24h')
    if (response.success && response.data) {
      summary.call_count = response.data.call_count ?? 0
      summary.blocked_count = response.data.blocked_count ?? 0
      summary.call_error_count = response.data.call_error_count ?? 0
      loaded.value = true
      const errors = await api.getActivities({ type: activityViewTypes('calls')?.join(','), status: 'error', start_time: new Date(Date.now() - DAY_MS).toISOString(), limit: 1 })
      exactErrors.value = errors.success && typeof errors.data?.total === 'number' ? errors.data.total : null
    }
  } catch {
    // Silently fail — the strip renders its placeholder dashes.
  }
}

// The strip is mounted once for every attention state, so it refreshes itself
// (and retries a failed first load) instead of relying on a remount.
let timer: ReturnType<typeof setInterval> | null = null
onMounted(() => {
  load()
  timer = setInterval(load, 30000)
})
onUnmounted(() => {
  if (timer) clearInterval(timer)
})

defineExpose({ load })
</script>
