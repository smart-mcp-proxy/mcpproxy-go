<template>
  <div class="space-y-3" :data-test="`${testPrefix}-form`">
    <div class="flex flex-wrap gap-3">
      <label class="form-control w-48">
        <span class="label-text text-xs font-medium">{{ $t('policy.ruleForm.ruleId') }}</span>
        <input :value="modelValue.id" class="input input-bordered input-sm font-mono" :class="fieldIssues('id').length ? 'input-error' : ''" :disabled="disabled" :data-test="`${testPrefix}-id`" @input="set({ id: value($event) })" />
      </label>
      <fieldset class="form-control">
        <legend class="label-text text-xs font-medium">{{ $t('policy.ruleForm.effect') }}</legend>
        <select :value="modelValue.effect" class="select select-bordered select-sm" :aria-label="'Effect'" :disabled="disabled" :data-test="`${testPrefix}-effect`" @change="set({ effect: value($event) as RuleEffect })">
          <option v-for="e in RULE_EFFECTS" :key="e" :value="e">{{ EFFECT_LABELS[e] }} ({{ e }})</option>
        </select>
      </fieldset>
    </div>
    <p class="text-xs opacity-70" :data-test="`${testPrefix}-effect-help`">{{ EFFECT_HELP[modelValue.effect] }}</p>
    <p v-for="(m, k) in [...fieldIssues('id'), ...fieldIssues('effect')]" :key="`ie${k}`" role="alert" class="text-error text-xs">{{ m }}</p>

    <label class="form-control">
      <span class="label-text text-xs font-medium">{{ $t('policy.ruleForm.description') }}</span>
      <input :value="modelValue.description" class="input input-bordered input-sm" :disabled="disabled" :data-test="`${testPrefix}-description`" @input="set({ description: value($event) })" />
    </label>
    <p v-for="(m, k) in fieldIssues('description')" :key="`id${k}`" role="alert" class="text-error text-xs">{{ m }}</p>

    <fieldset class="space-y-1">
      <legend class="label-text text-xs font-medium">{{ $t('policy.ruleForm.appliesTo') }}</legend>
      <div class="flex flex-wrap gap-3">
        <label class="label cursor-pointer gap-2 py-0"><input type="radio" class="radio radio-xs" value="tools" :checked="modelValue.selector === 'tools'" :name="`${testPrefix}-selector`" :disabled="disabled" :data-test="`${testPrefix}-selector-tools`" @change="set({ selector: 'tools' })" /><span class="label-text text-sm">{{ $t('policy.ruleForm.theseTools') }}</span></label>
        <label class="label cursor-pointer gap-2 py-0"><input type="radio" class="radio radio-xs" value="match" :checked="modelValue.selector === 'match'" :name="`${testPrefix}-selector`" :disabled="disabled" :data-test="`${testPrefix}-selector-match`" @change="set({ selector: 'match' })" /><span class="label-text text-sm">{{ $t('policy.ruleForm.everyToolOfATier') }}</span></label>
      </div>
      <textarea
        v-if="modelValue.selector === 'tools'"
        :value="modelValue.tools"
        rows="2"
        class="textarea textarea-bordered textarea-sm w-full font-mono"
        :placeholder="$t('policy.ruleForm.toolsPlaceholder')"
        :aria-label="$t('policy.ruleForm.toolsAria')"
        :disabled="disabled"
        :data-test="`${testPrefix}-tools`"
        @input="set({ tools: value($event) })"
      />
      <select v-else :value="modelValue.tier" class="select select-bordered select-sm" :aria-label="$t('policy.ruleForm.tier')" :disabled="disabled" :data-test="`${testPrefix}-tier`" @change="set({ tier: value($event) })">
        <option v-for="t in TIERS" :key="t" :value="t">{{ t }}</option>
      </select>
      <p v-for="(m, k) in [...fieldIssues('tools'), ...fieldIssues('match')]" :key="`it${k}`" role="alert" class="text-error text-xs">{{ m }}</p>
    </fieldset>

    <MatcherEditor :model-value="modelValue.args" :disabled="disabled" :errors="argErrors" :test-prefix="testPrefix" @update:model-value="set({ args: $event })" />
    <p v-for="(m, k) in argsGeneral" :key="`ia${k}`" role="alert" class="text-error text-xs" :data-test="`${testPrefix}-args-error`">{{ m }}</p>

    <label class="form-control">
      <span class="label-text text-xs font-medium">{{ $t('policy.ruleForm.condition') }}<abbr :title="$t('policy.ruleForm.celTitle')">{{ $t('policy.ruleForm.celAbbrev') }}</abbr>{{ $t('policy.ruleForm.optional') }}</span>
      <textarea :value="modelValue.when" rows="2" class="textarea textarea-bordered textarea-sm w-full font-mono" :class="fieldIssues('when').length ? 'textarea-error' : ''" :placeholder="$t('policy.ruleForm.whenPlaceholder')" :disabled="disabled" :aria-describedby="`${testPrefix}-when-status`" :data-test="`${testPrefix}-when`" @input="set({ when: value($event) })" />
    </label>
    <p :id="`${testPrefix}-when-status`" class="text-xs" aria-live="polite" :data-test="`${testPrefix}-when-status`">
      <template v-if="!modelValue.when.trim()"><span class="opacity-70">{{ $t('policy.ruleForm.checkedAsYouType') }}</span></template>
      <template v-else-if="validating"><span class="opacity-70">{{ $t('policy.ruleForm.checking') }}</span></template>
      <template v-else-if="fieldIssues('when').length"><span v-for="(m, k) in fieldIssues('when')" :key="k" role="alert" class="text-error block">{{ m }}</span></template>
      <template v-else-if="validated"><span class="text-success">{{ $t('policy.ruleForm.accepted') }}</span></template>
    </p>

    <fieldset v-if="modelValue.effect === 'limit'" class="space-y-1" :data-test="`${testPrefix}-limit`">
      <legend class="label-text text-xs font-medium">{{ $t('policy.ruleForm.limit') }}</legend>
      <div class="flex flex-wrap items-center gap-2">
        <input :value="modelValue.limitValue" inputmode="numeric" class="input input-bordered input-sm w-28" :aria-label="$t('policy.ruleForm.callsAllowed')" :disabled="disabled" :data-test="`${testPrefix}-limit-value`" @input="set({ limitValue: value($event) })" />
        <span class="text-sm">{{ $t('policy.ruleForm.calls') }}</span>
        <select :value="modelValue.limitWindow" class="select select-bordered select-sm" :aria-label="$t('policy.ruleForm.window')" :disabled="disabled" :data-test="`${testPrefix}-limit-window`" @change="set({ limitWindow: value($event) as RuleForm['limitWindow'] })">
          <option value="per_minute">{{ $t('policy.ruleForm.perMinute') }}</option>
          <option value="per_hour">{{ $t('policy.ruleForm.perHour') }}</option>
        </select>
      </div>
      <p v-for="(m, k) in fieldIssues('limit')" :key="`il${k}`" role="alert" class="text-error text-xs">{{ m }}</p>
    </fieldset>

    <div v-if="generalIssues.length" role="alert" class="text-error text-xs space-y-0.5" :data-test="`${testPrefix}-issues`">
      <p v-for="(m, k) in generalIssues" :key="k">{{ m }}</p>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import MatcherEditor from './MatcherEditor.vue'
import { EFFECT_LABELS, RULE_EFFECTS, TIERS, pointerSegments, type FormProblem, type RuleEffect, type RuleForm } from '@/utils/policyRules'
import type { PolicyIssue } from '@/types/policy'

// Spec 149 T117/T118: the form of one rule. Every field of a v1 rule is here,
// `args`, `when` and `limit` included, whatever this build enforces: the
// server's validation message is shown next to the field it names, as is.
const props = withDefaults(defineProps<{
  modelValue: RuleForm
  // Server issues of this rule (JSON pointers into the candidate document).
  issues?: PolicyIssue[]
  // Problems the form found before sending (field: id, args.<n>, limit, …).
  problems?: FormProblem[]
  validating?: boolean
  validated?: boolean
  disabled?: boolean
  testPrefix?: string
}>(), { issues: () => [], problems: () => [], validating: false, validated: false, disabled: false, testPrefix: 'rule' })
const emit = defineEmits<{ (e: 'update:modelValue', form: RuleForm): void }>()

const EFFECT_HELP: Record<RuleEffect, string> = {
  allow: 'Admits the tools, also above the tier cap. With conditions, only calls whose arguments satisfy them are admitted.',
  deny: 'Refuses the tools. With conditions, only calls whose arguments match them are refused.',
  require: 'Calls to these tools are refused unless every condition holds. Needs at least one condition.',
  ask: 'A person confirms each call in the client before it runs.',
  limit: 'Allows at most this many calls in the window; more are refused until the window moves on.',
}

function value(e: Event): string { return (e.target as HTMLInputElement).value }
function set(patch: Partial<RuleForm>) { emit('update:modelValue', { ...props.modelValue, ...patch }) }

// Segment 4 of /profiles/<p>/rules/<i>/<field>/… names the field.
function fieldOf(issue: PolicyIssue): string { return pointerSegments(issue.path)[4] ?? '' }
function fieldIssues(field: string): string[] {
  return [
    ...props.issues.filter(i => fieldOf(i) === field && !(field === 'args' && pointerSegments(i.path)[5])).map(i => i.message),
    ...props.problems.filter(p => p.field === field).map(p => p.message),
  ]
}
const argErrors = computed<Record<number, string[]>>(() => {
  const out: Record<number, string[]> = {}
  const push = (i: number, m: string) => { (out[i] ??= []).push(m) }
  for (const issue of props.issues) {
    const seg = pointerSegments(issue.path)
    if (seg[4] !== 'args' || seg[5] === undefined) continue
    const idx = props.modelValue.args.findIndex(r => r.path.trim() === seg[5])
    if (idx >= 0) push(idx, issue.message)
  }
  for (const p of props.problems) {
    const m = /^args\.(\d+)$/.exec(p.field)
    if (m) push(Number(m[1]), p.message)
  }
  return out
})
const argsGeneral = computed(() => [
  ...fieldIssues('args'),
  // An args issue whose path no row holds any more.
  ...props.issues.filter(i => { const s = pointerSegments(i.path); return s[4] === 'args' && s[5] !== undefined && !props.modelValue.args.some(r => r.path.trim() === s[5]) }).map(i => i.message),
])
const KNOWN = new Set(['id', 'effect', 'description', 'tools', 'match', 'args', 'when', 'limit'])
const generalIssues = computed(() => props.issues.filter(i => !KNOWN.has(fieldOf(i))).map(i => i.message))
</script>
