<template>
  <div class="space-y-4" data-test="services-page">
    <div class="flex flex-wrap items-start justify-between gap-4">
      <div>
        <h1 class="text-3xl font-bold">Services</h1>
        <p class="text-base-content/70 mt-1 max-w-3xl">
          Helper processes MCPProxy keeps running for your servers, like a search container or a <code>kubectl port-forward</code>.
          A server that uses a service connects once the service is ready.
        </p>
      </div>
      <button type="button" class="btn btn-primary min-h-11 md:min-h-8" data-test="services-add" @click="openEditor(null)">Add service</button>
    </div>

    <div v-if="store.error" role="alert" class="alert alert-error" data-test="services-error">
      <span class="flex-1">{{ store.error }}</span>
      <button type="button" class="btn btn-sm" @click="store.fetchServices()">Retry</button>
    </div>

    <div v-else-if="!store.loaded" class="text-center py-12"><span class="loading loading-spinner loading-lg"></span></div>

    <div v-else-if="!store.services.length" class="card bg-base-100 border border-dashed border-base-300" data-test="services-empty">
      <div class="card-body p-4 space-y-2 text-sm">
        <p>No services yet. Add one when a server needs something else running first, for example a SearXNG instance for a search server:</p>
        <pre class="bg-base-200 rounded p-2 text-xs overflow-x-auto">docker run --rm --name mcpproxy-searxng -p 127.0.0.1:8888:8080 docker.io/searxng/searxng</pre>
        <button type="button" class="btn btn-primary btn-sm self-start" @click="openEditor(null)">Add service</button>
      </div>
    </div>

    <ul v-else class="space-y-3" data-test="services-list">
      <li v-for="svc in store.services" :key="svc.name" class="card bg-base-100 border border-base-300" :data-test="`service-${svc.name}`">
        <div class="card-body p-4 space-y-2">
          <div class="flex flex-wrap items-center gap-2">
            <h2 class="font-semibold text-lg font-mono">{{ svc.name }}</h2>
            <span class="badge" :class="stateBadge(svc)" data-test="service-state">{{ stateLabel(svc) }}</span>
            <span class="flex-1"></span>
            <label class="label cursor-pointer gap-2 min-h-11 md:min-h-0">
              <span class="text-sm">Enabled</span>
              <input type="checkbox" class="toggle toggle-sm toggle-success" :checked="svc.enabled" :disabled="busy === svc.name" data-test="service-enabled" @change="toggleEnabled(svc, $event)" />
            </label>
            <button type="button" class="btn btn-sm btn-outline min-h-11 md:min-h-8" :disabled="!canRestart(svc) || busy === svc.name" data-test="service-restart" @click="restart(svc)">Restart</button>
            <button type="button" class="btn btn-sm btn-outline min-h-11 md:min-h-8" :aria-expanded="logsFor === svc.name" data-test="service-logs-toggle" @click="toggleLogs(svc.name)">Logs</button>
            <button type="button" class="btn btn-sm btn-outline min-h-11 md:min-h-8" data-test="service-edit" @click="openEditor(svc)">Edit</button>
            <button type="button" class="btn btn-sm btn-ghost text-error min-h-11 md:min-h-8" data-test="service-delete" @click="deleting = svc">Delete</button>
          </div>

          <p class="text-sm text-base-content/70" data-test="service-state-detail">{{ stateDetail(svc) }}</p>
          <p v-if="svc.status.last_error && svc.status.state !== 'running'" class="text-sm text-error break-words" data-test="service-last-error">{{ svc.status.last_error }}</p>

          <code class="block break-all whitespace-pre-wrap font-mono text-xs bg-base-200 rounded px-2 py-1" data-test="service-command">{{ commandLine(svc) }}</code>

          <dl class="grid grid-cols-1 sm:grid-cols-2 gap-x-6 gap-y-1 text-sm">
            <div class="flex flex-wrap items-center gap-1.5">
              <dt class="text-base-content/70">Used by</dt>
              <dd v-if="svc.used_by?.length" class="flex flex-wrap gap-1" data-test="service-used-by">
                <template v-for="server in svc.used_by" :key="server">
                  <span v-if="svc.unknown_servers?.includes(server)" class="badge badge-warning badge-outline" :title="'No server is named ' + server">{{ server }} (unknown)</span>
                  <router-link v-else :to="`/servers/${encodeURIComponent(server)}`" class="badge badge-outline link-hover">{{ server }}</router-link>
                </template>
              </dd>
              <dd v-else class="text-base-content/70">no server; runs whenever enabled</dd>
            </div>
            <div v-if="svc.ready_url" class="flex items-center gap-1.5 min-w-0">
              <dt class="text-base-content/70">Ready when</dt>
              <dd class="font-mono text-xs break-all">{{ svc.ready_url }} answers</dd>
            </div>
          </dl>

          <div v-if="logsFor === svc.name" class="space-y-1" data-test="service-logs">
            <div class="flex items-center gap-2 text-sm">
              <span class="text-base-content/70">Last {{ logs.length }} lines of output</span>
              <button type="button" class="btn btn-xs" @click="loadLogs(svc.name)">Refresh</button>
            </div>
            <pre class="bg-base-200 rounded p-2 text-xs max-h-80 overflow-auto whitespace-pre-wrap break-all">{{ logs.length ? logs.join('\n') : 'No output yet.' }}</pre>
          </div>
        </div>
      </li>
    </ul>

    <BaseDialog :open="editorOpen" :title="editing ? `Edit ${editing.name}` : 'Add service'" wide test-id="service-editor" @close="editorOpen = false">
      <form class="space-y-3" @submit.prevent="save">
        <label class="form-control w-full">
          <span class="label-text">Name</span>
          <input v-model.trim="form.name" class="input input-bordered w-full font-mono" :disabled="!!editing" required pattern="[A-Za-z0-9][A-Za-z0-9._\-]{0,63}" data-test="service-form-name" />
        </label>
        <label class="form-control w-full">
          <span class="label-text">Command</span>
          <input v-model.trim="form.command" class="input input-bordered w-full font-mono" required placeholder="docker" data-test="service-form-command" />
          <span class="label-text-alt text-base-content/70">It must stay in the foreground: MCPProxy restarts it when it exits. For Docker use <code>docker run --rm</code> without <code>-d</code>.</span>
        </label>
        <label class="form-control w-full">
          <span class="label-text">Arguments, one per line</span>
          <textarea v-model="form.args" class="textarea textarea-bordered w-full font-mono text-sm" rows="4" placeholder="run&#10;--rm&#10;-p&#10;127.0.0.1:8888:8080&#10;docker.io/searxng/searxng" data-test="service-form-args"></textarea>
        </label>
        <label class="form-control w-full">
          <span class="label-text">Ready URL (optional)</span>
          <input v-model.trim="form.ready_url" class="input input-bordered w-full font-mono" placeholder="http://127.0.0.1:8888/healthz or tcp://127.0.0.1:9000" data-test="service-form-ready-url" />
          <span class="label-text-alt text-base-content/70">The service counts as ready once this answers. Without it, as soon as the process starts.</span>
        </label>
        <fieldset class="space-y-1">
          <legend class="label-text">Used by</legend>
          <p class="text-xs text-base-content/70">These servers wait for the service and connect once it is ready. The service runs while one of them is enabled; with none picked it runs whenever it is enabled.</p>
          <div class="flex flex-wrap gap-x-4 gap-y-1 max-h-40 overflow-y-auto" data-test="service-form-used-by">
            <label v-for="name in serverNames" :key="name" class="label cursor-pointer gap-2 justify-start">
              <input v-model="form.used_by" type="checkbox" class="checkbox checkbox-sm" :value="name" />
              <span class="font-mono text-sm">{{ name }}</span>
            </label>
            <span v-if="!serverNames.length" class="text-sm text-base-content/70">No servers configured yet.</span>
          </div>
        </fieldset>
        <details class="collapse collapse-arrow border border-base-300" :open="!!(form.env || form.working_dir)">
          <summary class="collapse-title text-sm min-h-0 py-2">Environment and working directory</summary>
          <div class="collapse-content space-y-3">
            <label class="form-control w-full">
              <span class="label-text">Environment, one KEY=value per line</span>
              <textarea v-model="form.env" class="textarea textarea-bordered w-full font-mono text-sm" rows="3" placeholder="KUBECONFIG=${env:KUBECONFIG}" data-test="service-form-env"></textarea>
              <span class="label-text-alt text-base-content/70">Values may use <code>${env:NAME}</code> and <code>${keyring:NAME}</code>.</span>
            </label>
            <label class="form-control w-full">
              <span class="label-text">Working directory</span>
              <input v-model.trim="form.working_dir" class="input input-bordered w-full font-mono" data-test="service-form-working-dir" />
            </label>
          </div>
        </details>
        <label class="label cursor-pointer gap-2 justify-start">
          <input v-model="form.enabled" type="checkbox" class="checkbox checkbox-sm" data-test="service-form-enabled" />
          <span class="text-sm">Enabled</span>
        </label>
        <p v-if="formError" role="alert" class="text-sm text-error" data-test="service-form-error">{{ formError }}</p>
        <div class="modal-action">
          <button type="button" class="btn" @click="editorOpen = false">Cancel</button>
          <button type="submit" class="btn btn-primary" :disabled="saving" data-test="service-form-save">
            <span v-if="saving" class="loading loading-spinner loading-sm"></span>Save
          </button>
        </div>
      </form>
    </BaseDialog>

    <BaseDialog :open="!!deleting" :title="`Delete ${deleting?.name ?? ''}?`" test-id="service-delete-dialog" @close="deleting = null">
      <p class="text-sm">The service is stopped and removed from the configuration.<span v-if="deleting?.used_by?.length"> {{ deleting.used_by.join(', ') }} will no longer wait for it.</span></p>
      <template #actions>
        <button type="button" class="btn" @click="deleting = null">Cancel</button>
        <button type="button" class="btn btn-error" :disabled="busy === deleting?.name" data-test="service-delete-confirm" @click="remove">Delete</button>
      </template>
    </BaseDialog>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, reactive, ref } from 'vue'
import BaseDialog from '@/components/BaseDialog.vue'
import api from '@/services/api'
import { serviceStateLabel, useServicesStore } from '@/stores/services'
import { useServersStore } from '@/stores/servers'
import { useSystemStore } from '@/stores/system'
import type { ServiceConfig, ServiceView } from '@/types/api'
import { useNow } from '@/composables/useNow'

const store = useServicesStore()
const serversStore = useServersStore()
const systemStore = useSystemStore()
const now = useNow()

const busy = ref('')
const deleting = ref<ServiceView | null>(null)
const logsFor = ref('')
const logs = ref<string[]>([])

const serverNames = computed(() => {
  const names = new Set(serversStore.servers.map(s => s.name))
  for (const name of form.used_by) names.add(name)
  return [...names].sort()
})

let stopListening: (() => void) | null = null
let logsTimer: ReturnType<typeof setInterval> | null = null
onMounted(() => {
  void store.fetchServices()
  if (!serversStore.servers.length) void serversStore.fetchServers()
  stopListening = store.listen()
})
onUnmounted(() => {
  stopListening?.()
  if (logsTimer) clearInterval(logsTimer)
})

function stateLabel(svc: ServiceView): string {
  return serviceStateLabel(svc.status.state)
}
function stateBadge(svc: ServiceView): string {
  return { running: 'badge-success', starting: 'badge-info', restarting: 'badge-error', idle: 'badge-ghost', disabled: 'badge-ghost' }[svc.status.state] ?? 'badge-ghost'
}
function ago(iso?: string): string {
  if (!iso) return ''
  const secs = Math.max(0, Math.round((now.value - Date.parse(iso)) / 1000))
  if (secs < 60) return `${secs}s`
  if (secs < 3600) return `${Math.floor(secs / 60)}m`
  if (secs < 86400) return `${Math.floor(secs / 3600)}h ${Math.floor((secs % 3600) / 60)}m`
  return `${Math.floor(secs / 86400)}d`
}
function stateDetail(svc: ServiceView): string {
  const st = svc.status
  const restarts = st.restarts ? `, ${st.restarts} restart${st.restarts === 1 ? '' : 's'}` : ''
  switch (st.state) {
    case 'running': return `Up ${ago(st.started_at)}, PID ${st.pid}${restarts}`
    case 'starting': return svc.ready_url ? `Waiting for ${svc.ready_url} to answer (PID ${st.pid ?? '…'})` : 'Starting'
    case 'restarting': {
      const next = st.next_start_at ? Math.max(0, Math.round((Date.parse(st.next_start_at) - now.value) / 1000)) : 0
      return `Stopped; starting again in ${next}s${restarts}`
    }
    case 'idle': return 'Not running: none of the servers that use it is enabled.'
    case 'disabled': return 'Not running: disabled.' + (svc.used_by?.length ? ' The servers that use it wait.' : '')
  }
  return ''
}
function canRestart(svc: ServiceView): boolean {
  return ['running', 'starting', 'restarting'].includes(svc.status.state)
}
function commandLine(svc: ServiceConfig): string {
  const quote = (a: string) => (/[\s"'$]/.test(a) || a === '' ? JSON.stringify(a) : a)
  return [svc.command, ...(svc.args ?? [])].map(quote).join(' ')
}

function configOf(svc: ServiceView): ServiceConfig {
  const { name, command, args, env, working_dir, ready_url, used_by, enabled } = svc
  return { name, command, args, env, working_dir, ready_url, used_by, enabled }
}

async function run(name: string, fn: () => Promise<unknown>, done: string): Promise<boolean> {
  busy.value = name
  try {
    await fn()
    systemStore.addToast({ type: 'success', title: done, message: name })
    await store.fetchServices()
    return true
  } catch (err) {
    systemStore.addToast({ type: 'error', title: 'Service', message: err instanceof Error ? err.message : String(err) })
    return false
  } finally {
    busy.value = ''
  }
}

async function toggleEnabled(svc: ServiceView, e: Event): Promise<void> {
  // Without args the stored ones are kept, so masked credentials need no retyping.
  const { args: _args, ...cfg } = { ...configOf(svc), enabled: !svc.enabled }
  if (!(await run(svc.name, () => api.updateService(svc.name, cfg), cfg.enabled ? 'Service enabled' : 'Service disabled'))) {
    ;(e.target as HTMLInputElement).checked = svc.enabled
  }
}
function restart(svc: ServiceView): void {
  void run(svc.name, () => api.restartService(svc.name), 'Restarting service')
}
async function remove(): Promise<void> {
  const svc = deleting.value
  if (!svc) return
  if (await run(svc.name, () => api.deleteService(svc.name), 'Service deleted')) deleting.value = null
}

async function loadLogs(name: string): Promise<void> {
  try {
    logs.value = await api.getServiceLogs(name)
  } catch (err) {
    logs.value = [err instanceof Error ? err.message : String(err)]
  }
}
function toggleLogs(name: string): void {
  if (logsTimer) clearInterval(logsTimer)
  logsTimer = null
  if (logsFor.value === name) {
    logsFor.value = ''
    return
  }
  logsFor.value = name
  logs.value = []
  void loadLogs(name)
  logsTimer = setInterval(() => void loadLogs(name), 3000)
}

// --- editor -----------------------------------------------------------------
const editorOpen = ref(false)
const editing = ref<ServiceView | null>(null)
const saving = ref(false)
const formError = ref('')
const form = reactive({ name: '', command: '', args: '', env: '', working_dir: '', ready_url: '', used_by: [] as string[], enabled: true })

function openEditor(svc: ServiceView | null): void {
  editing.value = svc
  formError.value = ''
  Object.assign(form, {
    name: svc?.name ?? '',
    command: svc?.command ?? '',
    args: (svc?.args ?? []).join('\n'),
    env: Object.entries(svc?.env ?? {}).map(([k, v]) => `${k}=${v}`).join('\n'),
    working_dir: svc?.working_dir ?? '',
    ready_url: svc?.ready_url ?? '',
    used_by: [...(svc?.used_by ?? [])],
    enabled: svc?.enabled ?? true,
  })
  editorOpen.value = true
}

function lines(text: string): string[] {
  return text.split('\n').map(l => l.replace(/\r$/, '')).filter(l => l.trim() !== '')
}

async function save(): Promise<void> {
  const env: Record<string, string> = {}
  for (const line of lines(form.env)) {
    const i = line.indexOf('=')
    if (i <= 0) {
      formError.value = `Environment line "${line}" is not KEY=value`
      return
    }
    env[line.slice(0, i).trim()] = line.slice(i + 1)
  }
  const cfg: ServiceConfig = {
    name: form.name,
    command: form.command,
    // Unchanged args are left out so their masked credentials keep the stored values.
    args: editing.value && form.args === (editing.value.args ?? []).join('\n') ? undefined : lines(form.args),
    env: Object.keys(env).length ? env : undefined,
    working_dir: form.working_dir || undefined,
    ready_url: form.ready_url || undefined,
    used_by: form.used_by.length ? form.used_by : undefined,
    enabled: form.enabled,
  }
  saving.value = true
  formError.value = ''
  try {
    if (editing.value) await api.updateService(editing.value.name, cfg)
    else await api.createService(cfg)
    editorOpen.value = false
    systemStore.addToast({ type: 'success', title: editing.value ? 'Service saved' : 'Service added', message: cfg.name })
    await store.fetchServices()
  } catch (err) {
    formError.value = err instanceof Error ? err.message : String(err)
  } finally {
    saving.value = false
  }
}
</script>
