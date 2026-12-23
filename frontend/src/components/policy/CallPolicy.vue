<template>
  <div data-test="call-policy">
    <RuleReference v-if="rule" :key="activity.id" :refusal="rule" :decision-id="activity.id" />
    <div v-else-if="admission" class="space-y-2">
      <p class="text-sm" data-test="call-policy-tier">{{ tierAdmissionText(admission) }}</p>
      <p class="text-sm" data-test="call-policy-revision">Policy revision {{ admission.revision }}</p>
      <router-link class="btn btn-xs btn-outline max-sm:min-h-11" :to="profileEditorLink(admission.profile)" data-test="call-policy-profile">Open profile {{ admission.profile }}</router-link>
    </div>
    <p v-else-if="activity.profile" class="text-sm text-base-content/70" data-test="call-policy-none">
      No policy decision is recorded on this row. Either the call was not sent to the server, an older version of MCPProxy wrote the row, or the rule is outside your access.
    </p>
    <p v-else class="text-sm text-base-content/70" data-test="call-policy-none">
      No profile is recorded for this call, or you may not see it. Without a profile, MCPProxy checks no policy rule.
    </p>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import RuleReference from '@/components/policy/RuleReference.vue'
import { callPolicyRef, tierAdmissionText } from '@/utils/policyActivity'
import { profileEditorLink } from '@/utils/profileRoute'
import type { ActivityRecord } from '@/types/api'

// Spec 149 FR-045a / Spec 124 FR-062a: what the policy decided for one call:
// the rule that let it through or refused it, or the tier when no allow rule
// decided. Read-only: "Fix this" belongs to the Activity drawer of a refusal.
const props = defineProps<{ activity: ActivityRecord }>()

const admission = computed(() => props.activity.policy_admission)
const rule = computed(() => callPolicyRef(props.activity))
</script>
