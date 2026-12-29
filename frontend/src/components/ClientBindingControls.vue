<template>
  <div v-if="section !== 'remove' || hasRecord" class="space-y-3" :data-test="`client-binding-controls-${client.id}${section === 'all' ? '' : `-${section}`}`" @click.stop>
    <dl v-if="showKey || profileFact" class="grid grid-cols-1 sm:grid-cols-2 gap-x-6 gap-y-1 text-sm">
      <div v-if="showKey" class="flex gap-2"><dt class="opacity-70">{{ t('misc.clientBindingControls.credential') }}</dt><dd>{{ credentialLabel(client.credential_state) }}<template v-if="client.token_name"> (<code class="text-xs">{{ client.token_name }}</code>)</template></dd></div>
      <div v-if="client.expires_at && !lifecycleShown" class="flex gap-2"><dt class="opacity-70">{{ t('misc.clientBindingControls.expires') }}</dt><dd :data-test="`client-expires-${client.id}`">{{ formatDateTimeShort(client.expires_at) }}</dd></div>
      <div v-if="client.profile && (section === 'all' || profileFact)" class="flex gap-2"><dt class="opacity-70">{{ t('misc.clientBindingControls.profile') }}</dt><dd>{{ profiles.titleFor(client.profile) }} <span class="opacity-70">({{ client.profile_mode === 'locked' ? t('misc.clientBindingControls.locked') : t('misc.clientBindingControls.switchable') }})</span></dd></div>
    </dl>

    <div v-if="showKey && client.rotation_pending" class="alert alert-info text-sm flex flex-wrap items-center gap-2" :data-test="`client-rotation-pending-${client.id}`" role="status">
      <span class="badge badge-sm badge-info">{{ t('misc.clientBindingControls.rotationPending') }}</span>
      <span class="flex-1">{{ t('misc.clientBindingControls.bothSecrets') }}</span>
      <button type="button" class="btn btn-sm max-sm:min-h-11" :disabled="bindings.busy[client.id]" :data-test="`client-finalize-${client.id}`" @click="finalize">{{ t('misc.clientBindingControls.finalizeNow') }}</button>
    </div>

    <div class="flex flex-wrap gap-2">
      <button v-if="showAccess" type="button" class="btn btn-sm btn-outline max-sm:min-h-11" :data-test="`client-explain-${client.id}`" @click="explainOpen = true">{{ t('misc.clientBindingControls.explainAccess') }}</button>
      <button v-if="showKey && client.credential_state === 'client'" type="button" class="btn btn-sm btn-outline max-sm:min-h-11" :data-test="`client-rotate-${client.id}`" @click="startRotate">{{ t('misc.clientBindingControls.rotateCredential') }}</button>
    </div>
    <!-- Spec 134 FR-060: Forget sits in the closed "Disconnect or remove" group
         with one line saying what it does. -->
    <div v-if="showRemove && hasRecord" class="space-y-1">
      <button type="button" class="btn btn-sm btn-outline btn-error max-sm:min-h-11" :data-test="`client-forget-${client.id}`" @click="emit('forget', client)">{{ t('misc.clientBindingControls.forgetClient') }}</button>
      <p class="text-sm text-base-content/70">{{ t('misc.clientBindingControls.forgetBody') }}<template v-if="client.kind === 'supported'"> {{ t('misc.clientBindingControls.forgetBodyConfig') }}</template></p>
    </div>
    <p v-if="actionResult" role="status" aria-live="polite" class="text-sm" :data-test="`client-action-result-${client.id}`">{{ actionResult }}</p>
    <p v-if="actionError" role="alert" class="text-sm text-error" :data-test="`client-action-error-${client.id}`">{{ actionError }}</p>

    <AccessExplainer v-if="showAccess" :open="explainOpen" :subject="{ kind: 'client', name: client.id }" @close="explainOpen = false" />

    <BaseDialog v-if="showKey" :open="rotateOpen" :title="t('misc.clientBindingControls.rotateTitle', { name: client.display_name })" test-id="rotate-client-dialog" @close="closeRotate">
      <template v-if="isCustom">
        <p class="text-sm">{{ t('misc.clientBindingControls.rotateCustomBody') }}</p>
      </template>
      <template v-else>
        <p v-if="rotatePreview" class="text-sm">
          <i18n-t keypath="misc.clientBindingControls.rotateSupportedBody" tag="span">
            <template #path><code class="text-xs break-all">{{ rotatePreview.display_path || rotatePreview.config_path }}</code></template>
          </i18n-t>
        </p>
        <pre v-if="rotatePreview" class="text-xs font-mono whitespace-pre-wrap break-all rounded bg-base-300/60 border-l-2 border-success px-2 py-1.5" data-test="rotate-preview-entry">{{ rotatePreview.entry_text }}</pre>
        <span v-else-if="!rotateError" class="loading loading-spinner loading-sm" />
      </template>
      <div v-if="rotateError" role="alert" class="alert alert-error text-sm" data-test="rotate-error">{{ rotateError }}</div>
      <template #actions>
        <button type="button" class="btn btn-ghost btn-sm" :disabled="rotateBusy" @click="closeRotate">{{ t('common.actions.cancel') }}</button>
        <button type="button" class="btn btn-primary btn-sm" :disabled="rotateBusy || (!isCustom && !rotatePreview)" data-test="rotate-confirm" @click="confirmRotate">
          <span v-if="rotateBusy" class="loading loading-spinner loading-xs" />
          {{ t('misc.clientBindingControls.rotate') }}
        </button>
      </template>
    </BaseDialog>
  </div>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import BaseDialog from '@/components/BaseDialog.vue'
import AccessExplainer from '@/components/AccessExplainer.vue'
import api from '@/services/api'
import { useProfilesStore } from '@/stores/profiles'
import { useClientBindingsStore } from '@/stores/clientBindings'
import { credentialLabel, describeError } from '@/utils/profiles'
import { formatDateTimeShort } from '@/utils/datetime'
import type { ClientPresence, ConnectPreview } from '@/types/api'

// Spec 108-i I6/I13: the credential controls of an expanded Clients row -
// credential details, Explain access, staged Rotate, Finalize and Forget.
// Spec 134 FR-060: the Manage panel mounts one part per group - `access` (Explain),
// `key` (credential, rotation, Rotate) and `remove` (Forget). Without `section` the
// component renders everything, as before.
const props = withDefaults(defineProps<{ client: ClientPresence; section?: 'all' | 'access' | 'key' | 'remove' }>(), { section: 'all' })
const showAccess = computed(() => props.section === 'all' || props.section === 'access')
const showKey = computed(() => props.section === 'all' || props.section === 'key')
// In the Manage panel the lifecycle line above already says when the credential expires.
const lifecycleShown = computed(() => props.section === 'key' && (props.client.kind === 'custom' || Boolean(props.client.issuer)) && !props.client.lease)
// A client whose credential cannot be bound has no profile chip, so the profile and lock facts the old row showed stay here.
const profileFact = computed(() => props.section === 'access' && Boolean(props.client.profile) && props.client.credential_state !== 'client')
const showRemove = computed(() => props.section === 'all' || props.section === 'remove')
const emit = defineEmits<{
  (e: 'changed'): void
  // A rotation is in flight: the page must not tear the panel down before its one-time credential arrives.
  (e: 'busy', busy: boolean): void
  // The forget dialog lives on the page, not in the row: a forgotten custom
  // client drops out of the list, and its result must outlive the row.
  (e: 'forget', client: ClientPresence): void
  (e: 'credential', payload: { credential: string; snippet?: { generic_http: string; header_name: string } | null; title: string }): void
}>()
const profiles = useProfilesStore()
const bindings = useClientBindingsStore()
const { t } = useI18n()

const explainOpen = ref(false)
const rotateOpen = ref(false)
const rotatePreview = ref<ConnectPreview | null>(null)
const rotateError = ref('')
const rotateBusy = ref(false)
watch(rotateBusy, value => emit('busy', value))
const actionResult = ref('')
const actionError = ref('')

const isCustom = computed(() => props.client.kind === 'custom')
const hasRecord = computed(() => Boolean(props.client.token_name) || ['client', 'revoked', 'expired'].includes(props.client.credential_state ?? ''))

// Each opening of the dialog has its own number: a preview that answers for an earlier opening is dropped.
let openSeq = 0
async function startRotate() {
  const mine = ++openSeq
  rotateOpen.value = true
  rotateError.value = ''
  rotatePreview.value = null
  actionResult.value = ''
  actionError.value = ''
  if (isCustom.value) return
  // A supported client shows the change first; the preview's precondition token
  // then binds the rotate call, so a config edited in between is refused.
  try {
    const response = await api.getConnectPreview(props.client.id)
    if (mine !== openSeq) return
    if (response.success && response.data) rotatePreview.value = response.data
    else rotateError.value = response.error || t('misc.clientBindingControls.previewFailed')
  } catch (err) {
    if (mine === openSeq) rotateError.value = describeError(err)
  }
}

function closeRotate() {
  // The one-time credential of a custom rotation must reach the page: no closing while it is in flight.
  if (rotateBusy.value) return
  openSeq++
  rotateOpen.value = false
  rotatePreview.value = null
}

async function confirmRotate() {
  rotateBusy.value = true
  rotateError.value = ''
  try {
    const result = await api.rotateClient(props.client.id, isCustom.value ? {} : { precondition_token: rotatePreview.value?.precondition_token })
    rotateBusy.value = false
    closeRotate()
    if (isCustom.value && result.credential) {
      emit('credential', { credential: result.credential, snippet: result.snippet ?? null, title: t('misc.clientBindingControls.newCredentialTitle', { name: props.client.display_name }) })
    } else if (result.rotation?.state === 'rolled_back') {
      actionResult.value = t('misc.clientBindingControls.rolledBack')
    } else {
      actionResult.value = t('misc.clientBindingControls.rotationFinalized')
    }
    emit('changed')
  } catch (err) {
    rotateError.value = describeError(err)
  } finally {
    rotateBusy.value = false
  }
}

async function finalize() {
  actionError.value = ''
  actionResult.value = ''
  if (await bindings.finalizeRotation(props.client.id)) {
    actionResult.value = t('misc.clientBindingControls.rotationFinalized')
    emit('changed')
  } else {
    actionError.value = describeError(bindings.rowErrors[props.client.id])
  }
}
</script>
