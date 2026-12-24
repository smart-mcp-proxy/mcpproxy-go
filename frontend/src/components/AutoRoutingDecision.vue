<template>
  <!-- Spec 104 FR-023: what routing_mode "auto" chose, and against which budget. -->
  <div class="mx-2 mb-2 px-3 py-2 rounded-lg bg-base-200 text-xs leading-snug" data-test="auto-routing-decision">
    <p class="text-base-content/70" data-test="auto-routing-heading">{{ view.heading }}</p>
    <p v-if="view.served" class="text-sm font-medium" data-test="auto-routing-served">{{ view.served }}</p>
    <p v-if="view.figures" class="tabular-nums" data-test="auto-routing-figures">{{ view.figures }}</p>
    <p
      v-if="view.reason"
      :class="view.warn ? 'text-warning' : 'text-base-content/70'"
      data-test="auto-routing-reason"
    >{{ view.reason }}</p>
    <dl v-if="view.candidates.length" class="mt-1" data-test="auto-routing-candidates">
      <div
        v-for="c in view.candidates"
        :key="c.rung"
        class="flex justify-between gap-2"
        :class="c.chosen ? 'font-medium' : 'text-base-content/70'"
        :data-test="`auto-routing-candidate-${c.rung}`"
      >
        <dt>{{ c.label }}</dt>
        <dd class="tabular-nums">{{ c.figure }}</dd>
      </div>
    </dl>
    <p v-for="note in view.notes" :key="note" class="mt-1 text-base-content/70" data-test="auto-routing-note">{{ note }}</p>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import type { AutoRoutingStatus } from '@/types'
import { autoRoutingView } from '@/utils/autoRouting'

const props = defineProps<{ status: AutoRoutingStatus | null }>()
const view = computed(() => autoRoutingView(props.status))
</script>
