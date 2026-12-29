<template>
  <div class="card bg-base-100 shadow-md">
    <div class="card-body">
      <div class="flex items-center justify-between mb-4">
        <div>
          <h2 class="card-title text-lg">{{ t('misc.activityWidget.recentActivity') }}</h2>
          <p class="text-sm opacity-60">{{ t('misc.activityWidget.subtitle') }}</p>
        </div>
        <router-link to="/activity" class="btn btn-sm btn-ghost">
          {{ t('misc.activityWidget.viewAll') }}
        </router-link>
      </div>

      <!-- Summary Stats Row -->
      <div v-if="summary" class="stats stats-horizontal bg-base-200 mb-4">
        <!-- Rows in the window; only some of them are calls (F1, #1046). -->
        <div class="stat py-2 px-4">
          <div class="stat-title text-xs">{{ t('misc.activityWidget.events24h') }}</div>
          <div class="stat-value text-lg">{{ summary.total_count }}</div>
        </div>
        <div class="stat py-2 px-4">
          <div class="stat-title text-xs">{{ t('misc.activityWidget.calls') }}</div>
          <div class="stat-value text-lg">{{ summary.call_count }}</div>
        </div>
        <div class="stat py-2 px-4">
          <div class="stat-title text-xs">{{ t('misc.activityWidget.success') }}</div>
          <!-- Success is the norm — it gets no colour, so Errors can have it. -->
          <div class="stat-value text-lg text-base-content/70">{{ summary.success_count }}</div>
        </div>
        <div class="stat py-2 px-4">
          <div class="stat-title text-xs">{{ t('misc.activityWidget.errors') }}</div>
          <div class="stat-value text-lg text-error">{{ summary.error_count }}</div>
        </div>
      </div>

      <!-- Loading State -->
      <div v-if="loading" class="flex justify-center py-4">
        <span class="loading loading-spinner loading-sm"></span>
      </div>

      <!-- Error State -->
      <div v-else-if="error" class="alert alert-error alert-sm">
        <span class="text-sm">{{ error }}</span>
      </div>

      <!-- Empty State -->
      <div v-else-if="activities.length === 0" class="text-center py-4 text-base-content/60">
        <p class="text-sm">{{ t('misc.activityWidget.noActivity') }}</p>
      </div>

      <!-- Recent Activities List -->
      <div v-else class="space-y-2">
        <div
          v-for="activity in activities.slice(0, 5)"
          :key="activity.id"
          class="flex items-center justify-between p-2 bg-base-200 rounded-lg hover:bg-base-300 transition-colors cursor-pointer"
          @click="navigateToActivity(activity.id)"
        >
          <div class="flex items-center gap-3">
            <UiIcon :name="getTypeIcon(activity.type)" :label="formatType(activity.type)" class="w-5 h-5" />
            <div>
              <div class="text-sm font-medium">
                <span v-if="activity.server_name">{{ activity.server_name }}</span>
                <span v-if="activity.tool_name" class="text-base-content/70">:{{ activity.tool_name }}</span>
                <!-- Spec 098: a preflight has no server/tool — show its verdict instead of a blank row. -->
                <span
                  v-if="!activity.server_name && !activity.tool_name && isPreflightActivity(activity)"
                  class="text-base-content/70"
                >
                  {{ formatPreflightSummary(activity.metadata) || t('misc.activityWidget.preflight') }}
                </span>
              </div>
              <div class="flex items-center gap-2">
                <div class="text-xs text-base-content/60">{{ formatRelativeTime(activity.timestamp) }}</div>
                <!-- Sub-call of a code_execution run (see utils/activity). -->
                <!-- Context, not an alert: ghost chip, muted text. -->
                <span
                  v-if="isChildCall(activity)"
                  data-test="widget-child-badge"
                  class="badge badge-xs badge-ghost font-normal text-base-content/60"
                  :title="t('misc.activityWidget.childCallTitle')"
                >
                  {{ t('misc.activityWidget.viaCodeExecution') }}
                </span>
              </div>
            </div>
          </div>
          <!-- Same quiet-success treatment as the Activity Log table. -->
          <span
            data-test="widget-activity-status"
            :class="statusPresentation(activity.status).className"
          >
            {{ statusPresentation(activity.status).label }}
          </span>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import UiIcon from '@/components/UiIcon.vue'
import { ref, onMounted } from 'vue'
import { useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import api from '@/services/api'
import type { ActivityRecord, ActivitySummaryResponse } from '@/types/api'
import {
  formatPreflightSummary,
  formatType,
  getTypeIcon,
  isChildCall,
  isPreflightActivity,
  statusPresentation,
} from '@/utils/activity'

const router = useRouter()
const { t } = useI18n()

// State
const activities = ref<ActivityRecord[]>([])
const summary = ref<ActivitySummaryResponse | null>(null)
const loading = ref(false)
const error = ref<string | null>(null)

// Load data
const loadData = async () => {
  loading.value = true
  error.value = null

  try {
    const [activitiesResponse, summaryResponse] = await Promise.all([
      api.getActivities({ limit: 5 }),
      api.getActivitySummary('24h')
    ])

    if (activitiesResponse.success && activitiesResponse.data) {
      activities.value = activitiesResponse.data.activities || []
    }

    if (summaryResponse.success && summaryResponse.data) {
      summary.value = summaryResponse.data
    }
  } catch (err) {
    error.value = err instanceof Error ? err.message : t('misc.activityWidget.loadFailed')
  } finally {
    loading.value = false
  }
}

// Navigation
const navigateToActivity = (id: string) => {
  router.push('/activity')
}

// Format helpers
const formatRelativeTime = (timestamp: string): string => {
  const now = Date.now()
  const time = new Date(timestamp).getTime()
  const diff = now - time

  if (diff < 1000) return t('misc.activityWidget.justNow')
  if (diff < 60000) return t('misc.activityWidget.secondsAgo', { seconds: Math.floor(diff / 1000) })
  if (diff < 3600000) return t('misc.activityWidget.minutesAgo', { minutes: Math.floor(diff / 60000) })
  if (diff < 86400000) return t('misc.activityWidget.hoursAgo', { hours: Math.floor(diff / 3600000) })
  return t('misc.activityWidget.daysAgo', { days: Math.floor(diff / 86400000) })
}

// Lifecycle
onMounted(() => {
  loadData()
})
</script>
