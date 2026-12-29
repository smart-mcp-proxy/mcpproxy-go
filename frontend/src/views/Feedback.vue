<template>
  <div class="space-y-6">
    <!-- Page Header -->
    <div>
      <h1 class="text-3xl font-bold">{{ t('diagnostics.feedback.title') }}</h1>
      <p class="text-base-content/70 mt-1">{{ t('diagnostics.feedback.subtitle') }}</p>
    </div>

    <!-- Success Alert -->
    <div v-if="submitted" class="alert alert-success">
      <svg class="w-6 h-6 shrink-0" fill="none" stroke="currentColor" viewBox="0 0 24 24">
        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M9 12l2 2 4-4m6 2a9 9 0 11-18 0 9 9 0 0118 0z" />
      </svg>
      <div>
        <h3 class="font-bold">{{ t('diagnostics.feedback.thanks') }}</h3>
        <p v-if="issueUrl" class="text-sm mt-1">
          <a :href="issueUrl" target="_blank" rel="noopener noreferrer" class="link link-hover underline">
            {{ t('diagnostics.feedback.viewIssue') }}
          </a>
        </p>
      </div>
      <button class="btn btn-sm btn-ghost" @click="resetForm">{{ t('diagnostics.feedback.sendAnother') }}</button>
    </div>

    <!-- Error Alert -->
    <div v-if="errorMessage" class="alert alert-error">
      <svg class="w-6 h-6 shrink-0" fill="none" stroke="currentColor" viewBox="0 0 24 24">
        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M10 14l2-2m0 0l2-2m-2 2l-2-2m2 2l2 2m7-2a9 9 0 11-18 0 9 9 0 0118 0z" />
      </svg>
      <span>{{ errorMessage }}</span>
    </div>

    <!-- Feedback Form -->
    <div v-if="!submitted" class="card bg-base-100 shadow-md">
      <div class="card-body">
        <form @submit.prevent="submitFeedback" class="space-y-4">
          <!-- Category -->
          <div class="form-control w-full">
            <label class="label">
              <span class="label-text font-medium">{{ t('diagnostics.feedback.category') }}</span>
            </label>
            <select v-model="form.category" class="select select-bordered w-full">
              <option value="bug">{{ t('diagnostics.feedback.bugReport') }}</option>
              <option value="feature">{{ t('diagnostics.feedback.featureRequest') }}</option>
              <option value="other">{{ t('diagnostics.feedback.other') }}</option>
            </select>
          </div>

          <!-- Message -->
          <div class="form-control w-full">
            <label class="label">
              <span class="label-text font-medium">{{ t('diagnostics.feedback.message') }} <span class="text-error">*</span></span>
            </label>
            <textarea
              v-model="form.message"
              class="textarea textarea-bordered w-full h-40"
              :placeholder="t('diagnostics.feedback.messagePlaceholder')"
              required
              minlength="10"
              maxlength="5000"
            ></textarea>
            <label class="label">
              <span class="label-text-alt" :class="{ 'text-error': form.message.length > 0 && form.message.length < 10 }">
                {{ t('diagnostics.feedback.charsCounter', { count: form.message.length }, form.message.length) }}
              </span>
            </label>
          </div>

          <!-- Email -->
          <div class="form-control w-full">
            <label class="label">
              <span class="label-text font-medium">{{ t('diagnostics.feedback.email') }}</span>
            </label>
            <input
              v-model="form.email"
              type="email"
              class="input input-bordered w-full"
              :placeholder="t('diagnostics.feedback.emailPlaceholder')"
            />
          </div>

          <!-- Submit -->
          <div class="form-control mt-6">
            <button
              type="submit"
              class="btn btn-primary"
              :disabled="submitting || form.message.length < 10"
            >
              <span v-if="submitting" class="loading loading-spinner loading-sm"></span>
              <span v-else>{{ t('diagnostics.feedback.submit') }}</span>
            </button>
          </div>
        </form>
      </div>
    </div>

    <!-- GitHub Link -->
    <div class="text-sm text-base-content/60">
      <i18n-t keypath="diagnostics.feedback.githubPrefix" tag="span">
        <template #link>
          <a
            href="https://github.com/smart-mcp-proxy/mcpproxy-go/issues/new"
            target="_blank"
            rel="noopener noreferrer"
            class="link link-hover link-primary"
          >{{ t('diagnostics.feedback.githubLink') }}</a>
        </template>
      </i18n-t>
    </div>
  </div>
</template>

<script setup lang="ts">
import { ref, reactive } from 'vue'
import { useI18n } from 'vue-i18n'
import api from '@/services/api'

const { t } = useI18n()

const form = reactive({
  category: 'bug',
  message: '',
  email: '',
})

const submitting = ref(false)
const submitted = ref(false)
const errorMessage = ref('')
const issueUrl = ref('')

async function submitFeedback() {
  if (form.message.length < 10) return

  submitting.value = true
  errorMessage.value = ''

  try {
    const payload: { category: string; message: string; email?: string } = {
      category: form.category,
      message: form.message,
    }
    if (form.email) {
      payload.email = form.email
    }

    const response = await api.submitFeedback(payload)
    if (response.success) {
      submitted.value = true
      issueUrl.value = response.data?.issue_url || ''
    } else {
      errorMessage.value = response.error || t('diagnostics.feedback.submitFailed')
    }
  } catch (error) {
    errorMessage.value = error instanceof Error ? error.message : t('diagnostics.feedback.unexpectedError')
  } finally {
    submitting.value = false
  }
}

function resetForm() {
  form.category = 'bug'
  form.message = ''
  form.email = ''
  submitted.value = false
  errorMessage.value = ''
  issueUrl.value = ''
}
</script>
