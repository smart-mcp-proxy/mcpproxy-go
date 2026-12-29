<template>
  <div data-test="usage-error-rate-chart">
    <h3 class="font-semibold text-sm mb-2">{{ t('usage.errorRate.title') }}</h3>
    <div v-if="tools.length === 0" class="text-sm text-base-content/60 py-8 text-center" data-test="usage-error-rate-empty">
      {{ t('usage.errorRate.empty') }}
    </div>
    <template v-else>
      <!-- Error rate per tool. The bars and the table below measure DIFFERENT
           things; each says which (F22, #1046). -->
      <p class="text-xs text-base-content/60 mb-1">{{ t('usage.errorRate.barsNote') }}</p>
      <div class="relative mb-4" :style="{ height: chartHeight }">
        <Bar :data="chartData" :options="chartOptions" />
      </div>
      <!-- Per-tool p50/p95 latency (FR: tail-latency visibility, T019) -->
      <p class="text-xs text-base-content/60 mb-1">
        {{ t('usage.errorRate.tableNote') }}
      </p>
      <div class="overflow-x-auto">
        <table class="table table-xs" data-test="usage-latency-table">
          <thead>
            <tr>
              <th>{{ t('usage.errorRate.colTool') }}</th>
              <th class="text-right" :title="t('usage.errorRate.p50Title')">{{ t('usage.errorRate.p50') }}</th>
              <th class="text-right" :title="t('usage.errorRate.p95Title')">{{ t('usage.errorRate.p95') }}</th>
              <th class="text-right" :title="t('usage.errorRate.errTitle')">{{ t('usage.errorRate.err') }}</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="row in latencyRows" :key="`${row.server}:${row.tool}`">
              <td class="font-mono text-xs truncate max-w-[12rem]">
                {{ toolLabel(row.server, row.tool) }}
                <!-- A name that never completed a call has no latency to report
                     and is not evidence that such a tool exists. -->
                <span
                  v-if="neverCompleted(row)"
                  data-test="usage-latency-unresolved"
                  class="text-base-content/60"
                  :title="t('usage.errorRate.unresolvedTitle')"
                >
                  · {{ t('usage.errorRate.unresolved') }}
                </span>
              </td>
              <td class="text-right font-mono text-xs">{{ formatLatencyBound(row.p50_ms, row.p50_exceeds) }}</td>
              <td class="text-right font-mono text-xs">{{ formatLatencyBound(row.p95_ms, row.p95_exceeds) }}</td>
              <td class="text-right font-mono text-xs" :class="row.error_rate > 0 ? 'text-error' : 'text-base-content/60'">
                {{ (row.error_rate * 100).toFixed(1) }}%
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </template>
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
import { formatNumber, formatLatencyBound, neverCompleted, toolLabel } from '@/utils/usageFormat'
import { chartTextOptions, useChartColors } from '@/utils/chartColors'

ChartJS.register(BarElement, CategoryScale, LinearScale, Tooltip, Legend)

const props = defineProps<{ tools: UsageToolStat[] }>()
const colors = useChartColors()
const { t } = useI18n()

const chartHeight = computed(() => `${Math.max(140, props.tools.length * 24 + 40)}px`)

// Worst-offenders first in the latency table; cap the visible rows.
const latencyRows = computed(() =>
  [...props.tools].sort((a, b) => b.p95_ms - a.p95_ms).slice(0, 12)
)

const chartData = computed(() => ({
  labels: props.tools.map(t => toolLabel(t.server, t.tool)),
  datasets: [
    {
      label: t('usage.errorRate.series'),
      data: props.tools.map(t => +(t.error_rate * 100).toFixed(2)),
      backgroundColor: props.tools.map(t => (t.error_rate > 0 ? colors.value.error : colors.value.ok)),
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
          const t = props.tools[ctx.dataIndex]
          if (!t) return ''
          return `${(t.error_rate * 100).toFixed(1)}% (${formatNumber(t.errors)}/${formatNumber(t.calls)})`
        },
      },
    },
  },
  scales: {
    // The bars are an error RATE and the table beneath them is a latency; with
    // no axis title the two read as one chart (F22, #1046).
    x: {
      beginAtZero: true,
      max: 100,
      title: { display: true, text: t('usage.errorRate.xTitle'), color: colors.value.muted },
      ...chartTextOptions(colors.value),
      ticks: { callback: (v) => `${v}%`, color: colors.value.muted },
    },
    y: { ...chartTextOptions(colors.value), ticks: { autoSkip: false, font: { size: 12 }, color: colors.value.muted } },
  },
}))
</script>
