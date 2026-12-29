<template>
  <fieldset class="space-y-2" :data-test="`${testPrefix}-args`">
    <legend class="label-text font-medium">{{ $t('policy.matcherEditor.legend') }}</legend>
    <p class="text-xs opacity-70">{{ $t('policy.matcherEditor.hint') }}</p>
    <p v-if="!modelValue.length" class="text-xs opacity-70" :data-test="`${testPrefix}-args-none`">{{ $t('policy.matcherEditor.none') }}</p>
    <div v-for="(row, i) in modelValue" :key="row.key" class="rounded-lg border border-base-300 p-2 space-y-2" :data-test="`${testPrefix}-arg-${i}`">
      <div class="flex flex-wrap items-end gap-2">
        <label class="form-control w-40">
          <span class="label-text text-xs">{{ $t('policy.matcherEditor.path') }}</span>
          <input :value="row.path" class="input input-bordered input-xs font-mono" :placeholder="$t('policy.matcherEditor.path')" :aria-label="`Argument path ${i + 1}`" :data-test="`${testPrefix}-arg-path-${i}`" @input="update(i, { path: inputValue($event) })" />
        </label>
        <label class="form-control w-44">
          <span class="label-text text-xs">{{ $t('policy.matcherEditor.condition') }}</span>
          <select :value="row.kind" class="select select-bordered select-xs" :aria-label="`Condition kind ${i + 1}`" :data-test="`${testPrefix}-arg-kind-${i}`" @change="changeKind(i, inputValue($event) as MatcherKind)">
            <option v-for="kind in MATCHER_KINDS" :key="kind" :value="kind">{{ matcherLabel(kind) }} ({{ kind }})</option>
          </select>
        </label>
        <label v-if="shape(row) === 'scalar' || shape(row) === 'scalar_list'" class="form-control w-28">
          <span class="label-text text-xs">{{ $t('policy.matcherEditor.valueType') }}</span>
          <select :value="row.valueType" class="select select-bordered select-xs" :aria-label="`Value type ${i + 1}`" :data-test="`${testPrefix}-arg-type-${i}`" @change="changeType(i, inputValue($event) as ScalarType)">
            <option value="string">{{ $t('policy.matcherEditor.typeText') }}</option>
            <option value="number">{{ $t('policy.matcherEditor.typeNumber') }}</option>
            <option value="boolean">{{ $t('policy.matcherEditor.typeBoolean') }}</option>
            <option v-if="shape(row) === 'scalar'" value="null">{{ $t('policy.matcherEditor.typeNull') }}</option>
          </select>
        </label>
        <label class="label cursor-pointer gap-1 py-0">
          <input type="checkbox" class="checkbox checkbox-xs" :checked="row.optional" :data-test="`${testPrefix}-arg-optional-${i}`" @change="update(i, { optional: ($event.target as HTMLInputElement).checked })" />
          <span class="label-text text-xs">{{ $t('policy.matcherEditor.optional') }}</span>
        </label>
        <button type="button" class="btn btn-ghost btn-xs" :aria-label="`Remove condition on ${row.path || 'argument ' + (i + 1)}`" :data-test="`${testPrefix}-arg-remove-${i}`" @click="remove(i)">{{ $t('policy.matcherEditor.remove') }}</button>
      </div>
      <div v-if="shape(row) !== 'boolean' && !(shape(row) === 'scalar' && row.valueType === 'null')">
        <textarea
          v-if="shape(row) === 'scalar_list' || shape(row) === 'string_list'"
          :value="row.value"
          rows="2"
          class="textarea textarea-bordered textarea-xs w-full font-mono"
          :placeholder="shape(row) === 'string_list' ? '/absolute/path, one per line' : 'one value per line'"
          :aria-label="`Values for ${row.path || 'argument ' + (i + 1)}, one per line`"
          :data-test="`${testPrefix}-arg-value-${i}`"
          @input="update(i, { value: inputValue($event) })"
        />
        <select
          v-else-if="shape(row) === 'scalar' && row.valueType === 'boolean'"
          :value="row.value"
          class="select select-bordered select-xs"
          :aria-label="`Value for ${row.path || 'argument ' + (i + 1)}`"
          :data-test="`${testPrefix}-arg-value-${i}`"
          @change="update(i, { value: inputValue($event) })"
        >
          <option value="true">{{ $t('policy.matcherEditor.booleanTrue') }}</option>
          <option value="false">{{ $t('policy.matcherEditor.booleanFalse') }}</option>
        </select>
        <input
          v-else
          :value="row.value"
          type="text"
          :inputmode="shape(row) === 'number' || shape(row) === 'integer' || row.valueType === 'number' ? 'decimal' : undefined"
          class="input input-bordered input-xs w-full font-mono"
          :aria-label="`Value for ${row.path || 'argument ' + (i + 1)}`"
          :data-test="`${testPrefix}-arg-value-${i}`"
          @input="update(i, { value: inputValue($event) })"
        />
      </div>
      <p v-for="(msg, k) in rowErrors(i)" :key="k" role="alert" class="text-error text-xs" :data-test="`${testPrefix}-arg-error-${i}`">{{ msg }}</p>
    </div>
    <button type="button" class="btn btn-outline btn-xs" :disabled="disabled" :data-test="`${testPrefix}-arg-add`" @click="add">{{ $t('policy.matcherEditor.add') }}</button>
  </fieldset>
</template>

<script setup lang="ts">
import { MATCHER_KINDS, MATCHER_KIND_LABELS, matcherShape, nextKey, type MatcherKind, type MatcherRow, type ScalarType } from '@/utils/policyRules'
import { useI18n } from 'vue-i18n'

// Spec 149 T118: one row per argument path, a kind picker over every v1
// matcher kind, the operand, and `optional`. Values are text; the rule form
// turns them into the document's types (and says so when one does not parse).
const props = withDefaults(defineProps<{
  modelValue: MatcherRow[]
  disabled?: boolean
  // Messages per row index (local parse problems and server validation).
  errors?: Record<number, string[]>
  testPrefix?: string
}>(), { disabled: false, errors: () => ({}), testPrefix: 'rule' })
const emit = defineEmits<{ (e: 'update:modelValue', rows: MatcherRow[]): void }>()
const { t } = useI18n()

function matcherLabel(kind: MatcherKind): string { return t(`policy.matcherEditor.kinds.${kind}`) ?? MATCHER_KIND_LABELS[kind] }

function shape(row: MatcherRow) { return matcherShape(row.kind) }
function inputValue(e: Event): string { return (e.target as HTMLInputElement).value }
function rowErrors(i: number): string[] { return props.errors[i] ?? [] }

function update(i: number, patch: Partial<MatcherRow>) {
  emit('update:modelValue', props.modelValue.map((row, k) => (k === i ? { ...row, ...patch } : row)))
}
function changeKind(i: number, kind: MatcherKind) {
  const row = props.modelValue[i]
  const patch: Partial<MatcherRow> = { kind }
  if (matcherShape(kind) === 'boolean') patch.value = 'true'
  else if (matcherShape(row.kind) === 'boolean') patch.value = ''
  if (matcherShape(kind) !== 'scalar' && row.valueType === 'null') patch.valueType = 'string'
  update(i, patch)
}
function changeType(i: number, valueType: ScalarType) {
  const row = props.modelValue[i]
  // A boolean operand starts as true rather than as text no select option shows.
  const value = valueType === 'boolean' && row.value !== 'true' && row.value !== 'false' ? 'true' : row.value
  update(i, { valueType, value })
}
function add() {
  emit('update:modelValue', [...props.modelValue, { key: nextKey('m'), path: '', kind: 'equals', optional: false, value: '', valueType: 'string' }])
}
function remove(i: number) {
  emit('update:modelValue', props.modelValue.filter((_, k) => k !== i))
}
</script>
