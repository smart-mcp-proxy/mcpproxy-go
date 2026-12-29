<template>
  <div class="space-y-6 max-w-6xl mx-auto">
    <!-- Page Header -->
    <div class="flex justify-between items-center">
      <div>
        <h1 class="text-2xl font-bold">{{ t('teams.adminUsers.title') }}</h1>
        <p class="text-base-content/70 mt-1">{{ t('teams.adminUsers.subtitle') }}</p>
      </div>
      <button @click="loadUsers" class="btn btn-sm btn-ghost" :disabled="loading">
        <svg class="w-4 h-4" :class="{ 'animate-spin': loading }" fill="none" stroke="currentColor" viewBox="0 0 24 24">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M4 4v5h.582m15.356 2A8.001 8.001 0 004.582 9m0 0H9m11 11v-5h-.581m0 0a8.003 8.003 0 01-15.357-2m15.357 2H15" />
        </svg>
        {{ t('common.actions.refresh') }}
      </button>
    </div>

    <!-- Summary Stats -->
    <div class="stats shadow bg-base-100 w-full">
      <div class="stat">
        <div class="stat-title">{{ t('teams.adminUsers.stats.total') }}</div>
        <div class="stat-value">{{ users.length }}</div>
      </div>
      <div class="stat">
        <div class="stat-title">{{ t('teams.adminUsers.stats.active') }}</div>
        <div class="stat-value text-success">{{ activeCount }}</div>
      </div>
      <div class="stat">
        <div class="stat-title">{{ t('teams.adminUsers.stats.disabled') }}</div>
        <div class="stat-value text-base-content/40">{{ disabledCount }}</div>
      </div>
    </div>

    <!-- Loading -->
    <div v-if="loading && users.length === 0" class="flex justify-center py-12">
      <span class="loading loading-spinner loading-lg"></span>
    </div>

    <!-- Error -->
    <div v-else-if="error" class="alert alert-error">
      <svg class="w-5 h-5" fill="none" stroke="currentColor" viewBox="0 0 24 24">
        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 8v4m0 4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
      </svg>
      <span>{{ error }}</span>
      <button class="btn btn-sm" @click="loadUsers">{{ t('teams.common.tryAgain') }}</button>
    </div>

    <!-- Empty -->
    <div v-else-if="users.length === 0" class="text-center py-12 text-base-content/60">
      <p class="text-lg font-medium">{{ t('teams.adminUsers.empty') }}</p>
    </div>

    <!-- Users Table -->
    <div v-else class="card bg-base-100 shadow-sm">
      <!-- Search -->
      <div class="p-4 border-b border-base-300">
        <input
          v-model="searchQuery"
          type="text"
          :placeholder="t('teams.adminUsers.searchPlaceholder')"
          class="input input-bordered input-sm w-full max-w-xs"
        />
      </div>

      <div class="overflow-x-auto">
        <table class="table">
          <thead>
            <tr>
              <th>{{ t('teams.adminUsers.columns.user') }}</th>
              <th>{{ t('teams.adminUsers.columns.provider') }}</th>
              <th>{{ t('teams.adminUsers.columns.groups') }}</th>
              <th>{{ t('teams.adminUsers.columns.lastLogin') }}</th>
              <th>{{ t('teams.adminUsers.columns.status') }}</th>
              <th>{{ t('teams.adminUsers.columns.actions') }}</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="user in filteredUsers" :key="user.id" class="hover">
              <td>
                <div>
                  <div class="font-medium">{{ user.display_name || '-' }}</div>
                  <div class="text-sm text-base-content/60">{{ user.email }}</div>
                </div>
              </td>
              <td>
                <span class="badge badge-sm badge-outline">{{ user.provider }}</span>
              </td>
              <td>
                <div v-if="user.groups && user.groups.length" class="flex flex-wrap gap-1">
                  <span
                    v-for="group in user.groups"
                    :key="group"
                    class="badge badge-sm badge-ghost"
                    :title="t('teams.adminUsers.groupGrant', { group })"
                  >{{ group }}</span>
                </div>
                <span v-else class="text-sm text-base-content/40" :title="t('teams.adminUsers.noStoredGroup')">
                  {{ t('teams.adminUsers.none') }}
                </span>
              </td>
              <td>
                <span v-if="user.last_login_at" class="text-sm" :title="user.last_login_at">
                  {{ formatRelativeTime(user.last_login_at) }}
                </span>
                <span v-else class="text-sm text-base-content/40">{{ t('teams.relativeTime.never') }}</span>
              </td>
              <td>
                <span class="badge badge-sm" :class="user.disabled ? 'badge-error' : 'badge-success'">
                  {{ t(user.disabled ? 'teams.adminUsers.status.disabled' : 'teams.adminUsers.status.active') }}
                </span>
              </td>
              <td>
                <div class="flex gap-2">
                  <button
                    class="btn btn-ghost btn-xs"
                    @click="toggleUserStatus(user)"
                    :disabled="togglingUser === user.id"
                    :title="t(user.disabled ? 'teams.adminUsers.enableUser' : 'teams.adminUsers.disableUser')"
                  >
                    <span v-if="togglingUser === user.id" class="loading loading-spinner loading-xs"></span>
                    {{ t(user.disabled ? 'teams.adminUsers.enable' : 'teams.adminUsers.disable') }}
                  </button>
                  <router-link
                    :to="{ path: '/activity', query: { user_id: user.id } }"
                    class="btn btn-ghost btn-xs"
                    :title="t('teams.adminUsers.viewActivity')"
                  >
                    {{ t('teams.adminUsers.activity') }}
                  </router-link>
                </div>
              </td>
            </tr>
          </tbody>
        </table>
      </div>

      <div v-if="filteredUsers.length === 0 && searchQuery" class="p-8 text-center text-base-content/60">
        {{ t('teams.adminUsers.noMatch', { query: searchQuery }) }}
      </div>
    </div>

    <!-- Action Error -->
    <div v-if="actionError" class="alert alert-error">
      <span>{{ actionError }}</span>
      <button class="btn btn-ghost btn-xs" @click="actionError = ''">{{ t('teams.common.dismiss') }}</button>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted } from 'vue'
import { useI18n } from 'vue-i18n'

interface TeamUser {
  id: string
  email: string
  display_name: string
  provider: string
  created_at: string
  last_login_at: string
  disabled: boolean
  // Spec 107 FR-008/FR-023: always an array (never null) — empty means "no
  // stored group matches any access.group_servers key", not "unknown".
  groups: string[]
}

const { t } = useI18n()
const loading = ref(false)
const error = ref('')
const actionError = ref('')
const users = ref<TeamUser[]>([])
const searchQuery = ref('')
const togglingUser = ref('')

const activeCount = computed(() => users.value.filter(u => !u.disabled).length)
const disabledCount = computed(() => users.value.filter(u => u.disabled).length)

const filteredUsers = computed(() => {
  if (!searchQuery.value) return users.value
  const q = searchQuery.value.toLowerCase()
  return users.value.filter(u =>
    u.email.toLowerCase().includes(q) ||
    (u.display_name && u.display_name.toLowerCase().includes(q))
  )
})

function formatRelativeTime(timestamp: string): string {
  const now = Date.now()
  const time = new Date(timestamp).getTime()
  const diff = now - time
  if (diff < 1000) return t('teams.relativeTime.justNow')
  if (diff < 60000) return t('teams.relativeTime.secondsAgo', { count: Math.floor(diff / 1000) })
  if (diff < 3600000) return t('teams.relativeTime.minutesAgo', { count: Math.floor(diff / 60000) })
  if (diff < 86400000) return t('teams.relativeTime.hoursAgo', { count: Math.floor(diff / 3600000) })
  return t('teams.relativeTime.daysAgo', { count: Math.floor(diff / 86400000) })
}

async function loadUsers() {
  loading.value = true
  error.value = ''
  try {
    const res = await fetch('/api/v1/admin/users', { credentials: 'include' })
    if (!res.ok) throw new Error(`HTTP ${res.status}: ${res.statusText}`)
    const data = await res.json()
    users.value = Array.isArray(data) ? data : []
  } catch (err) {
    error.value = err instanceof Error ? err.message : t('teams.adminUsers.loadFailed')
  } finally {
    loading.value = false
  }
}

async function toggleUserStatus(user: TeamUser) {
  togglingUser.value = user.id
  actionError.value = ''
  try {
    const action = user.disabled ? 'enable' : 'disable'
    const res = await fetch(`/api/v1/admin/users/${encodeURIComponent(user.id)}/${action}`, {
      method: 'POST',
      credentials: 'include',
    })
    if (!res.ok) {
      const data = await res.json().catch(() => ({}))
      throw new Error(data.error || `HTTP ${res.status}`)
    }
    await loadUsers()
  } catch (err) {
    actionError.value = err instanceof Error ? err.message : t('teams.adminUsers.updateFailed')
  } finally {
    togglingUser.value = ''
  }
}

onMounted(() => {
  loadUsers()
})
</script>
