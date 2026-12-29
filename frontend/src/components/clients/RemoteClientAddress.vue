<template>
  <div class="flex items-center gap-1 min-w-0">
    <template v-if="url">
      <code
        class="font-mono text-xs truncate select-all min-w-0 max-w-[24rem]"
        :title="url"
        :data-test="`remote-url-${key}`"
      >{{ url }}</code>
      <button
        type="button"
        class="btn btn-ghost btn-xs shrink-0"
        :aria-label="t('clients.address.copyAria', { clientId })"
        :data-test="`remote-url-copy-${key}`"
        @click="copy"
      >{{ copied ? t('clients.common.copied') : t('common.actions.copy') }}</button>
      <span class="sr-only" aria-live="polite" :data-test="`remote-url-status-${key}`">{{ copied ? t('clients.address.copiedStatus', { clientId }) : '' }}</span>
    </template>
    <span v-else class="text-xs opacity-70" :data-test="`remote-url-hint-${key}`">
      <i18n-t keypath="clients.address.hint" scope="global">
        <template #path><code class="font-mono">{{ path }}</code></template>
      </i18n-t>
    </span>
  </div>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'

// Spec 145: the address to paste into a remote client (ChatGPT, Codex,
// claude.ai). `url` is the core's mcp_url (public origin + path), empty while
// remote mode is off or has no public origin; it is rendered as text only.
// testKey names the data-test hooks (default: clientId) when the same client
// is shown twice on the page.
const props = defineProps<{ clientId: string; url?: string; path: string; testKey?: string }>()
const key = computed(() => props.testKey || props.clientId)
const { t } = useI18n()

const copied = ref(false)
let timer: ReturnType<typeof setTimeout> | undefined
// A new address was never copied.
watch(() => props.url, () => { copied.value = false })

async function copy() {
  if (!props.url) return
  try {
    await navigator.clipboard.writeText(props.url)
    copied.value = true
    if (timer) clearTimeout(timer)
    timer = setTimeout(() => { copied.value = false }, 2000)
  } catch {
    // The URL stays selectable; a missing clipboard is not an error.
    copied.value = false
  }
}

onBeforeUnmount(() => { if (timer) clearTimeout(timer) })
</script>
