<template>
  <section v-if="visible && (section !== 'revoke' || revocable.length || pending || busy)" class="space-y-2" :data-test="`client-credentials-${client.id}${section === 'revoke' ? '-revoke' : ''}`">
    <h3 v-if="section === 'all'" class="text-sm font-semibold">{{ t('clients.credentials.heading') }}</h3>
    <!-- Spec 134 FR-060: in the Manage panel's closed "Disconnect or remove" group each
         revocation is a button with one line saying what it does. -->
    <ul v-if="section === 'revoke'" class="space-y-3">
      <li v-for="cred in revocable" :key="credKey(cred)" class="space-y-1">
        <button v-if="cred.kind === 'api_key'" type="button" class="btn btn-sm btn-outline btn-error max-sm:min-h-11" data-test="revoke-api-key" @click="ask({ kind: 'api_key', prefix: cred.prefix ?? '' })">{{ t('clients.credentials.revokeApiKey') }}</button>
        <button v-else type="button" class="btn btn-sm btn-outline btn-error max-sm:min-h-11" :data-test="`revoke-login-${cred.grant_id}`" :aria-label="t('clients.credentials.revokeLoginAria', { name: client.display_name })" @click="ask({ kind: 'browser_login', cred })">
          <i18n-t keypath="clients.credentials.revokeLoginOf" scope="parent">
            <template #name><bdi class="font-mono">{{ cred.reported_name }}</bdi></template>
          </i18n-t>
        </button>
        <p v-if="cred.kind === 'browser_login'" class="text-sm" :data-test="`credential-facts-${cred.grant_id}`">
          <i18n-t keypath="clients.credentials.facts" scope="parent">
            <template #approved>{{ when(cred.approved_at) }}</template>
            <template #lastUsed>{{ when(cred.last_used_at) }}</template>
            <template #host><bdi class="font-mono">{{ cred.redirect_host }}</bdi></template>
          </i18n-t>
        </p>
        <p class="text-sm text-base-content/70">{{ cred.kind === 'api_key' ? t('clients.credentials.apiKeyDescription') : t('clients.credentials.loginDescription', { host: cred.redirect_host }) }}</p>
      </li>
    </ul>
    <template v-else>
    <p v-if="client.browser_login_disabled" class="text-xs opacity-70" data-test="browser-login-disabled">
      {{ t('clients.credentials.browserLoginDisabled') }}
    </p>
    <p v-if="!credentials.length" class="text-sm opacity-60" data-test="credentials-empty">{{ t('clients.credentials.empty') }}</p>
    <ul v-else class="space-y-2">
      <li v-for="cred in credentials" :key="credKey(cred)" class="rounded-box border border-base-300 bg-base-100 p-2 text-sm" :data-test="cred.kind === 'api_key' ? 'credential-api_key' : `credential-login-${cred.grant_id}`">
        <div class="flex flex-wrap items-center gap-x-2 gap-y-1">
          <span class="font-medium">{{ cred.kind === 'api_key' ? t('clients.credentials.apiKey') : t('clients.credentials.browserLogin') }}</span>
          <code v-if="cred.kind === 'api_key' && cred.prefix" class="text-xs">{{ cred.prefix }}…</code>
          <span class="badge badge-sm" :class="stateClass(cred.state)" :data-test="`credential-state-${cred.kind === 'api_key' ? 'api_key' : cred.grant_id}`">{{ cred.state }}</span>
          <span class="grow" />
          <template v-if="section === 'all'">
            <button v-if="cred.kind === 'api_key' && cred.state !== 'revoked'" type="button" class="btn btn-ghost btn-xs text-error" data-test="revoke-api-key" @click="ask({ kind: 'api_key', prefix: cred.prefix ?? '' })">{{ t('clients.credentials.revokeApiKey') }}</button>
            <button v-if="cred.kind === 'browser_login' && cred.state !== 'revoked'" type="button" class="btn btn-ghost btn-xs text-error" :data-test="`revoke-login-${cred.grant_id}`" :aria-label="t('clients.credentials.revokeLoginAria', { name: client.display_name })" @click="ask({ kind: 'browser_login', cred })">{{ t('clients.credentials.revokeLogin') }}</button>
          </template>
        </div>
        <div class="mt-1 flex flex-wrap gap-x-4 gap-y-0.5 text-xs opacity-80">
          <span v-if="cred.kind === 'browser_login'">{{ t('clients.credentials.approved', { date: when(cred.approved_at) }) }}</span>
          <span v-if="cred.kind === 'api_key' && cred.expires_at">{{ t('clients.credentials.expires', { date: when(cred.expires_at) }) }}</span>
          <span>{{ t('clients.credentials.lastUsed', { date: when(cred.last_used_at) }) }}</span>
          <span v-if="cred.kind === 'browser_login'">
            <i18n-t keypath="clients.credentials.callsItself" scope="parent">
              <template #name><bdi class="font-mono" data-test="credential-reported-name">{{ cred.reported_name }}</bdi></template>
            </i18n-t>
          </span>
          <span v-if="cred.kind === 'browser_login'">
            <i18n-t keypath="clients.credentials.returnsTo" scope="parent">
              <template #host><bdi class="font-mono" data-test="credential-redirect-host">{{ cred.redirect_host }}</bdi></template>
            </i18n-t>
          </span>
        </div>
        <p v-if="cred.kind === 'browser_login' && cred.name_mismatch" class="mt-1 text-xs text-warning" :data-test="`credential-mismatch-${cred.grant_id}`" role="note">
          <i18n-t keypath="clients.credentials.nameMismatch" scope="parent">
            <template #approved><bdi class="font-mono">{{ cred.reported_name }}</bdi></template>
            <template #observed><bdi class="font-mono" data-test="credential-observed-name">{{ cred.observed_name }}</bdi></template>
          </i18n-t>
        </p>
      </li>
    </ul>

    </template>

    <BaseDialog v-if="section !== 'status'" :open="!!pending" :title="dialogTitle" test-id="revoke-credential-dialog" @close="cancel">
      <template v-if="pending">
        <p v-if="pending.kind === 'api_key'" class="text-sm">
          {{ t('clients.credentials.revokeApiKeyBody') }}
        </p>
        <p v-else class="text-sm">
          <i18n-t keypath="clients.credentials.revokeLoginBody" scope="parent">
            <template #name><bdi class="font-mono">{{ pending.cred.reported_name }}</bdi></template>
            <template #host><bdi class="font-mono">{{ pending.cred.redirect_host }}</bdi></template>
            <template #approved>{{ when(pending.cred.approved_at) }}</template>
            <template #lastUsed>{{ when(pending.cred.last_used_at) }}</template>
          </i18n-t>
        </p>
        <div v-if="error" role="alert" class="alert alert-error text-sm" data-test="revoke-credential-error">{{ error }}</div>
      </template>
      <template #actions>
        <button type="button" class="btn btn-ghost btn-sm" data-test="revoke-credential-cancel" :disabled="busy" @click="cancel">{{ t('common.actions.cancel') }}</button>
        <button type="button" class="btn btn-error btn-sm" :disabled="busy" data-test="revoke-credential-confirm" @click="confirm">
          <span v-if="busy" class="loading loading-spinner loading-xs" />
          {{ t('clients.credentials.revoke') }}
        </button>
      </template>
    </BaseDialog>
  </section>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import BaseDialog from '@/components/BaseDialog.vue'
import api from '@/services/api'
import { describeError } from '@/utils/profiles'
import type { ClientCredential, ClientPresence } from '@/types/api'

// Spec 132 US3: the credentials of one client in the Clients hub. It renders
// nothing until the payload carries `credentials` or `browser_login_disabled`,
// which the core adds only once browser login was used — so while the feature is
// off and was never used the page reads exactly as it did before.
//
// Reported names, observed names and redirect hosts come from the client
// itself: they are rendered as text inside <bdi>, never as HTML.
type Pending = { kind: 'api_key'; prefix: string } | { kind: 'browser_login'; cred: ClientCredential }

// `section` (Spec 134 FR-060): `status` lists the credentials without revoke buttons
// (group "How it connects"), `revoke` shows only the revoke actions (group
// "Disconnect or remove"); `all` is the whole section as before.
const props = withDefaults(defineProps<{ client: Pick<ClientPresence, 'id' | 'display_name' | 'credentials' | 'browser_login_disabled'>; section?: 'all' | 'status' | 'revoke' }>(), { section: 'all' })
const emit = defineEmits<{ (e: 'changed'): void; (e: 'busy', busy: boolean): void }>()
const { t, locale } = useI18n()

const pending = ref<Pending | null>(null)
const busy = ref(false)
// A revoke in flight keeps the panel mounted until it settles, so its refusal has somewhere to show.
watch(busy, value => emit('busy', value))
const error = ref('')

const visible = computed(() => props.client.credentials !== undefined || props.client.browser_login_disabled !== undefined)
const credentials = computed(() => props.client.credentials ?? [])
const revocable = computed(() => credentials.value.filter(cred => cred.state !== 'revoked'))
const dialogTitle = computed(() => pending.value?.kind === 'api_key' ? t('clients.credentials.revokeApiKeyTitle') : t('clients.credentials.revokeLoginTitle'))

// A confirmation names the credential the operator chose. If the credential set changes under an open
// confirmation (another session revoked or re-issued it) the confirmation is dropped, never retargeted.
// Only the credential the confirmation names matters: another credential changing leaves it alone.
function sigOf(cred: ClientCredential | undefined) { return cred ? `${cred.kind}:${cred.grant_id ?? ''}:${cred.prefix ?? ''}:${cred.state}` : 'gone' }
function pendingCredential(target: Pending): ClientCredential | undefined {
  return target.kind === 'api_key'
    ? credentials.value.find(cred => cred.kind === 'api_key')
    : credentials.value.find(cred => cred.kind === 'browser_login' && cred.grant_id === target.cred.grant_id)
}
let pendingSig = ''
watch(() => pending.value ? sigOf(pendingCredential(pending.value)) : '', (sig) => {
  if (!pending.value) { pendingSig = ''; return }
  if (!pendingSig) { pendingSig = sig; return }
  if (sig !== pendingSig && !busy.value) { pending.value = null; error.value = ''; pendingSig = '' }
})
function credKey(cred: ClientCredential) { return cred.kind === 'api_key' ? 'api_key' : `login-${cred.grant_id}` }
function when(value?: string | null) { return value ? new Date(value).toLocaleString(locale.value) : t('clients.credentials.never') }
function stateClass(state: string) {
  if (state === 'active') return 'badge-success'
  if (state === 'lapsed') return 'badge-warning'
  return 'badge-ghost'
}

// Every dialog opening and every revoke gets an identity. A completion that is
// no longer the current one changes nothing in the UI.
let opSeq = 0
let current = 0

function ask(next: Pending) {
  if (busy.value) return // a revoke is in flight: the target cannot change under it
  current = ++opSeq
  error.value = ''
  pendingSig = sigOf(pendingCredential(next))
  pending.value = next
}
function cancel() {
  if (busy.value) return // Cancel, Escape and the backdrop wait for the revoke to settle
  current = ++opSeq
  pending.value = null
  error.value = ''
}
async function confirm() {
  const target = pending.value
  if (!target || busy.value) return
  const op = current
  // The key shown when the confirmation opened is the key revoked: a replacement is never hit by a retry.
  if (target.kind === 'api_key' && (pendingCredential(target)?.prefix ?? '') !== target.prefix) {
    error.value = t('clients.credentials.keyChanged')
    return
  }
  busy.value = true
  error.value = ''
  try {
    if (target.kind === 'api_key') await api.revokeClientAPIKey(props.client.id)
    else await api.revokeClientLogin(props.client.id, target.cred.grant_id ?? '')
    // The revoke happened whatever the dialog shows now: tell the page.
    emit('changed')
    if (op === current) pending.value = null
  } catch (err) {
    if (op === current) error.value = describeError(err)
  } finally {
    if (op === current) busy.value = false
  }
}
</script>
