<template>
  <div class="space-y-2" data-test="rule-ref">
    <p class="text-sm" data-test="rule-ref-reason">{{ refusalReasonText(refusal.reason) }}</p>
    <dl class="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-sm">
      <dt class="font-semibold">Rule</dt>
      <dd class="flex flex-wrap items-center gap-2 min-w-0">
        <code class="text-xs bg-base-200 px-1 rounded break-all" data-test="rule-ref-id">{{ refusal.rule_id }}</code>
        <span class="badge badge-sm badge-outline" data-test="rule-ref-effect">{{ refusal.effect }}</span>
      </dd>
      <dt class="font-semibold">Revision</dt>
      <dd data-test="rule-ref-revision">Policy revision {{ refusal.revision }}</dd>
      <template v-if="refusal.arg_path">
        <dt class="font-semibold">Argument</dt>
        <dd data-test="rule-ref-argument"><code class="text-xs">{{ refusal.arg_path }}</code><template v-if="refusal.matcher_kind"> ({{ refusal.matcher_kind }})</template></dd>
      </template>
    </dl>

    <p v-if="loading" class="text-xs" aria-busy="true"><span class="loading loading-spinner loading-xs" /> Loading the rule&hellip;</p>
    <p v-else-if="missing" class="text-xs opacity-80" role="status" data-test="rule-ref-not-kept">{{ missing }}</p>
    <p v-else-if="loadError" class="text-xs text-error" role="alert" data-test="rule-ref-error">{{ loadError }}</p>
    <template v-else-if="view">
      <p v-if="!view.current" class="text-xs text-warning" role="status" data-test="rule-ref-differs">The current policy differs: this is the rule as it was in revision {{ view.revision }}, when the call was decided.</p>
      <PolicySource
        :source="view.yaml"
        :first-line="view.lines.start || 1"
        :caption="`Rule ${refusal.rule_id} — profile ${refusal.profile}, revision ${view.revision}`"
        test-id="rule-ref-source"
        max-height="max-h-48"
      />
    </template>
    <p v-if="canFix && !refusal.args_complete" class="text-xs opacity-80" data-test="rule-ref-args-incomplete">The stored arguments are not the whole call (masked or cut), so no fix can be computed from them.</p>

    <div class="flex flex-wrap items-center gap-2">
      <router-link class="btn btn-xs btn-outline max-sm:min-h-11" :to="ruleLinkFor(refusal)" data-test="rule-ref-link">Open the rule in profile {{ refusal.profile }}</router-link>
      <button v-if="canFix" type="button" class="btn btn-xs btn-primary" data-test="rule-ref-fix" @click="fixOpen = true">Fix this&hellip;</button>
    </div>
    <FixFromRefusalDialog v-if="canFix" :open="fixOpen" :decision-id="decisionId" @close="fixOpen = false" @applied="onApplied" />
  </div>
</template>

<script setup lang="ts">
import { ref, watch } from 'vue'
import api from '@/services/api'
import type { ApiError } from '@/services/api'
import PolicySource from '@/components/policy/PolicySource.vue'
import FixFromRefusalDialog from '@/components/policy/FixFromRefusalDialog.vue'
import { describeError } from '@/utils/profiles'
import { refusalReasonText, ruleLinkFor } from '@/utils/policyActivity'
import type { ActivityPolicyRule } from '@/types/api'
import type { PolicyRuleView } from '@/types/policy'

// Spec 149 T123 / FR-045: the rule that decided a call (refused it,
// or let it through, FR-045a), as it was in the decision's revision (GET /policy/rules/{profile}/{id}?revision=N), with a
// link to the profile editor at that rule. Rendered only for a row that
// carries `policy_rule` or a `policy_admission` with a rule: a scoped reader that may not see the rule gets no
// reference from the server, so nothing here names it.
const props = withDefaults(defineProps<{ refusal: ActivityPolicyRule; decisionId: string; canFix?: boolean }>(), { canFix: false })
const emit = defineEmits<{ (e: 'applied'): void }>()

const view = ref<PolicyRuleView | null>(null)
const loading = ref(false)
const loadError = ref('')
const missing = ref('')
const fixOpen = ref(false)
let ticket = 0

async function load() {
  const mine = ++ticket
  view.value = null
  loadError.value = ''
  missing.value = ''
  loading.value = true
  const { profile, rule_id: id, revision } = props.refusal
  try {
    const v = await api.getPolicyRule(profile, id, { revision })
    if (mine === ticket) view.value = v
  } catch (err) {
    if (mine !== ticket) return
    const e = err as ApiError
    if (e?.status === 404 && e.code === 'revision_not_kept') missing.value = `Revision ${revision} is no longer stored, so the rule as it was cannot be shown. Open the rule to see the current policy.`
    else if (e?.status === 404) missing.value = `Rule ${id} of profile ${profile} in revision ${revision} cannot be shown here.`
    else loadError.value = describeError(err, 'Could not load the rule')
  } finally {
    if (mine === ticket) loading.value = false
  }
}
watch(() => [props.refusal.profile, props.refusal.rule_id, props.refusal.revision], () => { void load() }, { immediate: true })

function onApplied() {
  emit('applied')
  void load()
}
</script>
