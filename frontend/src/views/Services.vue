<template>
  <div class="space-y-4" data-test="services-page">
    <div class="flex flex-wrap items-start justify-between gap-4">
      <div>
        <h1 class="text-3xl font-bold">Services</h1>
        <p class="text-base-content/70 mt-1 max-w-3xl">
          Helper processes MCPProxy keeps running for your servers, like a search container or a <code>kubectl port-forward</code>.
          A server lists the services it needs on its own page (Configuration, Services) and connects once they are ready.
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
        <p>No services yet. Add one when a server needs something else running first: a vector database for a memory server (image <code>docker.io/qdrant/qdrant</code>, port <code>6333</code>), or a <code>kubectl port-forward</code> in front of a remote one.</p>
        <button type="button" class="btn btn-primary btn-sm self-start" @click="openEditor(null)">Add service</button>
      </div>
    </div>

    <ul v-else class="space-y-3" data-test="services-list">
      <li v-for="svc in store.services" :key="svc.name" class="card bg-base-100 border border-base-300" :data-test="`service-${svc.name}`">
        <div class="card-body p-4 space-y-2">
          <div class="flex flex-wrap items-center gap-2">
            <h2 class="font-semibold text-lg font-mono">{{ svc.name }}</h2>
            <span class="badge" :class="stateBadge(svc)" data-test="service-state">{{ stateLabel(svc) }}</span>
            <span v-if="svc.always_on" class="badge badge-outline" title="Runs while enabled, even when no enabled server depends on it" data-test="service-always-on">Always on</span>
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
              <dd v-if="svc.used_by.length || svc.needed_by?.length" class="flex flex-wrap gap-1" data-test="service-used-by">
                <router-link v-for="server in svc.used_by" :key="server" :to="`/servers/${encodeURIComponent(server)}`" class="badge badge-outline link-hover">{{ server }}</router-link>
                <span v-for="other in svc.needed_by ?? []" :key="`service:${other}`" class="badge badge-outline font-mono" title="A service that starts after this one" :data-test="`service-needed-by-${other}`">service {{ other }}</span>
              </dd>
              <dd v-else class="text-base-content/70" data-test="service-used-by-none">{{ svc.always_on && svc.enabled ? 'nothing depends on it; it runs because it is always on' : 'no server or service depends on it, so it does not run' }}</dd>
            </div>
            <div v-if="svc.depends_on?.length" class="flex flex-wrap items-center gap-1.5">
              <dt class="text-base-content/70">Starts after</dt>
              <dd class="flex flex-wrap gap-1" data-test="service-depends-on">
                <span v-for="dep in svc.depends_on" :key="dep" class="badge badge-outline font-mono">{{ dep }}</span>
              </dd>
            </div>
            <div v-if="svc.ports?.length" class="flex flex-wrap items-center gap-1.5">
              <dt class="text-base-content/70">Ports</dt>
              <dd class="flex flex-wrap gap-1" data-test="service-ports">
                <span v-for="port in svc.ports" :key="port" class="badge badge-outline font-mono">{{ port }}</span>
              </dd>
            </div>
            <div v-if="svc.volumes?.length" class="flex flex-wrap items-center gap-1.5 min-w-0">
              <dt class="text-base-content/70">Volumes</dt>
              <dd class="font-mono text-xs break-all" data-test="service-volumes">{{ svc.volumes.join(', ') }}</dd>
            </div>
            <div v-if="readyWhen(svc)" class="flex items-center gap-1.5 min-w-0">
              <dt class="text-base-content/70">Ready when</dt>
              <dd class="text-xs break-all" data-test="service-ready-when">{{ readyWhen(svc) }}</dd>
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
        <fieldset class="flex flex-wrap gap-x-4" data-test="service-form-kind">
          <legend class="label-text mb-1">Runs</legend>
          <label class="label cursor-pointer gap-2 justify-start py-0.5">
            <input v-model="form.kind" type="radio" class="radio radio-sm" value="image" @change="switchKind" data-test="service-form-kind-image" />
            <span class="text-sm">A container image</span>
          </label>
          <label class="label cursor-pointer gap-2 justify-start py-0.5">
            <input v-model="form.kind" type="radio" class="radio radio-sm" value="command" @change="switchKind" data-test="service-form-kind-command" />
            <span class="text-sm">A command</span>
          </label>
        </fieldset>
        <template v-if="form.kind === 'image'">
          <div class="form-control w-full">
            <label class="label-text" for="service-form-image">Image</label>
            <div class="flex gap-2">
              <input id="service-form-image" v-model.trim="form.image" class="input input-bordered w-full font-mono" required placeholder="docker.io/qdrant/qdrant:latest" data-test="service-form-image" />
              <button type="button" class="btn btn-outline" :disabled="!form.image || inspecting" data-test="service-form-inspect" @click="inspectImage">
                <span v-if="inspecting" class="loading loading-spinner loading-sm"></span>Read image
              </button>
            </div>
            <span class="label-text-alt text-base-content/70">Run with Docker and removed when it stops. Read image fills in the ports it exposes.</span>
            <span v-if="imageNote" class="label-text-alt mt-1" :class="imageNoteError ? 'text-error' : 'text-base-content/70'" data-test="service-form-image-note">{{ imageNote }}</span>
          </div>
          <label class="form-control w-full">
            <span class="label-text">Ports, one per line</span>
            <textarea v-model="form.ports" class="textarea textarea-bordered w-full font-mono text-sm" rows="2" placeholder="6333&#10;8888:8080" data-test="service-form-ports"></textarea>
            <span class="label-text-alt text-base-content/70"><code>6333</code> publishes the container's port 6333 as 6333, <code>8888:8080</code> its 8080 as 8888. Only this computer can reach them, unless you start the line with an address (<code>0.0.0.0:8888:8080</code>).</span>
          </label>
          <label class="form-control w-full">
            <span class="label-text">Volumes, one per line (optional)</span>
            <textarea v-model="form.volumes" class="textarea textarea-bordered w-full font-mono text-sm" rows="2" placeholder="qdrant-data:/qdrant/storage" data-test="service-form-volumes"></textarea>
            <span class="label-text-alt text-base-content/70">Keep data across restarts: <code>name:/path/in/container</code> for a Docker volume, or <code>/host/path:/path/in/container</code>.</span>
          </label>
        </template>
        <template v-else>
          <label class="form-control w-full">
            <span class="label-text">Command</span>
            <input v-model.trim="form.command" class="input input-bordered w-full font-mono" required placeholder="kubectl" data-test="service-form-command" />
            <span class="label-text-alt text-base-content/70">It must stay in the foreground: MCPProxy restarts it when it exits.</span>
          </label>
          <label class="form-control w-full">
            <span class="label-text">Arguments, one per line</span>
            <textarea v-model="form.args" class="textarea textarea-bordered w-full font-mono text-sm" rows="4" placeholder="port-forward&#10;svc/postgres&#10;5432:5432" data-test="service-form-args"></textarea>
          </label>
        </template>
        <label class="form-control w-full">
          <span class="label-text">Ready URL (optional)</span>
          <input v-model.trim="form.ready_url" class="input input-bordered w-full font-mono" placeholder="http://127.0.0.1:8888/healthz or tcp://127.0.0.1:9000" data-test="service-form-ready-url" />
          <span class="label-text-alt text-base-content/70">{{ form.kind === 'image' ? 'Without it, the container is ready once its health check passes or, with none, once its first port accepts connections.' : 'The service counts as ready once this answers. Without it, as soon as the process starts.' }}</span>
        </label>
        <fieldset v-if="otherServices.length" class="space-y-1" data-test="service-form-depends-on">
          <legend class="label-text">Starts after (optional)</legend>
          <div class="flex flex-wrap gap-x-4">
            <label v-for="other in otherServices" :key="other" class="label cursor-pointer gap-2 justify-start py-0.5">
              <input v-model="form.depends_on" type="checkbox" class="checkbox checkbox-sm" :value="other" :data-test="`service-form-depends-on-${other}`" />
              <span class="text-sm font-mono">{{ other }}</span>
            </label>
          </div>
          <p class="label-text-alt text-base-content/70">This service starts only once those run (are ready), and running this one runs them too. Example: a database the service needs.</p>
        </fieldset>
        <p class="text-xs text-base-content/70">To make a server wait for this service, pick it on the server's page under Configuration, Services. The service runs while one of those servers is enabled, or always with Always on below.</p>
        <details class="collapse collapse-arrow border border-base-300" :open="!!(form.env || form.working_dir || (form.kind === 'image' && (form.args || form.health_cmd)))">
          <summary class="collapse-title text-sm min-h-0 py-2">{{ form.kind === 'image' ? 'Environment, command and health check' : 'Environment and working directory' }}</summary>
          <div class="collapse-content space-y-3">
            <label class="form-control w-full">
              <span class="label-text">Environment, one KEY=value per line</span>
              <textarea v-model="form.env" class="textarea textarea-bordered w-full font-mono text-sm" rows="3" :placeholder="form.kind === 'image' ? 'QDRANT__SERVICE__API_KEY=${keyring:qdrant}' : 'KUBECONFIG=${env:KUBECONFIG}'" data-test="service-form-env"></textarea>
              <span class="label-text-alt text-base-content/70">{{ form.kind === 'image' ? 'Set inside the container. ' : '' }}Values may use <code>${env:NAME}</code> and <code>${keyring:NAME}</code>.</span>
            </label>
            <template v-if="form.kind === 'image'">
              <label class="form-control w-full">
                <span class="label-text">Container command, one argument per line (optional)</span>
                <textarea v-model="form.args" class="textarea textarea-bordered w-full font-mono text-sm" rows="2" data-test="service-form-args"></textarea>
                <span class="label-text-alt text-base-content/70">Replaces the image's own command.</span>
              </label>
              <label class="form-control w-full">
                <span class="label-text">Health check command (optional)</span>
                <input v-model.trim="form.health_cmd" class="input input-bordered w-full font-mono" placeholder="pg_isready -h 127.0.0.1 -U postgres" data-test="service-form-health-cmd" />
                <span class="label-text-alt text-base-content/70">Runs inside the container; the service is ready once it succeeds. Replaces the image's own health check.</span>
              </label>
            </template>
            <label v-else class="form-control w-full">
              <span class="label-text">Working directory</span>
              <input v-model.trim="form.working_dir" class="input input-bordered w-full font-mono" data-test="service-form-working-dir" />
            </label>
          </div>
        </details>
        <label class="label cursor-pointer gap-2 justify-start">
          <input v-model="form.enabled" type="checkbox" class="checkbox checkbox-sm" data-test="service-form-enabled" />
          <span class="text-sm">Enabled</span>
        </label>
        <label class="label cursor-pointer gap-2 justify-start">
          <input v-model="form.always_on" type="checkbox" class="checkbox checkbox-sm" data-test="service-form-always-on" />
          <span class="text-sm">Always on: keep it running even when no enabled server depends on it</span>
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
      <p v-if="deleting?.needed_by?.length" role="alert" class="text-sm text-error mb-2" data-test="service-delete-needed-by">{{ deleting.needed_by.join(', ') }} {{ deleting.needed_by.length === 1 ? 'starts' : 'start' }} after it, so it can't be deleted. Edit {{ deleting.needed_by.length === 1 ? 'that service' : 'those services' }} and clear {{ deleting.name }} under Starts after first.</p>
      <p class="text-sm">The service is stopped and removed from the configuration.<span v-if="deleting?.used_by.length"> {{ deleting.used_by.join(', ') }} still {{ deleting.used_by.length === 1 ? 'depends' : 'depend' }} on it and will not connect until you add it back or remove it from {{ deleting.used_by.length === 1 ? 'that server' : 'those servers' }}.</span></p>
      <template #actions>
        <button type="button" class="btn" @click="deleting = null">Cancel</button>
        <button type="button" class="btn btn-error" :disabled="busy === deleting?.name || !!deleting?.needed_by?.length" data-test="service-delete-confirm" @click="remove">Delete</button>
      </template>
    </BaseDialog>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, reactive, ref } from 'vue'
import BaseDialog from '@/components/BaseDialog.vue'
import api from '@/services/api'
import { serviceStateLabel, useServicesStore } from '@/stores/services'
import { useSystemStore } from '@/stores/system'
import type { ServiceConfig, ServiceView } from '@/types/api'
import { useNow } from '@/composables/useNow'

const store = useServicesStore()
const systemStore = useSystemStore()
const now = useNow()

const busy = ref('')
const deleting = ref<ServiceView | null>(null)
const logsFor = ref('')
const logs = ref<string[]>([])

let stopListening: (() => void) | null = null
let logsTimer: ReturnType<typeof setInterval> | null = null
onMounted(() => {
  void store.fetchServices()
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
    case 'starting':
      if (st.waiting_for) return `Waiting for the service ${st.waiting_for} to run first`
      if (svc.ready_url) return `Waiting for ${svc.ready_url} to answer (PID ${st.pid ?? '…'})`
      return svc.image ? 'Waiting for the container to be ready (the first start pulls the image)' : 'Starting'
    case 'restarting': {
      const next = st.next_start_at ? Math.max(0, Math.round((Date.parse(st.next_start_at) - now.value) / 1000)) : 0
      return `Stopped; starting again in ${next}s${restarts}`
    }
    case 'idle': return 'Not running: none of the servers that use it is enabled.'
    case 'disabled': return 'Not running: disabled.' + (svc.used_by.length ? ' The servers that use it wait.' : '')
  }
  return ''
}
function canRestart(svc: ServiceView): boolean {
  // A start held for another service is refused (409) until it runs.
  return ['running', 'starting', 'restarting'].includes(svc.status.state) && !svc.status.waiting_for
}
function commandLine(svc: ServiceConfig): string {
  const quote = (a: string) => (/[\s"'$]/.test(a) || a === '' ? JSON.stringify(a) : a)
  return [svc.image ?? svc.command ?? '', ...(svc.args ?? [])].map(quote).join(' ')
}
function readyWhen(svc: ServiceConfig): string {
  if (svc.ready_url) return `${svc.ready_url} answers`
  if (!svc.image) return ''
  if (svc.health_cmd) return `${svc.health_cmd} succeeds in the container`
  // The first tcp port, as the backend probes it.
  const port = svc.ports?.find(p => !p.endsWith('/udp'))?.split('/')[0].split(':').slice(-2)[0]
  return port ? `its health check passes or, with none, port ${port} accepts connections` : 'its health check passes, or it runs'
}

function configOf(svc: ServiceView): ServiceConfig {
  const { name, command, args, env, working_dir, image, ports, volumes, health_cmd, ready_url, enabled, always_on, depends_on } = svc
  return { name, command, args, env, working_dir, image, ports, volumes, health_cmd, ready_url, enabled, always_on, depends_on }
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
const form = reactive({
  kind: 'image' as 'image' | 'command',
  name: '', command: '', args: '', env: '', working_dir: '',
  image: '', ports: '', volumes: '', health_cmd: '',
  ready_url: '', enabled: true, always_on: false, depends_on: [] as string[],
})
const inspecting = ref(false)
// Counts editor openings: a Read image answer belongs to the editor it was asked in.
let editorSession = 0
const imageNote = ref('')
const imageNoteError = ref(false)

// Read image: fill in the ports the image exposes (when none are typed yet)
// and say how its readiness will be told.
async function inspectImage(): Promise<void> {
  inspecting.value = true
  imageNote.value = ''
  imageNoteError.value = false
  try {
    const image = form.image
    const session = editorSession
    const info = await api.inspectServiceImage(image)
    // Edited, or the editor reopened (for another service with the same image),
    // meanwhile: the answer is for something else.
    if (form.image !== image || session !== editorSession) return
    // The backend refuses sctp ports.
    const ports = info.ports.filter(p => !p.endsWith('/sctp')).map(p => p.replace(/\/tcp$/, ''))
    if (!lines(form.ports).length) form.ports = ports.join('\n')
    const exposes = ports.length ? `It exposes ${ports.join(', ')}.` : 'It exposes no ports.'
    const health = info.health_check
      ? `Its health check (${info.health_check}) tells when it is ready.`
      : info.health_check_known
        ? 'It has no health check: it counts as ready once its first port accepts connections, unless you add a health check command.'
        : 'Whether it has a health check shows once it is pulled; without one, it counts as ready once its first port accepts connections.'
    imageNote.value = `${exposes} ${health}`
  } catch (err) {
    imageNote.value = err instanceof Error ? err.message : String(err)
    imageNoteError.value = true
  } finally {
    inspecting.value = false
  }
}
// Args mean another thing for the other kind: they start empty there, and the
// stored ones come back on switching back.
function switchKind(): void {
  const svc = editing.value
  form.args = svc && !!svc.image === (form.kind === 'image') ? (svc.args ?? []).join('\n') : ''
}
// The services this one may start after: every other one, in config order.
const otherServices = computed(() => store.services.map(s => s.name).filter(n => n !== form.name))

function openEditor(svc: ServiceView | null): void {
  editorSession++
  editing.value = svc
  formError.value = ''
  imageNote.value = ''
  Object.assign(form, {
    kind: svc && !svc.image ? 'command' : 'image',
    name: svc?.name ?? '',
    command: svc?.command ?? '',
    image: svc?.image ?? '',
    ports: (svc?.ports ?? []).join('\n'),
    volumes: (svc?.volumes ?? []).join('\n'),
    health_cmd: svc?.health_cmd ?? '',
    args: (svc?.args ?? []).join('\n'),
    env: Object.entries(svc?.env ?? {}).map(([k, v]) => `${k}=${v}`).join('\n'),
    working_dir: svc?.working_dir ?? '',
    ready_url: svc?.ready_url ?? '',
    enabled: svc?.enabled ?? true,
    always_on: svc?.always_on ?? false,
    depends_on: [...(svc?.depends_on ?? [])],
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
  const image = form.kind === 'image'
  const cfg: ServiceConfig = {
    name: form.name,
    // The fields of the other kind are dropped, so a service switched over keeps none.
    command: image ? undefined : form.command,
    // Unchanged args are left out so their masked credentials keep the stored
    // values; not after a switch between image and command, where they mean another thing.
    args: editing.value && !!editing.value.image === image && form.args === (editing.value.args ?? []).join('\n') ? undefined : lines(form.args),
    env: Object.keys(env).length ? env : undefined,
    working_dir: (!image && form.working_dir) || undefined,
    image: (image && form.image) || undefined,
    ports: image && lines(form.ports).length ? lines(form.ports).map(l => l.trim()) : undefined,
    volumes: image && lines(form.volumes).length ? lines(form.volumes).map(l => l.trim()) : undefined,
    health_cmd: (image && form.health_cmd) || undefined,
    ready_url: form.ready_url || undefined,
    enabled: form.enabled,
    always_on: form.always_on || undefined,
    // In config order, whatever order they were ticked in.
    depends_on: form.depends_on.length ? otherServices.value.filter(n => form.depends_on.includes(n)) : undefined,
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
