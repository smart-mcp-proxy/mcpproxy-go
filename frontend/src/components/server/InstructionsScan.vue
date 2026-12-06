<template>
  <div class="space-y-1 text-sm" :data-test="testId">
    <p><strong v-text="title"></strong>: <span :data-test="`${testId}-verdict`" v-text="summary"></span>
      <span v-if="scan?.scanned_at" class="text-xs text-base-content/60"> at {{ formatDateTime(scan.scanned_at) }}</span></p>
    <p v-if="scan?.hold_reason" class="text-xs text-base-content/70">Reason: <code v-text="scan.hold_reason"></code></p>
    <p v-if="scan?.signals?.length" class="text-xs text-base-content/70">Signals: <code v-for="s in scan.signals" :key="s" class="mr-1 break-all" v-text="s"></code></p>
    <ul v-if="scan?.findings?.length" class="space-y-1">
      <li v-for="(f, i) in scan.findings" :key="i" data-test="instructions-finding" class="border-l-2 border-warning pl-2">
        <span class="badge badge-xs" v-text="f.severity"></span>
        <code class="ml-1 break-all" v-text="f.rule"></code>
        <!-- Evidence quotes the upstream text: plain text, hidden characters shown. -->
        <pre v-if="f.evidence" class="whitespace-pre-wrap break-words text-xs text-base-content/70" v-text="revealHidden(f.evidence)"></pre>
      </li>
    </ul>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import type { InstructionsScanView } from '@/types'
import { formatDateTime } from '@/utils/datetime'
import { revealHidden } from '@/utils/instructions'

const props = withDefaults(defineProps<{ scan: InstructionsScanView | null | undefined; title?: string; testId?: string }>(), {
  title: 'Scan', testId: 'instructions-scan',
})
const summary = computed(() => {
  const s = props.scan
  if (!s || !s.verdict) return 'not scanned yet'
  const verdict = s.verdict === 'clean' ? 'clean' : s.verdict === 'warnings' ? 'warnings' : s.verdict === 'dangerous' ? 'dangerous findings' : s.verdict
  return s.complete ? verdict : `${verdict}, incomplete`
})
</script>
