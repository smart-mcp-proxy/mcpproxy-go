<template>
  <section class="space-y-2 rounded-box border border-base-300 p-3" aria-labelledby="profile-try-heading" data-test="profile-try">
    <div class="flex flex-wrap items-center gap-2">
      <h2 id="profile-try-heading" class="font-semibold">{{ t('profiles.tryPanel.title') }}</h2>
      <span class="badge badge-sm" :class="dirty ? 'badge-warning' : 'badge-ghost'" data-test="profile-try-source">{{ dirty ? t('profiles.tryPanel.usesUnsaved') : t('profiles.tryPanel.usesSaved') }}</span>
    </div>
    <p class="text-xs opacity-70">{{ t('profiles.tryPanel.hint') }}</p>
    <form class="flex flex-wrap items-end gap-2" @submit.prevent="run">
      <div class="form-control flex-1 min-w-[12rem]">
        <label class="label py-0" for="profile-try-query"><span class="label-text text-xs font-medium">{{ t('profiles.tryPanel.searchQuery') }}</span></label>
        <input id="profile-try-query" v-model.trim="query" class="input input-bordered input-sm w-full" :placeholder="t('profiles.tryPanel.searchPlaceholder')" data-test="profile-try-query" />
      </div>
      <button type="submit" class="btn btn-sm btn-outline" :disabled="busy || !query" data-test="profile-try-run">
        <span v-if="busy" class="loading loading-spinner loading-xs" />
        {{ t('profiles.tryPanel.try') }}
      </button>
    </form>
    <div aria-live="polite" class="space-y-2" data-test="profile-try-results">
      <p v-if="error" role="alert" class="text-sm text-error">{{ error }}</p>
      <template v-if="result">
        <p class="text-sm" data-test="profile-try-hidden-count">{{ t('profiles.tryPanel.hiddenByProfile', { hidden: result.hidden_by_profile }) }}</p>
        <ul class="text-sm space-y-1" data-test="profile-try-list">
          <li v-for="(row, index) in rows" :key="row.key || index" class="flex flex-col">
            <code class="text-xs">{{ row.key || t('profiles.tryPanel.unnamedTool') }}</code>
            <span v-if="row.description" class="text-xs opacity-70 line-clamp-2">{{ row.description }}</span>
          </li>
          <li v-if="!rows.length" class="opacity-70">{{ t('profiles.tryPanel.noVisibleMatch') }}</li>
        </ul>
        <div v-if="result.hidden.length" data-test="profile-try-hidden">
          <p class="text-xs font-medium">{{ t('profiles.tryPanel.hidden') }}</p>
          <ul class="text-xs space-y-0.5">
            <li v-for="item in result.hidden" :key="`${item.server}:${item.tool}`"><code>{{ item.server }}:{{ item.tool }}</code> &mdash; {{ reasonText(item.reason) }}</li>
          </ul>
          <p v-if="result.hidden_truncated" class="text-xs opacity-70">{{ t('profiles.tryPanel.truncated') }}</p>
        </div>
      </template>
    </div>

    <!-- Spec 149 T122: one tool decision under the profile as it is in the form. -->
    <div v-if="candidate && profileName" class="space-y-2 border-t border-base-300 pt-2" data-test="profile-try-explain">
      <h3 class="text-sm font-semibold">{{ $t('profiles.try.checkOneTool') }}</h3>
      <form class="flex flex-wrap items-end gap-2" @submit.prevent="check">
        <div class="form-control flex-1 min-w-[12rem]">
          <label class="label py-0" for="profile-try-tool"><span class="label-text text-xs font-medium">{{ $t('profiles.try.toolLabel') }}</span></label>
          <input id="profile-try-tool" v-model.trim="tool" class="input input-bordered input-sm w-full font-mono" placeholder="github:create_issue" data-test="profile-try-tool" data-i18n-ignore />
        </div>
        <div class="form-control basis-full">
          <label class="label py-0" for="profile-try-args"><span class="label-text text-xs font-medium">{{ $t('profiles.try.argsLabel') }}</span></label>
          <textarea id="profile-try-args" v-model="argsText" rows="3" class="textarea textarea-bordered textarea-sm w-full font-mono text-xs" placeholder='{"repo": "acme/api"}' aria-describedby="profile-try-args-help" data-test="profile-try-args" data-i18n-ignore />
          <p id="profile-try-args-help" class="text-xs opacity-70 mt-1"><i18n-t keypath="profiles.try.argsHelp" tag="span"><template #code><code>{}</code></template></i18n-t></p>
          <p v-if="argsError" role="alert" class="text-xs text-error" data-test="profile-try-args-error">{{ argsError }}</p>
        </div>
        <button type="submit" class="btn btn-sm btn-outline" :disabled="checking || !tool.includes(':')" data-test="profile-try-check">
          <span v-if="checking" class="loading loading-spinner loading-xs" />
          {{ $t('profiles.try.check') }}
        </button>
      </form>
      <div aria-live="polite" data-test="profile-try-explain-result">
        <p v-if="checkError" role="alert" class="text-sm text-error">{{ checkError }}</p>
        <template v-else-if="explanation">
          <p class="text-sm"><span class="badge badge-sm" :class="explanation.verdict === 'allowed' ? 'badge-success' : 'badge-warning'" data-test="profile-try-verdict">{{ explanation.verdict }}</span> <code class="text-xs">{{ explanation.tool }}</code> <span class="text-xs opacity-70">{{ $t('profiles.try.listing') }}</span></p>
          <p v-if="explanation.decision" class="text-sm" data-test="profile-try-call-decision">{{ checkedWithArgs ? $t('profiles.try.callWithArgs') : $t('profiles.try.callAny') }}: <span class="badge badge-sm" :class="explanation.decision === 'allowed' ? 'badge-success' : explanation.decision === 'refused' ? 'badge-error' : 'badge-ghost'">{{ CALL_DECISION[explanation.decision] ?? explanation.decision }}</span><template v-if="explanation.step && explanation.decision === 'refused'">{{ $t('profiles.try.at') }} {{ explanation.step }}</template></p>
          <p v-if="explanation.reason" class="text-sm" data-test="profile-try-decision">{{ refusalReasonText(explanation.reason) }}</p>
          <p v-if="explanation.rule" class="text-sm" data-test="profile-try-rule">{{ $t('profiles.try.decidingRule') }} <code class="text-xs">{{ explanation.rule.id }}</code> ({{ explanation.rule.effect }})<template v-if="explanation.rule.argument">{{ $t('profiles.try.ruleArgument') }} <code class="text-xs">{{ explanation.rule.argument }}</code><template v-if="explanation.rule.matcher"> ({{ explanation.rule.matcher }})</template></template><template v-if="explanation.revision">{{ $t('profiles.try.ruleRevision') }} {{ explanation.revision }}</template></p>
          <p v-if="explanation.other_matching_rules?.length" class="text-xs opacity-80" data-test="profile-try-others">{{ $t('profiles.try.otherMatchingRules') }} {{ explanation.other_matching_rules.join(', ') }}</p>
          <ul class="text-xs space-y-0.5">
            <li v-for="step in explanation.steps" :key="step.step"><span class="font-medium">{{ step.step }}</span>: {{ step.status }}<template v-if="step.detail"> &mdash; {{ step.detail }}</template></li>
          </ul>
        </template>
      </div>
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import api from '@/services/api'
import { describeError, reasonText, tryHitRow } from '@/utils/profiles'
import type { AccessExplanation, ProfileConfig, TryProfileResponse } from '@/types/api'
import type { PolicyDocument, PolicyExplainFields } from '@/types/policy'
import { refusalReasonText } from '@/utils/policyActivity'
import { unsafeIntegerPaths } from '@/utils/policyRules'

// Spec 108-i I18: Try it posts the CURRENT DRAFT to POST /profiles/try, so an
// operator can see what a change would hide before saving it. `dirty` says
// whether that draft differs from the saved profile (fix-usertest-web T169).
// Spec 149 T122: with the policy document in force, `candidate` is the
// document with the form's edits; "Check one tool" explains one decision
// under it (POST /policy/explain with the candidate while it is unsaved).
const props = defineProps<{ draft: () => ProfileConfig; dirty: boolean; profileName?: string; candidate?: () => PolicyDocument | null }>()
const { t } = useI18n()
const query = ref('')
const busy = ref(false)
const error = ref('')
const result = ref<TryProfileResponse | null>(null)
const rows = computed(() => (result.value?.results ?? []).map(item => tryHitRow(item as Record<string, unknown>)))

const tool = ref('')
const checking = ref(false)
const checkError = ref('')
const explanation = ref<(AccessExplanation & PolicyExplainFields) | null>(null)
const argsText = ref('')
const argsError = ref('')
const checkedWithArgs = ref(false)

// The sample arguments as sent: undefined for an empty field (a listing
// decision), else a JSON object; anything else is refused before sending.
function parseArgs(): { ok: true; value: Record<string, unknown> | undefined } | { ok: false; message?: string } {
  const text = argsText.value.trim()
  if (!text) return { ok: true, value: undefined }
  try {
    const v = JSON.parse(text)
    if (v && typeof v === 'object' && !Array.isArray(v)) {
      // JSON.parse has rounded an integer beyond ±(2^53 − 1): the server
      // would decide a different value than the one typed.
      const unsafe = unsafeIntegerPaths(v)
      if (unsafe.length) return { ok: false, message: t('profiles.try.unsafeNumbers', { numbers: unsafe.join(', ') }) }
      return { ok: true, value: v as Record<string, unknown> }
    }
  } catch { /* reported below */ }
  return { ok: false }
}

const CALL_DECISION: Record<string, string> = { allowed: 'allowed', refused: 'refused', depends_on_arguments: 'depends on the arguments' }
// A verdict is for the form it was checked against: an edit clears it.
let checkTicket = 0
watch(() => {
  try { return JSON.stringify(props.candidate?.() ?? null) } catch { return 'unbuildable' }
}, () => { explanation.value = null; checkTicket++ })
// So is an answer for other sample arguments.
watch(argsText, () => { explanation.value = null; checkTicket++ })

async function check() {
  if (!props.profileName || !props.candidate) return
  const args = parseArgs()
  if (!args.ok) {
    argsError.value = args.message ?? 'Sample arguments must be a JSON object, like {"repo": "acme/api"}.'
    return
  }
  argsError.value = ''
  checking.value = true
  checkError.value = ''
  const mine = ++checkTicket
  try {
    const document = props.dirty ? props.candidate() ?? undefined : undefined
    const body: Parameters<typeof api.explainPolicy>[0] = { subject: `profile:${props.profileName}`, tool: tool.value, document }
    if (args.value !== undefined) body.arguments = args.value
    const answer = await api.explainPolicy(body)
    // An answer for a form edited since is dropped.
    if (mine === checkTicket) { explanation.value = answer; checkedWithArgs.value = args.value !== undefined }
  } catch (err) {
    if (mine !== checkTicket) return
    explanation.value = null
    checkError.value = describeError(err)
  } finally {
    checking.value = false
  }
}

async function run() {
  busy.value = true
  error.value = ''
  try {
    result.value = await api.tryProfile({ profile: props.draft(), query: query.value })
  } catch (err) {
    result.value = null
    error.value = describeError(err)
  } finally {
    busy.value = false
  }
}
</script>
