<template>
  <BaseDialog :open="open" :title="t('clients.upgrade.title')" wide test-id="upgrade-admin-key-dialog" @close="emit('close')">
    <!-- Step 1: choose the binding every upgraded client receives. -->
    <form v-if="step === 'choose'" class="space-y-3" @submit.prevent="preview">
      <p class="text-sm opacity-70">
        {{ t('clients.upgrade.intro') }}
      </p>
      <div class="form-control">
        <label class="label" for="upgrade-profile"><span class="label-text font-medium">{{ t('clients.upgrade.profile') }}</span></label>
        <select id="upgrade-profile" v-model="profile" class="select select-bordered select-sm w-full" data-test="upgrade-profile">
          <option value="">{{ t('clients.upgrade.allServers') }}</option>
          <option v-for="item in profiles.profiles" :key="item.name" :value="item.name">{{ item.title || item.name }}</option>
        </select>
      </div>
      <fieldset class="form-control">
        <legend class="label-text font-medium mb-1">{{ t('clients.upgrade.mode') }}</legend>
        <label class="label cursor-pointer justify-start gap-2"><input v-model="mode" type="radio" class="radio radio-sm" value="" data-test="upgrade-mode-default" /><span class="label-text">{{ t('clients.upgrade.keepDefault') }}</span></label>
        <label class="label cursor-pointer justify-start gap-2"><input v-model="mode" type="radio" class="radio radio-sm" value="locked" :disabled="!profile" data-test="upgrade-mode-locked" /><span class="label-text">{{ t('clients.upgrade.locked') }}</span></label>
        <label class="label cursor-pointer justify-start gap-2"><input v-model="mode" type="radio" class="radio radio-sm" value="switchable" data-test="upgrade-mode-switchable" /><span class="label-text">{{ t('clients.upgrade.switchable') }}</span></label>
      </fieldset>
      <div v-if="error" role="alert" class="alert alert-error text-sm" data-test="upgrade-error">{{ error }}</div>
      <div class="modal-action">
        <button type="button" class="btn btn-ghost btn-sm" @click="emit('close')">{{ t('common.actions.cancel') }}</button>
        <button type="submit" class="btn btn-primary btn-sm" :disabled="busy" data-test="upgrade-preview">
          <span v-if="busy" class="loading loading-spinner loading-xs" />
          {{ t('clients.upgrade.preview') }}
        </button>
      </div>
    </form>

    <!-- Step 2: the combined preview. -->
    <div v-else-if="step === 'preview' && previewData" class="space-y-3" data-test="upgrade-preview-step">
      <p v-if="stale" role="alert" class="alert alert-warning text-sm" data-test="upgrade-stale">{{ t('clients.upgrade.stale') }}</p>
      <GuardRefusal v-if="previewData.guard" :refusal="{ error: guardText, bindings: previewData.guard.bindings, fixes: previewData.guard.fixes }" @navigate="emit('close')" />
      <div class="overflow-x-auto">
        <table class="table table-sm" data-test="upgrade-preview-table">
          <thead><tr><th scope="col">{{ t('clients.table.client') }}</th><th scope="col">{{ t('clients.managePanel.configPath') }}</th><th scope="col">{{ t('clients.upgrade.credential') }}</th><th scope="col">{{ t('clients.upgrade.profile') }}</th><th scope="col">{{ t('clients.upgrade.mode') }}</th></tr></thead>
          <tbody>
            <template v-for="row in previewData.preview" :key="row.client_id">
              <tr :data-test="`upgrade-row-${row.client_id}`">
                <td class="font-medium">{{ row.display_name || row.client_id }}</td>
                <td><code class="text-xs break-all">{{ row.display_path || '—' }}</code></td>
                <td><code class="text-xs">{{ row.credential }}</code></td>
                <td>{{ row.profile ? profiles.titleFor(row.profile) : t('clients.upgrade.allServers') }}</td>
                <td>{{ row.mode }}</td>
              </tr>
              <tr v-if="row.error"><td colspan="5" class="text-error text-xs">{{ row.error }}</td></tr>
              <tr>
                <td colspan="5" class="pt-0">
                  <details class="text-xs"><summary class="cursor-pointer opacity-70">{{ t('clients.upgrade.showChange') }}</summary><pre class="mt-1 whitespace-pre-wrap break-all rounded bg-base-200 p-2">{{ JSON.stringify(row.diff, null, 2) }}</pre></details>
                </td>
              </tr>
            </template>
          </tbody>
        </table>
      </div>
      <div v-if="error" role="alert" class="alert alert-error text-sm" data-test="upgrade-error">{{ error }}</div>
      <div class="modal-action">
        <button type="button" class="btn btn-ghost btn-sm" @click="step = 'choose'">{{ t('common.actions.back') }}</button>
        <button type="button" class="btn btn-primary btn-sm" :disabled="busy || !!previewData.guard || stale" data-test="upgrade-apply" @click="apply">
          <span v-if="busy" class="loading loading-spinner loading-xs" />
          {{ t('clients.upgrade.applyTo', { count: previewData.preview.length }, previewData.preview.length) }}
        </button>
        <button v-if="stale" type="button" class="btn btn-outline btn-sm" data-test="upgrade-preview-again" @click="preview">{{ t('clients.upgrade.previewAgain') }}</button>
      </div>
    </div>

    <!-- Step 3: what happened, and the step the dialog never does itself. -->
    <div v-else-if="step === 'done'" class="space-y-3" data-test="upgrade-done-step" role="status" aria-live="polite">
      <p v-if="applied" class="text-sm" data-test="upgrade-summary">
        <i18n-t keypath="clients.upgrade.upgraded" :plural="applied.upgraded.length" scope="parent">
          <template #count><strong>{{ applied.upgraded.length }}</strong></template>
          <template #names>{{ applied.upgraded.length ? `: ${applied.upgraded.join(', ')}` : '' }}</template>
        </i18n-t>
      </p>
      <p v-else class="text-sm">{{ t('clients.upgrade.noHolders') }}</p>
      <template v-if="hasFailures">
        <p class="text-sm text-error" data-test="upgrade-failed-heading">{{ t('clients.upgrade.couldNotUpgrade', { count: applied!.failed.length }, applied!.failed.length) }}</p>
        <ul class="text-sm text-error list-disc list-inside" data-test="upgrade-failed">
          <li v-for="item in applied!.failed" :key="item.client_id">{{ item.client_id }}: {{ item.error }}</li>
        </ul>
        <!-- FR-025: rotating invalidates every copy that was not upgraded, so a
             partial failure must not offer the rotate step. -->
        <section class="rounded-box border border-warning/50 p-3 space-y-2" data-test="upgrade-retry">
          <p class="text-sm">{{ t('clients.upgrade.fixThenRetry') }}</p>
          <button type="button" class="btn btn-outline btn-sm" data-test="upgrade-try-again" @click="step = 'choose'">{{ t('clients.upgrade.tryAgain') }}</button>
        </section>
      </template>
      <section v-else-if="rotateReady" class="rounded-box border border-warning/50 p-3 space-y-2" data-test="rotate-admin-key-panel">
        <h4 class="font-semibold">{{ t('clients.upgrade.rotateHeading') }}</h4>
        <p class="text-sm">{{ t('clients.upgrade.rotateIntro') }}</p>
        <ol class="list-decimal list-inside text-sm space-y-1">
          <li>
            <i18n-t keypath="clients.upgrade.rotateStep1" scope="parent">
              <template #field><code>api_key</code></template>
            </i18n-t>
          </li>
          <li>{{ t('clients.upgrade.rotateStep2') }}</li>
        </ol>
        <a class="link link-primary text-sm" :href="docsHref" target="_blank" rel="noopener noreferrer" data-test="rotate-admin-key-docs">{{ t('clients.upgrade.rotateDocs') }}</a>
      </section>
      <p v-else-if="applied" class="text-sm" data-test="upgrade-holders-remain">
        <i18n-t keypath="clients.upgrade.holdersRemain" scope="parent">
          <template #link><RouterLink class="link link-primary" :to="{ name: 'clients' }" @click="emit('close')">{{ t('clients.upgrade.clientsList') }}</RouterLink></template>
        </i18n-t>
      </p>
      <div class="modal-action"><button type="button" class="btn btn-primary btn-sm" data-test="upgrade-close" @click="emit('close')">{{ t('common.actions.close') }}</button></div>
    </div>
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import BaseDialog from '@/components/BaseDialog.vue'
import GuardRefusal from '@/components/GuardRefusal.vue'
import api, { type ApiError } from '@/services/api'
import { useProfilesStore } from '@/stores/profiles'
import { describeError, isGuardRefusal } from '@/utils/profiles'
import { docsUrl } from '@/views/settings/fields'
import type { UpgradeApplyResult, UpgradePreview } from '@/types/api'

// Spec 108-i I11 / FR-025. A previewed bulk upgrade of every client that holds
// the admin API key, then the prompt to rotate that key. The dialog never
// rotates the key itself.
const props = defineProps<{ open: boolean }>()
const emit = defineEmits<{ (e: 'close'): void; (e: 'done'): void }>()
const profiles = useProfilesStore()
const { t } = useI18n()
const step = ref<'choose' | 'preview' | 'done'>('choose')
const profile = ref('')
const mode = ref<'' | 'locked' | 'switchable'>('')
const busy = ref(false)
const error = ref('')
const stale = ref(false)
const previewData = ref<UpgradePreview | null>(null)
const applied = ref<UpgradeApplyResult | null>(null)
const hasFailures = computed(() => (applied.value?.failed?.length ?? 0) > 0)
// The backend sets next_step only once no admin-key holder remains, so it is the
// single signal that rotating is safe (on the apply path and the empty-preview path).
const rotateReady = computed(() => (applied.value ? !!applied.value.next_step : !!previewData.value?.next_step))
const docsHref = docsUrl('/configuration/config-file/')
const guardText = t('clients.upgrade.guard')

watch(() => props.open, open => {
  if (!open) return
  step.value = 'choose'; profile.value = ''; mode.value = ''; busy.value = false; error.value = ''; stale.value = false
  previewData.value = null; applied.value = null
  if (!profiles.loaded) void profiles.fetchProfiles()
})
watch(profile, value => { if (!value && mode.value === 'locked') mode.value = '' })

function body(): { profile?: string; mode?: 'locked' | 'switchable' } {
  const out: { profile?: string; mode?: 'locked' | 'switchable' } = {}
  if (profile.value) out.profile = profile.value
  if (mode.value) out.mode = mode.value
  return out
}

async function preview() {
  busy.value = true
  error.value = ''
  stale.value = false
  try {
    const result = await api.upgradeAdminKeyHolders(body())
    previewData.value = { preview: result.preview ?? [], precondition_token: result.precondition_token, guard: result.guard, next_step: result.next_step }
    if (!previewData.value.preview.length) {
      applied.value = null
      step.value = 'done'
    } else {
      step.value = 'preview'
    }
  } catch (err) {
    error.value = describeError(err)
  } finally {
    busy.value = false
  }
}

async function apply() {
  if (!previewData.value) return
  busy.value = true
  error.value = ''
  try {
    applied.value = await api.upgradeAdminKeyHolders({ ...body(), apply: true, precondition_token: previewData.value.precondition_token })
    step.value = 'done'
    emit('done')
  } catch (err) {
    const refused = err as ApiError
    if (refused.code === 'precondition_failed') stale.value = true
    else if (isGuardRefusal(err)) previewData.value = { ...previewData.value, guard: { code: refused.code ?? '', bindings: refused.bindings ?? [], fixes: refused.fixes ?? [] } }
    else error.value = describeError(err)
  } finally {
    busy.value = false
  }
}
</script>
