<template>
  <div data-test="usage-response-size-ranking">
    <div class="flex items-center justify-between mb-1">
      <h3 class="font-semibold text-sm">{{ t('usage.responseSize.title') }}</h3>
      <span class="text-xs text-base-content/60">{{ t('usage.responseSize.subtitle') }}</span>
    </div>
    <!-- FR-006: response size is a size-based proxy for token cost, not a real
         tokenizer count. Make that explicit so the number isn't mistaken for tokens. -->
    <p class="text-xs text-base-content/60 mb-2">
      {{ t('usage.responseSize.note') }}
    </p>
    <div v-if="ranked.length === 0" class="text-sm text-base-content/60 py-8 text-center" data-test="usage-response-size-ranking-empty">
      {{ t('usage.responseSize.empty') }}
    </div>
    <div v-else class="relative" :style="{ height: chartHeight }">
      <Bar :data="chartData" :options="chartOptions" />
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { Bar } from 'vue-chartjs'
import {
  Chart as ChartJS,
  BarElement,
  CategoryScale,
  LinearScale,
  Tooltip,
  Legend,
} from 'chart.js'
import type { ChartOptions } from 'chart.js'
import type { UsageToolStat } from '@/types'
import { formatBytes, partitionUsageTools, toolLabel } from '@/utils/usageFormat'
import { chartTextOptions, useChartColors } from '@/utils/chartColors'

ChartJS.register(BarElement, CategoryScale, LinearScale, Tooltip, Legend)

const props = defineProps<{ tools: UsageToolStat[] }>()
const colors = useChartColors()
const { t } = useI18n()

// Rank by total response bytes descending; drop tools with no sized output, and
// tools that never completed a call. An error message is a response with bytes,
// so without the second filter a name that only ever failed — an agent's typo,
// an unreachable server — ranked as a "token sink" (audit finding F22, #1046).
const ranked = computed(() =>
  partitionUsageTools(props.tools)
    .completed.filter(t => t.total_resp_bytes > 0)
    .sort((a, b) => b.total_resp_bytes - a.total_resp_bytes)
)

const chartHeight = computed(() => `${Math.max(160, ranked.value.length * 28 + 40)}px`)

const chartData = computed(() => ({
  labels: ranked.value.map(t => toolLabel(t.server, t.tool)),
  datasets: [
    {
      label: t('usage.responseSize.totalBytes'),
      data: ranked.value.map(t => t.total_resp_bytes),
      backgroundColor: colors.value.brand,
      borderWidth: 0,
      borderRadius: 3,
    },
  ],
}))

const chartOptions = computed<ChartOptions<'bar'>>(() => ({
  indexAxis: 'y',
  responsive: true,
  maintainAspectRatio: false,
  plugins: {
    legend: { display: false },
    tooltip: {
      callbacks: {
        label: (ctx) => {
          const stat = ranked.value[ctx.dataIndex]
          if (!stat) return ''
          const avg = stat.avg_resp_bytes != null ? t('usage.responseSize.avgPart', { size: formatBytes(stat.avg_resp_bytes) }) : ''
          return t('usage.responseSize.tooltip', { total: formatBytes(stat.total_resp_bytes), avg })
        },
      },
    },
  },
  scales: {
    x: {
      beginAtZero: true,
      title: { display: true, text: t('usage.responseSize.totalBytes'), color: colors.value.muted },
      ...chartTextOptions(colors.value),
      ticks: { callback: (v) => formatBytes(Number(v)), color: colors.value.muted },
    },
    y: { ...chartTextOptions(colors.value), ticks: { autoSkip: false, font: { size: 12 }, color: colors.value.muted } },
  },
}))
</script>
