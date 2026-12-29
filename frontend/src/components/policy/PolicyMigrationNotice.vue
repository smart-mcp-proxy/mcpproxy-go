<template>
  <div v-if="notice && !gone" role="status" class="alert alert-info text-sm block" data-test="policy-migration-notice">
    <p class="font-medium">{{ $t('policy.migrationNotice.moved') }}
      <template v-if="notice.backup"> {{ $t('policy.migrationNotice.backup') }} <code class="break-all">{{ notice.backup }}</code>.</template>
    </p>
    <div class="mt-2 flex flex-wrap gap-2">
      <button type="button" class="btn btn-xs btn-outline" :aria-expanded="sourceOpen ? 'true' : 'false'" data-test="policy-migration-view" @click="toggleSource">
        {{ sourceOpen ? $t('policy.migrationNotice.view') : $t('policy.migrationNotice.viewSource') }}
      </button>
      <router-link class="btn btn-xs btn-outline" :to="{ path: '/profiles', query: { revision: String(notice.revision) } }" data-test="policy-migration-revision">{{ $t('policy.migrationNotice.revision') }}</router-link>
      <button type="button" class="btn btn-xs btn-ghost" :disabled="busy" data-test="policy-migration-dismiss" @click="dismiss">{{ $t('policy.migrationNotice.dismiss') }}</button>
    </div>
    <p v-if="error" role="alert" class="mt-2 text-xs text-error" data-test="policy-migration-error">{{ error }}</p>
    <PolicySource v-if="sourceOpen && sourceText" class="mt-2" :source="sourceText" :caption="sourceCaption" test-id="policy-migration-source" max-height="max-h-64" />
  </div>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import api from '@/services/api'
import PolicySource from './PolicySource.vue'
import type { PolicyHealth } from '@/types/policy'

// The one-time notice after the Spec 149 first-start migration: the profiles
// moved to the policy file, access is unchanged, here is the backup. It shows
// while GET /policy `health.notices` holds `policy_migration` (administrators
// only; the core stops sending it once dismissed).
const props = defineProps<{ health: PolicyHealth | null | undefined }>()
const emit = defineEmits<{ (e: 'dismissed'): void }>()

const notice = computed(() => props.health?.notices?.find((n) => n.id === 'policy_migration') ?? null)
const gone = ref(false)
const busy = ref(false)
const error = ref('')
const sourceOpen = ref(false)
const sourceText = ref('')
const sourceCaption = ref('')

async function toggleSource() {
  sourceOpen.value = !sourceOpen.value
  if (sourceOpen.value && !sourceText.value) {
    try {
      // The revision the notice names, not the head: the caption says which one it is.
      try {
        const rev = await api.getPolicy({ revision: notice.value?.revision })
        sourceText.value = rev.yaml ?? ''
        sourceCaption.value = `policy.yaml — revision ${rev.revision}`
      } catch {
        // Only the last 50 revisions are kept: fall back to the file in force.
        const head = await api.getPolicy()
        sourceText.value = head.yaml ?? ''
        sourceCaption.value = `policy.yaml — revision ${head.revision} (current)`
      }
    } catch (e) {
      error.value = e instanceof Error ? e.message : String(e)
    }
  }
}

async function dismiss() {
  busy.value = true
  error.value = ''
  try {
    await api.dismissPolicyNotice('policy_migration')
    gone.value = true
    emit('dismissed')
  } catch (e) {
    error.value = e instanceof Error ? e.message : String(e)
  } finally {
    busy.value = false
  }
}
</script>
