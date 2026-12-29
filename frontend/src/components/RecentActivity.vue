<template>
  <!-- Spec 134 FR-040: the five most recent activity records, with a link to
       the full Activity log. Admin/personal only (the activity read is an
       admin core door, Spec 107 FR-041). -->
  <section class="card bg-base-100 border" style="border-color: var(--ds-border)" aria-labelledby="home-recent-activity-title" data-test="home-recent-activity">
    <div class="card-body p-4 gap-2">
      <div class="flex items-center justify-between gap-3">
        <h2 id="home-recent-activity-title" class="font-bold">{{ t('misc.recentActivity.title') }}</h2>
        <router-link :to="{ path: '/activity', query: { view: 'all' } }" class="btn btn-sm btn-outline max-sm:min-h-11" data-test="recent-activity-view-all">{{ t('misc.recentActivity.viewAll') }}</router-link>
      </div>
      <p v-if="loading" class="text-sm text-base-content/70" role="status">{{ t('common.states.loading') }}</p>
      <p v-else-if="error" class="text-sm" style="color: var(--status-error)" role="alert" data-test="recent-activity-error">{{ error }}</p>
      <p v-else-if="rows.length === 0" class="text-sm text-base-content/70" data-test="recent-activity-empty">{{ t('misc.recentActivity.noActivity') }}</p>
      <ul v-else>
        <li v-for="a in rows" :key="a.id" class="flex items-center justify-between gap-3 py-2 min-w-0 border-t first:border-t-0" style="border-color: var(--ds-border)" data-test="recent-activity-row">
          <div class="flex items-center gap-3 min-w-0">
            <UiIcon :name="getTypeIcon(a.type)" :label="formatType(a.type)" class="w-5 h-5 shrink-0" />
            <div class="min-w-0">
              <div class="text-sm font-medium truncate">
                <span v-if="a.server_name">{{ a.server_name }}</span><span v-if="a.tool_name" class="text-base-content/70">:{{ a.tool_name }}</span>
                <span v-if="!a.server_name && !a.tool_name" class="text-base-content/70">{{ isPreflightActivity(a) ? (formatPreflightSummary(a.metadata) || t('misc.recentActivity.preflight')) : formatType(a.type) }}</span>
              </div>
              <div class="text-xs text-base-content/70">{{ formatRelativeTime(a.timestamp) }}</div>
            </div>
          </div>
          <span v-if="!statusPresentation(a.status).pill" data-test="recent-activity-status" class="text-sm text-base-content/70">{{ statusPresentation(a.status).label }}</span>
          <StateTag v-else :tone="tagTone(a.status)" data-test="recent-activity-status">{{ statusPresentation(a.status).label }}</StateTag>
        </li>
      </ul>
    </div>
  </section>
</template>

<script setup lang="ts">
import { onMounted, onUnmounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import UiIcon from '@/components/UiIcon.vue'
import StateTag from '@/components/StateTag.vue'
import type { StatusTone } from '@/utils/healthTone'
import api from '@/services/api'
import type { ActivityRecord } from '@/types/api'
import { formatPreflightSummary, formatRelativeTime, formatType, getTypeIcon, isPreflightActivity, statusPresentation } from '@/utils/activity'

// Soft tones: error -> error, blocked -> review, anything else neutral.
const tagTone = (status: string): StatusTone => (status === 'error' ? 'error' : status === 'blocked' ? 'review' : 'neutral')

const { t } = useI18n()

const rows = ref<ActivityRecord[]>([])
const loading = ref(true)
const error = ref<string | null>(null)

async function load() {
  try {
    const r = await api.getActivities({ limit: 5 })
    if (r.success && r.data) {
      rows.value = (r.data.activities || []).slice(0, 5)
      error.value = null
    } else {
      error.value = r.error || t('misc.recentActivity.loadFailed')
    }
  } catch (e) {
    error.value = e instanceof Error ? e.message : t('misc.recentActivity.loadFailed')
  } finally {
    loading.value = false
  }
}

let timer: ReturnType<typeof setInterval> | null = null
onMounted(() => {
  load()
  timer = setInterval(load, 30000)
})
onUnmounted(() => {
  if (timer) clearInterval(timer)
})
</script>
