<template>
  <div class="space-y-1 text-sm" :data-test="testId">
    <p><strong v-text="titleText"></strong>: <span :data-test="`${testId}-verdict`" v-text="summary"></span>
      <span v-if="scan?.scanned_at" class="text-xs text-base-content/60"> {{ $t('servers.instructions.scan.scannedAt', { date: formatDateTime(scan.scanned_at) }) }}</span></p>
    <p v-if="scan?.hold_reason" class="text-xs text-base-content/70">{{ $t('servers.instructions.scan.reason') }} <code v-text="scan.hold_reason"></code></p>
    <p v-if="scan?.signals?.length" class="text-xs text-base-content/70">{{ $t('servers.instructions.scan.signals') }} <code v-for="s in scan.signals" :key="s" class="mr-1 break-all" v-text="s"></code></p>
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
import { useI18n } from 'vue-i18n'
import type { InstructionsScanView } from '@/types'
import { formatDateTime } from '@/utils/datetime'
import { revealHidden } from '@/utils/instructions'

const { t } = useI18n()
const props = withDefaults(defineProps<{ scan: InstructionsScanView | null | undefined; title?: string; testId?: string }>(), {
  testId: 'instructions-scan',
})
const titleText = computed(() => props.title ?? t('servers.instructions.scan.title'))
const summary = computed(() => {
  const s = props.scan
  if (!s || !s.verdict) return t('servers.instructions.scan.notScanned')
  const verdict = s.verdict === 'clean' ? t('servers.instructions.scan.verdict.clean') : s.verdict === 'warnings' ? t('servers.instructions.scan.verdict.warnings') : s.verdict === 'dangerous' ? t('servers.instructions.scan.verdict.dangerous') : s.verdict
  return s.complete ? verdict : t('servers.instructions.scan.incomplete', { verdict })
})
</script>
