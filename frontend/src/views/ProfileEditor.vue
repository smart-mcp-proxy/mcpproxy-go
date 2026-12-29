<template>
  <div ref="rootEl" class="space-y-4" data-test="profile-editor">
    <router-link class="link text-sm" :to="{ name: 'profiles' }" data-test="profile-editor-back">{{ t('profiles.editor.back') }}</router-link>

    <!-- Spec 149 T123: opened from a refusal's rule link at an older revision
         (also when the profile is no longer in the policy). -->
    <div v-if="linkedRule && linkedOlder" role="status" class="rounded-box border border-base-300 p-3 space-y-2 text-sm" data-test="policy-rule-link-older">
      <p v-if="linkedOlder.loading" aria-busy="true"><span class="loading loading-spinner loading-xs" /> {{ $t('profiles.editor.linkingRule', { rule: linkedRule, revision: linkedRevision }) }}</p>
      <p v-else-if="linkedOlder.error">{{ linkedOlder.error }}</p>
      <template v-else-if="linkedOlder.view">
        <p><i18n-t keypath="profiles.editor.followedLink" tag="span" :revision="linkedOlder.view.revision"><template #rule><code class="text-xs">{{ linkedRule }}</code></template></i18n-t><span v-if="linkedOlder.view.current">{{ $t('profiles.editor.linkedSame', { revision: policyData?.revision }) }}</span><span v-else-if="policyData?.revision">{{ $t('profiles.editor.linkedDiffers', { revision: policyData?.revision }) }}</span><span v-else>{{ $t('profiles.editor.linkedDiffersPlain') }}</span></p>
        <PolicySource :source="linkedOlder.view.yaml" :first-line="linkedOlder.view.lines.start || 1" :caption="`policy.yaml — revision ${linkedOlder.view.revision}`" test-id="policy-rule-link-older-source" max-height="max-h-48" />
      </template>
    </div>
    <div v-if="loading && !saved" class="space-y-3" aria-busy="true" data-test="profile-editor-skeleton">
      <div class="skeleton h-8 w-64" /><div class="skeleton h-48 w-full" />
    </div>

    <div v-else-if="notFound" role="alert" class="alert alert-warning" data-test="profile-editor-not-found">
      <span>{{ t('profiles.editor.notFound') }}</span>
      <router-link class="btn btn-sm" :to="{ name: 'profiles' }">{{ t('profiles.editor.backToProfiles') }}</router-link>
    </div>

    <div v-else-if="loadError" role="alert" class="alert alert-error" data-test="profile-editor-error">
      <span>{{ loadError }}</span>
      <button type="button" class="btn btn-sm" @click="load()">{{ t('common.actions.retry') }}</button>
    </div>

    <template v-else-if="saved">
      <div class="flex flex-wrap items-start justify-between gap-3">
        <div class="min-w-0">
          <h1 class="text-3xl font-bold truncate">{{ saved.title || saved.name }}</h1>
          <p class="text-xs font-mono opacity-70">{{ saved.name }}</p>
        </div>
        <div v-if="canEdit" class="flex gap-2">
          <button type="button" class="btn btn-sm btn-outline" data-test="profile-rename" @click="renameOpen = true">{{ t('profiles.editor.rename') }}</button>
          <button type="button" class="btn btn-sm btn-outline btn-error" data-test="profile-delete" @click="deleteOpen = true">{{ t('profiles.editor.delete') }}</button>
        </div>
      </div>

      <div v-if="changedElsewhere" role="status" class="alert alert-info text-sm" data-test="profile-changed-elsewhere">
        <span>{{ t('profiles.editor.changedElsewhere') }}</span>
        <button type="button" class="btn btn-sm" data-test="profile-reload" @click="reloadFromServer">{{ t('profiles.editor.reload') }}</button>
      </div>
      <div v-if="focusServerMissing" role="status" class="alert alert-warning text-sm" data-test="profile-focus-add-server">
        <span>{{ t('profiles.editor.focusMissing', { server: focusServerMissing, focus: route.query.focus }) }}</span>
        <button v-if="canEdit" type="button" class="btn btn-sm" @click="addServer(focusServerMissing)">{{ t('profiles.editor.addServer', { server: focusServerMissing }) }}</button>
      </div>
      <p class="sr-only" aria-live="polite" data-test="profile-focus-announce">{{ announcement }}</p>
      <div v-for="warning in warnings" :key="warning" role="status" class="alert alert-warning text-sm" data-test="profile-warning">{{ warning }}</div>

      <div class="grid grid-cols-1 min-[1280px]:grid-cols-2 gap-6 items-start">
        <!-- Left: the form. -->
        <form id="profile-edit-form" class="space-y-5" data-test="profile-form" @submit.prevent="save">
          <fieldset :disabled="!canEdit" class="space-y-5">
            <div class="form-control">
              <label class="label" for="profile-title"><span class="label-text font-medium">{{ t('profiles.editor.title') }}</span><span class="label-text-alt text-base-content/80">{{ draft.title.length }} / 80</span></label>
              <input id="profile-title" v-model="draft.title" maxlength="80" class="input input-bordered input-sm w-full" :class="fieldErrors.title && 'input-error'" data-test="profile-title" />
              <span v-if="fieldErrors.title" class="text-error text-xs mt-1">{{ fieldErrors.title }}</span>
            </div>
            <div class="form-control">
              <label class="label" for="profile-description"><span class="label-text font-medium">{{ t('profiles.editor.description') }}</span><span class="label-text-alt text-base-content/80">{{ draft.description.length }} / 500</span></label>
              <textarea id="profile-description" v-model="draft.description" maxlength="500" rows="2" class="textarea textarea-bordered w-full" :class="fieldErrors.description && 'textarea-error'" data-test="profile-description" />
              <span v-if="fieldErrors.description" class="text-error text-xs mt-1">{{ fieldErrors.description }}</span>
            </div>

            <fieldset class="form-control" :class="fieldErrors.servers && 'border border-error rounded p-2'" data-test="profile-servers">
              <legend class="label-text font-medium mb-1">{{ $t('profiles.editor.servers') }}</legend>
              <!-- Issue #2315: every server, present and future, as servers: ["*"]. -->
              <label class="flex items-center gap-2 cursor-pointer px-1 mb-1">
                <input v-model="allServers" type="checkbox" class="checkbox checkbox-sm checkbox-primary" data-test="profile-servers-all" />
                <span class="text-sm font-medium">{{ $t('profiles.card.allServers') }}</span>
                <span class="text-xs opacity-70">{{ $t('profiles.card.allServersHint') }}</span>
              </label>
              <p v-if="allServers" class="text-xs opacity-70 px-1" data-test="profile-servers-all-note">{{ $t('profiles.editor.allServersNote') }}</p>
              <div v-else class="max-h-44 overflow-y-auto space-y-1 border border-base-300 rounded-lg p-2">
                <p v-if="!serverChoices.length" class="text-sm opacity-70 text-center py-1">{{ $t('profiles.editor.noServers') }}</p>
                <label v-for="choice in serverChoices" :key="choice.name" class="flex items-center gap-2 cursor-pointer px-1">
                  <input v-model="draft.servers" type="checkbox" class="checkbox checkbox-sm" :value="choice.name" :data-test="`profile-server-${choice.name}`" />
                  <span class="text-sm">{{ choice.name }}</span>
                  <span v-if="choice.unknown" class="badge badge-warning badge-xs" :data-test="`profile-server-unknown-${choice.name}`">{{ t('profiles.editor.unknownServer') }}</span>
                </label>
              </div>
              <span v-if="fieldErrors.servers" class="text-error text-xs mt-1">{{ fieldErrors.servers }}</span>
            </fieldset>

            <fieldset class="form-control" data-test="profile-max-tier">
              <legend class="label-text font-medium mb-1">{{ t('profiles.editor.maxToolTier') }}</legend>
              <div class="join flex-wrap" role="radiogroup" :aria-label="t('profiles.editor.maxToolTier')">
                <label v-for="option in MAX_TIER_OPTIONS" :key="option.value || 'none'" class="join-item btn btn-sm" :class="draft.max_tier === option.value ? 'btn-primary' : 'btn-outline'">
                  <input v-model="draft.max_tier" type="radio" class="sr-only" :value="option.value" name="max-tier" :data-test="`profile-tier-${option.value || 'none'}`" />
                  {{ option.label }}
                </label>
              </div>
              <span v-if="fieldErrors.max_tier" class="text-error text-xs mt-1">{{ fieldErrors.max_tier }}</span>
              <!-- Spec 115 UI-003: what the saved profile actually admits, exceptions included. -->
              <span v-if="saved.max_tier" class="text-xs opacity-70 mt-1" data-test="profile-tier-summary">{{ t('profiles.editor.savedTier', { tier: tierPhrase(saved.max_tier, saved.tool_counts) }) }}</span>
            </fieldset>

            <fieldset class="form-control" data-test="profile-unannotated">
              <legend class="label-text font-medium mb-1">{{ t('profiles.editor.unannotatedTools') }}</legend>
              <div class="flex flex-wrap gap-3">
                <label v-for="option in unannotatedChoices" :key="option.value || 'default'" class="label cursor-pointer gap-2 py-0">
                  <input v-model="draft.unannotated" type="radio" class="radio radio-sm" :value="option.value" name="unannotated" :data-test="`profile-unannotated-${option.value || 'default'}`" />
                  <span class="label-text">{{ option.label }}</span>
                </label>
              </div>
              <span v-if="fieldErrors.unannotated" class="text-error text-xs mt-1">{{ fieldErrors.unannotated }}</span>
            </fieldset>

            <fieldset class="form-control" data-test="profile-code-execution">
              <legend class="label-text font-medium mb-1">{{ t('profiles.editor.codeExecution') }}</legend>
              <div class="flex flex-wrap gap-3">
                <label v-for="option in tristate('code execution', saved.effective_code_execution, saved.code_execution)" :key="option.value" class="label cursor-pointer gap-2 py-0">
                  <input v-model="draft.code_execution" type="radio" class="radio radio-sm" :value="option.value" name="code-execution" :data-test="`profile-code-execution-${option.value}`" />
                  <span class="label-text">{{ option.label }}</span>
                </label>
              </div>
              <span v-if="fieldErrors.code_execution" class="text-error text-xs mt-1">{{ fieldErrors.code_execution }}</span>
            </fieldset>

            <fieldset class="form-control" data-test="profile-management-tools">
              <legend class="label-text font-medium mb-1">{{ t('profiles.editor.managementTools') }}</legend>
              <div class="flex flex-wrap gap-3">
                <label v-for="option in tristate('management tools')" :key="option.value" class="label cursor-pointer gap-2 py-0">
                  <input v-model="draft.management_tools" type="radio" class="radio radio-sm" :value="option.value" name="management-tools" :data-test="`profile-management-tools-${option.value}`" />
                  <span class="label-text">{{ option.label }}</span>
                </label>
              </div>
              <span class="text-xs opacity-70 mt-1">{{ t('profiles.editor.managementToolsHint') }}</span>
              <span v-if="fieldErrors.management_tools" class="text-error text-xs mt-1">{{ fieldErrors.management_tools }}</span>
            </fieldset>

            <fieldset class="form-control" data-test="profile-response-limit">
              <legend class="label-text font-medium mb-1">{{ t('profiles.editor.responseLimit') }}</legend>
              <div class="flex flex-wrap gap-3">
                <label class="label cursor-pointer gap-2 py-0"><input v-model="draft.response_limit_mode" type="radio" class="radio radio-sm" value="inherit" name="response-limit-mode" data-test="profile-response-limit-inherit" /><span class="label-text">{{ t('profiles.editor.inherit') }}</span></label>
                <label class="label cursor-pointer gap-2 py-0"><input v-model="draft.response_limit_mode" type="radio" class="radio radio-sm" value="none" name="response-limit-mode" data-test="profile-response-limit-none" /><span class="label-text">{{ t('profiles.editor.noLimit') }}</span></label>
                <label class="label cursor-pointer gap-2 py-0"><input v-model="draft.response_limit_mode" type="radio" class="radio radio-sm" value="custom" name="response-limit-mode" data-test="profile-response-limit-custom" /><span class="label-text">{{ t('profiles.editor.custom') }}</span></label>
              </div>
              <label v-if="draft.response_limit_mode === 'custom'" class="flex items-center gap-2 mt-1">
                <input v-model.number="draft.response_limit" type="number" min="1" step="1" class="input input-bordered input-sm w-40" :aria-label="t('profiles.editor.responseLimitAria')" :aria-invalid="fieldErrors.tool_response_limit ? 'true' : undefined" :aria-describedby="fieldErrors.tool_response_limit ? 'profile-response-limit-error' : undefined" data-test="profile-response-limit-value" />
                <span class="text-sm opacity-70">{{ t('profiles.editor.characters') }}</span>
              </label>
              <span class="text-xs opacity-70 mt-1">{{ t('profiles.editor.responseLimitHint') }}</span>
              <span v-if="fieldErrors.tool_response_limit" id="profile-response-limit-error" role="alert" class="text-error text-xs mt-1">{{ fieldErrors.tool_response_limit }}</span>
            </fieldset>

            <fieldset class="form-control" data-test="profile-allow-remote">
              <legend class="label-text font-medium mb-1">{{ t('profiles.editor.remoteAccess') }}</legend>
              <label class="label cursor-pointer justify-start gap-2 py-0">
                <input v-model="draft.allow_remote" type="checkbox" class="checkbox checkbox-sm" data-test="profile-allow-remote-input" @change="onRemoteToggle" />
                <span class="label-text">{{ t('profiles.editor.allowRemote') }}</span>
              </label>
              <span class="text-xs opacity-70 mt-1">{{ t('profiles.editor.remoteHint') }}</span>
              <span v-if="fieldErrors.allow_remote" role="alert" class="text-error text-xs mt-1" data-test="profile-allow-remote-error">{{ fieldErrors.allow_remote }}</span>
            </fieldset>

            <fieldset class="form-control" data-test="profile-switchable">
              <legend class="label-text font-medium mb-1">{{ t('profiles.editor.switchTo') }}</legend>
              <div class="flex flex-wrap gap-3 mb-1">
                <label class="label cursor-pointer gap-2 py-0"><input v-model="draft.switch_mode" type="radio" class="radio radio-sm" value="unset" name="switch-mode" data-test="profile-switch-unset" /><span class="label-text">{{ t('profiles.editor.switchUnset') }}</span></label>
                <label class="label cursor-pointer gap-2 py-0"><input v-model="draft.switch_mode" type="radio" class="radio radio-sm" value="none" name="switch-mode" data-test="profile-switch-none" /><span class="label-text">{{ t('profiles.editor.switchNone') }}</span></label>
                <label class="label cursor-pointer gap-2 py-0"><input v-model="draft.switch_mode" type="radio" class="radio radio-sm" value="list" name="switch-mode" data-test="profile-switch-list" /><span class="label-text">{{ t('profiles.editor.switchList') }}</span></label>
              </div>
              <div v-if="draft.switch_mode === 'list'" class="space-y-1 border border-base-300 rounded-lg p-2">
                <p v-if="!otherProfiles.length" class="text-sm opacity-70">{{ t('profiles.editor.noOtherProfiles') }}</p>
                <label v-for="other in otherProfiles" :key="other.name" class="flex items-center gap-2 cursor-pointer px-1">
                  <input v-model="draft.switchable_to" type="checkbox" class="checkbox checkbox-sm" :value="other.name" :data-test="`profile-switch-${other.name}`" />
                  <span class="text-sm">{{ other.title || other.name }}</span>
                </label>
              </div>
              <span v-if="fieldErrors.switchable_to" class="text-error text-xs mt-1">{{ fieldErrors.switchable_to }}</span>
            </fieldset>
          </fieldset>

          <!-- Spec 149 FR-040: the profile's rules, from the policy document. -->
          <p v-if="policyError" role="alert" class="text-sm text-error" data-test="policy-load-error">{{ policyError }}. <span>{{ $t('profiles.editor.policySaveBlocked') }}</span> <button v-if="!dirty" type="button" class="btn btn-ghost btn-xs" @click="retryPolicy">{{ $t('profiles.editor.reload') }}</button><template v-else>{{ $t('profiles.editor.policyDiscardRetry') }}</template></p>
          <template v-if="policyMode">
            <!-- Spec 149 T123: opened from a refusal's rule link (?rule=&revision=). -->
            <p v-if="linkedRule && linkedRuleMissing" role="status" class="alert alert-warning text-sm" data-test="policy-rule-link-missing">{{ $t('profiles.editor.policyRuleMissing', { rule: linkedRule, revision: linkedRevision || '?' }) }}</p>
            <RuleList
              v-model="rules"
              :issues="ruleIssues"
              :problems="liveProblems"
              :validating="validating"
              :validated="validated"
              :disabled="!canEdit"
              :yaml="policyData?.yaml ?? ''"
              :profile="saved.name"
              :has-source="Boolean(policyData?.yaml)"
              :focus-rule="linkedRule"
              @show-source="showRuleSource"
            />
            <div v-if="otherIssues.length" role="alert" class="alert alert-error text-sm block" data-test="policy-live-issues">
              <p v-for="(issue, i) in otherIssues" :key="i"><code class="text-xs">{{ issue.path }}</code> {{ issue.message }}</p>
            </div>
            <details ref="sourceEl" class="rounded-box border border-base-300" :open="sourceOpen" data-test="policy-source-section" @toggle="sourceOpen = ($event.target as HTMLDetailsElement).open">
              <summary class="cursor-pointer px-3 py-2 text-sm font-medium">{{ $t('profiles.editor.policySource', { revision: policyData?.revision }) }}</summary>
              <div class="p-2">
                <p class="text-xs opacity-70 mb-2">{{ $t('profiles.editor.policyReadOnly') }}</p>
                <PolicySource v-if="sourceOpen" :source="policyData?.yaml ?? ''" :highlight="sourceHighlight" :caption="`policy.yaml — revision ${policyData?.revision}`" test-id="policy-source" />
              </div>
            </details>
          </template>
          <p v-else-if="policyNote" class="text-xs opacity-70" data-test="policy-legacy-note">{{ policyNote }}</p>

          <!-- Assigned to: who points at this profile (administrators only). -->
          <section v-if="saved.used_by" class="space-y-2" aria-labelledby="profile-assigned-heading" data-test="profile-assigned">
            <h2 id="profile-assigned-heading" class="font-semibold">{{ t('profiles.editor.assignedTo') }}</h2>
            <p v-if="!usedByAny" class="text-sm opacity-70">{{ t('profiles.editor.nothingYet') }}</p>
            <ul class="space-y-1 text-sm">
              <li v-for="client in saved.used_by.clients" :key="client.id" class="flex flex-wrap items-center gap-2" :data-test="`profile-assigned-client-${client.id}`">
                <span>{{ t('profiles.editor.client', { name: clientName(client.id) }) }}</span><span class="badge badge-sm">{{ modeLabel(client.mode) }}</span>
                <router-link class="link text-xs" :to="{ path: '/clients', query: { client: client.id } }" :data-test="`profile-assigned-client-open-${client.id}`">{{ t('profiles.editor.open') }}</router-link>
                <button v-if="canEdit" type="button" class="btn btn-xs btn-ghost" :data-test="`profile-unassign-${client.id}`" @click="unassign(client.id)">{{ t('profiles.editor.unassign') }}</button>
              </li>
              <li v-for="token in saved.used_by.tokens" :key="token" class="flex flex-wrap items-center gap-2" :data-test="`profile-assigned-token-${token}`">
                <span>{{ t('profiles.impact.token', { token }) }}</span>
                <router-link class="link text-xs" :to="{ name: 'tokens', query: { token } }">{{ t('profiles.editor.open') }}</router-link>
              </li>
              <li v-if="saved.used_by.anonymous_profile" data-test="profile-assigned-anonymous">{{ t('profiles.impact.anonymous') }}</li>
            </ul>
            <div v-if="assignError" role="alert" class="text-sm text-error">{{ assignError }}</div>
            <button v-if="canEdit" type="button" class="btn btn-sm btn-outline" data-test="profile-assign" @click="assignOpen = true">{{ t('profiles.editor.assignToClient') }}</button>
          </section>

          <div ref="refusalEl">
            <GuardRefusal v-if="guard" :refusal="guard" />
            <div v-else-if="saveConflict" role="alert" class="alert alert-warning text-sm" tabindex="-1" data-test="policy-save-conflict">
              <span>{{ saveConflict }}</span>
              <button type="button" class="btn btn-sm" data-test="policy-save-reload" @click="reloadFromServer">{{ $t('profiles.editor.reload') }}</button>
            </div>
            <div v-else-if="saveError" role="alert" class="alert alert-error text-sm" tabindex="-1" data-test="profile-save-error">{{ saveError }}</div>
            <div v-if="proposalNote" role="status" class="alert alert-info text-sm" data-test="policy-save-proposal">{{ proposalNote }}</div>
          </div>

        </form>

        <!-- Right: what the profile does to each tool, and Try it. -->
        <div class="space-y-4 min-w-0">
          <p v-if="toolsError" role="alert" class="text-sm text-error" data-test="profile-tools-error">{{ toolsError }}</p>
          <ProfileToolTable
            :rows="tools?.tools ?? []"
            :counts="tools?.counts"
            :stale="tools?.stale_classifications"
            :stale-reasons="tools?.stale_classification_reasons"
            :draft-rules="draftTools"
            :profile-label="saved.title || saved.name"
            :profile-name="saved.name"
            :servers-chosen="draft.servers.length > 0"
            :loading="toolsLoading"
            :editable="canEdit"
            :focus-key="focusKey"
            :unsaved="dirty"
            :initial-reason="typeof route.query.reason === 'string' ? route.query.reason : ''"
            @toggle="toggleRule"
            @classify="classify"
            @remove-classification="removeClassification"
          />
          <ProfileTryPanel v-if="canEdit" :draft="() => toConfig(draft)" :dirty="dirty" :profile-name="saved.name" :candidate="policyMode ? () => candidateDocument() : undefined" />
        </div>
      </div>

      <!-- Spec 134 FR-052: one action row after BOTH the policy form and the tool
           rules, in normal flow so it covers nothing. It stays a submit button of
           the form (the `form` attribute), so Enter in a field still saves. -->
      <div v-if="canEdit" class="border-t border-base-300 pt-4 flex flex-wrap items-center justify-between gap-2" data-test="profile-editor-footer">
        <span class="text-sm" aria-live="polite" data-test="profile-save-status">{{ dirty ? t('profiles.editor.unsavedChanges') : savedNote }}</span>
        <div class="flex gap-2">
          <button type="button" class="btn btn-ghost btn-sm" :disabled="!dirty || saving" data-test="profile-editor-discard" @click="discard">{{ t('profiles.editor.discard') }}</button>
          <button type="submit" form="profile-edit-form" class="btn btn-primary btn-sm" :disabled="!dirty || saving" data-test="profile-editor-save">
            <span v-if="saving" class="loading loading-spinner loading-xs" />
            {{ t('profiles.editor.save') }}
          </button>
        </div>
      </div>

      <PolicyDiffDialog
        v-if="policyMode"
        :open="diffOpen"
        :candidate="pendingCandidate"
        :base="pendingBase"
        :before="baseProfile"
        :after="pendingCandidate?.profiles?.[saved.name]"
        :title="`Save ${saved.title || saved.name}?`"
        :busy="saving"
        diff-heading="This profile, before and after"
        @close="diffOpen = false"
        @confirm="confirmPolicySave"
        @reload="diffOpen = false; reloadFromServer()"
      />
      <ProfileRenameDialog :open="renameOpen" :profile="saved" @close="renameOpen = false" @renaming="renaming = true" @rename-failed="renaming = false" @renamed="onRenamed" />
      <ProfileDeleteDialog :open="deleteOpen" :profile="saved" @close="deleteOpen = false" @deleted="onDeleted" />
      <AssignClientDialog :open="assignOpen" :profile-name="saved.name" @close="assignOpen = false" @assigned="loadProfile" />
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import GuardRefusal from '@/components/GuardRefusal.vue'
import ProfileToolTable from '@/components/profiles/ProfileToolTable.vue'
import ProfileTryPanel from '@/components/profiles/ProfileTryPanel.vue'
import ProfileRenameDialog from '@/components/profiles/ProfileRenameDialog.vue'
import ProfileDeleteDialog from '@/components/profiles/ProfileDeleteDialog.vue'
import AssignClientDialog from '@/components/profiles/AssignClientDialog.vue'
import RuleList from '@/components/policy/RuleList.vue'
import PolicySource from '@/components/policy/PolicySource.vue'
import PolicyDiffDialog from '@/components/policy/PolicyDiffDialog.vue'
import api from '@/services/api'
import { POLICY_CHANGED_EVENT } from '@/utils/policyEvents'
import { ALL_SERVERS, isAllServers, documentWith, fieldsFromProfile, issuesByField, pointerSegments, profileFromDraft, ruleToDraft, simpleList, toggleTool, unsafeIntegerPaths, type FormProblem, type ProfileFields, type RuleDraft } from '@/utils/policyRules'
import { profileRange, ruleRange, type LineRange } from '@/utils/policySource'
import { conflictText, proposalText, savePolicyDocument } from '@/utils/policySave'
import type { PolicyDocument, PolicyDocumentData, PolicyIssue, PolicyProfile, PolicyRuleView } from '@/types/policy'
import { useAuthStore } from '@/stores/auth'
import { useClientsStore, CLIENT_BINDING_CHANGED_EVENT, CREDENTIALS_CHANGED_EVENT } from '@/stores/clients'
import { useClientBindingsStore } from '@/stores/clientBindings'
import { useProfilesStore, PROFILES_CHANGED_EVENT } from '@/stores/profiles'
import { useServersStore } from '@/stores/servers'
import { MAX_TIER_OPTIONS, UNANNOTATED_OPTIONS, describeError, isGuardRefusal, modeLabel, tierPhrase, unannotatedLabel } from '@/utils/profiles'
import { remoteSwitchPayload } from '@/utils/remoteOAuth'
import type { EffectiveToolsResult, ProfileConfig, ProfileToolRules, ProfileView } from '@/types/api'
import type { ApiError } from '@/services/api'

// Spec 108-i I18 / FR-041 / FR-005: the profile policy editor. Edits change a
// local DRAFT; Save PUTs the whole ProfileConfig. The per-tool table is the
// server's evaluation of the SAVED profile; Try it evaluates the draft.
const props = defineProps<{ name: string }>()
const route = useRoute()
const router = useRouter()
const { t } = useI18n()
const auth = useAuthStore()
const profiles = useProfilesStore()
const clients = useClientsStore()
const bindings = useClientBindingsStore()
const serversStore = useServersStore()

const canEdit = computed(() => auth.principalKind !== 'tenant')

type Tri = 'inherit' | 'on' | 'off'
interface Draft {
  title: string
  description: string
  servers: string[]
  max_tier: '' | 'read' | 'write' | 'destructive'
  unannotated: '' | 'deny' | 'as_write' | 'as_read'
  allow: string[]
  deny: string[]
  classify: Record<string, string>
  code_execution: Tri
  management_tools: Tri
  switch_mode: 'unset' | 'none' | 'list'
  switchable_to: string[]
  response_limit_mode: 'inherit' | 'none' | 'custom'
  response_limit: number
  allow_remote: boolean
}

// Shown when the user first picks "Custom": the built-in global default.
const DEFAULT_RESPONSE_LIMIT = 20000

function triFrom(value: boolean | undefined): Tri { return value === undefined ? 'inherit' : value ? 'on' : 'off' }
function triTo(value: Tri): boolean | undefined { return value === 'inherit' ? undefined : value === 'on' }

// Spec 145 FR-020a: the stored switch as the server reports it (true or absent).
function viewAllowRemote(view: ProfileView | null | undefined): boolean {
  return (view as (ProfileView & { allow_remote?: boolean }) | null | undefined)?.allow_remote === true
}

// The remote switch value the operator saw when they first toggled the checkbox;
// null = untouched. A reload that replaces the draft resets it.
const remoteBase = ref<boolean | null>(null)
function onRemoteToggle() {
  if (remoteBase.value === null) remoteBase.value = !draft.allow_remote // the value before this toggle
}

function draftFrom(view: ProfileView): Draft {
  return {
    title: view.title ?? '',
    description: view.description ?? '',
    servers: [...(view.servers ?? [])],
    max_tier: (view.max_tier ?? '') as Draft['max_tier'],
    unannotated: (view.unannotated ?? '') as Draft['unannotated'],
    allow: [...(view.tools?.allow ?? [])],
    deny: [...(view.tools?.deny ?? [])],
    classify: { ...(view.tools?.classify ?? {}) },
    code_execution: triFrom(view.code_execution),
    management_tools: triFrom(view.management_tools),
    // `switchable_to` absent = legacy; present (even empty) = an explicit list.
    switch_mode: view.switchable_to === undefined ? 'unset' : view.switchable_to.length === 0 ? 'none' : 'list',
    switchable_to: [...(view.switchable_to ?? [])],
    // `tool_response_limit` absent = inherit the global limit; 0 = no limit.
    response_limit_mode: view.tool_response_limit === undefined ? 'inherit' : view.tool_response_limit === 0 ? 'none' : 'custom',
    response_limit: view.tool_response_limit || DEFAULT_RESPONSE_LIMIT,
    allow_remote: viewAllowRemote(view),
  }
}

// A custom response limit is a whole number of characters, 1 or more. An
// empty or invalid entry must never read as 0 ("no limit"): toConfig sends -1
// for it, which differs from every stored value (so the draft stays dirty) and
// which the server refuses.
function validResponseLimit(value: unknown): boolean {
  return value !== '' && value !== null && Number.isInteger(Number(value)) && Number(value) >= 1
}

// The PUT body. Omission semantics are the contract: code_execution and
// management_tools "Inherit" leave the key out; switchable_to "Not set" leaves
// it out and "None" sends []; tool_response_limit "Inherit" leaves the key out
// and "No limit" sends 0; empty strings and empty rule sets are left out.
function toConfig(d: Draft, remoteSeen: boolean | null = remoteBase.value): ProfileConfig {
  const cfg: ProfileConfig = { name: props.name, servers: [...d.servers] }
  if (d.title.trim()) cfg.title = d.title.trim()
  if (d.description.trim()) cfg.description = d.description.trim()
  if (d.max_tier) cfg.max_tier = d.max_tier
  if (d.unannotated) cfg.unannotated = d.unannotated
  const tools: ProfileToolRules = {}
  // In policy mode the simple allow / deny rules are the lists (Try it sends them).
  const allow = policyMode.value ? simpleList(rules.value, 'allow') : d.allow
  const deny = policyMode.value ? simpleList(rules.value, 'deny') : d.deny
  if (allow.length) tools.allow = [...allow]
  if (deny.length) tools.deny = [...deny]
  if (Object.keys(d.classify).length) tools.classify = { ...d.classify }
  if (Object.keys(tools).length) cfg.tools = tools
  const code = triTo(d.code_execution)
  if (code !== undefined) cfg.code_execution = code
  const mgmt = triTo(d.management_tools)
  if (mgmt !== undefined) cfg.management_tools = mgmt
  if (d.switch_mode === 'none') cfg.switchable_to = []
  else if (d.switch_mode === 'list') cfg.switchable_to = [...d.switchable_to]
  if (d.response_limit_mode === 'none') cfg.tool_response_limit = 0
  else if (d.response_limit_mode === 'custom') cfg.tool_response_limit = validResponseLimit(d.response_limit) ? Number(d.response_limit) : -1
  // allow_remote goes out only when the user toggled it, with the value they saw when
  // they toggled it as its base (a stale toggle is refused with 409, never a silent restore).
  Object.assign(cfg, remoteSwitchPayload(remoteSeen, d.allow_remote))
  return cfg
}

const saved = ref<ProfileView | null>(null)
const draft = reactive<Draft>(draftFrom({ name: props.name, servers: [] } as unknown as ProfileView))
const loading = ref(true)
const notFound = ref(false)
const loadError = ref('')
const tools = ref<EffectiveToolsResult | null>(null)
const toolsLoading = ref(false)
const toolsError = ref('')
const saving = ref(false)
const saveError = ref('')
const savedNote = ref('')
const guard = ref<ApiError | null>(null)
const fieldErrors = reactive<Record<string, string>>({})
// An edited limit is a new attempt: its old message (and aria-invalid) goes away.
watch(() => [draft?.response_limit_mode, draft?.response_limit], () => { delete fieldErrors.tool_response_limit })
const warnings = ref<string[]>([])
const changedElsewhere = ref(false)
const renameOpen = ref(false)
const deleteOpen = ref(false)
const assignOpen = ref(false)
const assignError = ref('')
const announcement = ref('')
const refusalEl = ref<HTMLElement | null>(null)
const rootEl = ref<HTMLElement | null>(null)
// Set when this editor is left: a save that settles afterwards must not touch the page.
let unmounted = false
// True from the moment a rename is sent until the route carries the new name. The
// events the rename emits must not reload the OLD name (a 404 per event).
const renaming = ref(false)

// --- Spec 149: the policy document -------------------------------------------
// While a policy revision is in force (and this caller may read it), the
// editor edits the profile in the document: the form's fields and the rule
// list are written onto the loaded profile and saved with PUT /policy against
// the revision the editor loaded, after the diff dialog (FR-041). Without a
// revision (or for a reader that cannot load the document) the Spec 108 PUT
// /profiles/{name} path below is unchanged.
const policyData = ref<PolicyDocumentData | null>(null)
const policyNote = ref('')
const rules = ref<RuleDraft[]>([])
const baseProfile = computed<PolicyProfile | null>(() => policyData.value?.document?.profiles?.[props.name] ?? null)
const policyMode = computed(() => canEdit.value && Boolean(saved.value) && Boolean(policyData.value?.revision) && Boolean(baseProfile.value))
const baseFields = computed<ProfileFields | null>(() => (baseProfile.value ? fieldsFromProfile(baseProfile.value, DEFAULT_RESPONSE_LIMIT) : null))
const diffOpen = ref(false)
const pendingCandidate = ref<PolicyDocument | null>(null)
// The revision and profile the candidate was built from: the write carries
// exactly these, whatever was loaded since the dialog opened.
const pendingBase = ref(0)
const pendingName = ref('')
// GET /policy failed for a reason other than "no such route": the editor cannot
// tell whether a policy is in force, so it saves nothing (never the Spec 108
// path by default).
const policyError = ref('')
// The policy revision the last read saw (0: none in force). A Spec 108 draft
// kept across a read that found a policy is not sent on the Spec 108 path.
const seenRevision = ref(0)
const saveConflict = ref('')
const proposalNote = ref('')
const serverIssues = ref<PolicyIssue[]>([])
const validating = ref(false)
const validated = ref(false)
const sourceOpen = ref(false)
const sourceEl = ref<HTMLDetailsElement | null>(null)
const sourceHighlight = ref<LineRange | null>(null)

function fieldsOf(d: Draft): ProfileFields {
  const { allow: _a, deny: _d, ...fields } = d
  return { ...fields, classify: { ...d.classify }, servers: [...d.servers], switchable_to: [...d.switchable_to] }
}
function draftFromPolicy(p: PolicyProfile): Draft {
  return { ...(fieldsFromProfile(p, DEFAULT_RESPONSE_LIMIT) as Omit<Draft, 'allow' | 'deny'>), allow: [], deny: [] } as Draft
}
// The candidate profile; `problems` collects what the form refuses to send.
function candidateProfile(problems: FormProblem[] = []): PolicyProfile | null {
  if (!baseProfile.value || !baseFields.value) return null
  return profileFromDraft(baseProfile.value, baseFields.value, fieldsOf(draft), rules.value, problems)
}
function candidateDocument(): PolicyDocument | null {
  const doc = policyData.value?.document
  const profile = candidateProfile()
  return doc && profile ? documentWith(doc, props.name, profile) : null
}
// Local problems of the current draft (bad numbers, a repeated argument path).
const liveProblems = computed<FormProblem[]>(() => {
  if (!policyMode.value) return []
  const problems: FormProblem[] = []
  candidateProfile(problems)
  return problems.filter(p => p.field.startsWith('rules.'))
})
const issueMap = computed(() => issuesByField(serverIssues.value, props.name, candidateDocumentSafe()))
function candidateDocumentSafe(): PolicyDocument | null { try { return candidateDocument() } catch { return null } }
const ruleIssues = computed(() => {
  const out = new Map<string, PolicyIssue[]>()
  for (const [k, v] of issueMap.value) if (/^rules\.\d+$/.test(k)) out.set(k, v)
  return out
})
// Issues outside the rules: profile fields (also shown next to the field after a save), the document.
const otherIssues = computed(() => {
  const out: PolicyIssue[] = []
  for (const [k, v] of issueMap.value) if (!k.startsWith('rules.')) out.push(...v)
  return out
})

const draftTools = computed<ProfileToolRules>(() => (policyMode.value
  ? { allow: simpleList(rules.value, 'allow'), deny: simpleList(rules.value, 'deny'), classify: draft.classify }
  : { allow: draft.allow, deny: draft.deny, classify: draft.classify }))
const dirty = computed(() => {
  if (!saved.value) return false
  if (policyMode.value) return JSON.stringify(candidateProfile()) !== JSON.stringify(baseProfile.value)
  return JSON.stringify(toConfig(draft)) !== JSON.stringify(toConfig(draftFrom(saved.value as ProfileView), null))
})
const usedByAny = computed(() => {
  const used = saved.value?.used_by
  return Boolean(used && (used.clients.length || used.tokens.length || used.anonymous_profile))
})
const otherProfiles = computed(() => profiles.profiles.filter(other => other.name !== props.name))
const unannotatedChoices = computed(() => [
  ...UNANNOTATED_OPTIONS,
  { value: '' as const, label: t('profiles.editor.unannotatedDefault', { value: unannotatedLabel(saved.value?.effective_unannotated) }) },
])

// On / Off / Inherit. Inherit names what it resolves to while nothing is set.
function tristate(_label: string, effective?: boolean, explicit?: boolean): Array<{ value: Tri; label: string }> {
  const inherit = explicit === undefined && effective !== undefined
    ? t('profiles.editor.inheritResolved', { state: effective ? t('profiles.editor.on') : t('profiles.editor.off') })
    : t('profiles.editor.inherit')
  return [{ value: 'on', label: t('profiles.editor.on') }, { value: 'off', label: t('profiles.editor.off') }, { value: 'inherit', label: inherit }]
}

// The all-servers scope (issue #2315): servers: ["*"]. Turning it off brings
// back the list it replaced (none for a profile that started on it).
let listBeforeAllServers: string[] = []
const allServers = computed<boolean>({
  get: () => isAllServers(draft.servers),
  set: (on: boolean) => {
    if (on === isAllServers(draft.servers)) return
    if (on) {
      listBeforeAllServers = draft.servers.filter(name => name !== ALL_SERVERS)
      draft.servers = [ALL_SERVERS]
    } else {
      draft.servers = [...listBeforeAllServers]
    }
  },
})

// Configured servers, plus any the profile names that are not configured (a
// typo or a removed server), flagged.
const serverChoices = computed(() => {
  // A server literally named "*" cannot be picked alone: "*" in servers is
  // the all-servers scope (#2315), so only "All servers" covers it.
  const configured = new Set(serversStore.servers.map(server => server.name).filter(name => name !== ALL_SERVERS))
  const names = new Set([...configured, ...draft.servers.filter(name => name !== ALL_SERVERS)])
  return [...names].sort((a, b) => a.localeCompare(b)).map(name => ({ name, unknown: configured.size > 0 && !configured.has(name) }))
})

function clientName(id: string): string { return clients.clients.find(client => client.id === id)?.display_name ?? id }

const focusKey = computed(() => (typeof route.query.focus === 'string' ? route.query.focus : ''))
const focusServerMissing = computed(() => {
  const key = focusKey.value
  if (!key.includes(':')) return ''
  const server = key.slice(0, key.indexOf(':'))
  return saved.value && server !== ALL_SERVERS && !allServers.value && !draft.servers.includes(server) ? server : ''
})
watch([focusKey, tools], () => {
  if (focusKey.value && tools.value?.tools.some(row => `${row.server}:${row.tool}` === focusKey.value)) announcement.value = t('profiles.editor.focused', { key: focusKey.value })
})

function clearErrors() {
  for (const key of Object.keys(fieldErrors)) delete fieldErrors[key]
  saveError.value = ''
  guard.value = null
  saveConflict.value = ''
  proposalNote.value = ''
}

// Every load takes a ticket; a response that is not the latest is dropped. A
// rename makes this matter: the profiles.changed event it emits can start a load
// under the OLD name while the route is already moving to the new one, and that
// 404 must never land after the new name's answer.
let loadTicket = 0

// `adoptPolicy`: the loaded policy becomes the draft's baseline even when the
// draft has unsaved edits (an explicit reload, a switch of profile, the answer
// to this editor's own write). Otherwise a dirty policy draft keeps the
// revision it was built from, so its write is checked against that revision
// and a change made meanwhile is reported, never overwritten.
async function loadProfile(ticket: number = ++loadTicket, adoptPolicy = false, followDraft = true): Promise<boolean> {
  const name = props.name
  try {
    const [view, policy] = await Promise.all([api.getProfile(name), loadPolicy()])
    if (ticket !== loadTicket) return false
    // A dirty draft keeps the state it was built on (its revision, or the read
    // error that blocks its save).
    // A failed read says nothing: it never lowers what an earlier read saw.
    // Nor does a 404 (data null): the highest revision any read saw is kept.
    if (!policy.error) seenRevision.value = Math.max(seenRevision.value, policy.data?.revision ?? 0)
    const keep = !adoptPolicy && dirty.value && props.name === name
    // A clean draft follows a newer revision, or a policy that appears: its
    // rules are reloaded with it, so the form never shows one revision's rules
    // against another's base.
    // (`load()` resets the draft itself and passes followDraft=false.)
    const follow = followDraft && !adoptPolicy && !keep && saved.value !== null && (policy.data?.revision ?? 0) !== (policyData.value?.revision ?? 0)
    if (keep) {
      if (policy.data?.revision !== policyData.value?.revision) changedElsewhere.value = true
      // A legacy draft has no revision for its write to be checked against: a
      // failed read blocks its save (a policy may have come into force), and a
      // later good read lifts that (seenRevision blocks it if a policy came).
      if (!policyData.value) policyError.value = policy.error
    } else {
      policyData.value = policy.data
      policyError.value = policy.error
    }
    saved.value = view
    notFound.value = false
    loadError.value = ''
    if (follow) resetDraft()
  } catch (err) {
    if (ticket !== loadTicket) return false
    if ((err as ApiError).status === 404) notFound.value = true
    else loadError.value = describeError(err, t('profiles.editor.errors.loadFailed'))
    saved.value = null
  }
  return true
}

// GET /policy. No policy in force (revision 0) or a core without the route
// (404) leaves the editor on the Spec 108 path; any other failure is reported
// and blocks saving, since a policy may be in force.
async function loadPolicy(): Promise<{ data: PolicyDocumentData | null; error: string }> {
  if (!canEdit.value) return { data: null, error: '' }
  try {
    const data = await api.getPolicy()
    if (!data || typeof data.revision !== 'number') return { data: null, error: t('profiles.editor.errors.policyNoRevision') }
    policyNote.value = data?.revision ? '' : 'Rules with conditions need a policy file; it is created with the first profile change.'
    if (data?.revision && !data.document) return { data: null, error: t('profiles.editor.errors.policyRevisionWithoutDocument', { revision: data.revision }) }
    return { data: data?.revision ? data : null, error: '' }
  } catch (err) {
    policyNote.value = ''
    // 404 is a core without the route; anything else (an error status, a
    // network failure, an unreadable answer) may hide a policy in force.
    if ((err as ApiError).status === 404) return { data: null, error: '' }
    return { data: null, error: describeError(err, 'Could not read the policy') }
  }
}

function resetFromPolicy() {
  if (!baseProfile.value) return
  Object.assign(draft, draftFromPolicy(baseProfile.value))
  rules.value = (baseProfile.value.rules ?? []).map(ruleToDraft)
  serverIssues.value = []
  validated.value = false
}

function resetDraft() {
  if (policyMode.value) resetFromPolicy()
  else if (saved.value) Object.assign(draft, draftFrom(saved.value))
}

async function loadTools(ticket: number) {
  const name = props.name
  toolsLoading.value = true
  toolsError.value = ''
  try {
    const result = await api.getProfileEffectiveTools(name)
    if (ticket !== loadTicket) return
    tools.value = result
  } catch (err) {
    if (ticket !== loadTicket) return
    tools.value = null
    toolsError.value = (err as ApiError).status === 503 ? t('profiles.editor.errors.toolsUnavailable') : describeError(err, t('profiles.editor.errors.toolsFailed'))
  } finally {
    if (ticket === loadTicket) toolsLoading.value = false
  }
}

// The draft's content, independent of which profile it is for. Compared before
// and after an await to tell whether the operator edited meanwhile.
function draftSnapshot(): string {
  // The fields and rules as edited (not as written): independent of the loaded
  // baseline and of the mode (policy or Spec 108) the editor is in.
  return JSON.stringify({ draft: { ...draft }, remote: remoteBase.value, rules: rules.value.map(r => (r.readOnly ? r.original : r.form)) })
}

// `force` replaces the draft whatever it holds (an explicit reload, or a switch
// to another profile). Otherwise edits made while the request was in flight win:
// the fetched profile becomes the saved baseline and the draft stays dirty.
async function load(force = false) {
  const ticket = ++loadTicket
  const before = draftSnapshot()
  loading.value = true
  clearErrors()
  const current = await loadProfile(ticket, force, false)
  if (!current) return
  if (saved.value) {
    if (force || draftSnapshot() === before) {
      resetDraft()
      remoteBase.value = null
      changedElsewhere.value = false
    } else {
      // An untouched checkbox follows the newly loaded value; a touched one keeps the
      // value it was toggled from, so saving it is refused if the stored value moved.
      if (remoteBase.value === null) draft.allow_remote = viewAllowRemote(saved.value)
      changedElsewhere.value = true
    }
    await loadTools(ticket)
  }
  if (ticket === loadTicket) loading.value = false
}

function reloadFromServer() { void load(true) }
// Retry after a failed policy read: offered only on a clean draft, and an edit
// typed while it runs is kept (not a forced reload).
function retryPolicy() { void load(false) }

async function save() {
  if (!dirty.value || saving.value) return
  clearErrors()
  savedNote.value = ''
  // An empty or non-positive custom limit would otherwise be sent as 0, which
  // means "no limit": refuse it here instead of widening the profile silently.
  if (draft.response_limit_mode === 'custom' && !validResponseLimit(draft.response_limit)) {
    fieldErrors.tool_response_limit = t('profiles.editor.errors.invalidLimit')
    void revealRefusal()
    return
  }
  if (policyError.value) {
    saveError.value = `${policyError.value}. Nothing was saved: reload the page and try again.`
    void revealRefusal()
    return
  }
  if (policyMode.value) {
    // A number the browser rounded on load would be written back changed by a
    // whole-document save: refuse (fail closed) and point to the CLI.
    const unsafe = unsafeIntegerPaths(policyData.value?.document)
    if (unsafe.length) {
      saveError.value = `The policy holds a number too large for the browser to keep exactly (at ${unsafe.join(', ')}); saving here would change it. Nothing was saved. Edit the policy with \`mcpproxy policy apply\` instead.`
      void revealRefusal()
      return
    }
    openPolicySave()
    return
  }
  if (canEdit.value && seenRevision.value > 0) {
    saveError.value = 'A policy came into force while you were editing; nothing was saved. Reload to edit this profile under it.'
    void revealRefusal()
    return
  }
  saving.value = true
  // The profile this save is for: if the operator navigates to another profile
  // while the PUT is in flight, its answer must not replace the new page's state.
  const name = props.name
  const body = toConfig(draft)
  const sent = draftSnapshot()
  const focusAtSubmit = document.activeElement
  try {
    const result = await api.updateProfile(name, body)
    if (props.name !== name) return
    saved.value = result.profile
    // Edits typed while the PUT was in flight stay in the draft (and keep it
    // dirty against the new baseline); only an untouched draft is refreshed.
    if (draftSnapshot() === sent) { Object.assign(draft, draftFrom(result.profile)); remoteBase.value = null }
    // This save carried the switch and the box was toggled back while it was in
    // flight: the stored value is the one just saved, so the pending toggle is
    // measured against it (dirty, and sent with that value as its base).
    else if ('allow_remote' in body && remoteBase.value !== null && draft.allow_remote !== viewAllowRemote(result.profile)) remoteBase.value = viewAllowRemote(result.profile)
    // Untouched, or toggled during the flight back to where it started (a net no-op):
    // follow the stored value. A real toggle made only during the flight keeps its own
    // base, so a stale one is refused with 409.
    else if (remoteBase.value === null || draft.allow_remote === remoteBase.value || draft.allow_remote === viewAllowRemote(result.profile)) { draft.allow_remote = viewAllowRemote(result.profile); remoteBase.value = null }
    warnings.value = result.warnings ?? []
    savedNote.value = t('profiles.editor.saved')
    void profiles.fetchProfiles()
    await loadTools(loadTicket)
  } catch (err) {
    if (props.name !== name) return
    const refused = err as ApiError
    if (isGuardRefusal(err)) guard.value = refused
    else if (refused.field) fieldErrors[refused.field] = refused.message
    else saveError.value = describeError(err, t('profiles.editor.errors.saveFailed'))
    // The draft stays: nothing was written. Bring the reason into view: it sits
    // under the form, away from the action row, and the row alone only says
    // "Unsaved changes".
    // An edit, or a move of focus, made while the save was in flight keeps the user's place.
    void revealRefusal(draftSnapshot() === sent && focusStayed(focusAtSubmit))
  } finally {
    saving.value = false
  }
}

// Spec 149 FR-041: Save shows the diff and the backup notice first; the write
// carries the revision the editor loaded.
function openPolicySave() {
  const problems: FormProblem[] = []
  const profile = candidateProfile(problems)
  const doc = policyData.value?.document
  if (problems.length || !profile || !doc) {
    for (const p of problems) if (!p.field.startsWith('rules.')) fieldErrors[p.field] = p.message
    if (problems.some(p => p.field.startsWith('rules.'))) saveError.value = 'Fix the marked rule fields first.'
    void revealRefusal()
    return
  }
  pendingCandidate.value = documentWith(doc, props.name, profile)
  pendingBase.value = policyData.value?.revision ?? 0
  pendingName.value = props.name
  diffOpen.value = true
}

async function confirmPolicySave() {
  const candidate = pendingCandidate.value
  const base = pendingBase.value
  if (!candidate || saving.value || pendingName.value !== props.name) return
  saving.value = true
  const name = props.name
  const sent = draftSnapshot()
  try {
    const result = await savePolicyDocument(candidate, base)
    if (props.name !== name || unmounted) return
    diffOpen.value = false
    switch (result.kind) {
      case 'applied': {
        warnings.value = result.warnings.map(w => w.message)
        // Edits typed while the write or the reload after it was in flight stay
        // in the draft, against the new baseline.
        const ticket = ++loadTicket
        await loadProfile(ticket, true)
        if (ticket !== loadTicket || props.name !== name) return
        if (draftSnapshot() === sent) { resetDraft(); remoteBase.value = null }
        else if (result.revision?.id && policyData.value?.revision !== result.revision.id) {
          // Edits kept, and the policy moved again after this write: their base
          // is the revision just written (its document is what was sent), so the
          // next save reports the later change instead of undoing it.
          policyData.value = { ...(policyData.value ?? { yaml: '', hash: '' }), revision: result.revision.id, document: candidate } as PolicyDocumentData
          policyError.value = ''
          changedElsewhere.value = true
        }
        savedNote.value = result.noChange ? 'No change' : `Saved as revision ${result.revision?.id ?? ''}`.trim()
        void profiles.fetchProfiles()
        await loadTools(loadTicket)
        break
      }
      case 'proposal':
        proposalNote.value = proposalText(result.proposal)
        break
      case 'conflict':
        saveConflict.value = conflictText(result.current)
        void revealRefusal(false)
        break
      case 'invalid': {
        serverIssues.value = result.errors
        for (const issue of result.errors) {
          const seg = pointerSegments(issue.path)
          if (seg[0] !== 'profiles' || seg[1] !== name || seg[2] === 'rules') continue
          const field = seg[2] === 'capabilities' ? seg[3] : seg[2]
          if (field && !fieldErrors[field]) fieldErrors[field] = issue.message
        }
        saveError.value = result.message || 'The policy would be invalid; nothing was saved.'
        void revealRefusal()
        break
      }
      case 'refused':
        if (isGuardRefusal(result.error)) guard.value = result.error
        else saveError.value = describeError(result.error, 'Failed to save the profile')
        void revealRefusal()
        break
    }
  } finally {
    saving.value = false
  }
}

// Live validation (T118): the candidate goes to POST /policy/validate, debounced;
// the answer's issues are shown next to the fields they name, as is.
let validateTimer: ReturnType<typeof setTimeout> | null = null
let validateTicket = 0
watch(() => (policyMode.value && dirty.value ? draftSnapshot() : ''), snapshot => {
  if (validateTimer) clearTimeout(validateTimer)
  validated.value = false
  if (!snapshot) { serverIssues.value = []; validating.value = false; return }
  validating.value = true
  validateTimer = setTimeout(() => { validateTimer = null; void runValidation() }, 400)
})
async function runValidation() {
  const mine = ++validateTicket
  const doc = candidateDocumentSafe()
  if (!doc) { validating.value = false; return }
  try {
    const view = await api.validatePolicy({ document: doc })
    if (mine !== validateTicket || unmounted) return
    serverIssues.value = view.errors ?? []
    validated.value = true
  } catch (err) {
    if (mine !== validateTicket || unmounted) return
    const e = err as ApiError
    // A 422 from the strict parser carries its issues; other failures say nothing new.
    serverIssues.value = e.errors ?? []
    validated.value = Boolean(e.errors)
  } finally {
    if (mine === validateTicket) validating.value = false
  }
}

function showRuleSource(id: string) {
  const yaml = policyData.value?.yaml ?? ''
  sourceHighlight.value = ruleRange(yaml, props.name, id) ?? profileRange(yaml, props.name)
  if (sourceEl.value) sourceEl.value.open = true
  sourceOpen.value = true
}
// Spec 149 T123 / FR-045: /profiles/:name?rule=<id>&revision=<n> opens the
// editor at that rule: the form opens (RuleList focusRule) and the source
// opens with the rule's lines marked. A link to an older revision also shows
// the rule as it was then, and says whether the current policy differs.
const linkedRule = computed(() => (typeof route.query.rule === 'string' ? route.query.rule : ''))
const linkedRevision = computed(() => {
  const n = Number(typeof route.query.revision === 'string' ? route.query.revision : '')
  return Number.isInteger(n) && n > 0 ? n : 0
})
const linkedRuleMissing = computed(() => Boolean(linkedRule.value && policyMode.value && !(baseProfile.value?.rules ?? []).some(r => r.id === linkedRule.value)))
const linkedOlder = ref<{ loading: boolean; error: string; view: PolicyRuleView | null } | null>(null)
let linkHandled = ''
watch(() => [linkedRule.value, linkedRevision.value, policyMode.value, policyData.value?.revision, props.name, notFound.value] as const, async ([id, rev, mode, head, name]) => {
  if (!id) { linkedOlder.value = null; linkHandled = ''; return }
  // A profile gone from the policy: the rule as it was is still shown.
  const gone = notFound.value && !mode
  if (!gone && (!mode || !head)) return
  const key = `${name}|${id}|${rev}|${head ?? 0}|${gone}`
  if (key === linkHandled) return
  linkHandled = key
  if (!gone && (baseProfile.value?.rules ?? []).some(r => r.id === id)) showRuleSource(id)
  if (!rev || rev === head) { linkedOlder.value = null; return }
  linkedOlder.value = { loading: true, error: '', view: null }
  try {
    const view = await api.getPolicyRule(name, id, { revision: rev })
    if (linkHandled === key) linkedOlder.value = { loading: false, error: '', view }
  } catch (err) {
    if (linkHandled !== key) return
    const e = err as ApiError
    const error = e?.status === 404 && e.code === 'revision_not_kept'
      ? `Revision ${rev} is no longer stored, so rule ${id} cannot be shown as it was. Below is the policy as it is now.`
      : e?.status === 404 ? `Rule ${id} was not in revision ${rev} of this profile.` : describeError(err, 'Could not load the linked rule')
    linkedOlder.value = { loading: false, error, view: null }
  }
}, { immediate: true })

watch(() => [sourceOpen.value, policyData.value?.yaml] as const, ([open]) => {
  if (open && !sourceHighlight.value) sourceHighlight.value = profileRange(policyData.value?.yaml ?? '', props.name)
})

// Focus is "where it was" if it is still there or has only fallen to <body> (a
// disabled Save button drops it there); anything else is a move by the user.
function focusStayed(at: Element | null): boolean {
  // A check that resumes after the editor was left has no focus of its own to judge.
  if (unmounted) return false
  const now = document.activeElement
  return !now || now === document.body || now === at
}

async function revealRefusal(mayMoveFocusToField = true) {
  await nextTick()
  if (unmounted) return
  // A refusal block, else the first field message: the action row now sits
  // after the tool rules, far from the field the message belongs to.
  const target = refusalEl.value?.querySelector<HTMLElement>('[data-test="guard-refusal"], [data-test="profile-save-error"], [data-test="policy-save-conflict"]')
    ?? rootEl.value?.querySelector<HTMLElement>('[data-test="profile-form"] .text-error')
  if (!target) return
  // A field message: focus the field it belongs to, so the next Tab stays on it.
  const input = target.matches('.text-error') && !refusalEl.value?.contains(target)
    ? (() => {
        const group = target.closest('.form-control')
        return group?.querySelector<HTMLElement>('input[type="number"], input[type="text"], input:not([type]), textarea, select')
          ?? group?.querySelector<HTMLElement>('input:checked')
          ?? group?.querySelector<HTMLElement>('input')
      })()
    : null
  if (input && !mayMoveFocusToField) return
  if (input) {
    input.focus({ preventScroll: true })
    input.scrollIntoView?.({ block: 'center', behavior: 'smooth' })
    return
  }
  target.setAttribute('tabindex', '-1')
  target.focus({ preventScroll: true })
  target.scrollIntoView?.({ block: 'center', behavior: 'smooth' })
}

function discard() {
  if (!saved.value) return
  resetDraft()
  listBeforeAllServers = []
  remoteBase.value = null
  clearErrors()
  savedNote.value = ''
  validateTicket++ // an answer for the discarded draft is dropped
}

// --- draft edits from the table ------------------------------------------------
function toggleRule(payload: { list: 'allow' | 'deny'; key: string }) {
  if (policyMode.value) { rules.value = toggleTool(rules.value, payload.list, payload.key, (baseProfile.value?.rules ?? []).map(ruleToDraft)); return }
  const list = draft[payload.list]
  const index = list.indexOf(payload.key)
  if (index >= 0) list.splice(index, 1)
  else list.push(payload.key)
}
function classify(payload: { key: string; tier: string }) {
  if (payload.tier) draft.classify = { ...draft.classify, [payload.key]: payload.tier }
  else removeClassification(payload.key)
}
function removeClassification(key: string) {
  const next = { ...draft.classify }
  delete next[key]
  draft.classify = next
}
// "*" is never added as a name: in servers it is the all-servers scope (#2315).
function addServer(name: string) { if (name !== ALL_SERVERS && !allServers.value && !draft.servers.includes(name)) draft.servers.push(name) }

async function unassign(clientId: string) {
  assignError.value = ''
  const moved = await bindings.setBinding(clientId, { profile: '' })
  if (moved) await loadProfile()
  else assignError.value = describeError(bindings.rowErrors[clientId])
}

function onRenamed(newName: string) {
  renameOpen.value = false
  void profiles.fetchProfiles()
  void router.replace({ name: 'profile-editor', params: { name: newName } })
}
function onDeleted() {
  deleteOpen.value = false
  void profiles.fetchProfiles()
  void router.push({ name: 'profiles' })
}

// A change made elsewhere never overwrites an unsaved draft.
function onChangedElsewhere() {
  if (!saved.value || saving.value || renaming.value) return
  if (dirty.value) {
    changedElsewhere.value = true
    // An untouched remote checkbox follows the stored value even while other edits
    // are pending; it is never sent unless the operator toggles it.
    if (remoteBase.value === null && !policyMode.value) {
      const name = props.name
      void api.getProfile(name).then(view => {
        if (props.name !== name || remoteBase.value !== null) return
        draft.allow_remote = viewAllowRemote(view)
        // Discard must restore the stored switch, not the stale baseline.
        if (saved.value) saved.value = { ...saved.value, allow_remote: viewAllowRemote(view) } as ProfileView
      }).catch(() => { /* the banner already says the profile changed */ })
    }
  } else void load()
}

onMounted(() => {
  void load()
  if (!serversStore.servers.length) void serversStore.fetchServers()
  if (!profiles.loaded) void profiles.fetchProfiles()
  if (canEdit.value && !clients.clients.length) void clients.refreshPresence()
  window.addEventListener(PROFILES_CHANGED_EVENT, onChangedElsewhere)
  window.addEventListener(CLIENT_BINDING_CHANGED_EVENT, onChangedElsewhere)
  window.addEventListener(CREDENTIALS_CHANGED_EVENT, onChangedElsewhere)
  window.addEventListener(POLICY_CHANGED_EVENT, onChangedElsewhere)
})
onBeforeUnmount(() => {
  unmounted = true
  window.removeEventListener(PROFILES_CHANGED_EVENT, onChangedElsewhere)
  window.removeEventListener(CLIENT_BINDING_CHANGED_EVENT, onChangedElsewhere)
  window.removeEventListener(CREDENTIALS_CHANGED_EVENT, onChangedElsewhere)
  window.removeEventListener(POLICY_CHANGED_EVENT, onChangedElsewhere)
  if (validateTimer) clearTimeout(validateTimer)
})
watch(() => props.name, () => {
  renaming.value = false
  // A dialog opened for the previous profile never sends from this page.
  diffOpen.value = false
  pendingCandidate.value = null
  void load(true)
})
</script>
