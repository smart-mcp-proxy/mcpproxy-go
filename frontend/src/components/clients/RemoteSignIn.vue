<template>
  <section class="space-y-4" data-test="remote-signin">
    <div v-if="loading" class="py-8 text-center"><span class="loading loading-spinner loading-lg" /></div>
    <div v-else-if="loadError" role="alert" class="alert alert-error" data-test="remote-error">{{ loadError }}</div>
    <template v-else>
      <!-- Remote mode status -->
      <div class="card bg-base-100 border border-base-300" data-test="remote-status">
        <div class="card-body gap-2">
          <h2 class="card-title">Remote sign-in</h2>
          <p class="text-sm">
            Remote mode is
            <span class="badge" :class="status?.enabled ? 'badge-success' : 'badge-ghost'" data-test="remote-mode-badge">{{ status?.enabled ? 'on' : 'off' }}</span>
            <span v-if="status?.public_origin"> &middot; public origin <code data-test="remote-origin">{{ status.public_origin }}</code></span>
          </p>
          <p v-if="!status?.enabled && !status?.marker_present" class="text-sm opacity-70" data-test="remote-off-hint">
            Remote mode lets a client you trust (for example ChatGPT) sign in through a tunnel you run yourself. It is off by default; turn it on with <code>remote_oauth</code> in the configuration. You can prepare remote clients and profiles here before turning it on.
          </p>
          <div v-if="status?.marker_present && !status?.enabled" role="alert" class="alert alert-warning text-sm" data-test="remote-marker">
            Remote mode was used and is now off, so requests that arrive through the tunnel are refused. Run <code>mcpproxy oauth remote reset</code> to restore the previous behaviour.
          </div>
          <ul v-if="status?.warnings?.length" class="space-y-1 text-sm" data-test="remote-warnings">
            <li v-for="w in status.warnings" :key="w.code" class="flex items-start gap-2" :data-test="`remote-warning-${w.code}`">
              <span class="badge badge-xs mt-1" :class="w.informational ? 'badge-info' : 'badge-warning'">{{ w.informational ? 'info' : 'warning' }}</span>
              <span>{{ w.message }}</span>
            </li>
          </ul>
          <p class="text-xs opacity-70" data-test="remote-counts">
            {{ status?.pending_requests ?? 0 }} pending &middot; {{ status?.remote_clients ?? 0 }} remote clients &middot; {{ status?.active_logins ?? 0 }} active logins
          </p>
        </div>
      </div>

      <p v-if="cancelNote" role="alert" class="alert alert-error text-sm" data-test="remote-cancel-note">{{ cancelNote }}</p>
      <!-- Pending sign-in requests -->
      <div class="card bg-base-100 border border-base-300" data-test="remote-pending">
        <div class="card-body gap-3">
          <h3 class="card-title text-base">Pending sign-ins</h3>
          <p v-if="!requests.length" class="text-sm opacity-70" data-test="remote-pending-empty">No sign-in is waiting.</p>
          <article v-for="req in requests" :key="req.request_id" class="rounded-box border border-base-300 p-3 space-y-2" :data-test="`remote-request-${req.request_id}`">
            <div class="flex flex-wrap items-baseline justify-between gap-2">
              <div>
                <strong data-test="remote-request-name">{{ req.display_name || req.client_id }}</strong>
                <span class="badge badge-outline badge-sm ml-2">remote</span>
                <span v-if="req.native" class="badge badge-info badge-sm ml-1" data-test="remote-request-native">desktop app</span>
              </div>
              <span class="text-xs opacity-70" data-test="remote-request-times">requested {{ formatTime(req.created_at) || 'unknown' }} &middot; expires {{ formatTime(req.expires_at) || 'unknown' }}</span>
            </div>
            <dl class="grid gap-x-4 gap-y-1 text-sm sm:grid-cols-2">
              <div><dt class="inline opacity-70">Client id: </dt><dd class="inline"><code>{{ req.client_id }}</code></dd></div>
              <div><dt class="inline opacity-70">Profile: </dt><dd class="inline">{{ req.profile || 'none' }}<span v-if="req.profile_max_tier"> (up to {{ req.profile_max_tier }})</span></dd></div>
              <div><dt class="inline opacity-70">Redirects to: </dt><dd class="inline">{{ req.redirect_host }}<span v-if="req.native"> (a program on the requesting computer)</span></dd></div>
              <div><dt class="inline opacity-70">Reported name (unverified): </dt><dd class="inline">{{ req.reported_name || 'none' }}</dd></div>
              <div><dt class="inline opacity-70">Address (reported by the tunnel, unverified): </dt><dd class="inline">{{ req.requester_address }}</dd></div>
              <div><dt class="inline opacity-70">Earlier logins: </dt><dd class="inline">{{ req.existing_logins }}</dd></div>
            </dl>
            <p v-if="req.native" class="text-sm opacity-80" data-test="remote-request-native-note">This sign-in returns to a loopback address: after approval the requesting browser hands it to a program listening on that computer. Approve only if you started this sign-in from that desktop app.</p>
            <p v-if="!req.eligible" role="alert" class="text-sm text-warning" data-test="remote-request-blocked">{{ blockedReasonLabel(req.blocked_by) }} It cannot be approved until this is fixed.</p>
            <form class="flex flex-wrap items-end gap-2" @submit.prevent="approve(req)">
              <label class="form-control">
                <span class="label-text text-xs">Code shown in the requesting browser</span>
                <input v-model="codes[req.request_id]" type="password" autocomplete="off" autocapitalize="characters" spellcheck="false" maxlength="32" :disabled="busyId === req.request_id" class="input input-bordered input-sm w-44 font-mono" placeholder="K7QM-4XTP" :data-test="`remote-code-${req.request_id}`" />
              </label>
              <button type="submit" class="btn btn-primary btn-sm" :disabled="!req.eligible || !(codes[req.request_id] ?? '').trim() || busyId === req.request_id" :data-test="`remote-approve-${req.request_id}`">Approve</button>
              <button type="button" class="btn btn-ghost btn-sm" :disabled="busyId === req.request_id" :data-test="`remote-deny-${req.request_id}`" @click="deny(req)">Deny</button>
            </form>
            <p v-if="rowErrors[req.request_id]" role="alert" class="text-sm text-error" :data-test="`remote-request-error-${req.request_id}`">{{ rowErrors[req.request_id] }}</p>
          </article>
        </div>
      </div>

      <!-- Remote clients -->
      <div class="card bg-base-100 border border-base-300" data-test="remote-clients">
        <div class="card-body gap-3">
          <div class="flex items-center justify-between gap-2">
            <h3 class="card-title text-base">Remote clients</h3>
            <button type="button" class="btn btn-outline btn-sm" data-test="remote-add-client" @click="openAdd">Add remote client&hellip;</button>
          </div>
          <div v-if="added" role="status" class="alert alert-success text-sm flex flex-col items-start gap-1" data-test="remote-added">
            <div class="flex w-full items-center justify-between gap-2">
              <span>Added <strong>{{ added.display_name || added.client_id }}</strong>. {{ added.mcp_url ? 'Paste this URL into the client:' : '' }}</span>
              <button type="button" class="btn btn-ghost btn-xs" aria-label="Dismiss" data-test="remote-added-dismiss" @click="addedId = ''">&times;</button>
            </div>
            <RemoteClientAddress class="w-full" :client-id="added.client_id" test-key="added" :url="added.mcp_url" :path="added.resource_path" />
          </div>
          <p v-if="!clients.length" class="text-sm opacity-70" data-test="remote-clients-empty">No remote client yet.</p>
          <div v-else class="overflow-x-auto">
            <table class="table table-sm" data-test="remote-clients-table">
              <thead><tr><th>Client</th><th>MCP URL</th><th>Kind</th><th>Profile</th><th>State</th><th>Logins</th><th>Last used</th><th /></tr></thead>
              <tbody>
                <tr v-for="c in clients" :key="c.client_id" :data-test="`remote-client-${c.client_id}`">
                  <td>
                    <div class="font-medium">{{ c.display_name || c.client_id }} <span class="badge badge-outline badge-xs" data-test="remote-marker-badge">remote</span></div>
                    <code class="text-xs opacity-70">{{ c.client_id }}</code>
                  </td>
                  <td class="max-w-[26rem]"><RemoteClientAddress :client-id="c.client_id" :url="c.mcp_url" :path="c.resource_path" /></td>
                  <td>
                    <label class="label cursor-pointer justify-start gap-2 p-0">
                      <input type="checkbox" class="checkbox checkbox-xs" :checked="c.native" :disabled="!!nativeBusy" :aria-label="`${c.client_id} is a desktop app`" :data-test="`remote-native-${c.client_id}`" @change="setNative(c, $event.target as HTMLInputElement)" />
                      <span class="text-xs" :data-test="`remote-kind-${c.client_id}`">{{ c.native ? 'desktop app' : 'web connector' }}</span>
                    </label>
                  </td>
                  <td>
                    <select class="select select-bordered select-xs min-w-[7rem]" :value="c.profile" :aria-label="`Profile of ${c.client_id}`" :data-test="`remote-bind-${c.client_id}`" @change="rebind(c, ($event.target as HTMLSelectElement).value)">
                      <option v-if="!allowProfiles.includes(c.profile)" :value="c.profile">{{ c.profile || 'none' }} (not remote)</option>
                      <option v-for="p in allowProfiles" :key="p" :value="p">{{ p }}</option>
                    </select>
                  </td>
                  <td>
                    <span v-if="c.usable" class="badge badge-success badge-sm whitespace-nowrap" data-test="remote-state">can sign in</span>
                    <span v-else class="badge badge-warning badge-sm whitespace-nowrap" data-test="remote-state">blocked</span>
                    <div v-if="!c.usable" class="text-xs mt-1" :data-test="`remote-blocked-${c.client_id}`">{{ blockedReasonLabel(c.blocked_by) }}</div>
                  </td>
                  <td>{{ c.logins }}</td>
                  <td class="text-xs" data-test="remote-last-used">{{ formatTime(c.last_used_at) || 'never' }}</td>
                  <td class="whitespace-nowrap text-right">
                    <button type="button" class="btn btn-ghost btn-xs" :data-test="`remote-revoke-${c.client_id}`" @click="confirm = { kind: 'revoke', client: c }">Revoke</button>
                    <button type="button" class="btn btn-ghost btn-xs text-error" :data-test="`remote-forget-${c.client_id}`" @click="confirm = { kind: 'forget', client: c }">Forget</button>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
          <p v-if="clientError" role="alert" class="text-sm text-error" data-test="remote-client-error">{{ clientError }}</p>
        </div>
      </div>
    </template>

    <BaseDialog :open="addOpen" title="Add remote client" test-id="remote-add-dialog" @close="addOpen = false">
      <p class="text-sm opacity-70">A remote client has no API key and signs in through your tunnel at its own address. It is bound to a profile that allows remote connections.</p>
      <form class="space-y-3" @submit.prevent="submitAdd">
        <label class="form-control"><span class="label-text font-medium">Client id</span>
          <input v-model.trim="form.client_id" class="input input-bordered input-sm w-full" maxlength="56" autocomplete="off" placeholder="chatgpt" data-test="remote-add-id" /></label>
        <label class="form-control"><span class="label-text font-medium">Display name (optional)</span>
          <input v-model="form.display_name" class="input input-bordered input-sm w-full" data-test="remote-add-name" /></label>
        <label class="form-control"><span class="label-text font-medium">Profile</span>
          <select v-model="form.profile" class="select select-bordered select-sm w-full" data-test="remote-add-profile">
            <option value="" disabled>Choose a profile</option>
            <option v-for="p in allowProfiles" :key="p" :value="p">{{ p }}</option>
          </select></label>
        <label class="label cursor-pointer justify-start gap-2">
          <input v-model="form.native" type="checkbox" class="checkbox checkbox-sm" data-test="remote-add-native" />
          <span class="label-text">Desktop app (Codex, Claude Code, Cursor)</span>
        </label>
        <p class="text-xs opacity-70" data-test="remote-add-native-help">A desktop app's sign-in returns to a loopback address (127.0.0.1, [::1] or localhost, any port) on the computer it runs on. Leave this off for web connectors such as ChatGPT or claude.ai.</p>
        <p v-if="!allowProfiles.length" class="text-sm text-warning" data-test="remote-add-noprofile">No profile allows remote connections yet. Open a profile and switch on "Allow remote connection through the tunnel".</p>
        <div v-if="addError" role="alert" class="alert alert-error text-sm" data-test="remote-add-error">{{ addError }}</div>
        <div class="modal-action">
          <button type="button" class="btn btn-ghost btn-sm" @click="addOpen = false">Cancel</button>
          <button type="submit" class="btn btn-primary btn-sm" :disabled="addBusy || !form.client_id || !form.profile" data-test="remote-add-submit">Add client</button>
        </div>
      </form>
    </BaseDialog>

    <BaseDialog :open="!!confirm" :title="confirm?.kind === 'forget' ? 'Forget remote client' : 'Revoke remote logins'" test-id="remote-confirm-dialog" @close="confirm = null">
      <p class="text-sm" data-test="remote-confirm-text">
        <template v-if="confirm?.kind === 'forget'">Forget <strong>{{ confirm?.client.display_name || confirm?.client.client_id }}</strong>? Every login it holds stops working and the client is removed.</template>
        <template v-else>Revoke every login of <strong>{{ confirm?.client.display_name || confirm?.client.client_id }}</strong>? It stays listed and can sign in again.</template>
      </p>
      <div class="modal-action">
        <button type="button" class="btn btn-ghost btn-sm" @click="confirm = null">Cancel</button>
        <button type="button" class="btn btn-error btn-sm" data-test="remote-confirm-yes" @click="runConfirm">{{ confirm?.kind === 'forget' ? 'Forget' : 'Revoke' }}</button>
      </div>
    </BaseDialog>
  </section>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref } from 'vue'
import BaseDialog from '@/components/BaseDialog.vue'
import RemoteClientAddress from '@/components/clients/RemoteClientAddress.vue'
import api from '@/services/api'
import { describeError } from '@/utils/profiles'
import { useProfilesStore } from '@/stores/profiles'
import { blockedReasonLabel, realTimestamp } from '@/utils/remoteOAuth'
import type { RemoteClient, RemoteClientCreate, RemoteOAuthStatus, RemoteSignInRequest } from '@/types/api'

// Spec 145 FR-016..FR-020a. Every client-supplied string (names, labels,
// redirect hosts, addresses) is rendered by text interpolation only. The
// approval code lives in a local input model, is sent once to the approve
// call, and is cleared at once; it is never stored, logged or read back.
const status = ref<RemoteOAuthStatus | null>(null)
const requests = ref<RemoteSignInRequest[]>([])
const clients = ref<RemoteClient[]>([])
const loading = ref(true)
const loadError = ref('')
const codes = reactive<Record<string, string>>({})
const rowErrors = reactive<Record<string, string>>({})
const busyId = ref('')
const clientError = ref('')
const cancelNote = ref('')
// Profiles that allow remote connections come from the profiles API, not from the
// status report (which lists none while remote mode was never used), so a client
// can be added before remote mode is turned on.
const profilesStore = useProfilesStore()
const allowProfiles = computed(() => profilesStore.profiles
  .filter(p => (p as { allow_remote?: boolean }).allow_remote === true).map(p => p.name))

const addOpen = ref(false)
const addBusy = ref(false)
const addError = ref('')
// The client just added, shown with its URL until dismissed. Read from the
// loaded list, so a forgotten client or a changed remote mode updates it.
const addedId = ref('')
const added = computed(() => (addedId.value ? clients.value.find(c => c.client_id === addedId.value) ?? null : null))
const form = reactive({ client_id: '', display_name: '', profile: '', native: false })
const confirm = ref<{ kind: 'revoke' | 'forget'; client: RemoteClient } | null>(null)

function formatTime(iso: string | undefined): string {
  const d = realTimestamp(iso)
  return d ? d.toLocaleString() : ''
}

// Responses that arrive out of order are dropped.
let loadSeq = 0
let expiryTimer: ReturnType<typeof setTimeout> | undefined
let pollTimer: ReturnType<typeof setInterval> | undefined
// After unmount nothing may arm a timer or start a request.
let unmounted = false

// A row disappears when it expires: refresh when the earliest expiry passes.
function armExpiry() {
  if (expiryTimer) clearTimeout(expiryTimer)
  expiryTimer = undefined
  const times = requests.value.map(r => realTimestamp(r.expires_at)?.getTime() ?? 0).filter(t => t > 0)
  if (!times.length) return
  const wait = Math.min(Math.max(Math.min(...times) - Date.now() + 500, 500), 2_147_000_000)
  expiryTimer = setTimeout(() => { void load() }, wait)
}

async function load() {
  if (unmounted) return
  const seq = ++loadSeq
  try {
    const [s, r, c] = await Promise.all([api.getRemoteOAuthStatus(), api.listRemoteSignInRequests(), api.listRemoteClients()])
    if (unmounted || seq !== loadSeq) return
    status.value = s
    requests.value = r
    clients.value = c
    armExpiry()
    loadError.value = ''
    // Forget codes typed for requests that ended.
    for (const id of Object.keys(codes)) if (!r.some(x => x.request_id === id)) { delete codes[id]; delete rowErrors[id] }
  } catch (err) {
    if (loading.value && seq === loadSeq) loadError.value = describeError(err, 'Could not load remote sign-in')
  } finally {
    // Whichever load finishes last clears the first-load spinner, so a refresh
    // started by an SSE frame during the first load cannot leave it stuck.
    if (seq === loadSeq) loading.value = false
  }
}

async function approve(req: RemoteSignInRequest) {
  const code = (codes[req.request_id] ?? '').trim()
  if (!code) return
  busyId.value = req.request_id
  delete rowErrors[req.request_id]
  try {
    cancelNote.value = ''
    await api.approveRemoteSignIn(req.request_id, code)
  } catch (err) {
    if ((err as { code?: string }).code === 'too_many_wrong_codes') cancelNote.value = 'Too many wrong codes: every pending remote sign-in was cancelled. Ask the client to start again.'
    // Wrong code, expired, already decided, too many wrong codes, client not allowed: the server's words.
    rowErrors[req.request_id] = describeError(err, 'The sign-in could not be approved')
  } finally {
    // The code is never kept: cleared after the call settles, whatever the answer.
    codes[req.request_id] = ''
    delete codes[req.request_id]
    busyId.value = ''
    void load()
  }
}

async function deny(req: RemoteSignInRequest) {
  busyId.value = req.request_id
  delete rowErrors[req.request_id]
  try {
    await api.denyRemoteSignIn(req.request_id)
  } catch (err) {
    rowErrors[req.request_id] = describeError(err, 'The sign-in could not be denied')
  } finally {
    busyId.value = ''
    void load()
  }
}

async function rebind(c: RemoteClient, profile: string) {
  clientError.value = ''
  if (profile === c.profile) return
  try {
    await api.rebindRemoteClient(c.client_id, profile)
  } catch (err) {
    clientError.value = describeError(err, 'Could not change the profile')
  } finally {
    void load()
  }
}

// One change at a time: every box is disabled while a PUT runs,
// and on failure it is put back to the server's value (Vue would not repaint
// a box whose bound value did not change).
const nativeBusy = ref('')
async function setNative(c: RemoteClient, box: HTMLInputElement) {
  clientError.value = ''
  const native = box.checked
  if (native === c.native || nativeBusy.value) { box.checked = c.native; return }
  nativeBusy.value = c.client_id
  try {
    const v = await api.setRemoteClientNative(c.client_id, native)
    c.native = v.native
  } catch (err) {
    box.checked = c.native
    clientError.value = describeError(err, 'Could not change the client kind')
  } finally {
    box.checked = c.native
    nativeBusy.value = ''
    void load()
  }
}

async function runConfirm() {
  const c = confirm.value
  if (!c) return
  confirm.value = null
  clientError.value = ''
  try {
    if (c.kind === 'forget') await api.forgetRemoteClient(c.client.client_id)
    else await api.revokeRemoteClient(c.client.client_id)
  } catch (err) {
    clientError.value = describeError(err, c.kind === 'forget' ? 'Could not forget the client' : 'Could not revoke the logins')
  } finally {
    void load()
  }
}

function openAdd() {
  Object.assign(form, { client_id: '', display_name: '', profile: allowProfiles.value[0] ?? '', native: false })
  addError.value = ''
  addOpen.value = true
}

async function submitAdd() {
  addBusy.value = true
  addError.value = ''
  try {
    const body: RemoteClientCreate = { client_id: form.client_id, profile: form.profile }
    if (form.display_name.trim()) body.display_name = form.display_name.trim()
    if (form.native) body.native = true
    addedId.value = (await api.createRemoteClient(body)).client_id
    addOpen.value = false
    await load()
  } catch (err) {
    addError.value = describeError(err, 'Could not add the client')
  } finally {
    addBusy.value = false
  }
}

// SSE: system.ts re-dispatches remote oauth.authorization_* frames.
const refresh = () => { void load() }
// A config reload or save can change the public origin or switch remote mode
// off, which changes every client's MCP URL: reload so Copy never hands out a
// stale address.
const EVENTS = ['mcpproxy:remote-oauth-changed', 'mcpproxy:profiles.changed', 'mcpproxy:credentials.changed', 'mcpproxy:config-reloaded', 'mcpproxy:config-saved']
onMounted(() => {
  void load()
  void profilesStore.fetchProfiles()
  pollTimer = setInterval(() => { if (!document.hidden) void load() }, 30_000)
  for (const name of EVENTS) window.addEventListener(name, refresh)
})
onBeforeUnmount(() => {
  unmounted = true
  if (expiryTimer) clearTimeout(expiryTimer)
  if (pollTimer) clearInterval(pollTimer)
  for (const name of EVENTS) window.removeEventListener(name, refresh)
})
</script>
