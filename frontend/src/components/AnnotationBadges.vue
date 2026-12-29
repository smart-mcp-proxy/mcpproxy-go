<template>
  <div v-if="hasAnnotations" class="flex flex-wrap gap-1 items-center" :class="compact ? 'gap-0.5' : 'gap-1'">
    <!-- Title -->
    <div
      v-if="annotations?.title"
      class="text-sm font-medium text-base-content/80"
      :class="compact ? 'text-xs' : ''"
    >
      {{ annotations.title }}
    </div>

    <!-- Read Only -->
    <div
      v-if="annotations?.readOnlyHint"
      :class="badgeClasses('info')"
      :title="compact ? t('misc.annotationBadges.readOnlyTitle') : ''"
    >
      <span v-if="!compact" class="inline-flex items-center gap-1"><UiIcon name="eye" class="w-4 h-4" /> {{ t('misc.annotationBadges.readOnly') }}</span>
      <UiIcon v-else name="eye" class="w-4 h-4" :label="t('misc.annotationBadges.readOnly')" />
    </div>

    <!-- Destructive: destructiveHint is meaningful only when readOnlyHint is
         false (MCP schema), so a read-only tool never shows it (#2231). -->
    <div
      v-if="annotations?.destructiveHint && !annotations?.readOnlyHint"
      :class="badgeClasses('error')"
      :title="compact ? t('misc.annotationBadges.destructiveTitle') : ''"
    >
      <span v-if="!compact" class="inline-flex items-center gap-1"><UiIcon name="alert" class="w-4 h-4" /> {{ t('misc.annotationBadges.destructive') }}</span>
      <UiIcon v-else name="alert" class="w-4 h-4" :label="t('misc.annotationBadges.destructive')" />
    </div>

    <!-- Idempotent -->
    <div
      v-if="annotations?.idempotentHint"
      :class="badgeClasses('neutral')"
      :title="compact ? t('misc.annotationBadges.idempotentTitle') : ''"
    >
      <span v-if="!compact" class="inline-flex items-center gap-1"><UiIcon name="refresh" class="w-4 h-4" /> {{ t('misc.annotationBadges.idempotent') }}</span>
      <UiIcon v-else name="refresh" class="w-4 h-4" :label="t('misc.annotationBadges.idempotent')" />
    </div>

    <!-- Open World -->
    <div
      v-if="annotations?.openWorldHint"
      :class="badgeClasses('secondary')"
      :title="compact ? t('misc.annotationBadges.openWorldTitle') : ''"
    >
      <span v-if="!compact" class="inline-flex items-center gap-1"><UiIcon name="globe" class="w-4 h-4" /> {{ t('misc.annotationBadges.openWorld') }}</span>
      <UiIcon v-else name="globe" class="w-4 h-4" :label="t('misc.annotationBadges.openWorld')" />
    </div>
  </div>
</template>

<script setup lang="ts">
import UiIcon from '@/components/UiIcon.vue'
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import type { ToolAnnotation } from '@/types/api'

const { t } = useI18n()

const props = withDefaults(defineProps<{
  annotations?: ToolAnnotation
  compact?: boolean
}>(), {
  compact: false
})

const hasAnnotations = computed(() => {
  if (!props.annotations) return false
  return (
    props.annotations.title ||
    props.annotations.readOnlyHint ||
    props.annotations.destructiveHint ||
    props.annotations.idempotentHint ||
    props.annotations.openWorldHint
  )
})

const badgeClasses = (variant: 'info' | 'error' | 'neutral' | 'secondary') => {
  const baseClasses = props.compact
    ? 'badge badge-sm cursor-help'
    : 'badge badge-sm'

  switch (variant) {
    case 'info':
      return `${baseClasses} badge-info`
    case 'error':
      return `${baseClasses} badge-error`
    case 'neutral':
      return `${baseClasses} badge-neutral`
    case 'secondary':
      return `${baseClasses} badge-secondary`
    default:
      return baseClasses
  }
}
</script>
