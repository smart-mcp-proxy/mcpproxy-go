<template>
  <div class="space-y-1" :data-test="testId">
    <p class="text-xs text-base-content/70"><span class="font-mono">-</span> {{ beforeLabelText }} · <span class="font-mono">+</span> {{ afterLabelText }}</p>
    <p v-if="diff.tooLarge" class="text-sm text-base-content/70" :data-test="`${testId}-too-large`">{{ $t('servers.instructions.diff.tooLarge') }}</p>
    <!-- v-text only: both texts were written by the upstream server; hidden characters are shown as markers. -->
    <pre v-else class="text-xs bg-base-200 rounded p-2 max-h-96 overflow-auto"><template v-for="(l, i) in diff.ops" :key="i"><span data-test="instructions-diff-line" :data-op="l.op" class="block whitespace-pre-wrap break-words" :class="lineClass[l.op]" v-text="prefix[l.op] + l.text"></span></template></pre>
    <p v-if="!diff.tooLarge && !changed" class="text-xs text-base-content/60">{{ $t('servers.instructions.diff.identical') }}</p>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { instructionsDiff } from '@/utils/instructions'

const { t } = useI18n()
const props = withDefaults(defineProps<{ before: string; after: string; beforeLabel?: string; afterLabel?: string; testId?: string }>(), {
  testId: 'instructions-diff',
})
const beforeLabelText = computed(() => props.beforeLabel ?? t('servers.instructions.diff.approved'))
const afterLabelText = computed(() => props.afterLabel ?? t('servers.instructions.diff.new'))
const diff = computed(() => instructionsDiff(props.before, props.after))
const changed = computed(() => diff.value.ops.some(op => op.op === 'add' || op.op === 'del'))
// The sign is part of the line text so the change does not rest on colour alone.
const prefix = { same: '  ', add: '+ ', del: '- ', skip: '  … ' } as const
const lineClass = { same: '', add: 'bg-success/20', del: 'bg-error/20', skip: 'text-base-content/50 italic' } as const
</script>
