<template>
  <!-- Per-server upstream OAuth settings: shows the configured block (the
       client secret arrives masked) and edits it through PATCH, which
       replaces the stored block. Mount with :key="server.name" so a draft
       never carries over to another server. -->
  <div class="card bg-base-100 shadow-sm" data-test="server-oauth-card">
    <div class="card-body py-4">
      <div class="flex items-center justify-between gap-2">
        <h3 class="card-title text-base" data-i18n-ignore>OAuth</h3>
        <button
          v-if="!editing"
          type="button"
          class="btn btn-ghost btn-xs"
          data-test="server-oauth-edit"
          @click="startEdit"
        >{{ configured ? t('misc.serverOAuthCard.edit') : t('misc.serverOAuthCard.configure') }}</button>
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
              :aria-label="secretShown ? t('misc.serverOAuthCard.hideClientSecret') : t('misc.serverOAuthCard.showClientSecret')"
              data-test="server-oauth-client_secret-reveal"
              @click="secretShown = !secretShown"
            >{{ secretShown ? t('misc.secretToggle.hide') : t('misc.secretToggle.show') }}</button>
          </div>
          <span v-if="f.hint" class="text-base-content/50 text-xs mt-1">{{ f.hint }}</span>
        </label>
        <label class="form-control w-full max-w-xl">
          <span class="label-text text-base-content/60 mb-1">{{ t('misc.serverOAuthCard.extraParams') }}</span>
          <span class="text-base-content/50 text-xs mb-1">
            <i18n-t keypath="misc.serverOAuthCard.extraParamsHelp" tag="span">
              <template #equals><code>=</code></template>
              <template #example><code>claims="{
  ...}"</code></template>
            </i18n-t>
          </span>
          <textarea
            v-model="draft.extra_params"
            class="textarea textarea-bordered textarea-sm font-mono w-full leading-snug"
            rows="2"
            placeholder="resource=https://mcp.example.com"
            data-i18n-ignore
            :disabled="saving"
            spellcheck="false"
            data-test="server-oauth-extra_params"
          ></textarea>
        </label>
        <details class="max-w-xl" :open="advancedSet">
          <summary class="cursor-pointer text-base-content/70">{{ t('misc.serverOAuthCard.advanced') }}</summary>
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
          {{ t('misc.serverOAuthCard.saveHint') }}
        </p>
        <div class="flex gap-2">
          <button type="submit" class="btn btn-primary btn-sm" :disabled="saving" data-test="server-oauth-save">{{ t('common.actions.save') }}</button>
          <button type="button" class="btn btn-ghost btn-sm" :disabled="saving" data-test="server-oauth-cancel" @click="cancel">{{ t('common.actions.cancel') }}</button>
          <button
            v-if="configured"
            type="button"
            class="btn btn-ghost btn-sm text-error ml-auto"
            :disabled="saving"
            data-test="server-oauth-remove"
            @click="removeOpen = true"
          >{{ t('misc.serverOAuthCard.removeSettings') }}</button>
        </div>
      </form>

      <template v-else>
        <p v-if="!configured" class="text-sm text-base-content/60 mt-1" data-test="server-oauth-empty">
          {{ t('misc.serverOAuthCard.empty') }}
        </p>
        <p v-else-if="!rows.length" class="text-sm text-base-content/60 mt-1" data-test="server-oauth-empty-block">
          {{ t('misc.serverOAuthCard.emptyBlock') }}
        </p>
        <dl v-else class="grid grid-cols-[max-content_1fr] gap-x-6 gap-y-2 mt-2 text-sm" data-test="server-oauth-view">
          <template v-for="row in rows" :key="row.label">
            <dt class="text-base-content/60">{{ row.label }}</dt>
            <dd class="flex flex-wrap items-center gap-2">
              <code class="bg-base-200 px-1.5 py-0.5 rounded text-xs break-all">{{ row.value }}</code>
              <button
                v-if="row.label === t('misc.serverOAuthCard.clientSecret') && secretIsLiteral"
                type="button"
                class="btn btn-ghost btn-xs"
                :title="t('misc.serverOAuthCard.convertSecretTitle', { ref: '${keyring:name}' })"
                data-test="server-oauth-convert-secret"
                @click="emit('convertSecret')"
              >
                <UiIcon name="lock" class="w-4 h-4" />
                <span class="hidden md:inline ml-1">{{ t('misc.serverOAuthCard.convertToSecret') }}</span>
              </button>
            </dd>
          </template>
        </dl>

        <!-- What the runtime knows: discovery and the stored sign-in. Read only;
             never a token or a secret. -->
        <div v-if="oauth" class="mt-4 pt-3 border-t border-base-200" data-test="server-oauth-state">
          <h4 class="text-sm font-semibold">{{ t('misc.serverOAuthCard.signIn') }}</h4>
          <dl class="grid grid-cols-[max-content_1fr] gap-x-6 gap-y-2 mt-2 text-sm">
            <template v-for="row in stateRows" :key="row.label">
              <dt class="text-base-content/60">{{ row.label }}</dt>
              <dd><code class="bg-base-200 px-1.5 py-0.5 rounded text-xs break-all">{{ row.value }}</code></dd>
            </template>
          </dl>
          <p v-if="!oauth.discovery" class="text-xs text-base-content/60 mt-2" data-test="server-oauth-not-discovered">
            {{ t('misc.serverOAuthCard.notDiscovered') }}
          </p>
          <template v-if="oauth.registered_client_id">
            <div v-if="!confirmingForget" class="mt-3">
              <button
                type="button"
                class="btn btn-ghost btn-xs text-error"
                :disabled="forgetting"
                data-test="server-oauth-forget"
                @click="confirmingForget = true"
              >{{ t('misc.serverOAuthCard.forgetRegistration') }}</button>
            </div>
            <div v-else class="mt-3 flex flex-wrap items-center gap-2 text-sm" role="alert" data-test="server-oauth-forget-confirm">
              <span>{{ t('misc.serverOAuthCard.forgetConfirm') }}</span>
              <button type="button" class="btn btn-error btn-xs" :disabled="forgetting" data-test="server-oauth-forget-yes" @click="forget">{{ t('misc.serverOAuthCard.forget') }}</button>
              <button type="button" class="btn btn-ghost btn-xs" :disabled="forgetting" @click="confirmingForget = false">{{ t('common.actions.cancel') }}</button>
            </div>
          </template>
        </div>
      </template>
      <BaseDialog :open="removeOpen" :title="t('misc.serverOAuthCard.removeTitle', { server: server.name })" test-id="server-oauth-remove-dialog" @close="removeOpen = false">
        <p class="text-sm">
          {{ t('misc.serverOAuthCard.removeBody') }}
        </p>
        <template #actions>
          <button type="button" class="btn btn-sm" data-test="server-oauth-remove-cancel" @click="removeOpen = false">{{ t('common.actions.cancel') }}</button>
          <button type="button" class="btn btn-sm btn-error" :disabled="saving" data-test="server-oauth-remove-confirm" @click="confirmRemove">{{ t('misc.serverOAuthCard.removeConfirm') }}</button>
        </template>
      </BaseDialog>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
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
const { t } = useI18n()

type TextKey = Exclude<keyof OAuthDraft, 'pkce_enabled' | 'refresh_replay_enabled' | 'skip_issuer_validation' | 'extra_params'>
type SwitchKey = 'pkce_enabled' | 'refresh_replay_enabled' | 'skip_issuer_validation'

const mainFields: { key: TextKey; label: string; placeholder?: string; hint?: string }[] = [
  { key: 'client_id', label: t('misc.serverOAuthCard.clientId'), placeholder: t('misc.serverOAuthCard.clientIdPlaceholder') },
  {
    key: 'client_secret',
    label: t('misc.serverOAuthCard.clientSecret'),
    hint: t('misc.serverOAuthCard.clientSecretHint', { ref: '${keyring:name}' }),
  },
  { key: 'scopes', label: t('misc.serverOAuthCard.scopes'), placeholder: t('misc.serverOAuthCard.scopesPlaceholder') },
  { key: 'redirect_uri', label: t('misc.serverOAuthCard.redirectUri'), placeholder: 'http://127.0.0.1:<port>/oauth/callback' }, // i18n-ignore
]
const advancedFields: { key: TextKey; label: string; placeholder?: string }[] = [
  { key: 'callback_base_url', label: t('misc.serverOAuthCard.callbackBaseUrl') },
  { key: 'authorization_endpoint', label: t('misc.serverOAuthCard.authorizationEndpoint'), placeholder: t('misc.serverOAuthCard.discoveredWhenEmpty') },
  { key: 'token_endpoint', label: t('misc.serverOAuthCard.tokenEndpoint'), placeholder: t('misc.serverOAuthCard.discoveredWhenEmpty') },
  { key: 'registration_endpoint', label: t('misc.serverOAuthCard.registrationEndpoint'), placeholder: t('misc.serverOAuthCard.discoveredWhenEmpty') },
  { key: 'auth_server_metadata_url', label: t('misc.serverOAuthCard.metadataUrl'), placeholder: t('misc.serverOAuthCard.discoveredWhenEmpty') },
]
const switches: { key: SwitchKey; label: string; hint: string }[] = [
  {
    key: 'pkce_enabled',
    label: 'PKCE', // i18n-ignore
    hint: t('misc.serverOAuthCard.pkceHint'),
  },
  { key: 'refresh_replay_enabled', label: t('misc.serverOAuthCard.refreshReplay'), hint: t('misc.serverOAuthCard.refreshReplayHint') },
  { key: 'skip_issuer_validation', label: t('misc.serverOAuthCard.skipIssuer'), hint: t('misc.serverOAuthCard.skipIssuerHint') },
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
    if (value !== undefined && value !== '' && value !== false) out.push({ label, value: value === true ? t('misc.serverOAuthCard.on') : String(value) })
  }
  add(t('misc.serverOAuthCard.clientId'), o.client_id)
  add(t('misc.serverOAuthCard.clientSecret'), o.client_secret)
  add(t('misc.serverOAuthCard.scopes'), o.scopes?.join(' '))
  add(t('misc.serverOAuthCard.redirectUri'), o.redirect_uri)
  for (const [k, v] of Object.entries(o.extra_params ?? {})) add(t('misc.serverOAuthCard.parameter', { name: k }), v)
  add(t('misc.serverOAuthCard.callbackBaseUrl'), o.callback_base_url)
  add(t('misc.serverOAuthCard.authorizationEndpoint'), o.authorization_endpoint)
  add(t('misc.serverOAuthCard.tokenEndpoint'), o.token_endpoint)
  add(t('misc.serverOAuthCard.registrationEndpoint'), o.registration_endpoint)
  add(t('misc.serverOAuthCard.metadataUrlShort'), o.auth_server_metadata_url)
  add('PKCE', o.pkce_enabled)
  add(t('misc.serverOAuthCard.refreshReplay'), o.refresh_replay_enabled)
  add(t('misc.serverOAuthCard.skipIssuer'), o.skip_issuer_validation)
  return out
})

const stateRows = computed(() => {
  const o = oauth.value
  if (!o) return []
  const out: { label: string; value: string }[] = []
  const add = (label: string, value?: string) => {
    if (value) out.push({ label, value })
  }
  if (!props.server.authenticated) add(t('misc.serverOAuthCard.status'), t('misc.serverOAuthCard.notSignedIn'))
  else if (o.token_valid === false) add(t('misc.serverOAuthCard.status'), t('misc.serverOAuthCard.expired'))
  // A stored, unexpired token the server refuses (revoked or rotated).
  else if (props.server.oauth_status === 'error') add(t('misc.serverOAuthCard.status'), t('misc.serverOAuthCard.refused'))
  else add(t('misc.serverOAuthCard.status'), t('misc.serverOAuthCard.signedIn'))
  if (props.server.authenticated) {
    add(t('misc.serverOAuthCard.expires'), o.token_expires_at ? formatDateTime(o.token_expires_at) : t('misc.serverOAuthCard.never'))
    add(t('misc.serverOAuthCard.refreshToken'), o.has_refresh_token ? t('misc.serverOAuthCard.yes') : t('misc.serverOAuthCard.no'))
  }
  add(t('misc.serverOAuthCard.registeredClientId'), o.registered_client_id)
  add(t('misc.serverOAuthCard.registeredRedirectUri'), o.registered_redirect_uri)
  // As discovered; an endpoint override in the settings above wins at sign-in.
  const d = o.discovery
  add(t('misc.serverOAuthCard.issuer'), d?.issuer)
  add(t('misc.serverOAuthCard.discoveredAuthorizationEndpoint'), d?.authorization_endpoint)
  add(t('misc.serverOAuthCard.discoveredTokenEndpoint'), d?.token_endpoint)
  add(t('misc.serverOAuthCard.discoveredRegistrationEndpoint'), d?.registration_endpoint)
  add(t('misc.serverOAuthCard.metadataUrlShort'), d?.metadata_url) // the configured one when auth_server_metadata_url is set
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
      systemStore.addToast({ type: 'error', title: t('misc.serverOAuthCard.forgetFailed'), message: resp.error || '' })
      return
    }
    systemStore.addToast({ type: 'success', title: t('misc.serverOAuthCard.forgotten'), message: t('misc.serverOAuthCard.nextSignIn') })
    confirmingForget.value = false
    emit('saved')
  } catch (e: any) {
    systemStore.addToast({ type: 'error', title: t('misc.serverOAuthCard.forgetFailed'), message: e?.message || String(e) })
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
  if (!message) return t('misc.serverOAuthCard.saveError')
  if (message.includes('redaction placeholder')) {
    return t('misc.serverOAuthCard.maskedError')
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
    error.value = t('misc.serverOAuthCard.changedElsewhere')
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
    systemStore.addToast({ type: 'success', title: value === null ? t('misc.serverOAuthCard.removedToast') : t('misc.serverOAuthCard.updatedToast'), message: '' })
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
