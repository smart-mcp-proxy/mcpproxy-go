<template>
  <div class="rounded-box border border-base-300 overflow-hidden" :data-test="testId">
    <div v-if="caption" class="px-3 py-1 text-xs opacity-80 border-b border-base-300 bg-base-200">{{ caption }}</div>
    <pre ref="preEl" class="text-xs overflow-auto leading-5 py-2" :class="maxHeight" tabindex="0" :aria-label="caption || 'Policy source'"><span
      v-for="(line, i) in shown"
      :key="i"
      class="block whitespace-pre px-3"
      :class="isHighlighted(line.n) && 'bg-warning/20'"
      :data-line="line.n"
      :data-highlight="isHighlighted(line.n) ? 'true' : undefined"
    ><span class="select-none opacity-60 inline-block w-10 text-right pr-3">{{ line.n }}</span>{{ line.text }}</span></pre>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, ref, watch } from 'vue'
import type { LineRange } from '@/utils/policySource'

// Spec 149 T119: read-only policy source with line numbers and an optional
// highlighted range. `range` limits the view to those lines (a rule's own
// source); `highlight` marks lines and scrolls the first into view.
const props = withDefaults(defineProps<{
  source: string
  range?: LineRange | null
  highlight?: LineRange | null
  caption?: string
  testId?: string
  maxHeight?: string
  // The number of the source's first line (a rule's lines cut from a document).
  firstLine?: number
}>(), { range: null, highlight: null, caption: '', testId: 'policy-source', maxHeight: 'max-h-96', firstLine: 1 })

const preEl = ref<HTMLElement | null>(null)
const shown = computed(() => {
  const all = props.source.replace(/\n$/, '').split('\n').map((text, i) => ({ n: i + props.firstLine, text }))
  return props.range ? all.filter(l => l.n >= props.range!.start && l.n <= props.range!.end) : all
})
function isHighlighted(n: number): boolean {
  return Boolean(props.highlight && n >= props.highlight.start && n <= props.highlight.end)
}
watch(() => props.highlight, async h => {
  if (!h) return
  await nextTick()
  preEl.value?.querySelector<HTMLElement>(`[data-line="${h.start}"]`)?.scrollIntoView?.({ block: 'nearest' })
}, { immediate: true })
</script>
