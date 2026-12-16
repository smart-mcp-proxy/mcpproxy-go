<template>
  <section class="space-y-2 rounded-box border border-base-300 p-3" aria-labelledby="profile-try-heading" data-test="profile-try">
    <div class="flex flex-wrap items-center gap-2">
      <h2 id="profile-try-heading" class="font-semibold">Try it</h2>
      <span class="badge badge-sm" :class="dirty ? 'badge-warning' : 'badge-ghost'" data-test="profile-try-source">{{ dirty ? 'Uses your unsaved edits' : 'Uses the saved profile' }}</span>
    </div>
    <p class="text-xs opacity-70">Runs a real tool search under this profile as it is in the form. Nothing is saved.</p>
    <form class="flex flex-wrap items-end gap-2" @submit.prevent="run">
      <div class="form-control flex-1 min-w-[12rem]">
        <label class="label py-0" for="profile-try-query"><span class="label-text text-xs font-medium">Search query</span></label>
        <input id="profile-try-query" v-model.trim="query" class="input input-bordered input-sm w-full" placeholder="create issue" data-test="profile-try-query" />
      </div>
      <button type="submit" class="btn btn-sm btn-outline" :disabled="busy || !query" data-test="profile-try-run">
        <span v-if="busy" class="loading loading-spinner loading-xs" />
        Try
      </button>
    </form>
    <div aria-live="polite" class="space-y-2" data-test="profile-try-results">
      <p v-if="error" role="alert" class="text-sm text-error">{{ error }}</p>
      <template v-if="result">
        <p class="text-sm" data-test="profile-try-hidden-count">Hidden by profile: {{ result.hidden_by_profile }}</p>
        <ul class="text-sm space-y-1" data-test="profile-try-list">
          <li v-for="(row, index) in rows" :key="row.key || index" class="flex flex-col">
            <code class="text-xs">{{ row.key || '(unnamed tool)' }}</code>
            <span v-if="row.description" class="text-xs opacity-70 line-clamp-2">{{ row.description }}</span>
          </li>
          <li v-if="!rows.length" class="opacity-70">No visible tool matches.</li>
        </ul>
        <div v-if="result.hidden.length" data-test="profile-try-hidden">
          <p class="text-xs font-medium">Hidden</p>
          <ul class="text-xs space-y-0.5">
            <li v-for="item in result.hidden" :key="`${item.server}:${item.tool}`"><code>{{ item.server }}:{{ item.tool }}</code> &mdash; {{ reasonText(item.reason) }}</li>
          </ul>
          <p v-if="result.hidden_truncated" class="text-xs opacity-70">The list is truncated.</p>
        </div>
      </template>
    </div>

    <!-- Spec 149 T122: one tool decision under the profile as it is in the form. -->
    <div v-if="candidate && profileName" class="space-y-2 border-t border-base-300 pt-2" data-test="profile-try-explain">
      <h3 class="text-sm font-semibold">Check one tool</h3>
      <form class="flex flex-wrap items-end gap-2" @submit.prevent="check">
        <div class="form-control flex-1 min-w-[12rem]">
          <label class="label py-0" for="profile-try-tool"><span class="label-text text-xs font-medium">Tool (server:tool)</span></label>
          <input id="profile-try-tool" v-model.trim="tool" class="input input-bordered input-sm w-full font-mono" placeholder="github:create_issue" data-test="profile-try-tool" />
        </div>
        <button type="submit" class="btn btn-sm btn-outline" :disabled="checking || !tool.includes(':')" data-test="profile-try-check">
          <span v-if="checking" class="loading loading-spinner loading-xs" />
          Check
        </button>
      </form>
      <p class="text-xs opacity-70" data-test="profile-try-no-args">Sample arguments cannot be sent yet: this version's explain route takes a tool but no arguments, so argument and CEL conditions are not evaluated here.</p>
      <div aria-live="polite" data-test="profile-try-explain-result">
        <p v-if="checkError" role="alert" class="text-sm text-error">{{ checkError }}</p>
        <template v-else-if="explanation">
          <p class="text-sm"><span class="badge badge-sm" :class="explanation.verdict === 'allowed' ? 'badge-success' : 'badge-warning'" data-test="profile-try-verdict">{{ explanation.verdict }}</span> <code class="text-xs">{{ explanation.tool }}</code></p>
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
import api from '@/services/api'
import { describeError, reasonText, tryHitRow } from '@/utils/profiles'
import type { AccessExplanation, ProfileConfig, TryProfileResponse } from '@/types/api'
import type { PolicyDocument } from '@/types/policy'

// Spec 108-i I18: Try it posts the CURRENT DRAFT to POST /profiles/try, so an
// operator can see what a change would hide before saving it. `dirty` says
// whether that draft differs from the saved profile (fix-usertest-web T169).
// Spec 149 T122: with the policy document in force, `candidate` is the
// document with the form's edits; "Check one tool" explains one decision
// under it (POST /policy/explain with the candidate while it is unsaved).
const props = defineProps<{ draft: () => ProfileConfig; dirty: boolean; profileName?: string; candidate?: () => PolicyDocument | null }>()
const query = ref('')
const busy = ref(false)
const error = ref('')
const result = ref<TryProfileResponse | null>(null)
const rows = computed(() => (result.value?.results ?? []).map(item => tryHitRow(item as Record<string, unknown>)))

const tool = ref('')
const checking = ref(false)
const checkError = ref('')
const explanation = ref<AccessExplanation | null>(null)
// A verdict is for the form it was checked against: an edit clears it.
let checkTicket = 0
watch(() => {
  try { return JSON.stringify(props.candidate?.() ?? null) } catch { return 'unbuildable' }
}, () => { explanation.value = null; checkTicket++ })

async function check() {
  if (!props.profileName || !props.candidate) return
  checking.value = true
  checkError.value = ''
  const mine = ++checkTicket
  try {
    const document = props.dirty ? props.candidate() ?? undefined : undefined
    const answer = await api.explainPolicy({ subject: `profile:${props.profileName}`, tool: tool.value, document })
    // An answer for a form edited since is dropped.
    if (mine === checkTicket) explanation.value = answer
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
