<!--
  The table of MCP connections (GET /sessions): one row per client connection,
  with the capabilities, token count and credential each one initialized with.

  Until Spec 124 this was the whole Sessions view (Spec 109-k T118). The view
  now lists WORK sessions (SessionsPanel.vue), and this table sits one level
  down in a collapsed "Client connections" section there, unchanged (Spec 134
  R1: nothing a user can read or do is removed).

  The parent (Activity.vue) already polls `GET /sessions` for its own
  session-name join (`loadSessions()`/`sessionsRaw`), so this component takes
  the list as a prop rather than fetching its own copy.
-->
<template>
  <div class="space-y-4">
    <div>
      <div>
        <div v-if="sessions.length === 0" class="text-center py-12 text-base-content/60" data-test="sessions-empty">
          <svg class="w-16 h-16 mx-auto mb-4 opacity-30" fill="none" stroke="currentColor" viewBox="0 0 24 24">
            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M9 12l2 2 4-4m5.618-4.016A11.955 11.955 0 0112 2.944a11.955 11.955 0 01-8.618 3.04A12.02 12.02 0 003 9c0 5.591 3.824 10.29 9 11.622 5.176-1.332 9-6.03 9-11.622 0-1.042-.133-2.052-.382-3.016z" />
          </svg>
          <p class="text-lg" data-test="sessions-empty-title">{{ scopeSummary ? t('activity.sessions.emptyFor', { scope: scopeSummary }) : t('activity.sessions.empty') }}</p>
          <p class="text-sm mt-1">{{ scopeSummary ? t('activity.sessions.emptyHintFiltered') : t('activity.sessions.emptyHint') }}</p>
        </div>

        <div v-else class="overflow-x-auto" data-test="sessions-table">
          <table class="table">
            <thead>
              <tr>
                <th>{{ t('activity.sessions.table.sessionId') }}</th>
                <th>{{ t('activity.sessions.table.client') }}</th>
                <!-- Spec 108-j J11 (FR-033): the credential and profile the
                     session initialized with. Folded away below lg. -->
                <th class="hidden lg:table-cell" data-test="sessions-profile-col">{{ t('activity.sessions.table.profile') }}</th>
                <th class="hidden lg:table-cell" data-test="sessions-token-col">{{ t('activity.sessions.table.token') }}</th>
                <th>{{ t('activity.sessions.table.status') }}</th>
                <th class="hidden 2xl:table-cell">{{ t('activity.sessions.table.capabilities') }}</th>
                <th>{{ t('activity.sessions.table.toolCalls') }}</th>
                <th>{{ t('activity.sessions.table.tokens') }}</th>
                <th>{{ t('activity.sessions.table.started') }}</th>
                <th>{{ t('activity.sessions.table.lastActive') }}</th>
                <th class="whitespace-nowrap">{{ t('activity.sessions.table.actions') }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="session in sessions" :key="session.id" data-test="sessions-row">
                <td>
                  <code class="text-xs bg-base-200 px-2 py-1 rounded" :title="session.id">
                    {{ session.id.substring(0, 12) }}...
                  </code>
                </td>
                <td>
                  <!-- A credentialed client is its display name (a link to the
                       Clients page); the self-reported clientInfo.name is only
                       ever advisory ("~name (reported)"). -->
                  <template v-if="session.client_id">
                    <router-link
                      :to="scopeQuery.linkTo('clients', { client: session.client_id })"
                      class="link link-hover font-medium"
                      data-test="sessions-client"
                    >{{ clientLabel(session.client_id) }}</router-link>
                    <div v-if="session.client_name" class="text-xs text-base-content/60">{{ t('activity.attribution.reported', { name: session.client_name }) }}</div>
                  </template>
                  <template v-else>
                    <div class="font-medium" data-test="sessions-client">{{ session.client_name || t('activity.sessions.unknown') }}</div>
                  </template>
                  <div v-if="session.client_version" class="text-xs text-base-content/60" data-i18n-ignore>
                    v{{ session.client_version }}
                  </div>
                </td>
                <td class="hidden lg:table-cell" data-test="sessions-profile">
                  <router-link
                    v-if="session.profile"
                    :to="profileEditorLink(session.profile)"
                    class="link link-hover text-sm"
                  >{{ profileLabel(session) }}</router-link>
                  <span v-else class="text-xs text-base-content/60">—</span>
                </td>
                <td class="hidden lg:table-cell" data-test="sessions-token">
                  <router-link
                    v-if="showToken(session)"
                    :to="scopeQuery.linkTo('tokens', { token: session.token_name! })"
                    class="link link-hover text-sm"
                  >{{ session.token_name }}</router-link>
                  <span v-else class="text-xs text-base-content/60">—</span>
                </td>
                <td>
                  <div class="badge" :class="session.status === 'active' ? 'badge-success' : 'badge-neutral'">
                    {{ session.status === 'active' ? t('activity.sessions.status.active') : t('activity.sessions.status.closed') }}
                  </div>
                </td>
                <td class="hidden 2xl:table-cell">
                  <div class="flex flex-wrap gap-1">
                    <span v-if="session.has_roots" class="badge badge-sm badge-info" :title="t('activity.sessions.capabilities.rootsTitle')" data-i18n-ignore>Roots</span>
                    <span v-if="session.has_sampling" class="badge badge-sm badge-info" :title="t('activity.sessions.capabilities.samplingTitle')" data-i18n-ignore>Sampling</span>
                    <span
                      v-if="session.experimental && session.experimental.length > 0"
                      class="badge badge-sm badge-warning"
                      :title="t('activity.sessions.capabilities.experimentalTitle', { features: session.experimental.join(', ') })"
                    >
                      {{ t('activity.sessions.capabilities.experimental', { n: session.experimental.length }) }}
                    </span>
                    <span v-if="!session.has_roots && !session.has_sampling && (!session.experimental || session.experimental.length === 0)" class="text-xs text-base-content/40">
                      {{ t('activity.sessions.capabilities.none') }}
                    </span>
                  </div>
                </td>
                <td><span class="font-mono">{{ session.tool_call_count }}</span></td>
                <td><span class="font-mono text-sm" :title="t('activity.sessions.totalTokensTitle')">{{ session.total_tokens.toLocaleString(locale) }}</span></td>
                <td>
                  <div class="text-sm">{{ formatTimestamp(session.start_time) }}</div>
                  <div class="text-xs text-base-content/60">{{ formatRelativeTime(session.start_time) }}</div>
                </td>
                <td>
                  <div class="text-sm">{{ formatTimestamp(session.last_activity) }}</div>
                  <div class="text-xs text-base-content/60">{{ formatRelativeTime(session.last_activity) }}</div>
                </td>
                <td>
                  <div class="flex flex-wrap gap-1">
                  <!-- Link map: "Session row" -> the tools this client sees. -->
                  <router-link
                    v-if="session.client_id && clientFilterAvailable"
                    :to="scopeQuery.linkTo('tools', { client: session.client_id, profile: '' })"
                    class="btn btn-xs btn-outline whitespace-nowrap max-sm:min-h-11"
                    :data-test="`sessions-tools-it-sees-${session.id}`"
                  >
                    {{ t('activity.sessions.toolsItSees') }}
                  </router-link>
                  <!-- Link map: "Activity row (Sessions view)" -> session ->
                       `/activity?view=calls&session=<work_session_id>` — the
                       WORK session (Spec 082), falling back to the transport
                       id so a pre-082 row still resolves (toRest() routes
                       either one by the `ws-` prefix rule). -->
                  <router-link
                    :to="scopeQuery.linkTo('activity', { view: 'calls', session: session.work_session_id || session.id })"
                    class="btn btn-xs btn-primary whitespace-nowrap max-sm:min-h-11"
                    :title="t('activity.sessions.viewActivityTitle')"
                    data-test="session-view-activity"
                  >
                    {{ t('activity.sessions.viewActivity') }}
                  </router-link>
                  </div>
                </td>
              </tr>
            </tbody>
          </table>
        </div>

        <div v-if="sessions.length > 0" class="text-sm text-base-content/60 mt-4 text-center">
          {{ t('activity.sessions.showing', { count: sessions.length }, sessions.length) }}
        </div>
      </div>
    </div>

    <div>
      <div>
        <h3 class="font-semibold text-base">{{ t('activity.sessions.about.title') }}</h3>
        <div class="prose prose-sm max-w-none">
          <p>
            {{ t('activity.sessions.about.intro') }}
          </p>
          <ul class="text-sm space-y-1 mt-2">
            <li><strong>{{ t('activity.sessions.about.toolCallsLabel') }}</strong> {{ t('activity.sessions.about.toolCallsText') }}</li>
            <li><strong>{{ t('activity.sessions.about.tokenUsageLabel') }}</strong> {{ t('activity.sessions.about.tokenUsageText') }}</li>
            <li><strong>{{ t('activity.sessions.about.durationLabel') }}</strong> {{ t('activity.sessions.about.durationText') }}</li>
          </ul>
          <p class="mt-2 text-xs text-base-content/60">
            {{ t('activity.sessions.about.retention') }}
          </p>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import type { MCPSession } from '@/types/api'
import { formatDateTime } from '@/utils/datetime'
import { isScopeParamAvailable, useScopeQuery } from '@/composables/useScopeQuery'
import { useScopeLabels, type ScopeName } from '@/composables/useScopeLabels'
import { profileEditorLink } from '@/utils/profileRoute'
import { profileSourceLabel } from '@/utils/profiles'
import { useProfilesStore } from '@/stores/profiles'

defineProps<{ sessions: MCPSession[] }>()

const { t, locale } = useI18n()
const scopeQuery = useScopeQuery('activity')
const profiles = useProfilesStore()
const { valueLabel, chipLabel } = useScopeLabels()

const clientFilterAvailable = computed(() => isScopeParamAvailable('client'))
const clientLabel = (id: string): string => valueLabel('client', id)

// "Work · locked by credential": the profile title and how it was resolved.
function profileLabel(session: MCPSession): string {
  const title = profiles.titleFor(session.profile)
  const source = profileSourceLabel(session.profile_source)
  return source ? `${title} · ${source}` : title
}

// The client's own credential (`client-<id>`) is the client column already.
function showToken(session: MCPSession): boolean {
  if (!session.token_name) return false
  return !(session.client_id && session.token_name === `client-${session.client_id}`)
}

// "Client: Cursor" for the empty state, from the applied filters.
const scopeSummary = computed(() =>
  scopeQuery.chips.value
    .filter(chip => chip.name === 'profile' || chip.name === 'client' || chip.name === 'token')
    .map(chip => chipLabel(chip.name as ScopeName, chip.value))
    .join(', ')
)

const formatTimestamp = (timestamp: string): string => formatDateTime(timestamp)

const formatRelativeTime = (timestamp: string): string => {
  const now = Date.now()
  const time = new Date(timestamp).getTime()
  const diff = now - time

  if (diff < 1000) return t('activity.relative.justNow')
  if (diff < 60000) return t('activity.relative.secondsAgo', { n: Math.floor(diff / 1000) })
  if (diff < 3600000) return t('activity.relative.minutesAgo', { n: Math.floor(diff / 60000) })
  if (diff < 86400000) return t('activity.relative.hoursAgo', { n: Math.floor(diff / 3600000) })
  return t('activity.relative.daysAgo', { n: Math.floor(diff / 86400000) })
}
</script>
