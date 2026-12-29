<template>
  <dialog ref="nativeDialogEl" class="modal" data-test="add-secret-modal">
    <div
      ref="dialogRef"
      class="modal-box max-w-2xl"
      role="dialog"
      aria-modal="true"
      aria-labelledby="add-secret-modal-title"
    >
      <form @submit.prevent="handleSubmit">
        <div class="flex items-start justify-between gap-4 mb-4">
          <h3 id="add-secret-modal-title" class="font-bold text-lg">
            {{ props.predefinedName ? t('misc.addSecretModal.setSecretValue') : t('misc.addSecretModal.addNewSecret') }}
          </h3>
          <button
            type="button"
            class="btn btn-sm btn-circle btn-ghost"
            data-modal-close-button
            data-test="add-secret-modal-close"
            :aria-label="t('common.actions.close')"
            @click="handleClose"
          >
            ✕
          </button>
        </div>

        <!-- Secret Name -->
        <div class="form-control mb-4">
          <label class="label">
            <span class="label-text font-semibold">{{ t('misc.addSecretModal.secretName') }}</span>
          </label>
          <input
            type="text"
            v-model="formData.name"
            :placeholder="t('misc.addSecretModal.exampleName')"
            class="input input-bordered"
            :class="{ 'input-disabled': !!props.predefinedName }"
            :readonly="!!props.predefinedName"
            required
          />
          <label class="label">
            <span v-if="!props.predefinedName" class="label-text-alt">{{ t('misc.addSecretModal.nameHint') }}</span>
            <span v-else class="label-text-alt text-info">{{ t('misc.addSecretModal.namePredefined') }}</span>
          </label>
        </div>

        <!-- Secret Value -->
        <div class="form-control mb-4">
          <label class="label">
            <span class="label-text font-semibold">{{ t('misc.addSecretModal.secretValue') }}</span>
          </label>
          <input
            type="password"
            v-model="formData.value"
            :placeholder="t('misc.addSecretModal.enterSecretValue')"
            class="input input-bordered"
            required
          />
        </div>

        <!-- Configuration Reference Preview -->
        <div v-if="formData.name" class="alert alert-info mb-4">
          <svg class="w-5 h-5" fill="none" stroke="currentColor" viewBox="0 0 24 24">
            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M13 16h-1v-4h-1m1-4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
          </svg>
          <div>
            <div class="font-semibold">{{ t('misc.addSecretModal.configReference') }}</div>
            <code>${keyring:{{ formData.name }}}</code>
          </div>
        </div>

        <!-- Error Display -->
        <div v-if="error" class="alert alert-error mb-4">
          <svg class="w-5 h-5" fill="none" stroke="currentColor" viewBox="0 0 24 24">
            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 8v4m0 4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
          </svg>
          <span>{{ error }}</span>
        </div>

        <!-- Actions -->
        <div class="modal-action">
          <button type="button" @click="handleClose" class="btn btn-ghost">{{ t('common.actions.cancel') }}</button>
          <button type="submit" class="btn btn-primary" :disabled="loading || !formData.name || !formData.value">
            <span v-if="loading" class="loading loading-spinner loading-sm"></span>
            {{ loading ? t('misc.addSecretModal.adding') : t('misc.addSecretModal.addSecret') }}
          </button>
        </div>
      </form>
    </div>
    <form method="dialog" class="modal-backdrop" @click="handleClose">
      <button>{{ t('misc.addSecretModal.backdropClose') }}</button>
    </form>
  </dialog>
</template>

<script setup lang="ts">
import { reactive, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import apiClient from '@/services/api'
import { useSystemStore } from '@/stores/system'
import { useModalA11y } from '@/composables/useModalA11y'
import { useDialogOpen } from '@/composables/useDialogOpen'

interface Props {
  show: boolean
  predefinedName?: string
}

interface Emits {
  (e: 'close'): void
  (e: 'added'): void
}

const props = defineProps<Props>()
const emit = defineEmits<Emits>()
const { t } = useI18n()

// UX audit F6/F8: Escape closes, focus enters the dialog and is trapped there.
const { dialogRef } = useModalA11y(() => props.show, () => handleClose())
// Spec 109 FR-055: the <dialog> itself opens via showModal() (top layer),
// separate from dialogRef above (the inner .modal-box, used for focus trap).
const { dialogEl: nativeDialogEl } = useDialogOpen(() => props.show, () => handleClose())

const systemStore = useSystemStore()

const formData = reactive({
  name: '',
  value: ''
})

const loading = ref(false)
const error = ref('')

// Watch for predefinedName changes and set the form name
watch(() => props.predefinedName, (newName) => {
  if (newName) {
    formData.name = newName
  }
}, { immediate: true })

async function handleSubmit() {
  error.value = ''
  loading.value = true

  try {
    const response = await apiClient.setSecret(formData.name, formData.value)
    if (response.success) {
      systemStore.addToast({
        type: 'success',
        title: t('misc.addSecretModal.secretAdded'),
        message: t('misc.addSecretModal.secretAddedMessage', { name: formData.name, reference: response.data?.reference })
      })

      emit('added')
      handleClose()
    } else {
      error.value = response.error || t('misc.addSecretModal.addFailed')
    }
  } catch (err) {
    error.value = err instanceof Error ? err.message : t('misc.addSecretModal.addFailed')
  } finally {
    loading.value = false
  }
}

function handleClose() {
  // Reset form
  formData.name = ''
  formData.value = ''
  error.value = ''

  emit('close')
}
</script>
