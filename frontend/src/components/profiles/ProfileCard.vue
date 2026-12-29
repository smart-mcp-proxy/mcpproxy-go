<template>
  <article class="card bg-base-100 border border-base-300" :data-test="`profile-card-${profile.name}`" :aria-labelledby="`profile-card-title-${profile.name}`">
    <div class="card-body p-4 space-y-2">
      <div class="flex items-start justify-between gap-2">
        <div class="min-w-0">
          <h2 :id="`profile-card-title-${profile.name}`" class="card-title text-base truncate">{{ profile.title || profile.name }}</h2>
          <p v-if="profile.title" class="text-xs font-mono opacity-70 truncate">{{ profile.name }}</p>
        </div>
        <span v-if="isAllServers(profile.servers)" class="badge badge-ghost badge-sm shrink-0" :data-test="`profile-all-servers-${profile.name}`" :title="$t('profiles.card.allServersTitle')">{{ $t('profiles.card.allServers') }}</span>
        <span v-if="profile.is_legacy" class="badge badge-ghost badge-sm shrink-0" :data-test="`profile-legacy-${profile.name}`" :title="$t('profiles.card.legacyTitle')">{{ $t('profiles.card.serversOnly') }}</span>
      </div>

      <p class="text-sm" data-test="profile-tier">
        <span class="opacity-70">{{ t('profiles.card.maxTier') }}</span>
        {{ tierPhrase(profile.max_tier, profile.tool_counts) || t('profiles.card.noCap') }}
      </p>
      <dl class="flex flex-wrap gap-x-4 gap-y-1 text-sm" data-test="profile-counts">
        <div class="flex gap-1"><dt class="opacity-70">{{ t('profiles.card.readAllowed') }}</dt><dd>{{ profile.tool_counts.read }}</dd></div>
        <div class="flex gap-1"><dt class="opacity-70">{{ t('profiles.card.writeAllowed') }}</dt><dd>{{ profile.tool_counts.write }}</dd></div>
        <div class="flex gap-1"><dt class="opacity-70">{{ t('profiles.card.destructiveAllowed') }}</dt><dd>{{ profile.tool_counts.destructive }}</dd></div>
      </dl>
      <p v-if="accessCounts?.callable !== undefined" class="text-sm font-medium" data-test="profile-access-counts">{{ t('profiles.card.accessCounts', { callable: accessCounts.callable, held: Math.max(0, accessCounts.visible - accessCounts.callable), hidden: accessCounts.hidden }) }}</p>
      <p v-if="profile.tool_counts.unannotated_hidden > 0" class="text-xs opacity-70" data-test="profile-unannotated">{{ t('profiles.card.unannotatedHidden', { count: profile.tool_counts.unannotated_hidden }) }}</p>

      <!-- used_by is administrator-only: absent, never empty, for anyone else. -->
      <p v-if="profile.used_by" class="text-sm" data-test="profile-used-by">
        <span class="opacity-70">{{ t('profiles.card.usedBy') }}</span>
        {{ ' ' }}{{ usedByText || t('profiles.card.nothingYet') }}
      </p>

      <p class="text-xs opacity-70" data-test="profile-stats">{{ t('profiles.card.stats', { count: profile.calls_24h, blocked: profile.blocked_24h }) }}</p>

      <nav v-if="profileScopeAvailable" class="flex flex-wrap gap-x-3 text-sm" :aria-label="t('profiles.card.linksAria', { profile: profile.title || profile.name })">
        <router-link class="link" :to="scope.linkTo('tools', { profile: profile.name })" data-test="profile-link-tools">{{ t('profiles.card.tools') }}</router-link>
        <router-link class="link" :to="scope.linkTo('activity', { profile: profile.name })" data-test="profile-link-activity">{{ t('profiles.card.activity') }}</router-link>
        <router-link v-if="!tenant" class="link" :to="scope.linkTo('clients', { profile: profile.name })" data-test="profile-link-clients">{{ t('profiles.card.clients') }}</router-link>
        <router-link v-if="!tenant" class="link" :to="scope.linkTo('tokens', { profile: profile.name })" data-test="profile-link-tokens">{{ t('profiles.card.tokens') }}</router-link>
      </nav>

      <div class="card-actions justify-end items-center pt-1">
        <router-link class="btn btn-sm btn-primary" :to="{ name: 'profile-editor', params: { name: profile.name } }" :data-test="`profile-edit-${profile.name}`">{{ tenant ? t('profiles.card.view') : t('profiles.card.edit') }}</router-link>
        <!-- A plain disclosure (not a hidden daisyUI dropdown): nothing of the
             menu is in the DOM, or measured by the contrast sweep, while it is closed. -->
        <div v-if="!tenant" class="relative" @focusout="onFocusOut" @keydown.esc="menuOpen = false">
          <button
            type="button"
            class="btn btn-sm btn-ghost"
            aria-haspopup="menu"
            :aria-expanded="menuOpen ? 'true' : 'false'"
            :aria-label="t('profiles.card.moreActions', { profile: profile.title || profile.name })"
            :data-test="`profile-more-${profile.name}`"
            @click="menuOpen = !menuOpen"
          >&hellip;</button>
          <ul v-if="menuOpen" role="menu" class="absolute right-0 bottom-full mb-1 menu menu-sm bg-base-100 rounded-box border border-base-300 shadow z-[var(--z-dropdown)] w-64 p-1">
            <li role="none"><button type="button" role="menuitem" :data-test="`profile-assign-${profile.name}`" @click="pick('assign')">{{ t('profiles.card.assign') }}</button></li>
            <li role="none"><router-link role="menuitem" :to="{ path: '/clients', query: { tab: 'tokens', create: '1', profile: profile.name } }" :data-test="`profile-create-token-${profile.name}`">{{ t('profiles.card.createToken') }}</router-link></li>
            <li role="none"><button type="button" role="menuitem" class="text-error" :data-test="`profile-delete-${profile.name}`" @click="pick('delete')">{{ t('profiles.card.delete') }}</button></li>
          </ul>
        </div>
      </div>
    </div>
  </article>
</template>

<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { useClientsStore } from '@/stores/clients'
import { isScopeParamAvailable, useScopeQuery } from '@/composables/useScopeQuery'
import { tierPhrase } from '@/utils/profiles'
import { isAllServers } from '@/utils/policyRules'
import type { EffectiveToolsResult, ProfileView } from '@/types/api'

// Spec 108-i I17 / FR-040: one profile on the Profiles page. The four links go
// through Spec 109's link map (`linkTo`), so the profile travels as the
// `profile` URL filter and the target pages read it the same way everywhere.
const props = defineProps<{ profile: ProfileView; tenant?: boolean; accessCounts?: EffectiveToolsResult['counts'] }>()
const emit = defineEmits<{ (e: 'assign'): void; (e: 'delete'): void }>()
const { t } = useI18n()
const scope = useScopeQuery('profiles')
const menuOpen = ref(false)
function onFocusOut(event: FocusEvent) {
  const next = event.relatedTarget as Node | null
  if (!next || !(event.currentTarget as HTMLElement).contains(next)) menuOpen.value = false
}
function pick(action: 'assign' | 'delete') {
  menuOpen.value = false
  if (action === 'assign') emit('assign')
  else emit('delete')
}
const clients = useClientsStore()
const profileScopeAvailable = computed(() => isScopeParamAvailable('profile'))

function clientName(id: string): string { return clients.clients.find(client => client.id === id)?.display_name ?? id }
const usedByText = computed(() => {
  const used = props.profile.used_by
  if (!used) return ''
  const parts: string[] = []
  if (used.clients.length) parts.push(used.clients.map(client => `${clientName(client.id)}${client.mode === 'locked' ? ' \u{1F512}' : ''}`).join(', '))
  if (used.tokens.length) parts.push(t('profiles.card.tokensUsed', { count: used.tokens.length }))
  if (used.anonymous_profile) parts.push(t('profiles.card.anonymousCallers'))
  return parts.join(' · ')
})
</script>
