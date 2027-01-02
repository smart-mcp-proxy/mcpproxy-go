<template>
  <StateTag v-if="tool.task_support === 'required'" tone="review" class="whitespace-nowrap" title="This tool runs only as an MCP task, and mcpproxy does not support tasks yet. A call returns the server's error." data-test="tool-badge-tasks">Not callable yet: needs tasks</StateTag>
  <StateTag v-else-if="tool.task_support === 'optional'" tone="neutral" class="whitespace-nowrap" title="The server can run this tool as an MCP task. mcpproxy calls it as a normal tool." data-test="tool-badge-tasks">Tasks optional</StateTag>
  <StateTag v-if="tool.defer_loading" tone="neutral" class="whitespace-nowrap" title="The server asks clients to load this tool only when it is needed (defer_loading)" data-test="tool-badge-deferred">Loads on demand</StateTag>
  <StateTag v-if="tool.title_pending" tone="review" class="whitespace-nowrap" title="Agents do not see the new title until it is approved. The tool itself keeps working." data-test="tool-badge-title-pending">Title waiting for review</StateTag>
</template>

<script setup lang="ts">
import StateTag from '@/components/StateTag.vue'

// Spec 137 FR-021 / FR-031.
defineProps<{ tool: { task_support?: string; defer_loading?: boolean; title_pending?: boolean } }>()
</script>
