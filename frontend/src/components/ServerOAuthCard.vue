<template>
  <!-- Per-server upstream OAuth settings: shows the configured block (the
       client secret arrives masked) and edits it through PATCH, which
       replaces the stored block. Mount with :key="server.name" so a draft
       never carries over to another server. -->
  <div class="card bg-base-100 shadow-sm" data-test="server-oauth-card">
    <div class="card-body py-4">
      <div class="flex items-center justify-between gap-2">
        <h3 class="card-title text-base">OAuth</h3>
        <button
          v-if="!editing"
          type="button"
          class="btn btn-ghost btn-xs"
          data-test="server-oauth-edit"
          @click="startEdit"
        >{{ configured ? 'Edit' : 'Configure' }}</button>
      </div>

      <form v-if="editing" class="mt-2 space-y-3 text-sm" data-test="server-oauth-form" @submit.prevent="save" @keyup.escape="cancel">
        <label v-for="f in mainFields" :key="f.key" class="form-control w-full max-w-xl">
          <span class="label-text text-base-content/60 mb-1">{{ f.label }}</span>
          <div class="flex items-center gap-1">
            <input
              v-model="draft[f.key]"
              :type="f.key === 'client_secret' && !secretShown ? 'password' : 'text'"
              class="input input-bordered input-sm font-mono w-full"
              :placeholder="f.placeholder"
              :disabled="saving"
              autocomplete="off"
              autocapitalize="off"
              spellcheck="false"
              :data-1p-ignore="f.key === 'client_secret' || undefined"
              :data-lpignore="f.key === 'client_secret' ? 'true' : undefined"
              :data-test="`server-oauth-${f.key}`"
            />
            <button
              v-if="f.key === 'client_secret'"
              type="button"
              class="btn btn-ghost btn-xs shrink-0"
              :aria-pressed="secretShown"
              :aria-label="`${secretShown ? 'Hide' : 'Show'} client secret`"
              data-test="server-oauth-client_secret-reveal"
              @click="secretShown = !secretShown"
            >{{ secretShown ? 'Hide' : 'Show' }}</button>
          </div>
          <span v-if="f.hint" class="text-base-content/50 text-xs mt-1">{{ f.hint }}</span>
        </label>
        <label class="form-control w-full max-w-xl">
          <span class="label-text text-base-content/60 mb-1">Extra parameters, one name=value per line</span>
          <span class="text-base-content/50 text-xs mb-1">Write a value with line breaks or edge spaces, or a name with <code>=</code> or edge spaces, as a JSON string: <code>claims="{\n  ...}"</code></span>
          <textarea
            v-model="draft.extra_params"
            class="textarea textarea-bordered textarea-sm font-mono w-full leading-snug"
            rows="2"
            placeholder="resource=https://mcp.example.com"
            :disabled="saving"
            spellcheck="false"
            data-test="server-oauth-extra_params"
          ></textarea>
        </label>
        <details class="max-w-xl" :open="advancedSet">
          <summary class="cursor-pointer text-base-content/70">Advanced</summary>
          <div class="mt-2 space-y-3">
            <label v-for="f in advancedFields" :key="f.key" class="form-control w-full">
              <span class="label-text text-base-content/60 mb-1">{{ f.label }}</span>
              <input
                v-model="draft[f.key]"
                type="text"
                class="input input-bordered input-sm font-mono w-full"
                :placeholder="f.placeholder"
                :disabled="saving"
                autocomplete="off"
                spellcheck="false"
                :data-test="`server-oauth-${f.key}`"
              />
            </label>
            <label v-for="f in switches" :key="f.key" class="flex items-start gap-2 cursor-pointer">
              <input v-model="draft[f.key]" type="checkbox" class="checkbox checkbox-sm mt-0.5" :disabled="saving" :data-test="`server-oauth-${f.key}`" />
              <span>{{ f.label }}<span class="block text-base-content/50 text-xs">{{ f.hint }}</span></span>
            </label>
          </div>
        </details>
        <p v-if="error" class="text-error text-xs" role="alert" data-test="server-oauth-error">{{ error }}</p>
        <p v-else class="text-base-content/60 text-xs" data-test="server-oauth-hint">
          Leave a field empty for discovery and dynamic client registration to fill it in. Changing anything
          but the two switches signs this server out: its stored tokens and registered client are cleared, and
          you sign in again. Replacing the secret with a reference that resolves to the same value keeps the
          sign-in.
        </p>
        <div class="flex gap-2">
          <button type="submit" class="btn btn-primary btn-sm" :disabled="saving" data-test="server-oauth-save">Save</button>
          <button type="button" class="btn btn-ghost btn-sm" :disabled="saving" data-test="server-oauth-cancel" @click="cancel">Cancel</button>
          <button
            v-if="configured"
            type="button"
            class="btn btn-ghost btn-sm text-error ml-auto"
            :disabled="saving"
            data-test="server-oauth-remove"
            @click="removeOpen = true"
          >Remove settings&hellip;</button>
        </div>
      </form>

      <template v-else>
        <p v-if="!configured" class="text-sm text-base-content/60 mt-1" data-test="server-oauth-empty">
          No OAuth settings. If the server asks for sign-in, mcpproxy discovers its authorization server and
          registers a client by itself.
        </p>
        <p v-else-if="!rows.length" class="text-sm text-base-content/60 mt-1" data-test="server-oauth-empty-block">
          OAuth is required, with no settings: mcpproxy discovers the authorization server and registers a
          client when you sign in.
        </p>
        <dl v-else class="grid grid-cols-[max-content_1fr] gap-x-6 gap-y-2 mt-2 text-sm" data-test="server-oauth-view">
          <template v-for="row in rows" :key="row.label">
            <dt class="text-base-content/60">{{ row.label }}</dt>
            <dd class="flex flex-wrap items-center gap-2">
              <code class="bg-base-200 px-1.5 py-0.5 rounded text-xs break-all">{{ row.value }}</code>
              <button
                v-if="row.label === 'Client secret' && secretIsLiteral"
                type="button"
                class="btn btn-ghost btn-xs"
                title="Move the secret into the OS keyring and reference it as ${keyring:name}. The server stays signed in."
                data-test="server-oauth-convert-secret"
                @click="emit('convertSecret')"
              >
                <UiIcon name="lock" class="w-4 h-4" />
                <span class="hidden md:inline ml-1">Convert to secret</span>
              </button>
            </dd>
          </template>
        </dl>

        <!-- What the runtime knows: discovery and the stored sign-in. Read only;
             never a token or a secret. -->
        <div v-if="oauth" class="mt-4 pt-3 border-t border-base-200" data-test="server-oauth-state">
          <h4 class="text-sm font-semibold">Sign-in</h4>
          <dl class="grid grid-cols-[max-content_1fr] gap-x-6 gap-y-2 mt-2 text-sm">
            <template v-for="row in stateRows" :key="row.label">
              <dt class="text-base-content/60">{{ row.label }}</dt>
              <dd><code class="bg-base-200 px-1.5 py-0.5 rounded text-xs break-all">{{ row.value }}</code></dd>
            </template>
          </dl>
          <p v-if="!oauth.discovery" class="text-xs text-base-content/60 mt-2" data-test="server-oauth-not-discovered">
            No authorization server was discovered in this session yet, or the last attempt failed (the
            server's log says why). mcpproxy discovers it when the server connects or you sign in.
          </p>
          <template v-if="oauth.registered_client_id">
            <div v-if="!confirmingForget" class="mt-3">
              <button
                type="button"
                class="btn btn-ghost btn-xs text-error"
                :disabled="forgetting"
                data-test="server-oauth-forget"
                @click="confirmingForget = true"
              >Forget registration</button>
            </div>
            <div v-else class="mt-3 flex flex-wrap items-center gap-2 text-sm" role="alert" data-test="server-oauth-forget-confirm">
              <span>Forget the registered client and sign out? The next sign-in registers a new client.</span>
              <button type="button" class="btn btn-error btn-xs" :disabled="forgetting" data-test="server-oauth-forget-yes" @click="forget">Forget</button>
              <button type="button" class="btn btn-ghost btn-xs" :disabled="forgetting" @click="confirmingForget = false">Cancel</button>
            </div>
          </template>
        </div>
      </template>
      <BaseDialog :open="removeOpen" :title="`Remove OAuth settings of ${server.name}?`" test-id="server-oauth-remove-dialog" @close="removeOpen = false">
        <p class="text-sm">
          The client ID, client secret and every other OAuth setting of this server are deleted, and the server is
          signed out. If it still asks for sign-in, mcpproxy discovers its authorization server and registers a
          client by itself.
        </p>
        <template #actions>
          <button type="button" class="btn btn-sm" data-test="server-oauth-remove-cancel" @click="removeOpen = false">Cancel</button>
          <button type="button" class="btn btn-sm btn-error" :disabled="saving" data-test="server-oauth-remove-confirm" @click="confirmRemove">Remove settings</button>
        </template>
      </BaseDialog>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import type { Server } from '@/types'
import api from '@/services/api'
import UiIcon from '@/components/UiIcon.vue'
import BaseDialog from '@/components/BaseDialog.vue'
import { formatDateTime } from '@/utils/datetime'
import { useSystemStore } from '@/stores/system'
import { draftFromOAuth, oauthSaveValue, type OAuthDraft } from '@/utils/oauthConfigDraft'

const props = defineProps<{ server: Server }>()
const emit = defineEmits<{ saved: []; convertSecret: [] }>()
const systemStore = useSystemStore()

type TextKey = Exclude<keyof OAuthDraft, 'pkce_enabled' | 'refresh_replay_enabled' | 'skip_issuer_validation' | 'extra_params'>
type SwitchKey = 'pkce_enabled' | 'refresh_replay_enabled' | 'skip_issuer_validation'

const mainFields: { key: TextKey; label: string; placeholder?: string; hint?: string }[] = [
  { key: 'client_id', label: 'Client ID', placeholder: 'registered automatically when empty' },
  {
    key: 'client_secret',
    label: 'Client secret',
    hint: 'Shown masked: leave it as it is to keep the stored secret, or type a new one. Moving an endpoint to another host needs the secret typed again. ${keyring:name} references work.',
  },
  { key: 'scopes', label: 'Scopes, space separated', placeholder: 'from the server metadata when empty' },
  { key: 'redirect_uri', label: 'Redirect URI', placeholder: 'http://127.0.0.1:<port>/oauth/callback' },
]
const advancedFields: { key: TextKey; label: string; placeholder?: string }[] = [
  { key: 'callback_base_url', label: 'Callback base URL' },
  { key: 'authorization_endpoint', label: 'Authorization endpoint', placeholder: 'discovered when empty' },
  { key: 'token_endpoint', label: 'Token endpoint', placeholder: 'discovered when empty' },
  { key: 'registration_endpoint', label: 'Registration endpoint', placeholder: 'discovered when empty' },
  { key: 'auth_server_metadata_url', label: 'Authorization server metadata URL', placeholder: 'discovered when empty' },
]
const switches: { key: SwitchKey; label: string; hint: string }[] = [
  { key: 'pkce_enabled', label: 'PKCE', hint: 'Signs the server out when changed.' },
  { key: 'refresh_replay_enabled', label: 'Refresh replay', hint: 'Only for a token endpoint that replays a refresh idempotently; needs an explicit token endpoint.' },
  { key: 'skip_issuer_validation', label: 'Skip issuer validation', hint: 'For a provider that misreports its issuer; such a sign-in is not mix-up protected.' },
]

const oauth = computed(() => props.server.oauth)
// A configured block, even an empty one, forces OAuth on the server; an object
// marked autodiscovery only reports OAuth found at runtime.
const configured = computed(() => !!oauth.value && !oauth.value.autodiscovery)

// The read path shows a whole ${keyring:…} or ${env:…} reference as itself and
// masks everything else, so anything else is offered for conversion. A masked
// ${file:…} reference is offered too, and the server refuses it with a clear
// error.
const secretIsLiteral = computed(() => {
  const v = oauth.value?.client_secret
  return !!v && !/\$\{[^:}]+:[^}]+\}/.test(v)
})

const rows = computed(() => {
  const o = oauth.value
  if (!o) return []
  const out: { label: string; value: string }[] = []
  const add = (label: string, value?: string | boolean) => {
    if (value !== undefined && value !== '' && value !== false) out.push({ label, value: value === true ? 'on' : String(value) })
  }
  add('Client ID', o.client_id)
  add('Client secret', o.client_secret)
  add('Scopes', o.scopes?.join(' '))
  add('Redirect URI', o.redirect_uri)
  for (const [k, v] of Object.entries(o.extra_params ?? {})) add(`Parameter ${k}`, v)
  add('Callback base URL', o.callback_base_url)
  add('Authorization endpoint', o.authorization_endpoint)
  add('Token endpoint', o.token_endpoint)
  add('Registration endpoint', o.registration_endpoint)
  add('Metadata URL', o.auth_server_metadata_url)
  add('PKCE', o.pkce_enabled)
  add('Refresh replay', o.refresh_replay_enabled)
  add('Skip issuer validation', o.skip_issuer_validation)
  return out
})

const stateRows = computed(() => {
  const o = oauth.value
  if (!o) return []
  const out: { label: string; value: string }[] = []
  const add = (label: string, value?: string) => {
    if (value) out.push({ label, value })
  }
  if (!props.server.authenticated) add('Status', 'Not signed in')
  else if (o.token_valid === false) add('Status', 'Expired')
  // A stored, unexpired token the server refuses (revoked or rotated).
  else if (props.server.oauth_status === 'error') add('Status', 'Refused by the server: sign in again')
  else add('Status', 'Signed in')
  if (props.server.authenticated) {
    add('Expires', o.token_expires_at ? formatDateTime(o.token_expires_at) : 'never')
    add('Refresh token', o.has_refresh_token ? 'yes' : 'no')
  }
  add('Registered client ID', o.registered_client_id)
  add('Registered redirect URI', o.registered_redirect_uri)
  // As discovered; an endpoint override in the settings above wins at sign-in.
  const d = o.discovery
  add('Issuer', d?.issuer)
  add('Discovered authorization endpoint', d?.authorization_endpoint)
  add('Discovered token endpoint', d?.token_endpoint)
  add('Discovered registration endpoint', d?.registration_endpoint)
  add('Metadata URL', d?.metadata_url) // the configured one when auth_server_metadata_url is set
  return out
})

const confirmingForget = ref(false)
const forgetting = ref(false)

// Forget registration signs the server out through the logout door, which
// deletes the stored record: tokens and the registered client alike.
async function forget() {
  forgetting.value = true
  try {
    const resp = await api.triggerOAuthLogout(props.server.name)
    if (!resp.success) {
      systemStore.addToast({ type: 'error', title: 'Could not forget the registration', message: resp.error || '' })
      return
    }
    systemStore.addToast({ type: 'success', title: 'Forgot the registration', message: 'The next sign-in registers a new client.' })
    confirmingForget.value = false
    emit('saved')
  } catch (e: any) {
    systemStore.addToast({ type: 'error', title: 'Could not forget the registration', message: e?.message || String(e) })
  } finally {
    forgetting.value = false
  }
}

const editing = ref(false)
const saving = ref(false)
const error = ref('')
const draft = ref<OAuthDraft>(draftFromOAuth())
const secretShown = ref(false)
const removeOpen = ref(false)
let snapshot: { oauth: Server['oauth']; generation?: number; incarnation?: number } | null = null

const advancedSet = computed(() =>
  advancedFields.some((f) => draft.value[f.key]) || switches.some((f) => draft.value[f.key]),
)

function startEdit() {
  snapshot = { oauth: oauth.value, generation: props.server.generation, incarnation: props.server.incarnation }
  draft.value = draftFromOAuth(oauth.value)
  secretShown.value = false
  error.value = ''
  editing.value = true
}

function cancel() {
  if (saving.value) return
  editing.value = false
  snapshot = null
}

function describeError(message?: string): string {
  if (!message) return 'The OAuth settings could not be saved'
  if (message.includes('redaction placeholder')) {
    return 'A masked value cannot be saved in place of a different one. Type the real value, or restore the field as it was shown.'
  }
  return message
}

async function save() {
  const snap = snapshot
  if (!snap || saving.value) return
  const result = oauthSaveValue(snap.oauth, draft.value)
  if (result.error) {
    error.value = result.error
    return
  }
  if (result.value === undefined) {
    cancel()
    return
  }
  await send(result.value)
}

async function confirmRemove() {
  removeOpen.value = false
  await send(null)
}

// send writes the block, or null to remove it.
async function send(value: Server['oauth'] | null) {
  const snap = snapshot
  if (!snap || saving.value) return
  // Two different secrets render as the same mask, so the committed
  // generation decides whether the server changed while the editor was open.
  if (props.server.generation !== snap.generation || props.server.incarnation !== snap.incarnation) {
    error.value = 'The configuration of this server was changed somewhere else while you were editing. Cancel and open the editor again.'
    return
  }
  error.value = ''
  saving.value = true
  try {
    const resp = await api.patchServer(props.server.name, { oauth: value })
    if (!resp.success) {
      error.value = describeError(resp.error)
      return
    }
    systemStore.addToast({ type: 'success', title: value === null ? 'Removed OAuth settings' : 'Updated OAuth settings', message: '' })
    editing.value = false
    snapshot = null
    emit('saved')
  } catch (e: any) {
    error.value = describeError(e?.message || String(e))
  } finally {
    saving.value = false
  }
}
</script>
