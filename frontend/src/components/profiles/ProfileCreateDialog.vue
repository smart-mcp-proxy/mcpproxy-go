<template>
  <BaseDialog :open="open" :title="t('profiles.createDialog.title')" test-id="profile-create-dialog" @close="emit('close')">
    <form class="space-y-3" @submit.prevent="submit">
      <div class="form-control">
        <label class="label" for="profile-name"><span class="label-text font-medium">{{ t('profiles.createDialog.name') }}</span></label>
        <input id="profile-name" v-model.trim="form.name" class="input input-bordered input-sm w-full font-mono" :class="fieldError('name') && 'input-error'" placeholder="work-readonly" autocomplete="off" data-test="profile-create-name" data-i18n-ignore />
        <span v-if="fieldError('name')" class="text-error text-xs mt-1" data-test="profile-create-name-error">{{ fieldError('name') }}</span>
        <span v-else class="text-xs opacity-70 mt-1">{{ t('profiles.createDialog.nameHint') }}</span>
      </div>
      <div class="form-control">
        <label class="label" for="profile-title"><span class="label-text font-medium">{{ t('profiles.createDialog.titleLabel') }}</span></label>
        <input id="profile-title" v-model="form.title" maxlength="80" class="input input-bordered input-sm w-full" :class="fieldError('title') && 'input-error'" :placeholder="t('profiles.createDialog.titlePlaceholder')" data-test="profile-create-title" />
        <span v-if="fieldError('title')" class="text-error text-xs mt-1">{{ fieldError('title') }}</span>
      </div>
      <fieldset class="form-control" :class="fieldError('servers') && 'border border-error rounded p-2'">
        <legend class="label-text font-medium mb-1">{{ $t('profiles.createDialog.servers') }}</legend>
        <label class="flex items-center gap-2 cursor-pointer px-1 mb-1">
          <input v-model="form.allServers" type="checkbox" class="checkbox checkbox-sm checkbox-primary" data-test="profile-create-servers-all" />
          <span class="text-sm font-medium">{{ $t('profiles.card.allServers') }}</span>
          <span class="text-xs opacity-70">{{ $t('profiles.card.allServersHint') }}</span>
        </label>
        <div v-if="!form.allServers" class="max-h-40 overflow-y-auto space-y-1 border border-base-300 rounded-lg p-2" data-test="profile-create-servers">
          <p v-if="!serverNames.length" class="text-sm opacity-70 text-center py-1">{{ $t('profiles.createDialog.noServers') }}</p>
          <label v-for="name in serverNames" :key="name" class="flex items-center gap-2 cursor-pointer px-1">
            <input v-model="form.servers" type="checkbox" class="checkbox checkbox-sm" :value="name" :data-test="`profile-create-server-${name}`" />
            <span class="text-sm">{{ name }}</span>
          </label>
        </div>
        <span v-if="fieldError('servers')" class="text-error text-xs mt-1">{{ fieldError('servers') }}</span>
      </fieldset>
      <fieldset class="form-control">
        <legend class="label-text font-medium mb-1">{{ t('profiles.createDialog.startingPoint') }}</legend>
        <label v-for="option in STARTING_POINTS" :key="option.id" class="label cursor-pointer justify-start gap-2 py-1">
          <input v-model="form.start" type="radio" class="radio radio-sm" :value="option.id" :data-test="`profile-create-start-${option.id}`" />
          <span class="label-text">{{ t(`profiles.createDialog.startingPoints.${option.id}`) }}</span>
        </label>
      </fieldset>
      <GuardRefusal v-if="guard" :refusal="guard" @navigate="emit('close')" />
      <div v-else-if="otherError" role="alert" class="alert alert-error text-sm" data-test="profile-create-error">{{ otherError }}</div>
      <div class="modal-action">
        <button type="button" class="btn btn-ghost btn-sm" @click="emit('close')">{{ t('profiles.createDialog.cancel') }}</button>
        <button type="submit" class="btn btn-primary btn-sm" :disabled="busy || !form.name" data-test="profile-create-submit">
          <span v-if="busy" class="loading loading-spinner loading-xs" />
          {{ t('profiles.createDialog.submit') }}
        </button>
      </div>
    </form>
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed, reactive, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import BaseDialog from '@/components/BaseDialog.vue'
import GuardRefusal from '@/components/GuardRefusal.vue'
import api from '@/services/api'
import { useServersStore } from '@/stores/servers'
import { describeError, isGuardRefusal } from '@/utils/profiles'
import { ALL_SERVERS } from '@/utils/policyRules'
import type { ProfileConfig } from '@/types/api'
import type { ApiError } from '@/services/api'

// Spec 108-i I5 / FR-040: the goal flow "create Work Read-only with chosen
// servers, read tools only" in one dialog. The starting point sets max_tier;
// Custom sets none and the editor takes over.
const STARTING_POINTS = [
  { id: 'read', tier: 'read' },
  { id: 'write', tier: 'write' },
  { id: 'destructive', tier: 'destructive' },
  { id: 'custom', tier: '' },
] as const

const props = defineProps<{ open: boolean }>()
const emit = defineEmits<{ (e: 'close'): void; (e: 'created', name: string): void }>()
const { t } = useI18n()
const serversStore = useServersStore()
const busy = ref(false)
const error = ref<ApiError | null>(null)
const form = reactive({ name: '', title: '', servers: [] as string[], allServers: false, start: 'read' as (typeof STARTING_POINTS)[number]['id'] })

// A server literally named "*" is left out: "*" in servers is the
// all-servers scope (#2315), so only "All servers" covers it.
const serverNames = computed(() => serversStore.servers.map(server => server.name).filter(name => name !== ALL_SERVERS).sort((a, b) => a.localeCompare(b)))

watch(() => props.open, open => {
  if (!open) return
  Object.assign(form, { name: '', title: '', servers: [], allServers: false, start: 'read' })
  error.value = null
  busy.value = false
  if (!serversStore.servers.length) void serversStore.fetchServers()
})

function fieldError(field: string): string { return error.value?.field === field ? error.value.message : '' }
const guard = computed(() => (error.value && isGuardRefusal(error.value) ? error.value : null))
const otherError = computed(() => (error.value && !guard.value && !['name', 'title', 'servers'].includes(error.value.field ?? '') ? describeError(error.value) : ''))

async function submit() {
  busy.value = true
  error.value = null
  try {
    // Issue #2315: every server, present and future, is servers: ["*"].
    const cfg: ProfileConfig = { name: form.name, servers: form.allServers ? [ALL_SERVERS] : [...form.servers] }
    if (form.title.trim()) cfg.title = form.title.trim()
    const tier = STARTING_POINTS.find(option => option.id === form.start)?.tier
    if (tier) cfg.max_tier = tier
    const result = await api.createProfile(cfg)
    emit('created', result.profile.name)
  } catch (err) {
    error.value = err as ApiError
  } finally {
    busy.value = false
  }
}
</script>
