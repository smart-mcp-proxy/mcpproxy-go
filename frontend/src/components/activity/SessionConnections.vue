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
          <p class="text-lg" data-test="sessions-empty-title">{{ scopeSummary ? `No sessions for ${scopeSummary}` : 'No sessions found' }}</p>
          <p class="text-sm mt-1">{{ scopeSummary ? 'Remove a filter chip above to see more.' : 'Sessions will appear here when MCP clients connect' }}</p>
        </div>

        <div v-else class="overflow-x-auto" data-test="sessions-table">
          <table class="table">
            <thead>
              <tr>
                <th>Session ID</th>
                <th>Client</th>
                <!-- Spec 108-j J11 (FR-033): the credential and profile the
                     session initialized with. Folded away below lg. -->
                <th class="hidden lg:table-cell" data-test="sessions-profile-col">Profile</th>
                <th class="hidden lg:table-cell" data-test="sessions-token-col">Token</th>
                <th>Status</th>
                <th class="hidden 2xl:table-cell">Capabilities</th>
                <th>Tool Calls</th>
                <th>Tokens</th>
                <th>Started</th>
                <th>Last Active</th>
                <th class="whitespace-nowrap">Actions</th>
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
                    <div v-if="session.client_name" class="text-xs text-base-content/60">~{{ session.client_name }} (reported)</div>
                  </template>
                  <template v-else>
                    <div class="font-medium" data-test="sessions-client">{{ session.client_name || 'Unknown' }}</div>
                  </template>
                  <div v-if="session.client_version" class="text-xs text-base-content/60">
                    v{{ session.client_version }}
                  </div>
                  <div v-if="session.from" class="mt-1 min-w-36 text-xs text-base-content/70" data-test="sessions-from">
                    From <ClientFrom :from="session.from" />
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
                    {{ session.status === 'active' ? 'Active' : 'Closed' }}
                  </div>
                </td>
                <td class="hidden 2xl:table-cell">
                  <div class="flex flex-wrap gap-1">
                    <span v-if="session.has_roots" class="badge badge-sm badge-info" title="Client supports roots capability">Roots</span>
                    <span v-if="session.has_sampling" class="badge badge-sm badge-info" title="Client supports sampling capability">Sampling</span>
                    <span
                      v-if="session.experimental && session.experimental.length > 0"
                      class="badge badge-sm badge-warning"
                      :title="`Experimental features: ${session.experimental.join(', ')}`"
                    >
                      Experimental ({{ session.experimental.length }})
                    </span>
                    <span v-if="!session.has_roots && !session.has_sampling && (!session.experimental || session.experimental.length === 0)" class="text-xs text-base-content/40">
                      None
                    </span>
                  </div>
                </td>
                <td><span class="font-mono">{{ session.tool_call_count }}</span></td>
                <td><span class="font-mono text-sm" title="Total tokens used in this session">{{ session.total_tokens.toLocaleString() }}</span></td>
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
                    Tools it sees
                  </router-link>
                  <!-- Link map: "Activity row (Sessions view)" -> session ->
                       `/activity?view=calls&session=<work_session_id>` — the
                       WORK session (Spec 082), falling back to the transport
                       id so a pre-082 row still resolves (toRest() routes
                       either one by the `ws-` prefix rule). -->
                  <router-link
                    :to="scopeQuery.linkTo('activity', { view: 'calls', session: session.work_session_id || session.id })"
                    class="btn btn-xs btn-primary whitespace-nowrap max-sm:min-h-11"
                    title="View activity for this session"
                    data-test="session-view-activity"
                  >
                    View Activity
                  </router-link>
                  </div>
                </td>
              </tr>
            </tbody>
          </table>
        </div>

        <div v-if="sessions.length > 0" class="text-sm text-base-content/60 mt-4 text-center">
          Showing {{ sessions.length }} most recent connections
        </div>
      </div>
    </div>

    <div>
      <div>
        <h3 class="font-semibold text-base">About MCP Sessions</h3>
        <div class="prose prose-sm max-w-none">
          <p>
            MCP sessions represent individual connections from AI clients (like Claude Code) to MCPProxy.
            Each session tracks:
          </p>
          <ul class="text-sm space-y-1 mt-2">
            <li><strong>Tool Calls:</strong> Number of tool invocations made during the session</li>
            <li><strong>Token Usage:</strong> Total tokens consumed across all tool calls</li>
            <li><strong>Duration:</strong> Time from connection to disconnection</li>
          </ul>
          <p class="mt-2 text-xs text-base-content/60">
            Sessions are retained for the 100 most recent connections.
          </p>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import type { MCPSession } from '@/types/api'
import ClientFrom from '@/components/clients/ClientFrom.vue'
import { formatDateTime } from '@/utils/datetime'
import { isScopeParamAvailable, useScopeQuery } from '@/composables/useScopeQuery'
import { useScopeLabels, type ScopeName } from '@/composables/useScopeLabels'
import { profileEditorLink } from '@/utils/profileRoute'
import { profileSourceLabel } from '@/utils/profiles'
import { useProfilesStore } from '@/stores/profiles'

defineProps<{ sessions: MCPSession[] }>()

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

  if (diff < 1000) return 'Just now'
  if (diff < 60000) return `${Math.floor(diff / 1000)}s ago`
  if (diff < 3600000) return `${Math.floor(diff / 60000)}m ago`
  if (diff < 86400000) return `${Math.floor(diff / 3600000)}h ago`
  return `${Math.floor(diff / 86400000)}d ago`
}
</script>
