<template>
  <div class="space-y-6" data-test="profiles-page">
    <div class="flex flex-wrap items-start justify-between gap-4">
      <div>
        <h1 class="text-3xl font-bold">{{ t('profiles.profilesPage.title') }}</h1>
        <p class="text-base-content/70 mt-1">{{ t('profiles.profilesPage.subtitle') }}</p>
      </div>
      <button v-if="!tenant" type="button" class="btn btn-primary" data-test="profiles-add" @click="createOpen = true">{{ t('profiles.profilesPage.addProfile') }}</button>
    </div>

    <PolicyHealthBanner v-if="!tenant" :health="policy?.health" />
    <PolicyMigrationNotice v-if="!tenant" :health="policy?.health" @dismissed="loadPolicy" />

    <div v-if="store.error" role="alert" class="alert alert-error" data-test="profiles-error">
      <span>{{ errorText }}</span>
      <button type="button" class="btn btn-sm" data-test="profiles-retry" @click="store.fetchProfiles()">{{ t('common.actions.retry') }}</button>
    </div>

    <div v-else-if="store.loading && !store.loaded" class="grid gap-4 grid-cols-1 min-[768px]:grid-cols-2 min-[1280px]:grid-cols-3" aria-busy="true" data-test="profiles-skeleton">
      <div v-for="n in 3" :key="n" class="skeleton h-44 w-full" />
    </div>

    <div v-else class="grid gap-4 grid-cols-1 min-[768px]:grid-cols-2 min-[1280px]:grid-cols-3" data-test="profiles-grid">
      <!-- The All servers card is the default everything falls back to. -->
      <article class="card bg-base-100 border border-base-300" data-test="profile-card-all-servers" aria-labelledby="profile-card-title-all-servers">
        <div class="card-body p-4 space-y-2">
          <h2 id="profile-card-title-all-servers" class="card-title text-base">{{ t('profiles.profilesPage.allServers.title') }}</h2>
          <p class="text-sm">{{ t('profiles.profilesPage.allServers.description') }}</p>
          <p class="text-sm" data-test="profile-anonymous-status">
            <span class="opacity-70">{{ t('profiles.profilesPage.allServers.anonymousCallers') }}</span>
            {{ store.anonymousProfile ? profileTitle(store.anonymousProfile) : t('profiles.profilesPage.allServers.unconfined') }}
            <router-link v-if="!tenant" class="link ml-1" :to="{ path: '/settings', query: { tab: 'security', focus: 'anonymous_profile' } }" data-test="profile-anonymous-link">{{ t('profiles.profilesPage.allServers.changeInSettings') }}</router-link>
          </p>
        </div>
      </article>

      <ProfileCard
        v-for="profile in store.profiles"
        :key="profile.name"
        :profile="profile"
        :access-counts="accessCounts[profile.name]"
        :tenant="tenant"
        @assign="assignTo = profile.name"
        @delete="deleting = profile"
      />

      <div v-if="!store.profiles.length" class="card bg-base-100 border border-dashed border-base-300" data-test="profiles-empty">
        <div class="card-body p-4 space-y-2">
          <p class="text-sm">{{ t('profiles.profilesPage.empty.text') }}</p>
          <button v-if="!tenant" type="button" class="btn btn-primary btn-sm self-start" data-test="profiles-create-empty" @click="createOpen = true">{{ t('profiles.profilesPage.empty.create') }}</button>
        </div>
      </div>
    </div>

    <!-- Spec 149 FR-043: proposals and the revision history (administrators, policy in force). -->
    <template v-if="!tenant && policy">
      <!-- A proposal can exist before the first revision (it waits for approval). -->
      <ProposalsPanel :head="policy.revision" :refresh-key="policyRefresh" :open-proposal="linkedProposal" @changed="loadPolicy" />
      <RevisionHistory v-if="policy.revision" :head="policy.revision" :head-document="policy.document ?? null" :refresh-key="policyRefresh" :open-revision="linkedRevision" @changed="loadPolicy" />
    </template>

    <ProfileCreateDialog :open="createOpen" @close="createOpen = false" @created="onCreated" />
    <AssignClientDialog :open="!!assignTo" :profile-name="assignTo" @close="assignTo = ''" @assigned="store.fetchProfiles()" />
    <ProfileDeleteDialog v-if="deleting" :open="true" :profile="deleting" @close="deleting = null" @deleted="onDeleted" />
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import ProfileCard from '@/components/profiles/ProfileCard.vue'
import ProfileCreateDialog from '@/components/profiles/ProfileCreateDialog.vue'
import ProfileDeleteDialog from '@/components/profiles/ProfileDeleteDialog.vue'
import AssignClientDialog from '@/components/profiles/AssignClientDialog.vue'
import PolicyMigrationNotice from '@/components/policy/PolicyMigrationNotice.vue'
import PolicyHealthBanner from '@/components/policy/PolicyHealthBanner.vue'
import ProposalsPanel from '@/components/policy/ProposalsPanel.vue'
import RevisionHistory from '@/components/policy/RevisionHistory.vue'
import { POLICY_CHANGED_EVENT, POLICY_PROPOSAL_EVENT } from '@/utils/policyEvents'
import type { PolicyDocumentData } from '@/types/policy'
import { useAuthStore } from '@/stores/auth'
import { useProfilesStore } from '@/stores/profiles'
import { useClientsStore } from '@/stores/clients'
import api from '@/services/api'
import type { EffectiveToolsResult, ProfileView } from '@/types/api'

// Spec 108-i I17 / FR-040: the Profiles page. A server-edition tenant sees the
// profiles it can reach, read only and without `used_by`.
const route = useRoute()
const router = useRouter()
const { t } = useI18n()
// Spec 149 T124: an Activity policy_change row links here with ?revision=N
// (that revision's diff) or ?proposal=<id> (its review).
const linkedRevision = computed(() => {
  const n = Number(typeof route.query.revision === 'string' ? route.query.revision : '')
  return Number.isInteger(n) && n > 0 ? n : 0
})
const linkedProposal = computed(() => (typeof route.query.proposal === 'string' ? route.query.proposal : ''))
const auth = useAuthStore()
const store = useProfilesStore()
const clients = useClientsStore()
const tenant = computed(() => auth.principalKind === 'tenant')
const createOpen = ref(false)
const assignTo = ref('')
const deleting = ref<ProfileView | null>(null)
const accessCounts = ref<Record<string, EffectiveToolsResult['counts']>>({})
let countsGeneration = 0
let countsRefreshTimer: ReturnType<typeof setTimeout> | null = null
// Use the same live access projection as the profile preview. A profile's tier
// counts describe policy permission, and cannot tell whether its tools are callable.
async function refreshAccessCounts() {
  const generation = ++countsGeneration
  if (tenant.value) { accessCounts.value = {}; return } // callable/by_reason are administrator-only
  const names = store.profiles.map(p => p.name)
  const results = await Promise.allSettled(names.map(name => api.getProfileEffectiveTools(name)))
  if (generation !== countsGeneration) return
  const next: Record<string, EffectiveToolsResult['counts']> = {}
  results.forEach((result, i) => {
    if (result.status === 'fulfilled') next[names[i]] = result.value.counts
  })
  accessCounts.value = next
}
watch([() => store.profiles, tenant], () => { void refreshAccessCounts() })
function scheduleAccessCountsRefresh() {
  if (countsRefreshTimer) clearTimeout(countsRefreshTimer)
  countsRefreshTimer = setTimeout(() => { countsRefreshTimer = null; void refreshAccessCounts() }, 150)
}

// Spec 149: the policy document's head, health and the panels that hang off it.
// A failure (no administrator, an older core) shows none of them.
const policy = ref<PolicyDocumentData | null>(null)
const policyRefresh = ref(0)
let policyTicket = 0
async function loadPolicy() {
  const mine = ++policyTicket
  if (tenant.value) { policy.value = null; return }
  try {
    const data = await api.getPolicy()
    if (mine === policyTicket) { policy.value = data; policyRefresh.value++ }
  } catch {
    if (mine === policyTicket) policy.value = null
  }
}
function onPolicyEvent() {
  void loadPolicy()
  void store.fetchProfiles()
}

const errorText = computed(() => {
  if (store.errorStatus === 503) return t('profiles.profilesPage.errors.evaluationUnavailable')
  return store.error ?? t('profiles.profilesPage.errors.loadFailed')
})

function profileTitle(name: string): string { return store.titleFor(name) }

// "+ Add -> Profile" (and the palette) arrive as /profiles?create=1. Open the
// dialog, then drop `create` so a reload or Back does not reopen it - the same
// pattern as the token dialog.
function consumeCreateParam() {
  if (route.query.create !== '1') return
  if (!tenant.value) createOpen.value = true
  const { create: _create, ...rest } = route.query
  void router.replace({ query: rest })
}
watch(() => route.query.create, consumeCreateParam)

function onCreated(name: string) {
  createOpen.value = false
  void store.fetchProfiles()
  void router.push({ name: 'profile-editor', params: { name } })
}

function onDeleted() {
  deleting.value = null
  void store.fetchProfiles()
  void clients.refreshPresence()
}

onMounted(() => {
  consumeCreateParam()
  void store.fetchProfiles()
  // Who uses a profile (client names) comes from the clients store.
  if (!tenant.value && (!clients.allClients.length || clients.stale)) void clients.refreshPresence()
  window.addEventListener('mcpproxy:servers-changed', scheduleAccessCountsRefresh)
  window.addEventListener(POLICY_CHANGED_EVENT, onPolicyEvent)
  window.addEventListener(POLICY_PROPOSAL_EVENT, onPolicyEvent)
  void loadPolicy()
})
onUnmounted(() => {
  countsGeneration++
  if (countsRefreshTimer) clearTimeout(countsRefreshTimer)
  window.removeEventListener('mcpproxy:servers-changed', scheduleAccessCountsRefresh)
  window.removeEventListener(POLICY_CHANGED_EVENT, onPolicyEvent)
  window.removeEventListener(POLICY_PROPOSAL_EVENT, onPolicyEvent)
  policyTicket++
})
</script>
