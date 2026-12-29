<template>
  <div class="p-4 max-w-6xl mx-auto">
    <div class="flex justify-between items-center mb-6">
      <h1 class="text-2xl font-bold">{{ t('teams.userServers.title') }}</h1>
      <button class="btn btn-primary btn-sm" @click="showAddModal = true">
        <svg class="w-4 h-4" fill="none" stroke="currentColor" viewBox="0 0 24 24">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 4v16m8-8H4" />
        </svg>
        {{ t('teams.userServers.addPersonal') }}
      </button>
    </div>

    <!-- Personal Servers -->
    <div class="mb-8">
      <h2 class="text-lg font-semibold mb-3">{{ t('teams.userServers.personal.title') }}</h2>
      <div v-if="loading" class="flex justify-center py-8">
        <span class="loading loading-spinner loading-lg"></span>
      </div>
      <div v-else-if="servers.personal.length === 0" class="text-base-content/50 py-8 text-center">
        {{ t('teams.userServers.personal.empty') }}
      </div>
      <div v-else class="overflow-x-auto">
        <table class="table table-sm w-full">
          <thead>
            <tr class="text-xs uppercase text-base-content/50">
              <th>{{ t('teams.userServers.columns.server') }}</th>
              <th>{{ t('teams.userServers.columns.protocol') }}</th>
              <th>{{ t('teams.userServers.columns.endpoint') }}</th>
              <th>{{ t('teams.userServers.columns.status') }}</th>
              <th>{{ t('teams.userServers.columns.tools') }}</th>
              <th class="text-right">{{ t('teams.userServers.columns.actions') }}</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="server in servers.personal" :key="server.name"
                class="hover:bg-base-200/50 cursor-pointer transition-colors"
                @click="navigateToDetail(server)">
              <td class="font-medium">{{ server.name }}</td>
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
                <span v-else class="badge badge-xs" :class="healthBadgeClass(server)">
                  {{ healthLabel(server) }}
                </span>
              </td>
              <td class="text-xs text-base-content/60">
                {{ server.tool_count != null ? server.tool_count : '\u2014' }}
              </td>
              <td class="text-right" @click.stop>
                <div class="dropdown dropdown-end">
                  <label tabindex="0" class="btn btn-ghost btn-xs btn-square">
                    <svg class="w-4 h-4" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                      <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 5v.01M12 12v.01M12 19v.01" />
                    </svg>
                  </label>
                  <ul tabindex="0" class="dropdown-content z-[1] menu p-1 shadow-lg bg-base-100 rounded-lg w-40 border border-base-300">
                    <li><a @click="toggleServer(server)" :disabled="togglingServer === server.name">
                      {{ server.enabled ? t('teams.userServers.disable') : t('teams.userServers.enable') }}
                    </a></li>
                    <li class="border-t border-base-200 mt-1 pt-1"><a class="text-error" @click="confirmRemoveServer(server.name)" :disabled="removingServer === server.name">
                      {{ t('teams.userServers.remove') }}
                    </a></li>
                  </ul>
                </div>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </div>

    <!-- Shared Servers -->
    <div>
      <h2 class="text-lg font-semibold mb-3">{{ t('teams.userServers.shared.title') }}</h2>
      <div v-if="servers.shared.length === 0" class="rounded-lg border border-base-300 bg-base-200/30 py-8 text-center">
        <svg class="w-10 h-10 mx-auto mb-3 text-base-content/30" fill="none" stroke="currentColor" viewBox="0 0 24 24">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d="M5 12h14M5 12a2 2 0 01-2-2V6a2 2 0 012-2h14a2 2 0 012 2v4a2 2 0 01-2 2M5 12a2 2 0 00-2 2v4a2 2 0 002 2h14a2 2 0 002-2v-4a2 2 0 00-2-2" />
        </svg>
        <p class="text-base-content/50 text-sm">{{ t('teams.userServers.shared.empty') }}</p>
        <p class="text-base-content/40 text-xs mt-1">{{ t('teams.userServers.shared.hint') }}</p>
      </div>
      <div v-else class="overflow-x-auto">
        <table class="table table-sm w-full">
          <thead>
            <tr class="text-xs uppercase text-base-content/50">
              <th>{{ t('teams.userServers.columns.server') }}</th>
              <th>{{ t('teams.userServers.columns.protocol') }}</th>
              <th>{{ t('teams.userServers.columns.endpoint') }}</th>
              <th>{{ t('teams.userServers.columns.status') }}</th>
              <th>{{ t('teams.userServers.columns.tools') }}</th>
              <th class="text-right">{{ t('teams.userServers.columns.actions') }}</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="server in servers.shared" :key="server.name"
                class="hover:bg-base-200/50 cursor-pointer transition-colors"
                :class="{ 'opacity-50': isSharedDisabled(server) }"
                @click="navigateToDetail(server)">
              <td class="font-medium">
                {{ server.name }}
                <span class="badge badge-info badge-xs ml-1">{{ t('teams.userServers.badges.shared') }}</span>
              </td>
              <td>
                <span class="badge badge-ghost badge-xs">{{ server.protocol }}</span>
              </td>
              <td class="text-xs text-base-content/50 truncate max-w-xs">
                {{ server.url || server.command || '\u2014' }}
              </td>
              <td>
                <span v-if="isSharedDisabled(server) || !server.health?.status" class="badge badge-xs" :class="healthBadgeClass(server)">
                  {{ isSharedDisabled(server) ? t('teams.userServers.status.disabledByYou') : healthLabel(server) }}
                </span>
                <template v-else>
                  <StatusPill :status="server.health.status" :level="server.health.level" />
                  <span
                    v-if="server.health.summary"
                    class="block text-xs text-base-content/70 max-w-xs whitespace-normal break-words"
                    data-test="server-status-summary"
                  >{{ server.health.summary }}</span>
                </template>
              </td>
              <td class="text-xs text-base-content/60">
                {{ server.tool_count != null ? server.tool_count : '\u2014' }}
              </td>
              <td class="text-right" @click.stop>
                <button class="btn btn-ghost btn-xs" @click="toggleSharedServer(server)" :disabled="togglingServer === server.name">
                  <span v-if="togglingServer === server.name" class="loading loading-spinner loading-xs"></span>
                  {{ isSharedDisabled(server) ? t('teams.userServers.enable') : t('teams.userServers.disable') }}
                </button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </div>

    <!-- Error Alert -->
    <div v-if="error" class="alert alert-error mt-4">
      <svg class="w-5 h-5" fill="none" stroke="currentColor" viewBox="0 0 24 24">
        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 8v4m0 4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
      </svg>
      <span>{{ error }}</span>
      <button class="btn btn-ghost btn-xs" @click="error = ''">{{ t('teams.common.dismiss') }}</button>
    </div>

    <!-- Add Server Modal -->
    <dialog ref="addModalDialogEl" class="modal">
      <div class="modal-box">
        <h3 class="font-bold text-lg mb-4">{{ t('teams.userServers.addDialog.title') }}</h3>
        <form @submit.prevent="addServer">
          <div class="form-control mb-3">
            <label class="label"><span class="label-text">{{ t('teams.userServers.addDialog.name') }}</span></label>
            <input v-model="newServer.name" type="text" class="input input-bordered" required placeholder="my-server" data-i18n-ignore />
          </div>
          <div class="form-control mb-3">
            <label class="label"><span class="label-text">{{ t('teams.userServers.addDialog.protocol') }}</span></label>
            <select v-model="newServer.protocol" class="select select-bordered" data-i18n-ignore>
              <option value="http">HTTP</option>
              <option value="sse">SSE</option>
              <option value="streamable-http">Streamable HTTP</option>
              <option value="stdio">stdio</option>
            </select>
          </div>
          <div v-if="newServer.protocol !== 'stdio'" class="form-control mb-3">
            <label class="label"><span class="label-text">{{ t('teams.userServers.addDialog.url') }}</span></label>
            <input v-model="newServer.url" type="text" class="input input-bordered" placeholder="https://..." required data-i18n-ignore />
          </div>
          <div v-if="newServer.protocol === 'stdio'" class="form-control mb-3">
            <label class="label"><span class="label-text">{{ t('teams.userServers.addDialog.command') }}</span></label>
            <input v-model="newServer.command" type="text" class="input input-bordered" placeholder="npx" required data-i18n-ignore />
          </div>
          <div v-if="newServer.protocol === 'stdio'" class="form-control mb-3">
            <label class="label"><span class="label-text">{{ t('teams.userServers.addDialog.args') }}</span></label>
            <textarea v-model="newServer.args" class="textarea textarea-bordered" placeholder="@modelcontextprotocol/server-filesystem&#10;/path/to/dir" rows="3" data-i18n-ignore></textarea>
          </div>
          <div v-if="addError" class="alert alert-error mb-3 text-sm">{{ addError }}</div>
          <div class="modal-action">
            <button type="button" class="btn" @click="closeAddModal">{{ t('common.actions.cancel') }}</button>
            <button type="submit" class="btn btn-primary" :disabled="adding">
              <span v-if="adding" class="loading loading-spinner loading-xs"></span>
              {{ adding ? t('teams.userServers.addDialog.adding') : t('teams.userServers.addDialog.addServer') }}
            </button>
          </div>
        </form>
      </div>
      <form method="dialog" class="modal-backdrop" @click="closeAddModal"></form>
    </dialog>

    <!-- Remove Confirmation Modal -->
    <dialog ref="removeDialogEl" class="modal">
      <div class="modal-box">
        <h3 class="font-bold text-lg">{{ t('teams.userServers.removeDialog.title') }}</h3>
        <i18n-t keypath="teams.userServers.removeDialog.confirm" tag="p" class="py-4">
          <template #name><strong>{{ serverToRemove }}</strong></template>
        </i18n-t>
        <div class="modal-action">
          <button class="btn" @click="serverToRemove = ''">{{ t('common.actions.cancel') }}</button>
          <button class="btn btn-error" @click="removeServer" :disabled="removingServer === serverToRemove">
            <span v-if="removingServer === serverToRemove" class="loading loading-spinner loading-xs"></span>
            {{ t('teams.userServers.removeDialog.remove') }}
          </button>
        </div>
      </div>
      <form method="dialog" class="modal-backdrop" @click="serverToRemove = ''"></form>
    </dialog>
  </div>
</template>

<script setup lang="ts">
import { ref, reactive, onMounted, computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { useDialogOpen } from '@/composables/useDialogOpen'
import { useRouter } from 'vue-router'
import { healthStatusTextOrEmpty } from '@/utils/health'
import StatusPill from '@/components/StatusPill.vue'

interface UserServer {
  name: string
  url?: string
  command?: string
  protocol: string
  enabled: boolean
  // Optional, not required: GET /api/v1/user/servers never actually sends
  // this field today (see the comment on healthLabel/healthBadgeClass
  // below) — `required: boolean` here would be a type lie about the real
  // response shape.
  connected?: boolean
  owner_type: 'personal' | 'shared'
  user_enabled?: boolean | null
  tool_count?: number
  health?: {
    level: string
    summary: string
    status?: string
  }
}

const router = useRouter()
const { t } = useI18n()
const loading = ref(true)
const error = ref('')
const allServers = ref<UserServer[]>([])
const showAddModal = ref(false)
const { dialogEl: addModalDialogEl } = useDialogOpen(() => showAddModal.value, () => closeAddModal())
const adding = ref(false)
const addError = ref('')
const togglingServer = ref('')
const removingServer = ref('')
const serverToRemove = ref('')
const { dialogEl: removeDialogEl } = useDialogOpen(() => serverToRemove.value !== '', () => { serverToRemove.value = '' })

const newServer = reactive({
  name: '',
  url: '',
  protocol: 'http',
  command: '',
  args: '',
})

const servers = computed(() => ({
  personal: allServers.value.filter(s => s.owner_type === 'personal'),
  shared: allServers.value.filter(s => s.owner_type === 'shared'),
}))

// Round-6 review finding: GET /api/v1/user/servers (internal/serveredition/
// api/user_handlers.go ServerResponse) embeds only *config.ServerConfig plus
// Ownership/UserEnabled — it never sends `connected` or `health` today, so
// the `!server.health` branch below is the ONLY one this endpoint's real
// payload can reach; every enabled server therefore renders 'disconnected'
// regardless of actual state. That is a pre-existing gap (wiring live
// per-user connection/health status into the server-edition multi-user door
// needs its own runtime-status provider plumbed through UserHandlers — out of
// scope for this fix) tracked separately from this review round. The
// `server.health` branch is kept, forward-compatible, for whenever that
// wiring lands; frontend/tests/unit/user-servers-status-fallback.spec.ts
// pins its FR-011 label-fallback behavior, and
// user-servers-real-payload-shape.spec.ts pins today's actual (degraded)
// behavior so a future fix here is a deliberate, visible diff.
function healthBadgeClass(server: UserServer): string {
  if (!server.health) {
    return server.enabled ? (server.connected ? 'badge-success' : 'badge-warning') : 'badge-ghost'
  }
  switch (server.health.level) {
    case 'healthy': return 'badge-success'
    case 'degraded': return 'badge-warning'
    case 'unhealthy': return 'badge-error'
    default: return 'badge-ghost'
  }
}

function healthLabel(server: UserServer): string {
  // One helper, one order (Spec 109): resolve through the same
  // `healthStatusTextOrEmpty()` ServerCard/ServerDetail use — summary first,
  // then the shared status label. Never render `level` as text (FR-011).
  // This table's own connected/disconnected/disabled fallback wording
  // (lowercase, unlike the card's capitalized "Connected"/"Disconnected")
  // stays a local convention, not part of the shared precedence.
  if (server.health) {
    const text = healthStatusTextOrEmpty(server.health)
    if (text) return text
  }
  return server.enabled ? (server.connected ? t('teams.userServers.status.connected') : t('teams.userServers.status.disconnected')) : t('teams.userServers.status.disabled')
}

function navigateToDetail(server: UserServer) {
  router.push('/servers/' + encodeURIComponent(server.name))
}

async function fetchServers() {
  loading.value = true
  error.value = ''
  try {
    const res = await fetch('/api/v1/user/servers', { credentials: 'include' })
    if (!res.ok) throw new Error(`HTTP ${res.status}: ${res.statusText}`)
    const data = await res.json()
    const personal = (data.personal || []).map((s: any) => ({ ...s, owner_type: 'personal' }))
    const shared = (data.shared || []).map((s: any) => ({ ...s, owner_type: 'shared', user_enabled: s.user_enabled ?? null }))
    allServers.value = [...personal, ...shared]
  } catch (err) {
    error.value = err instanceof Error ? err.message : t('teams.userServers.loadFailed')
  } finally {
    loading.value = false
  }
}

function isSharedDisabled(server: UserServer): boolean {
  return server.user_enabled === false
}

async function toggleSharedServer(server: UserServer) {
  togglingServer.value = server.name
  error.value = ''
  try {
    const newEnabled = isSharedDisabled(server) ? true : false
    const res = await fetch(`/api/v1/user/servers/${encodeURIComponent(server.name)}/enable`, {
      method: 'POST',
      credentials: 'include',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ enabled: newEnabled }),
    })
    if (!res.ok) {
      const data = await res.json().catch(() => ({}))
      throw new Error(data.message || `HTTP ${res.status}`)
    }
    await fetchServers()
  } catch (err) {
    error.value = err instanceof Error ? err.message : t('teams.userServers.updateFailed')
  } finally {
    togglingServer.value = ''
  }
}

async function toggleServer(server: UserServer) {
  togglingServer.value = server.name
  error.value = ''
  try {
    const action = server.enabled ? 'disable' : 'enable'
    const res = await fetch(`/api/v1/user/servers/${encodeURIComponent(server.name)}/${action}`, {
      method: 'POST',
      credentials: 'include',
    })
    if (!res.ok) {
      const data = await res.json().catch(() => ({}))
      throw new Error(data.error || `HTTP ${res.status}`)
    }
    await fetchServers()
  } catch (err) {
    error.value = err instanceof Error ? err.message : t('teams.userServers.updateFailed')
  } finally {
    togglingServer.value = ''
  }
}

function confirmRemoveServer(name: string) {
  serverToRemove.value = name
}

async function removeServer() {
  const name = serverToRemove.value
  if (!name) return
  removingServer.value = name
  error.value = ''
  try {
    const res = await fetch(`/api/v1/user/servers/${encodeURIComponent(name)}`, {
      method: 'DELETE',
      credentials: 'include',
    })
    if (!res.ok) {
      const data = await res.json().catch(() => ({}))
      throw new Error(data.error || `HTTP ${res.status}`)
    }
    serverToRemove.value = ''
    await fetchServers()
  } catch (err) {
    error.value = err instanceof Error ? err.message : t('teams.userServers.removeFailed')
  } finally {
    removingServer.value = ''
  }
}

async function addServer() {
  adding.value = true
  addError.value = ''
  try {
    const body: Record<string, unknown> = {
      name: newServer.name,
      protocol: newServer.protocol,
      enabled: true,
    }
    if (newServer.protocol === 'stdio') {
      body.command = newServer.command
      if (newServer.args.trim()) {
        body.args = newServer.args.trim().split('\n').map(a => a.trim()).filter(Boolean)
      }
    } else {
      body.url = newServer.url
    }
    const res = await fetch('/api/v1/user/servers', {
      method: 'POST',
      credentials: 'include',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    })
    if (!res.ok) {
      const data = await res.json().catch(() => ({}))
      throw new Error(data.error || `HTTP ${res.status}`)
    }
    closeAddModal()
    await fetchServers()
  } catch (err) {
    addError.value = err instanceof Error ? err.message : t('teams.userServers.addFailed')
  } finally {
    adding.value = false
  }
}

function closeAddModal() {
  showAddModal.value = false
  addError.value = ''
  newServer.name = ''
  newServer.url = ''
  newServer.protocol = 'http'
  newServer.command = ''
  newServer.args = ''
}

onMounted(() => {
  fetchServers()
})
</script>
