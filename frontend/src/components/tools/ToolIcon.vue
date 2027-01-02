<template>
  <span v-if="choice" class="inline-flex items-center" :class="src && !failed ? 'shrink-0' : 'order-last'" data-test="tool-icon">
    <!-- An image element only: an icon is never inlined as markup and never linked. -->
    <img
      v-if="src && !failed"
      :src="src"
      alt=""
      width="24"
      height="24"
      class="w-6 h-6 object-contain"
      referrerpolicy="no-referrer"
      data-test="tool-icon-image"
      @error="failed = true"
    >
    <span v-else-if="failed && choice.kind === 'remote'" class="text-xs text-base-content/70" role="status" data-test="tool-icon-failed">The icon could not be loaded</span>
    <button
      v-else-if="choice.kind === 'remote' && remoteAllowed"
      type="button"
      class="btn btn-ghost btn-xs"
      :aria-label="`Load the icon of ${name} from ${choice.host}`"
      :title="`Your browser will contact ${choice.host}`"
      data-test="tool-icon-load"
      @click.stop="requested = choice.src"
    >Load icon from {{ choice.host }}</button>
  </span>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useSystemStore } from '@/stores/system'
import type { ToolIconData } from '@/types/api'
import { toolIconChoice } from '@/utils/toolListing'

// Spec 137 FR-021: an embedded icon is shown; an https icon is requested only
// when the administrator asks for it here, so a listing contacts no icon host.
const props = defineProps<{ icons?: ToolIconData[]; name: string; remoteAllowed?: boolean }>()
const system = useSystemStore()
const dark = computed(() => system.themes.find(t => t.name === system.resolvedTheme)?.dark === true)
const choice = computed(() => toolIconChoice(props.icons, dark.value))
const requested = ref('')
const failed = ref(false)
const src = computed(() => {
  const c = choice.value
  if (!c) return ''
  return c.kind === 'data' || (props.remoteAllowed && requested.value === c.src) ? c.src : ''
})
watch(() => choice.value?.src, () => { requested.value = ''; failed.value = false })
</script>
