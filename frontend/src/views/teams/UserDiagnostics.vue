<template>
  <div class="space-y-6 max-w-6xl mx-auto">
    <!-- Page Header -->
    <div class="flex justify-between items-center">
      <div>
        <h1 class="text-2xl font-bold">{{ t('teams.userDiagnostics.title') }}</h1>
        <p class="text-base-content/70 mt-1">{{ t('teams.userDiagnostics.subtitle') }}</p>
      </div>
      <button @click="loadDiagnostics" class="btn btn-sm btn-ghost" :disabled="loading">
        <svg class="w-4 h-4" :class="{ 'animate-spin': loading }" fill="none" stroke="currentColor" viewBox="0 0 24 24">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M4 4v5h.582m15.356 2A8.001 8.001 0 004.582 9m0 0H9m11 11v-5h-.581m0 0a8.003 8.003 0 01-15.357-2m15.357 2H15" />
        </svg>
        {{ t('common.actions.refresh') }}
      </button>
    </div>

    <!-- Summary Stats -->
    <div class="stats shadow bg-base-100 w-full">
      <div class="stat">
        <div class="stat-title">{{ t('teams.userDiagnostics.stats.totalServers') }}</div>
        <div class="stat-value">{{ servers.length }}</div>
      </div>
      <div class="stat">
        <div class="stat-title">{{ t('teams.userDiagnostics.health.healthy') }}</div>
        <div class="stat-value text-success">{{ healthyCounts.healthy }}</div>
      </div>
      <div class="stat">
        <div class="stat-title">{{ t('teams.userDiagnostics.health.degraded') }}</div>
        <div class="stat-value text-warning">{{ healthyCounts.degraded }}</div>
      </div>
      <div class="stat">
        <div class="stat-title">{{ t('teams.userDiagnostics.health.unhealthy') }}</div>
        <div class="stat-value text-error">{{ healthyCounts.unhealthy }}</div>
      </div>
    </div>

    <!-- Loading -->
    <div v-if="loading && servers.length === 0" class="flex justify-center py-12">
      <span class="loading loading-spinner loading-lg"></span>
    </div>

    <!-- Error -->
    <div v-else-if="error" class="alert alert-error">
      <svg class="w-5 h-5" fill="none" stroke="currentColor" viewBox="0 0 24 24">
        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 8v4m0 4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
      </svg>
      <span>{{ error }}</span>
      <button class="btn btn-sm" @click="loadDiagnostics">{{ t('teams.common.tryAgain') }}</button>
    </div>

    <!-- Empty -->
    <div v-else-if="servers.length === 0" class="text-center py-12 text-base-content/60">
      <p class="text-lg font-medium">{{ t('teams.userDiagnostics.empty.title') }}</p>
      <p class="text-sm mt-1">{{ t('teams.userDiagnostics.empty.hint') }}</p>
    </div>

    <!-- Server Health Cards -->
    <div v-else class="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-4">
      <div v-for="server in servers" :key="server.name" class="card bg-base-100 shadow-sm">
        <div class="card-body p-4">
          <div class="flex items-center justify-between mb-2">
            <h3 class="font-semibold truncate">{{ server.name }}</h3>
            <span class="badge badge-sm" :class="ownerBadgeClass(server.owner_type)">
              {{ server.owner_type }}
            </span>
          </div>

          <!-- Health Indicator -->
          <div class="flex items-center gap-2 mb-3">
            <div class="w-3 h-3 rounded-full" :class="healthDotClass(server.health_level)"></div>
            <span class="text-sm font-medium" :class="healthTextClass(server.health_level)">
              {{ healthLevelLabel(server.health_level) }}
            </span>
          </div>

          <!-- Health Summary -->
          <p v-if="server.health_summary" class="text-sm text-base-content/60 mb-2">
            {{ server.health_summary }}
          </p>

          <!-- Server Info -->
          <div class="flex flex-wrap gap-2 mt-auto">
            <span class="badge badge-outline badge-xs">{{ server.protocol }}</span>
            <span v-if="server.connected" class="badge badge-outline badge-xs badge-success">{{ t('teams.userDiagnostics.badges.connected') }}</span>
            <span v-else class="badge badge-outline badge-xs badge-error">{{ t('teams.userDiagnostics.badges.disconnected') }}</span>
            <span v-if="server.tool_count > 0" class="badge badge-outline badge-xs">{{ t('teams.userDiagnostics.tools', { count: server.tool_count }) }}</span>
          </div>

          <!-- Health Detail / Action -->
          <div v-if="server.health_detail" class="mt-3 text-xs text-base-content/50">
            {{ server.health_detail }}
          </div>
          <div v-if="server.health_action" class="mt-2">
            <button class="btn btn-xs btn-outline btn-primary" @click="handleAction(server)">
              {{ actionLabel(server.health_action) }}
            </button>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted } from 'vue'
import { useI18n } from 'vue-i18n'

interface DiagServer {
  name: string
  protocol: string
  enabled: boolean
  connected: boolean
  tool_count: number
  owner_type: 'personal' | 'shared'
  health_level: string
  health_summary: string
  health_detail: string
  health_action: string
}

const { t } = useI18n()
const loading = ref(false)
const error = ref('')
const servers = ref<DiagServer[]>([])

const healthyCounts = computed(() => {
  const counts = { healthy: 0, degraded: 0, unhealthy: 0 }
  for (const s of servers.value) {
    if (s.health_level === 'healthy') counts.healthy++
    else if (s.health_level === 'degraded') counts.degraded++
    else counts.unhealthy++
  }
  return counts
})

function healthLevelLabel(level: string): string {
  switch (level) {
    case 'healthy': return t('teams.userDiagnostics.health.healthy')
    case 'degraded': return t('teams.userDiagnostics.health.degraded')
    case 'unhealthy': return t('teams.userDiagnostics.health.unhealthy')
    default: return level ? level.charAt(0).toUpperCase() + level.slice(1) : ''
  }
}

function healthDotClass(level: string): string {
  switch (level) {
    case 'healthy': return 'bg-success'
    case 'degraded': return 'bg-warning'
    case 'unhealthy': return 'bg-error'
    default: return 'bg-base-content/30'
  }
}

function healthTextClass(level: string): string {
  switch (level) {
    case 'healthy': return 'text-success'
    case 'degraded': return 'text-warning'
    case 'unhealthy': return 'text-error'
    default: return ''
  }
}

function ownerBadgeClass(type: string): string {
  return type === 'shared' ? 'badge-info' : 'badge-primary'
}

function actionLabel(action: string): string {
  switch (action) {
    case 'login': return t('teams.userDiagnostics.actions.login')
    case 'restart': return t('teams.userDiagnostics.actions.restart')
    case 'enable': return t('teams.userDiagnostics.actions.enable')
    case 'approve': return t('teams.userDiagnostics.actions.approve')
    case 'view_logs': return t('teams.userDiagnostics.actions.viewLogs')
    case 'set_secret': return t('teams.userDiagnostics.actions.setSecret')
    case 'configure': return t('teams.userDiagnostics.actions.configure')
    default: return action
  }
}

async function handleAction(server: DiagServer) {
  try {
    if (server.health_action === 'login') {
      await fetch(`/api/v1/user/servers/${encodeURIComponent(server.name)}/login`, {
        method: 'POST',
        credentials: 'include',
      })
    } else if (server.health_action === 'restart') {
      await fetch(`/api/v1/user/servers/${encodeURIComponent(server.name)}/restart`, {
        method: 'POST',
        credentials: 'include',
      })
    } else if (server.health_action === 'enable') {
      await fetch(`/api/v1/user/servers/${encodeURIComponent(server.name)}/enable`, {
        method: 'POST',
        credentials: 'include',
      })
    }
    // Refresh after action
    setTimeout(loadDiagnostics, 1000)
  } catch (err) {
    error.value = err instanceof Error ? err.message : t('teams.userDiagnostics.actionFailed')
  }
}

async function loadDiagnostics() {
  loading.value = true
  error.value = ''
  try {
    const res = await fetch('/api/v1/user/diagnostics', { credentials: 'include' })
    if (!res.ok) throw new Error(`HTTP ${res.status}: ${res.statusText}`)
    const data = await res.json()
    servers.value = (data.servers || []).map((s: any) => ({
      ...s,
      owner_type: s.ownership || 'shared',
      health_level: s.connected ? 'healthy' : (s.enabled ? 'unhealthy' : 'degraded'),
      health_summary: s.connected ? t('teams.userDiagnostics.healthSummary.connected') : (s.enabled ? t('teams.userDiagnostics.healthSummary.notConnected') : t('teams.userDiagnostics.healthSummary.disabled')),
      health_detail: '',
      health_action: '',
    }))
  } catch (err) {
    error.value = err instanceof Error ? err.message : t('teams.userDiagnostics.loadFailed')
  } finally {
    loading.value = false
  }
}

onMounted(() => {
  loadDiagnostics()
})
</script>
