<template>
  <BaseDialog :open="open" :title="`Rename ${serverName}`" test-id="server-rename-dialog" @close="emit('close')">
    <form class="space-y-3" @submit.prevent="submit">
      <p class="text-sm">
        The server keeps its tool approvals, quarantine state and sign-in. Profiles, tool rules and agent tokens that name
        it are updated in the same step.
      </p>
      <p class="text-sm opacity-80">
        Agents will see its tools as <code class="font-mono">{{ previewName }}:&lt;tool&gt;</code>; a running server
        reconnects. The Activity log keeps past calls under the old name, but the
        server's own tool-call history is cleared.
      </p>
      <div class="form-control">
        <label class="label" for="server-new-name"><span class="label-text font-medium">New name</span></label>
        <input
          id="server-new-name"
          v-model.trim="newName"
          class="input input-bordered input-sm w-full font-mono"
          :class="error && 'input-error'"
          :aria-invalid="error ? 'true' : undefined"
          :aria-describedby="error ? 'server-rename-error' : undefined"
          autocomplete="off"
          data-test="server-rename-input"
        />
        <span v-if="error" id="server-rename-error" class="text-error text-xs mt-1" data-test="server-rename-error">{{ error }}</span>
      </div>
      <div class="modal-action">
        <button type="button" class="btn btn-ghost btn-sm" @click="emit('close')">Cancel</button>
        <button type="submit" class="btn btn-primary btn-sm" :disabled="busy || !newName || newName === serverName" data-test="server-rename-submit">
          <span v-if="busy" class="loading loading-spinner loading-xs" />
          Rename
        </button>
      </div>
    </form>
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import BaseDialog from '@/components/BaseDialog.vue'
import api from '@/services/api'

const props = defineProps<{ open: boolean; serverName: string }>()
const emit = defineEmits<{ (e: 'close'): void; (e: 'renamed', newName: string): void }>()
const newName = ref('')
const busy = ref(false)
const error = ref('')
const previewName = computed(() => newName.value || props.serverName)

watch(() => props.open, open => {
  if (!open) return
  newName.value = props.serverName
  error.value = ''
  busy.value = false
})

async function submit() {
  busy.value = true
  error.value = ''
  try {
    const result = await api.renameServer(props.serverName, newName.value)
    emit('renamed', result.to)
  } catch (err) {
    error.value = err instanceof Error ? err.message : String(err)
  } finally {
    busy.value = false
  }
}
</script>
