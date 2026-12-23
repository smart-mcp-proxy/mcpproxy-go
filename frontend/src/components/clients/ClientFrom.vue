<template>
  <template v-if="label.text === '—'">
    <span v-if="full" class="text-base-content/70">Not recorded</span>
    <template v-else><span aria-hidden="true">—</span><span class="sr-only">Not recorded</span></template>
  </template>
  <template v-else>
    <!-- Only a long IPv6 address may break. -->
    <span :class="label.text.includes(':') ? 'break-all' : 'whitespace-nowrap'">{{ label.text }}</span>
    <template v-if="label.note">
      <template v-if="full">{{ ' ' }}<span class="text-base-content/70">({{ label.note }})</span></template>
      <span v-else class="block text-xs text-base-content/70 max-sm:inline">{{ ' ' }}{{ label.note }}</span>
    </template>
    <p v-if="full && label.detail" class="mt-1 text-base-content/70">{{ label.detail }}</p>
  </template>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { clientFrom } from '@/utils/clientFrom'
import type { ClientAddress } from '@/types/contracts'

// Spec 145 FR-056: where a client connects from. `full` adds the sentence that
// says how the address is known.
const props = defineProps<{ from?: ClientAddress | null; full?: boolean }>()
const label = computed(() => clientFrom(props.from))
</script>
