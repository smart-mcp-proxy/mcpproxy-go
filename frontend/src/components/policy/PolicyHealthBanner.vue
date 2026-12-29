<template>
  <div v-if="message" :role="severity === 'error' ? 'alert' : 'status'" class="alert text-sm block" :class="severity === 'error' ? 'alert-error' : 'alert-warning'" data-test="policy-health-banner" :data-state="health?.state">
    <p class="font-medium">{{ message }}</p>
    <p v-if="health?.error" class="mt-1 font-mono text-xs break-all" data-test="policy-health-error">{{ health.error }}</p>
    <p v-if="health?.path" class="mt-1 text-xs">{{ $t('policy.policyHealth.file') }} <code class="break-all">{{ health.path }}</code></p>
    <p v-if="health?.conflict_file" class="mt-1 text-xs">{{ $t('policy.policyHealth.editorFile') }} <code class="break-all">{{ health.conflict_file }}</code></p>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import type { PolicyHealth } from '@/types/policy'

// Spec 149 T125: the policy file's health (GET /policy `health`, the same
// block as /status and `mcpproxy doctor`). Nothing is shown while it is ok.
const props = defineProps<{ health: PolicyHealth | null | undefined }>()

const severity = computed(() => (props.health?.state === 'invalid_file' ? 'error' : 'warning'))
const message = computed(() => {
  switch (props.health?.state) {
    case 'invalid_file':
      return `The policy file could not be loaded, so revision ${props.health.revision} stays in force and every policy change is refused until the file is fixed or removed.`
    case 'conflict_file':
      return 'An editor saved the policy file while MCPProxy was writing it. The editor\'s file was kept beside it; compare it with the policy and remove it when you are done.'
    case 'mirror_edited':
      return 'The profiles in mcp_config.json were edited by hand. That copy is generated from the policy file and was rewritten; make profile changes here or in the policy file.'
    default:
      return ''
  }
})
</script>
