<template>
  <span
    v-if="status || sleeping"
    class="status-pill"
    :class="`tone-${tone}`"
    :data-tone="tone"
    data-test="status-pill"
  >
    <span class="status-pill__dot" data-pill-dot aria-hidden="true" />
    {{ text }}
  </span>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { healthPillText, healthTone } from '@/utils/healthTone'

// Spec 134 FR-003: the one component that prints a server's `health.status`.
// Known values print the Spec 109 label; an unknown value prints raw in the
// neutral tone; a missing value renders nothing (the caller keeps its present
// fallback, see utils/health.ts healthStatusText). `level` only colours a
// `ready` server that is degraded or unhealthy (see healthTone).
//
// `sleeping` is an intentional third state, not an outage. A
// sleeping server's backend health still reads "error" (it is disconnected on
// purpose), so the sleep marker owns the pill: it prints Sleeping in the
// resting (busy) tone instead of Error.
const props = defineProps<{ status?: string | null; level?: string | null; sleeping?: boolean }>()
const tone = computed(() => (props.sleeping ? 'busy' : healthTone(props.status, props.level)))
const text = computed(() => {
  if (props.sleeping) return 'Sleeping'
  return props.status ? healthPillText(props.status) : ''
})
</script>
