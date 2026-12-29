<template>
  <div data-test="usage-call-histogram">
    <div class="flex items-center justify-between mb-2">
      <h3 class="font-semibold text-sm">{{ t('usage.callHistogram.title') }}</h3>
      <span class="text-xs text-base-content/60">{{ t('usage.callHistogram.charted', { count: charted.length }, charted.length) }}</span>
    </div>
    <div v-if="charted.length === 0" class="text-sm text-base-content/60 py-8 text-center" data-test="usage-call-histogram-empty">
      {{ t('usage.callHistogram.empty') }}
    </div>
    <div v-else class="relative" :style="{ height: chartHeight }">
      <Bar :data="chartData" :options="chartOptions" />
    </div>
    <!--
      Names that came from failed calls are not a catalog (F22, #1046). They are
      named here, once, so they are not hidden either — the Errors & latency
      chart below still charts them.
    -->
    <!-- Spec 109 FR-074: this group is titled "Calls to unknown tools" — a
         name that never completed a call is not a tool this proxy can vouch
         for (F22, #1046), so it stays out of the ranking above, but the
         calls made to it are still named and counted rather than vanishing
         silently. -->
    <p
      v-if="unresolved.length > 0"
      data-test="usage-call-histogram-unresolved"
      class="text-xs text-base-content/60 mt-2"
      :title="unresolvedLabels"
    >
      <span class="font-medium">{{ t('usage.callHistogram.unknownTools') }}</span>
      {{ t('usage.callHistogram.unresolved', { count: unresolved.length }, unresolved.length) }}
    </p>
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
import { formatNumber, partitionUsageTools, toolLabel } from '@/utils/usageFormat'
import { chartTextOptions, useChartColors } from '@/utils/chartColors'

ChartJS.register(BarElement, CategoryScale, LinearScale, Tooltip, Legend)

const props = defineProps<{ tools: UsageToolStat[] }>()
const colors = useChartColors()
const { t } = useI18n()

// Spec 109-k (activity-scope-filters), T119: link map "Usage chart bar (tool
// x bucket)" -> the calls behind the bar. Chart.js bars are canvas-rendered,
// not DOM elements a template can put a router-link on, so the click is
// wired through the chart's own onClick and re-emitted as a plain tool
// selection — Usage.vue (which knows the active window/status) turns that
// into the actual `/activity?...` navigation.
const emit = defineEmits<{ (e: 'select-tool', tool: UsageToolStat): void }>()

// This chart answers "what do my agents use". A name that has never once
// completed a call answers nothing about use — it is a typo the agent made or a
// server that was never reachable, and charting it invents a tool catalog out
// of failures (audit finding F22, #1046).
const split = computed(() => partitionUsageTools(props.tools))
const charted = computed(() => split.value.completed)
const unresolved = computed(() => split.value.unresolved)
const unresolvedLabels = computed(() =>
  unresolved.value.map(t => toolLabel(t.server, t.tool)).join(', ')
)

// Horizontal bars so long server:tool labels stay readable on high cardinality.
const chartHeight = computed(() => `${Math.max(160, charted.value.length * 28 + 40)}px`)

const chartData = computed(() => ({
  labels: charted.value.map(t => toolLabel(t.server, t.tool)),
  datasets: [
    {
      label: t('usage.callHistogram.callsSeries'),
      data: charted.value.map(t => t.calls),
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
  onClick: (_event, elements) => {
    const el = elements[0]
    const tool = el ? charted.value[el.index] : undefined
    if (tool) emit('select-tool', tool)
  },
  onHover: (event, elements) => {
    const target = event.native?.target as HTMLElement | undefined
    if (target) target.style.cursor = elements.length > 0 ? 'pointer' : 'default'
  },
  plugins: {
    legend: { display: false },
    tooltip: {
      callbacks: {
        label: (ctx) => {
          const stat = charted.value[ctx.dataIndex]
          if (!stat) return ''
          const errPart = stat.errors > 0 ? t('usage.callHistogram.errorsPart', { total: formatNumber(stat.errors) }) : ''
          return t('usage.callHistogram.tooltip', { calls: formatNumber(stat.calls), errors: errPart })
        },
      },
    },
  },
  scales: {
    // Say what the bars measure. An unlabelled axis is guesswork (F22, #1046).
    x: {
      beginAtZero: true,
      title: { display: true, text: t('usage.callHistogram.xTitle'), color: colors.value.muted },
      // Spec 109 FR-074: a call count is never fractional — force integer
      // ticks rather than letting chart.js round a small max into 0.5/1.5s.
      ...chartTextOptions(colors.value),
      ticks: { precision: 0, callback: (v) => formatNumber(Number(v)), color: colors.value.muted },
    },
    y: { ...chartTextOptions(colors.value), ticks: { autoSkip: false, font: { size: 12 }, color: colors.value.muted } },
  },
}))
</script>
