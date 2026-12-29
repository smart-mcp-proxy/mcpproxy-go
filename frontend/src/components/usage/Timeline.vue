<template>
  <div data-test="usage-timeline">
    <div class="flex items-center justify-between mb-2">
      <h3 class="font-semibold text-sm">{{ t('usage.timeline.title') }}</h3>
      <span class="text-xs text-base-content/60">{{ windowLabel }}</span>
    </div>
    <div v-if="buckets.length === 0" class="text-sm text-base-content/60 py-8 text-center" data-test="usage-timeline-empty">
      {{ t('usage.timeline.empty') }}
    </div>
    <div v-else class="relative" style="height: 220px">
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
import type { UsageTimeBucket, UsageWindow } from '@/types'
import { chartTextOptions, useChartColors } from '@/utils/chartColors'
import { formatNumber } from '@/utils/usageFormat'

ChartJS.register(BarElement, CategoryScale, LinearScale, Tooltip, Legend)

const props = defineProps<{ buckets: UsageTimeBucket[]; window: UsageWindow }>()
const colors = useChartColors()
const { t, locale } = useI18n()

// Spec 109-k, T119: link map "Usage chart bar (tool x bucket)" -> the calls
// behind the bar. A bucket carries only its own `start`; `end` is the next
// bucket's start (or, for the last one, the same span extrapolated forward —
// a single-bucket window falls back to "now").
const emit = defineEmits<{ (e: 'select-bucket', range: { start: string; end: string }): void }>()

function bucketRange(index: number): { start: string; end: string } {
  const start = props.buckets[index].start
  const next = props.buckets[index + 1]
  if (next) return { start, end: next.start }
  const prev = props.buckets[index - 1]
  if (prev) {
    const gapMs = new Date(start).getTime() - new Date(prev.start).getTime()
    return { start, end: new Date(new Date(start).getTime() + gapMs).toISOString() }
  }
  return { start, end: new Date().toISOString() }
}

const windowLabel = computed(() => {
  switch (props.window) {
    case '24h': return t('usage.timeline.last24h')
    case '7d': return t('usage.timeline.last7d')
    default: return t('usage.timeline.allTime')
  }
})

// Coarser label for wider windows; the buckets themselves come from the backend.
function bucketLabel(iso: string): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  if (props.window === '24h') {
    return d.toLocaleTimeString(locale.value, { hour: '2-digit', minute: '2-digit' })
  }
  return d.toLocaleDateString(locale.value, { month: 'short', day: 'numeric' })
}

const chartData = computed(() => ({
  labels: props.buckets.map(b => bucketLabel(b.start)),
  datasets: [
    {
      label: t('usage.timeline.callsSeries'),
      data: props.buckets.map(b => b.calls - b.errors),
      backgroundColor: colors.value.brand,
      borderWidth: 0,
      stack: 'activity',
    },
    {
      label: t('usage.timeline.errorsSeries'),
      data: props.buckets.map(b => b.errors),
      backgroundColor: colors.value.error,
      borderWidth: 0,
      stack: 'activity',
    },
  ],
}))

const chartOptions = computed<ChartOptions<'bar'>>(() => ({
  responsive: true,
  maintainAspectRatio: false,
  onClick: (_event, elements) => {
    const el = elements[0]
    if (el && props.buckets[el.index]) emit('select-bucket', bucketRange(el.index))
  },
  onHover: (event, elements) => {
    const target = event.native?.target as HTMLElement | undefined
    if (target) target.style.cursor = elements.length > 0 ? 'pointer' : 'default'
  },
  plugins: {
    legend: { display: true, position: 'bottom', labels: { boxWidth: 12, font: { size: 12 }, color: colors.value.muted } },
    tooltip: {
      callbacks: {
        footer: (items) => {
          const b = props.buckets[items[0]?.dataIndex ?? -1]
          return b ? t('usage.timeline.footer', { calls: formatNumber(b.calls) }) : ''
        },
      },
    },
  },
  scales: {
    x: { stacked: true, ...chartTextOptions(colors.value), ticks: { maxRotation: 0, autoSkip: true, font: { size: 12 }, color: colors.value.muted } },
    // Spec 109 FR-074: a call count is never fractional — force integer
    // ticks rather than letting chart.js round a small max into 0.5/1.5s.
    y: { stacked: true, beginAtZero: true, ...chartTextOptions(colors.value), ticks: { precision: 0, callback: (v) => formatNumber(Number(v)), color: colors.value.muted } },
  },
}))
</script>
