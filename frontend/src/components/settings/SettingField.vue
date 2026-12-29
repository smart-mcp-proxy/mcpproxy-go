<template>
  <h3
    v-if="field.heading"
    class="text-sm font-semibold text-base-content/80 pt-4 pb-1"
    :data-test="headingTestId"
  >{{ field.heading }}</h3>
  <div
    class="flex flex-col sm:flex-row sm:items-center sm:justify-between gap-2 py-3 px-2 -mx-2 border-b border-base-200 last:border-0 rounded transition-colors"
    :class="dirty ? 'bg-warning/5 border-l-2 border-l-warning' : 'border-l-2 border-l-transparent'"
    :data-test="`setting-row-${field.key}`"
  >
    <!-- Label + help + badges -->
    <div class="sm:max-w-md">
      <div class="flex items-center gap-2 flex-wrap">
        <span class="font-medium">{{ field.label }}</span>
        <span v-if="dirty" class="badge badge-warning badge-soft badge-xs" :title="$t('settings.settingField.unsavedChange')">●</span>
        <span
          v-if="modified"
          class="badge badge-info badge-soft badge-xs"
          :title="$t('settings.settingField.modifiedTitle')"
          :data-test="`setting-modified-${field.key}`"
        >{{ $t('settings.settingField.modifiedBadge') }}</span>
        <a
          v-if="docsHref"
          :href="docsHref"
          target="_blank"
          rel="noopener noreferrer"
          class="link link-primary text-xs font-normal"
          :data-test="`setting-docs-${field.key}`"
          :title="$t('settings.settingField.openDocumentation')"
          @click.stop
        >{{ $t('settings.settingField.docsLink') }}</a>
        <span v-if="field.badge" class="badge badge-outline badge-xs" :data-test="`setting-badge-${field.key}`">{{ field.badge }}</span>
        <span v-if="field.restart" class="badge badge-warning badge-soft badge-xs gap-1" :title="$t('settings.settingField.requiresRestart')">
          {{ $t('settings.settingField.restartBadge') }}
        </span>
        <span v-if="field.danger && field.danger.tone !== 'info'" class="badge badge-error badge-soft badge-xs" :title="$t('settings.settingField.sensitiveChange')">
          {{ $t('settings.settingField.sensitiveBadge') }}
        </span>
      </div>
      <!-- Spec 134 FR-051: a short summary that may wrap; the full help is one
           activation away, local to the page (no docs page needed). -->
      <p v-if="field.help" class="text-xs text-base-content/70 mt-0.5" :data-test="`setting-help-${field.key}`">
        <template v-if="!helpIsLong">{{ field.help }}</template>
        <template v-else>
          <span v-if="!helpOpen">{{ helpSummary }}</span>
          <span v-else :id="helpId" :data-test="`setting-help-full-${field.key}`">{{ field.help }}</span>
          <button
            type="button"
            class="link link-primary ml-1 text-xs"
            :aria-expanded="helpOpen ? 'true' : 'false'"
            :aria-controls="helpOpen ? helpId : undefined"
            :data-test="`setting-help-toggle-${field.key}`"
            @click="helpOpen = !helpOpen"
          >{{ helpOpen ? $t('settings.settingField.showLess') : $t('settings.settingField.showFullHelp') }}</button>
        </template>
      </p>
      <!-- Spec 109 FR-044a: the effective value is forced from outside the
           config file (e.g. an environment opt-out); say why and how to unlock. -->
      <p v-if="lock" class="text-xs text-warning mt-0.5" :data-test="`setting-locked-${field.key}`">{{ lock.reason }}</p>
    </div>

    <!-- Control -->
    <div class="shrink-0">
      <!-- toggle -->
      <input
        v-if="field.control === 'toggle'"
        type="checkbox"
        class="toggle toggle-primary"
        :checked="lock ? !!lock.value : !!modelValue"
        :disabled="!!lock"
        :aria-label="field.label"
        :data-test="`setting-toggle-${field.key}`"
        @change="emitVal(($event.target as HTMLInputElement).checked)"
      />

      <!-- select -->
      <select
        v-else-if="field.control === 'select'"
        class="select select-bordered select-sm min-w-[12rem]"
        :value="modelValue ?? ''"
        :disabled="!!lock"
        :aria-label="field.label"
        :data-test="`setting-select-${field.key}`"
        @change="emitVal(($event.target as HTMLSelectElement).value)"
      >
        <option v-for="opt in field.options" :key="opt.value" :value="opt.value">{{ opt.label }}</option>
      </select>

      <!-- number -->
      <div v-else-if="field.control === 'number'" class="flex flex-col items-end">
        <input
          type="number"
          class="input input-bordered input-sm w-32"
          :class="{ 'input-error': validationError }"
          :value="modelValue"
          :min="field.min"
          :max="field.max"
          :step="field.step"
          :disabled="!!lock"
          :aria-label="field.label"
          :data-test="`setting-number-${field.key}`"
          @input="onNumber(($event.target as HTMLInputElement).value)"
        />
        <span v-if="validationError" class="text-error text-xs mt-1" :data-test="`setting-error-${field.key}`">{{ validationError }}</span>
      </div>

      <!-- secret -->
      <template v-else-if="field.control === 'secret'">
        <div class="join">
          <input
            :type="showSecret ? 'text' : 'password'"
            class="input input-bordered input-sm join-item w-56 font-mono"
            :value="modelValue ?? ''"
            :placeholder="field.placeholder"
            :aria-label="field.label"
            :data-test="`setting-secret-${field.key}`"
            @input="emitVal(($event.target as HTMLInputElement).value)"
          />
          <button type="button" class="btn btn-sm join-item" :title="showSecret ? $t('settings.settingField.hide') : $t('settings.settingField.show')" @click="showSecret = !showSecret">
            <UiIcon :name="showSecret ? 'eyeOff' : 'eye'" class="w-4 h-4" />
          </button>
          <button
            type="button"
            class="btn btn-sm join-item"
            :class="{ 'btn-success': copied }"
            :data-test="`setting-copy-${field.key}`"
            :title="copied ? $t('settings.settingField.copied') : $t('settings.settingField.copyToClipboard')"
            :disabled="!modelValue"
            @click="copy"
          >
            <template v-if="copied">✓</template><UiIcon v-else name="copy" class="w-4 h-4" />
          </button>
          <button
            type="button"
            class="btn btn-sm join-item"
            :data-test="`setting-regenerate-${field.key}`"
            :title="$t('settings.settingField.generateNewKey')"
            @click="regenEl?.showModal()"
          >
            ↻
          </button>
        </div>
        <dialog ref="regenEl" class="modal" :data-test="`setting-regenerate-confirm-${field.key}`">
          <div class="modal-box">
            <h3 class="font-bold text-lg">{{ $t('settings.settingField.regenerateTitle', { label: field.label }) }}</h3>
            <i18n-t keypath="settings.settingField.regenerateBody" tag="p" class="text-sm mt-2">
              <template #save><b>{{ saveChangesLabel() }}</b></template>
            </i18n-t>
            <div class="modal-action">
              <button class="btn btn-sm" @click="regenEl?.close()" :data-test="`setting-regenerate-cancel-${field.key}`">{{ $t('common.actions.cancel') }}</button>
              <button class="btn btn-sm btn-primary" @click="confirmRegenerate" :data-test="`setting-regenerate-proceed-${field.key}`">
                {{ $t('settings.settingField.generate') }}
              </button>
            </div>
          </div>
          <form method="dialog" class="modal-backdrop"><button>{{ $t('common.actions.close') }}</button></form>
        </dialog>
      </template>

      <!-- text / duration -->
      <div v-else-if="field.control === 'text' || field.control === 'duration'" class="flex flex-col items-end">
        <div v-if="field.resetDefault != null" class="flex justify-end mb-1">
          <button
            type="button"
            class="btn btn-ghost btn-xs text-base-content/50 hover:text-base-content"
            :data-test="`setting-reset-${field.key}`"
            @click="emitText(field.resetDefault ?? '')"
          >↩ {{ $t('settings.settingField.useDefault') }}</button>
        </div>
        <input
          type="text"
          class="input input-bordered input-sm w-56 font-mono"
          :class="{ 'input-error': validationError }"
          :value="modelValue ?? ''"
          :placeholder="field.placeholder"
          :disabled="!!lock"
          :aria-label="field.label"
          :data-test="`setting-text-${field.key}`"
          @input="emitText(($event.target as HTMLInputElement).value)"
        />
        <!-- FR-036: the value in the box is the raw config value; say which
             source it is. A cleared box is the built-in default (source
             `default`), anything else is the global setting (source `global`). -->
        <span
          v-if="field.effectiveLabel || field.clearWhenBlank"
          class="text-xs text-base-content/50 mt-1"
          :data-test="`setting-source-${field.key}`"
        >{{ !dirty && field.effectiveLabel ? field.effectiveLabel : (modelValue == null || modelValue === '' ? $t('settings.settingField.usingBuiltInDefault') : $t('settings.settingField.setInGlobalConfiguration')) }}</span>
        <span v-if="validationError" class="text-error text-xs mt-1" :data-test="`setting-error-${field.key}`">{{ validationError }}</span>
      </div>

      <!-- textarea (multi-line text, e.g. MCP server instructions) -->
      <div v-else-if="field.control === 'textarea'" class="flex flex-col items-stretch w-full sm:w-96">
        <div v-if="field.resetDefault != null" class="flex justify-end mb-1">
          <button
            type="button"
            class="btn btn-ghost btn-xs text-base-content/50 hover:text-base-content"
            :data-test="`setting-reset-${field.key}`"
            @click="emitText(field.resetDefault ?? '')"
          >↩ {{ $t('settings.settingField.resetToDefault') }}</button>
        </div>
        <textarea
          class="textarea textarea-bordered textarea-sm w-full font-mono leading-snug"
          :class="{ 'textarea-error': validationError }"
          rows="6"
          :value="modelValue ?? ''"
          :placeholder="field.placeholder"
          :aria-label="field.label"
          :data-test="`setting-textarea-${field.key}`"
          @input="emitText(($event.target as HTMLTextAreaElement).value)"
        ></textarea>
        <span v-if="validationError" class="text-error text-xs mt-1" :data-test="`setting-error-${field.key}`">{{ validationError }}</span>
      </div>

      <!-- multiselect (checkbox group) -->
      <div v-else-if="field.control === 'multiselect'" class="flex flex-wrap gap-3 justify-end max-w-xs">
        <label v-for="opt in field.options" :key="opt.value" class="label cursor-pointer gap-1 p-0">
          <input
            type="checkbox"
            class="checkbox checkbox-xs"
            :checked="Array.isArray(modelValue) && modelValue.includes(opt.value)"
            :data-test="`setting-multi-${field.key}-${opt.value}`"
            @change="toggleMulti(opt.value, ($event.target as HTMLInputElement).checked)"
          />
          <span class="text-xs">{{ opt.label }}</span>
        </label>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import UiIcon from '@/components/UiIcon.vue'
import { ref, computed, inject } from 'vue'
import { docsUrl, validateField, saveChangesLabel, CONFIG_FILE_KEYS, type SettingField } from '@/views/settings/fields'

const props = defineProps<{
  field: SettingField
  modelValue: any
  dirty?: boolean
  // Spec 109 FR-044a: when set the control is disabled, shows `value`, and the
  // reason is rendered under the help text. emitVal becomes a no-op.
  lock?: { reason: string; value?: unknown } | null
}>()
const emit = defineEmits<{ (e: 'update:modelValue', v: any): void }>()

// The config file sets this key (any value, even the default); otherwise the
// setting is at its default. Like VS Code's "Modified" marker.
const fileKeys = inject(CONFIG_FILE_KEYS, null)
const modified = computed(() => !!fileKeys?.value.has(props.field.key))

const showSecret = ref(false)
const helpOpen = ref(false)
const helpId = computed(() => `setting-help-full-${props.field.key.replace(/[^a-zA-Z0-9_-]/g, '_')}`)
// Help up to this length is shown whole; longer help is summarised.
const HELP_SHORT = 140
const helpIsLong = computed(() => (props.field.help?.length ?? 0) > HELP_SHORT)
const helpSummary = computed(() => {
  const help = (props.field.help ?? '').trim()
  const first = help.match(/^.*?[.!?](?=\s|$)/)?.[0]
  if (first && first.length <= HELP_SHORT && first.length < help.length) return first
  const cut = help.slice(0, HELP_SHORT - 20)
  return cut.slice(0, Math.max(cut.lastIndexOf(' '), 40)).trimEnd() + '…'
})
const copied = ref(false)
const regenEl = ref<HTMLDialogElement | null>(null)
const docsHref = computed(() => docsUrl(props.field.docs))
const headingTestId = computed(() =>
  'setting-heading-' + String(props.field.heading ?? '').toLowerCase().replace(/[^a-z0-9]+/g, '-')
)

async function copy() {
  const val = props.modelValue
  if (!val) return
  try {
    await navigator.clipboard.writeText(String(val))
  } catch {
    // clipboard API unavailable (e.g. non-secure context) — fall back
    const ta = document.createElement('textarea')
    ta.value = String(val)
    document.body.appendChild(ta)
    ta.select()
    try {
      document.execCommand('copy')
    } catch {
      /* ignore */
    }
    document.body.removeChild(ta)
  }
  copied.value = true
  setTimeout(() => {
    copied.value = false
  }, 1500)
}

function confirmRegenerate() {
  regenEl.value?.close()
  regenerate()
}

// Only surface validation errors for fields the user has actually edited, so a
// pre-existing value (e.g. a short legacy API key) never alarms or blocks
// saving unrelated fields.
const validationError = computed(() => (props.dirty ? validateField(props.field, props.modelValue) : null))

function emitVal(v: any) {
  if (props.lock) return
  emit('update:modelValue', v)
}

// Text/duration input. A blank optional duration is "unset" — emit null
// (reset to the default) rather than "" which the backend can't parse as a
// duration. This mirrors the tri-state contract (nil = default).
function emitText(raw: string) {
  if (props.field.control === 'duration' && props.field.optional && raw.trim() === '') {
    emitVal(null)
    return
  }
  // Empty-means-default: a textarea cleared to only whitespace persists as ""
  // (the backend maps "" → built-in default), never a whitespace-only string.
  if (props.field.control === 'textarea' && raw.trim() === '') {
    emitVal('')
    return
  }
  emitVal(raw)
}

function onNumber(raw: string) {
  if (raw === '') {
    emitVal('')
    return
  }
  emitVal(Number(raw))
}

function toggleMulti(value: string, checked: boolean) {
  const cur = Array.isArray(props.modelValue) ? [...props.modelValue] : []
  const idx = cur.indexOf(value)
  if (checked && idx === -1) cur.push(value)
  if (!checked && idx !== -1) cur.splice(idx, 1)
  emitVal(cur)
}

function regenerate() {
  // 32-byte random hex key — generated client-side; user must save + restart.
  const bytes = new Uint8Array(32)
  crypto.getRandomValues(bytes)
  const hex = Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('')
  showSecret.value = true
  emitVal(hex)
}

defineExpose({ validationError })
</script>
