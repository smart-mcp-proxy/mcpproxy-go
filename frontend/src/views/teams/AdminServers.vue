<template>
  <div class="p-4 max-w-7xl mx-auto">
    <div class="flex justify-between items-center mb-6">
      <div>
        <h1 class="text-2xl font-bold">{{ t('teams.adminServers.title') }}</h1>
        <p class="text-sm text-base-content/60 mt-1">{{ t('teams.adminServers.subtitle') }}</p>
      </div>
    </div>

    <!-- Stats row -->
    <div class="grid grid-cols-4 gap-3 mb-6">
      <div class="stat bg-base-100 rounded-lg shadow-sm p-3">
        <div class="stat-title text-xs">{{ t('teams.adminServers.stats.total') }}</div>
        <div class="stat-value text-lg">{{ servers.length }}</div>
      </div>
      <div class="stat bg-base-100 rounded-lg shadow-sm p-3">
        <div class="stat-title text-xs">{{ t('teams.adminServers.stats.connected') }}</div>
        <div class="stat-value text-lg text-success">{{ connectedCount }}</div>
      </div>
      <div class="stat bg-base-100 rounded-lg shadow-sm p-3">
        <div class="stat-title text-xs">{{ t('teams.adminServers.stats.shared') }}</div>
        <div class="stat-value text-lg text-info">{{ sharedCount }}</div>
      </div>
      <div class="stat bg-base-100 rounded-lg shadow-sm p-3">
        <div class="stat-title text-xs">{{ t('teams.adminServers.stats.disabled') }}</div>
        <div class="stat-value text-lg text-base-content/40">{{ disabledCount }}</div>
      </div>
    </div>

    <!-- Loading -->
    <div v-if="loading" class="flex justify-center py-8">
      <span class="loading loading-spinner loading-lg"></span>
    </div>

    <template v-else>
      <!-- Search/filter bar -->
      <div class="flex gap-2 mb-4">
        <input v-model="searchQuery" type="text" :placeholder="t('teams.adminServers.filterPlaceholder')" class="input input-bordered input-sm flex-1" />
        <select v-model="statusFilter" class="select select-bordered select-sm">
          <option value="">{{ t('teams.adminServers.allStatus') }}</option>
          <option value="enabled">{{ t('teams.adminServers.enabled') }}</option>
          <option value="disabled">{{ t('teams.adminServers.disabled') }}</option>
        </select>
        <select v-model="shareFilter" class="select select-bordered select-sm">
          <option value="">{{ t('teams.adminServers.all') }}</option>
          <option value="shared">{{ t('teams.adminServers.shared') }}</option>
          <option value="private">{{ t('teams.adminServers.private') }}</option>
        </select>
      </div>

      <!-- Empty state -->
      <div v-if="servers.length === 0" class="text-base-content/50 py-8 text-center">
        {{ t('teams.adminServers.empty') }}
      </div>

      <!-- Server table -->
      <div v-else class="overflow-x-auto">
        <table class="table table-sm w-full">
          <thead>
            <tr class="text-xs uppercase text-base-content/50">
              <th>{{ t('teams.adminServers.columns.server') }}</th>
              <th>{{ t('teams.adminServers.columns.protocol') }}</th>
              <th>{{ t('teams.adminServers.columns.endpoint') }}</th>
              <th>{{ t('teams.adminServers.columns.status') }}</th>
              <th>{{ t('teams.adminServers.columns.sharing') }}</th>
              <th>{{ t('teams.adminServers.columns.groups') }}</th>
              <th class="text-right">{{ t('teams.adminServers.columns.actions') }}</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="server in filteredServers" :key="server.name"
                class="hover:bg-base-200/50 cursor-pointer transition-colors"
                @click="navigateToDetail(server)">
              <td class="font-medium">
                {{ server.name }}
              </td>
              <td>
                <span class="badge badge-ghost badge-xs">{{ server.protocol }}</span>
              </td>
              <td class="text-xs text-base-content/50 truncate max-w-xs">
                {{ server.url || server.command || '\u2014' }}
              </td>
              <td>
                <template v-if="server.health?.status">
                  <StatusPill :status="server.health.status" :level="server.health.level" />
                  <span
                    v-if="server.health.summary"
                    class="block text-xs text-base-content/70 max-w-xs whitespace-normal break-words"
                    data-test="server-status-summary"
                  >{{ server.health.summary }}</span>
                </template>
                <span v-else class="badge badge-xs" :class="statusBadge(server)">
                  {{ statusLabel(server) }}
                </span>
              </td>
              <td>
                <span v-if="server.shared" class="badge badge-info badge-xs">{{ t('teams.adminServers.badges.shared') }}</span>
                <span v-else class="badge badge-ghost badge-xs">{{ t('teams.adminServers.badges.private') }}</span>
              </td>
              <td @click.stop>
                <!-- Spec 107 FR-007/FR-041: read-only view of
                     server_edition.access.group_servers, derived from the
                     already-fetched config — edit it in Settings /
                     the config file, not here. -->
                <div v-if="groupsForServer(server.name).length" class="flex flex-wrap gap-1">
                  <span
                    v-for="group in groupsForServer(server.name)"
                    :key="group"
                    class="badge badge-sm badge-ghost"
                    :title="t('teams.adminServers.grantedViaGroup', { group })"
                  >{{ group }}</span>
                </div>
                <span
                  v-else-if="isDefaultGrantServer(server.name)"
                  class="badge badge-sm badge-ghost"
                  :title="t('teams.adminServers.grantedViaDefault')"
                >{{ t('teams.adminServers.badges.default') }}</span>
                <span v-else class="text-xs text-base-content/40">&mdash;</span>
              </td>
              <td class="text-right" @click.stop>
                <div class="dropdown dropdown-end">
                  <label tabindex="0" class="btn btn-ghost btn-xs btn-square">
                    <svg class="w-4 h-4" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                      <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 5v.01M12 12v.01M12 19v.01" />
                    </svg>
                  </label>
                  <ul tabindex="0" class="dropdown-content z-[1] menu p-1 shadow-lg bg-base-100 rounded-lg w-48 border border-base-300">
                    <li><a @click="toggleEnabled(server)">
                      {{ t(server.enabled ? 'teams.adminServers.disable' : 'teams.adminServers.enable') }}
                    </a></li>
                    <li><a @click="restartServer(server)" :class="{ 'opacity-50': !server.enabled }">
                      {{ t('teams.adminServers.restart') }}
                    </a></li>
                    <li class="border-t border-base-200 mt-1 pt-1"><a @click="toggleShared(server)">
                      {{ t(server.shared ? 'teams.adminServers.makePrivate' : 'teams.adminServers.shareWithUsers') }}
                    </a></li>
                  </ul>
                </div>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </template>

    <!-- Error alert -->
    <div v-if="error" class="alert alert-error mt-4">
      <span>{{ error }}</span>
      <button class="btn btn-ghost btn-xs" @click="error = ''">{{ t('teams.common.dismiss') }}</button>
    </div>

    <!-- Success toast -->
    <div v-if="successMsg" class="toast toast-end toast-bottom">
      <div class="alert alert-success">
        <span>{{ successMsg }}</span>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, onMounted } from 'vue'
import { useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import api from '@/services/api'
import { healthStatusLabel, healthStatusTextOrEmpty } from '@/utils/health'
import StatusPill from '@/components/StatusPill.vue'

interface AdminServer {
  name: string
  url?: string
  command?: string
  protocol: string
  enabled: boolean
  connected: boolean
  quarantined: boolean
  shared: boolean
  health?: {
    level: string
    admin_state: string
    summary: string
    status?: string
  }
}

const router = useRouter()
const { t } = useI18n()
const loading = ref(true)
const error = ref('')
const successMsg = ref('')
const servers = ref<AdminServer[]>([])
const searchQuery = ref('')
const statusFilter = ref('')
const shareFilter = ref('')

// Spec 107 FR-007/FR-041/T088: server -> [groups] reverse-derived from
// server_edition.access.group_servers, plus which server names fall back to
// access.default_servers. Read-only display only — editing lives in Settings
// / the config file (contracts/entitlement-predicate.md is the source of
// truth for how these combine into a grant). `config.access` was never
// wired into the frontend's `any`-typed GetConfigResponse.config before
// this task; guarded throughout since the block is entirely optional.
// Raw access config, as fetched — expansion against `servers` (Spec 107
// cross-review round 3, chunk 4 P3, see below) happens in the `computed`s
// below, reactively, rather than being baked in at fetch time: fetchServers()
// and loadAccessGroups() are both fired from onMounted with no ordering
// guarantee between them, so a one-shot expansion could run before
// `servers.value` was ever populated and silently stay empty.
const rawGroupServers = ref<Record<string, string[]>>({})
const rawDefaultServers = ref<string[]>([])

// Spec 107 cross-review round 3, chunk 4 (P3): entitlement-predicate.md §1
// defines a group/default grant of "*" as every SHARED server, and
// entitlement composition only ever admits a server that is Shared —
// group_servers naming a private server grants nothing. This read-only
// annotation must mirror that, or it misrepresents the live access
// configuration: "*" showed no badge on any shared server (the literal
// string was never expanded), and an explicit private-server entry showed
// "Granted" despite composition excluding it.
const sharedServerNames = computed(() => servers.value.filter(s => s.shared).map(s => s.name))

function expandAccessNames(names: string[]): string[] {
  const shared = sharedServerNames.value
  const out = new Set<string>()
  for (const name of names) {
    if (name === '*') {
      for (const s of shared) out.add(s)
    } else if (shared.includes(name)) {
      out.add(name)
    }
  }
  return [...out]
}

const groupServersByName = computed<Record<string, string[]>>(() => {
  const byName: Record<string, string[]> = {}
  for (const [group, names] of Object.entries(rawGroupServers.value)) {
    for (const name of expandAccessNames(names ?? [])) {
      if (!byName[name]) byName[name] = []
      byName[name].push(group)
    }
  }
  return byName
})

const defaultServerNames = computed<Set<string>>(() => new Set(expandAccessNames(rawDefaultServers.value)))

function groupsForServer(name: string): string[] {
  return groupServersByName.value[name] ?? []
}

function isDefaultGrantServer(name: string): boolean {
  return defaultServerNames.value.has(name)
}

async function loadAccessGroups() {
  try {
    const res = await api.getConfig()
    if (!res.success || !res.data) return
    const access = res.data.config?.server_edition?.access
    if (!access) return
    rawGroupServers.value = (access.group_servers as Record<string, string[]> | undefined) ?? {}
    rawDefaultServers.value = access.default_servers ?? []
  } catch {
    // Best-effort, read-only annotation — leave the table usable without it.
  }
}

const connectedCount = computed(() => servers.value.filter(s => s.enabled && s.connected).length)
const sharedCount = computed(() => servers.value.filter(s => s.shared).length)
const disabledCount = computed(() => servers.value.filter(s => !s.enabled).length)

const filteredServers = computed(() => {
  let result = servers.value

  if (searchQuery.value) {
    const q = searchQuery.value.toLowerCase()
    result = result.filter(s =>
      s.name.toLowerCase().includes(q) ||
      (s.url && s.url.toLowerCase().includes(q)) ||
      (s.command && s.command.toLowerCase().includes(q)) ||
      s.protocol.toLowerCase().includes(q)
    )
  }

  if (statusFilter.value === 'enabled') {
    result = result.filter(s => s.enabled)
  } else if (statusFilter.value === 'disabled') {
    result = result.filter(s => !s.enabled)
  }

  if (shareFilter.value === 'shared') {
    result = result.filter(s => s.shared)
  } else if (shareFilter.value === 'private') {
    result = result.filter(s => !s.shared)
  }

  return result
})

function statusBadge(server: AdminServer): string {
  if (server.quarantined) return 'badge-error'
  if (!server.enabled) return 'badge-ghost'
  if (server.health) {
    switch (server.health.level) {
      case 'healthy': return 'badge-success'
      case 'degraded': return 'badge-warning'
      case 'unhealthy': return 'badge-error'
    }
  }
  return server.connected ? 'badge-success' : 'badge-warning'
}

function statusLabel(server: AdminServer): string {
  // One helper, one order (Spec 109): resolve through the same
  // `healthStatusTextOrEmpty()` ServerCard/ServerDetail use — summary first,
  // then the shared status label. Never render `level` as text (FR-011).
  // This table's own connected/disconnected/admin-state fallback wording
  // (lowercase, unlike the card's capitalized "Connected"/"Disconnected")
  // stays a local convention, not part of the shared precedence.
  if (server.health) {
    const text = healthStatusTextOrEmpty(server.health)
    if (text) return text
  }
  // Round (this PR) review finding: these two checks used to be an `else if`
  // chained onto `if (server.health)` above, so they only ran when
  // `server.health` was absent entirely. A server that HAS a health object
  // but whose summary/status are both empty (an old-core / version-skew
  // payload) fell straight through to the bare connected/disconnected
  // fallback below, skipping quarantined -> 'Needs review' and
  // disabled -> 'Disabled'. Both checks must run unconditionally, exactly
  // like statusBadge() above and UserServers.vue's healthLabel(), which
  // re-checks `enabled` in its own final fallback regardless of `health`.
  if (server.quarantined) {
    return healthStatusLabel('needs_review')
  }
  if (!server.enabled) {
    return healthStatusLabel('disabled')
  }
  return server.connected ? t('teams.adminServers.status.connected') : t('teams.adminServers.status.disconnected')
}

function navigateToDetail(server: AdminServer) {
  router.push('/servers/' + encodeURIComponent(server.name))
}

async function fetchServers() {
  loading.value = true
  error.value = ''
  try {
    const res = await fetch('/api/v1/admin/servers', { credentials: 'include' })
    if (!res.ok) throw new Error(`HTTP ${res.status}: ${res.statusText}`)
    const data = await res.json()
    // Handle both response formats: array or object with servers key
    if (Array.isArray(data)) {
      servers.value = data
    } else if (data && Array.isArray(data.servers)) {
      servers.value = data.servers
    } else {
      servers.value = []
    }
  } catch (err) {
    error.value = err instanceof Error ? err.message : t('teams.adminServers.loadFailed')
  } finally {
    loading.value = false
  }
}

async function toggleEnabled(server: AdminServer) {
  error.value = ''
  successMsg.value = ''
  try {
    const action = server.enabled ? 'disable' : 'enable'
    const res = await fetch(`/api/v1/admin/servers/${encodeURIComponent(server.name)}/${action}`, {
      method: 'POST',
      credentials: 'include',
    })
    if (!res.ok) {
      const data = await res.json().catch(() => ({}))
      throw new Error(data.message || data.error || `HTTP ${res.status}`)
    }
    successMsg.value = t(server.enabled ? 'teams.adminServers.messages.serverDisabled' : 'teams.adminServers.messages.serverEnabled', { name: server.name })
    await fetchServers()
    clearSuccessAfterDelay()
  } catch (err) {
    error.value = err instanceof Error ? err.message : t('teams.adminServers.updateFailed')
  }
}

async function restartServer(server: AdminServer) {
  if (!server.enabled) return
  error.value = ''
  successMsg.value = ''
  try {
    const res = await fetch(`/api/v1/admin/servers/${encodeURIComponent(server.name)}/restart`, {
      method: 'POST',
      credentials: 'include',
    })
    if (!res.ok) {
      const data = await res.json().catch(() => ({}))
      throw new Error(data.message || data.error || `HTTP ${res.status}`)
    }
    successMsg.value = t('teams.adminServers.messages.serverRestarted', { name: server.name })
    await fetchServers()
    clearSuccessAfterDelay()
  } catch (err) {
    error.value = err instanceof Error ? err.message : t('teams.adminServers.restartFailed')
  }
}

async function toggleShared(server: AdminServer) {
  error.value = ''
  successMsg.value = ''
  try {
    const newShared = !server.shared
    const res = await fetch(`/api/v1/admin/servers/${encodeURIComponent(server.name)}/shared`, {
      method: 'POST',
      credentials: 'include',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ shared: newShared }),
    })
    if (!res.ok) {
      const data = await res.json().catch(() => ({}))
      throw new Error(data.message || data.error || `HTTP ${res.status}`)
    }
    successMsg.value = t(newShared ? 'teams.adminServers.messages.serverShared' : 'teams.adminServers.messages.serverPrivate', { name: server.name })
    await fetchServers()
    clearSuccessAfterDelay()
  } catch (err) {
    error.value = err instanceof Error ? err.message : t('teams.adminServers.updateFailed')
  }
}

function clearSuccessAfterDelay() {
  setTimeout(() => {
    successMsg.value = ''
  }, 3000)
}

onMounted(() => {
  fetchServers()
  void loadAccessGroups()
})
</script>
