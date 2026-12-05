<template>
  <div class="space-y-1" :data-test="testId">
    <!-- v-text only: this text was written by the upstream server. Hidden and control characters are shown as markers. -->
    <pre class="whitespace-pre-wrap break-words text-xs bg-base-200 rounded p-2 max-h-96 overflow-auto" :data-test="`${testId}-text`" v-text="shown"></pre>
    <p v-if="hidden" class="text-xs text-warning" :data-test="`${testId}-hidden`">This text holds characters you cannot normally see; each is shown as ⟦U+…⟧ (a tab as ⟦TAB⟧, trailing spaces as ·).</p>
    <p v-if="endsWithNewline" class="text-xs text-base-content/60" :data-test="`${testId}-trailing-newline`">The text ends with a line break.</p>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { hasHiddenCharacters, revealHidden } from '@/utils/instructions'

// Spec 146: upstream instructions as plain text, never HTML or Markdown.
const props = withDefaults(defineProps<{ text: string; testId?: string }>(), { testId: 'instructions-text' })
const shown = computed(() => revealHidden(props.text))
const hidden = computed(() => hasHiddenCharacters(props.text))
const endsWithNewline = computed(() => props.text.endsWith('\n'))
</script>
