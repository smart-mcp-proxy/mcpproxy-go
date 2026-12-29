<template>
  <!-- Language switcher: native <details> dropdown matching Theme menu pattern (Spec 147 D7).
       Keyboard-open, Escape closes and restores focus to summary, every choice is a real button. -->
  <details ref="localeMenu" class="dropdown dropdown-top" data-test="header-locale-menu" @keydown.esc="onLocaleEscape">
    <summary
      class="btn btn-ghost btn-sm font-normal gap-1.5 px-2 list-none"
      :title="t('common.locale.label')"
      :aria-label="t('common.locale.label')"
      data-test="header-locale-trigger"
    >
      <UiIcon name="globe" class="w-4 h-4 shrink-0" />
      <span class="hidden min-[1100px]:inline">{{ localeLabel }}</span>
    </summary>
    <ul class="dropdown-content z-[1] menu flex-nowrap p-2 shadow-2xl bg-base-300 rounded-box w-56 mb-2" :aria-label="t('common.locale.menuLabel')">
      <li class="menu-title">
        <span>{{ t('common.locale.menuLabel') }}</span>
      </li>
      <li v-for="option in localeOptions" :key="option.value">
        <button
          type="button"
          :data-test="`header-locale-option-${option.value}`"
          :aria-current="systemStore.locale === option.value ? 'true' : undefined"
          :class="{ 'active': systemStore.locale === option.value }"
          @click="chooseLocale(option.value)"
        >
          {{ option.label }}
        </button>
      </li>
    </ul>
  </details>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import type { LocalePreference } from '@/i18n/locale'
import { SUPPORTED_LOCALES } from '@/i18n/supported-locales'
import { useI18n } from 'vue-i18n'
import { useSystemStore } from '@/stores/system'
import UiIcon from './UiIcon.vue'

const { t } = useI18n()
const systemStore = useSystemStore()

const localeMenu = ref<HTMLDetailsElement | null>(null)

function closeMenu(menu: HTMLDetailsElement | null, returnFocus = false) {
  if (!menu?.open) return
  menu.open = false
  if (returnFocus) menu.querySelector<HTMLElement>('summary')?.focus()
}

function onLocaleEscape(event: KeyboardEvent) {
  if (!localeMenu.value?.open) return
  event.stopPropagation()
  closeMenu(localeMenu.value, true)
}

async function chooseLocale(preference: LocalePreference) {
  closeMenu(localeMenu.value, true)
  await systemStore.setLocale(preference)
}

const localeOptions = computed<{ value: LocalePreference; label: string }[]>(() => [
  { value: 'auto', label: t('common.locale.auto') },
  ...SUPPORTED_LOCALES.map(({ code, nativeName }) => ({ value: code, label: nativeName })),
])

const localeLabel = computed(() => {
  const opt = localeOptions.value.find(o => o.value === systemStore.locale)
  return opt?.label ?? t('common.locale.auto')
})
</script>
