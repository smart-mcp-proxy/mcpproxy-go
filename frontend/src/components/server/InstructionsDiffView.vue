<template>
  <div class="space-y-1" :data-test="testId">
    <p class="text-xs text-base-content/70"><span class="font-mono">-</span> {{ beforeLabel }} · <span class="font-mono">+</span> {{ afterLabel }}</p>
    <p v-if="diff.tooLarge" class="text-sm text-base-content/70" :data-test="`${testId}-too-large`">The texts are too different to show a line diff; read both copies below.</p>
    <!-- v-text only: both texts were written by the upstream server; hidden characters are shown as markers. -->
    <pre v-else class="text-xs bg-base-200 rounded p-2 max-h-96 overflow-auto"><template v-for="(l, i) in diff.ops" :key="i"><span data-test="instructions-diff-line" :data-op="l.op" class="block whitespace-pre-wrap break-words" :class="lineClass[l.op]" v-text="prefix[l.op] + l.text"></span></template></pre>
    <p v-if="!diff.tooLarge && !changed" class="text-xs text-base-content/60">The two texts are identical.</p>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { instructionsDiff } from '@/utils/instructions'

const props = withDefaults(defineProps<{ before: string; after: string; beforeLabel?: string; afterLabel?: string; testId?: string }>(), {
  beforeLabel: 'Approved', afterLabel: 'New', testId: 'instructions-diff',
})
const diff = computed(() => instructionsDiff(props.before, props.after))
const changed = computed(() => diff.value.ops.some(op => op.op === 'add' || op.op === 'del'))
// The sign is part of the line text so the change does not rest on colour alone.
const prefix = { same: '  ', add: '+ ', del: '- ', skip: '  … ' } as const
const lineClass = { same: '', add: 'bg-success/20', del: 'bg-error/20', skip: 'text-base-content/50 italic' } as const
</script>
