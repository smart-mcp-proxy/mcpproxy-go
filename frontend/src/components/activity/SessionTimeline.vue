<!--
  Spec 124 PR-3 (FR-061..FR-064): one page of a work session's failure
  timeline, from GET /api/v1/work-sessions/{id}/timeline.

  The address is the state: `?view=sessions&ws=<id>&at=<position>` names the
  session and the row the page is positioned at (`first_failure` when absent,
  `failure:<n>`, `row:<activity id>`, `end`), so a timeline can be shared and
  reloaded. Stepping to another failure rewrites `at`; loading earlier or later
  rows widens the page around the same position.

  Rows come without argument and response bodies. A row's bodies are fetched
  only when the row is expanded, through the same door (`at=row:<id>` with no
  context and `include_bodies`), so a scoped caller reads them under the same
  rules as the page.
-->
<template>
  <div class="session-timeline space-y-4" data-test="session-timeline">
    <div class="flex flex-wrap items-center gap-x-3 gap-y-2">
      <router-link
        :to="listLink"
        class="btn btn-sm btn-outline gap-1 max-sm:min-h-11 border-[var(--ds-border)]"
        data-test="timeline-back"
      >
        <svg class="w-4 h-4" fill="none" stroke="currentColor" viewBox="0 0 24 24" aria-hidden="true">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M15 19l-7-7 7-7" />
        </svg>
        {{ t('activity.timeline.back') }}
      </router-link>
      <h2 class="text-lg font-semibold min-w-0 break-all outline-none" tabindex="-1" data-test="timeline-heading">{{ t('activity.timeline.heading') }}</h2>
      <code class="text-xs bg-base-200 px-2 py-1 rounded break-all" data-test="timeline-session-id">{{ sessionId }}</code>
    </div>

    <!-- A session that is not there, is not the caller's, or has nothing in
         the caller's reach: the door answers the same 404 for all three. -->
    <div v-if="notFound" class="card bg-base-100 shadow-sm" role="alert" data-test="timeline-not-found">
      <div class="card-body items-center text-center py-10">
        <p class="text-lg">{{ t('activity.timeline.notFound.title') }}</p>
        <p class="text-sm text-base-content/70">
          {{ t('activity.timeline.notFound.hint') }}
        </p>
        <router-link :to="listLink" class="btn btn-sm btn-primary mt-2 max-sm:min-h-11" data-test="timeline-back-to-list">
          {{ t('activity.timeline.notFound.back') }}
        </router-link>
      </div>
    </div>

    <div v-else-if="error" class="alert alert-error" role="alert" data-test="timeline-error">
      <UiIcon name="alert" class="w-5 h-5" />
      <span>{{ error }}</span>
      <div class="flex flex-wrap gap-2">
        <button
          v-if="at !== TIMELINE_AT_DEFAULT"
          type="button"
          class="btn btn-sm btn-ghost max-sm:min-h-11"
          data-test="timeline-open-first-failure"
          @click="goTo(TIMELINE_AT_DEFAULT)"
        >{{ t('activity.timeline.openFirstFailure') }}</button>
        <button
          type="button"
          class="btn btn-sm btn-ghost gap-2 max-sm:min-h-11"
          data-test="timeline-retry"
          :aria-disabled="loading ? 'true' : undefined"
          :class="{ 'btn-disabled': loading }"
          @click="retry()"
        >
          <span v-if="loading" class="loading loading-spinner loading-xs" aria-hidden="true"></span>
          {{ loading ? t('activity.sessionsPanel.retrying') : t('common.actions.retry') }}
        </button>
      </div>
    </div>

    <div v-else-if="!page" class="flex justify-center py-12" role="status" data-test="timeline-loading">
      <span class="loading loading-spinner loading-lg" aria-hidden="true"></span>
      <span class="sr-only">{{ t('activity.timeline.loading') }}</span>
    </div>

    <template v-else>
      <!-- What the list row shows, in full, plus what only this screen has. -->
      <div class="card bg-base-100 shadow-sm">
        <div class="card-body py-3 gap-3 max-sm:p-3">
          <dl class="grid grid-cols-2 sm:grid-cols-3 xl:grid-cols-6 gap-x-4 gap-y-2 text-sm" data-test="timeline-facts">
            <div v-for="fact in facts" :key="fact.label" class="min-w-0">
              <dt class="text-xs text-base-content/70">{{ fact.label }}</dt>
              <dd class="break-words">
                <router-link v-if="fact.to" :to="fact.to" class="link link-hover">{{ fact.value }}</router-link>
                <template v-else>{{ fact.value }}</template>
                <div v-if="fact.note" class="text-xs text-base-content/70">{{ fact.note }}</div>
              </dd>
            </div>
          </dl>

          <div class="flex flex-wrap items-center gap-2">
            <StateTag :tone="session.status === 'active' ? 'ok' : 'off'">{{ session.status === 'active' ? t('activity.sessionsPanel.statusWord.active') : t('activity.timeline.ended') }}</StateTag>
            <StateTag v-if="session.rebuilt" tone="off" :title="t('activity.timeline.rebuiltTitle')">{{ t('activity.sessionsPanel.rebuilt') }}</StateTag>
            <StateTag v-if="session.ownerless" tone="off" :title="OWNERLESS_NOTE" data-test="timeline-ownerless">{{ t('activity.sessionsPanel.noSingleOwner') }}</StateTag>
            <div class="flex-1"></div>
            <!-- FR-065: the session's rows in the Tool calls view. -->
            <router-link
              :to="callsLink"
              class="btn btn-sm btn-outline max-sm:min-h-11 border-[var(--ds-border)]"
              data-test="timeline-calls-link"
              @click="onCallsClick"
            >{{ t('activity.sessionsPanel.callsTitle') }}</router-link>
          </div>

          <!-- The page's "View as" and token chips narrow the list of sessions.
               A timeline is one session, whoever made it. -->
          <p v-if="scopeNote" class="text-xs text-base-content/70" data-test="timeline-scope-note">{{ scopeNote }}</p>
          <div
            v-if="session.truncated_start_at"
            class="soft-panel tone-review rounded px-3 py-2 text-sm"
            data-test="timeline-truncated-start"
          >
            {{ t('activity.timeline.truncatedStart', { date: formatDateTimeMillis(session.truncated_start_at) }) }}
          </div>
          <div
            v-if="page.earlier_failures_not_stored"
            class="soft-panel tone-review rounded px-3 py-2 text-sm"
            data-test="timeline-earlier-failures"
          >
            {{ t('activity.timeline.hadFailures', { count: page.lifetime_failures }, page.lifetime_failures) }}
            {{ t('activity.timeline.failuresStillStored', { count: page.failure_total }, page.failure_total) }}
          </div>
        </div>
      </div>

      <div class="card bg-base-100 shadow-sm">
        <div class="card-body py-3 gap-3 max-sm:p-3">
          <div class="flex flex-wrap items-center gap-2">
            <!-- A step that does not exist is `aria-disabled`, not `disabled`:
                 the step to the first or the last failure would otherwise take
                 the keyboard focus away from the button that made it. -->
            <div class="join">
              <button
                type="button"
                class="btn btn-sm join-item max-sm:min-h-11"
                data-test="timeline-prev-failure"
                :aria-disabled="navigation.prev ? undefined : 'true'"
                :class="{ 'btn-disabled': !navigation.prev }"
                @click="navigation.prev && goTo(navigation.prev)"
              >
                <svg class="w-4 h-4" fill="none" stroke="currentColor" viewBox="0 0 24 24" aria-hidden="true">
                  <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M15 19l-7-7 7-7" />
                </svg>
                {{ t('activity.timeline.previousFailure') }}
              </button>
              <button
                type="button"
                class="btn btn-sm join-item max-sm:min-h-11"
                data-test="timeline-next-failure"
                :aria-disabled="navigation.next ? undefined : 'true'"
                :class="{ 'btn-disabled': !navigation.next }"
                @click="navigation.next && goTo(navigation.next)"
              >
                {{ t('activity.timeline.nextFailure') }}
                <svg class="w-4 h-4" fill="none" stroke="currentColor" viewBox="0 0 24 24" aria-hidden="true">
                  <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M9 5l7 7-7 7" />
                </svg>
              </button>
            </div>
            <span class="text-sm font-medium" role="status" aria-live="polite" data-test="timeline-failure-label">{{ navigation.label }}</span>
            <span v-if="loading" class="loading loading-spinner loading-xs" aria-hidden="true"></span>
            <div class="flex-1"></div>
            <span class="text-xs text-base-content/70" data-test="timeline-range">{{ rangeText }}</span>
            <!-- "Load earlier/later rows" changes the range and nothing else
                 that is announced: say it. A step to another failure has the
                 label above. -->
            <span class="sr-only" role="status" aria-live="polite" data-test="timeline-range-announce">{{ rangeAnnounced }}</span>
            <!-- An active session grows: read the same page again. -->
            <button
              type="button"
              class="btn btn-sm btn-outline gap-2 max-sm:min-h-11 border-[var(--ds-border)]"
              data-test="timeline-refresh"
              :aria-disabled="loading ? 'true' : undefined"
              :class="{ 'btn-disabled': loading }"
              @click="refresh()"
            >
              <UiIcon name="refresh" class="w-4 h-4" :class="{ 'animate-spin': loading }" />
              {{ t('common.actions.refresh') }}
            </button>
            <button
              type="button"
              class="btn btn-sm btn-outline max-sm:min-h-11 border-[var(--ds-border)]"
              data-test="timeline-open-end"
              :aria-disabled="at === 'end' ? 'true' : undefined"
              :class="{ 'btn-disabled': at === 'end' }"
              @click="at === 'end' || goTo('end')"
            >{{ t('activity.timeline.latestRows') }}</button>
          </div>

          <div v-if="page.has_before" class="flex justify-center">
            <button
              type="button"
              class="btn btn-sm btn-ghost max-sm:min-h-11"
              data-test="timeline-load-earlier"
              :aria-disabled="loading ? 'true' : undefined"
              :class="{ 'btn-disabled': loading }"
              @click="loadEarlier"
            >{{ before >= TIMELINE_CONTEXT_MAX ? t('activity.timeline.continueEarliest') : t('activity.timeline.loadEarlier') }}</button>
          </div>

          <div class="overflow-x-auto">
            <table class="table table-sm w-full table-fixed max-sm:[&_td]:px-1.5 max-sm:[&_th]:px-1.5" data-test="timeline-table">
              <caption class="sr-only">
                {{ t('activity.timeline.table.caption') }}
              </caption>
              <thead>
                <tr>
                  <th class="w-[5.75rem] sm:w-[6.5rem]">{{ t('activity.timeline.table.time') }}</th>
                  <th>{{ t('activity.timeline.table.whatHappened') }}</th>
                  <!-- Below sm the result is printed inside "What happened". -->
                  <th class="hidden sm:table-cell sm:w-28">{{ t('activity.timeline.table.result') }}</th>
                  <th class="hidden sm:table-cell sm:w-28">{{ t('activity.timeline.table.duration') }}</th>
                  <th class="w-12 max-sm:w-14"><span class="sr-only">{{ t('activity.timeline.table.details') }}</span></th>
                </tr>
              </thead>
              <tbody>
                <template v-for="row in page.rows" :key="row.index">
                  <tr
                    data-test="timeline-row"
                    :data-index="row.index"
                    :data-kind="row.kind"
                    :data-failed="row.failed ? 'true' : undefined"
                    :data-position="row.index === page.position ? 'true' : undefined"
                    :aria-current="row.index === page.position ? 'true' : undefined"
                    :class="rowClass(row)"
                  >
                    <td class="whitespace-nowrap font-mono text-xs align-top" :title="formatDateTimeMillis(row.at)">
                      <span data-test="timeline-time">{{ formatTimeMillis(row.at) }}</span>
                    </td>

                    <!-- Start and end of the session: derived rows, nothing stored. -->
                    <td v-if="isBoundary(row)" :colspan="columnCount - 1" class="text-sm text-base-content/70 break-words">
                      {{ row.kind === 'session_start' ? t('activity.timeline.sessionStarted') : t('activity.timeline.sessionEnded') }}
                      <span class="text-xs">· {{ formatDateTimeMillis(row.at) }}</span>
                    </td>

                    <template v-else>
                      <td class="min-w-0 align-top">
                        <!-- An upstream event: why a call one row later could not work. -->
                        <div v-if="row.kind === 'upstream_event'" class="flex flex-wrap items-center gap-x-2 gap-y-1 text-sm">
                          <UiIcon name="plug" class="w-4 h-4 shrink-0" />
                          <span class="font-medium break-all">{{ row.activity?.server_name || t('activity.timeline.upstream') }}</span>
                          <span>{{ upstreamEventLabel(row.activity) }}</span>
                          <!-- Repeats within a minute are one row at the time of the
                               first; the last one may be what a later call ran into. -->
                          <span v-if="eventCount(row) > 1" class="text-xs" data-test="timeline-event-repeats">
                            ×{{ eventCount(row) }}<template v-if="eventLastAt(row)">, {{ t('activity.timeline.lastAt', { time: eventLastAt(row) }) }}</template>
                          </span>
                          <StateTag v-if="row.precedes_session" tone="off">{{ t('activity.timeline.beforeSession') }}</StateTag>
                        </div>
                        <div v-else class="flex flex-wrap items-center gap-x-2 gap-y-1 min-w-0">
                          <!-- A name wraps after ":" and "_" (the <wbr> hints); a
                               break inside a word is left to one word that is
                               longer than the line. -->
                          <code
                            v-if="toolLabel(row)"
                            class="text-sm bg-base-200 px-2 py-0.5 rounded min-w-0 max-w-full [overflow-wrap:anywhere]"
                            data-test="timeline-tool"
                          ><template v-for="(part, i) in softBreakSegments(toolLabel(row))" :key="i"><wbr v-if="i > 0" />{{ part }}</template></code>
                          <span v-if="kindLabel(row)" class="text-xs text-base-content/70">{{ kindLabel(row) }}</span>
                        </div>
                        <!-- An error on a row that is not the counted failure (the
                             built-in wrapper of the call above it) repeats that
                             failure's text: one line here, whole in the details. -->
                        <div
                          v-if="isRepeatedError(row)"
                          class="text-xs mt-0.5 truncate text-base-content/70"
                          :title="rowMessage(row)"
                          data-test="timeline-message"
                        >{{ rowMessage(row) }}</div>
                        <div
                          v-else-if="rowMessage(row) || eventCode(row)"
                          class="text-xs mt-0.5 break-words"
                          :class="row.failed ? '' : 'text-base-content/70'"
                          data-test="timeline-message"
                        >
                          {{ rowMessage(row) }}
                          <code v-if="eventCode(row)" class="ml-1 [overflow-wrap:anywhere]" data-test="timeline-code"><template v-for="(part, i) in softBreakSegments(eventCode(row))" :key="i"><wbr v-if="i > 0" />{{ part }}</template></code>
                        </div>
                        <div class="sm:hidden mt-1" data-test="timeline-result-narrow">
                          <StateTag v-if="resultTone(row)" :tone="resultTone(row)!">{{ resultLabel(row) }}</StateTag>
                          <span v-else class="text-xs text-base-content/70">{{ resultLabel(row) }}</span>
                        </div>
                      </td>
                      <td class="hidden sm:table-cell align-top">
                        <StateTag v-if="resultTone(row)" :tone="resultTone(row)!">{{ resultLabel(row) }}</StateTag>
                        <span v-else class="text-sm text-base-content/70">{{ resultLabel(row) }}</span>
                      </td>
                      <td class="hidden sm:table-cell whitespace-nowrap text-sm align-top" data-test="timeline-duration">
                        {{ durationText(row) }}
                      </td>
                      <td class="align-top">
                        <button
                          type="button"
                          class="btn btn-xs btn-ghost max-sm:min-h-11 max-sm:min-w-11"
                          :aria-expanded="isExpanded(row)"
                          :aria-controls="`timeline-detail-${row.index}`"
                          :aria-label="isExpanded(row)
                            ? t('activity.timeline.hideDetailsAria', { subject: toolLabel(row) || kindLabel(row) || t('activity.timeline.theRow'), time: formatTimeMillis(row.at) })
                            : t('activity.timeline.showDetailsAria', { subject: toolLabel(row) || kindLabel(row) || t('activity.timeline.theRow'), time: formatTimeMillis(row.at) })"
                          :data-test="`timeline-expand-${row.index}`"
                          @click="toggle(row)"
                        >
                          <svg class="w-4 h-4 transition-transform" :class="isExpanded(row) ? 'rotate-90' : ''" fill="none" stroke="currentColor" viewBox="0 0 24 24" aria-hidden="true">
                            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M9 5l7 7-7 7" />
                          </svg>
                        </button>
                      </td>
                    </template>
                  </tr>

                  <tr v-if="!isBoundary(row) && isExpanded(row)" class="timeline-row-detail">
                    <td :colspan="columnCount" :id="`timeline-detail-${row.index}`" :data-test="`timeline-detail-${row.index}`">
                      <dl class="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-3 gap-x-4 gap-y-1 text-xs mb-2">
                        <div v-for="item in detailFacts(row)" :key="item.label" class="min-w-0">
                          <dt class="inline text-base-content/70">{{ item.label }}: </dt>
                          <dd class="inline break-all">{{ item.value }}</dd>
                        </div>
                      </dl>
                      <p v-if="detailMessage(row)" class="text-sm break-words mb-2" :data-test="`timeline-detail-message-${row.index}`">{{ detailMessage(row) }}</p>
                      <!-- The error the built-in call answered the agent with, when it differs. -->
                      <p v-if="variantError(row)" class="text-sm break-words mb-2" :data-test="`timeline-variant-error-${row.index}`">
                        <span class="text-base-content/70">{{ t('activity.timeline.answeredBy', { tool: (bodyState(row)?.callTool ?? row.call_tool)?.tool_name }) }}</span> {{ variantError(row) }}
                      </p>

                      <div :data-test="`timeline-bodies-${row.index}`">
                        <p v-if="row.kind === 'upstream_event'" class="text-sm text-base-content/70">
                          {{ t('activity.timeline.bodies.noEventBodies') }}
                        </p>
                        <p v-else-if="bodyState(row)?.loading" class="text-sm text-base-content/70">
                          <span class="loading loading-spinner loading-xs"></span> {{ t('activity.timeline.bodies.loading') }}
                        </p>
                        <div v-else-if="bodyState(row)?.error" class="text-sm">
                          {{ bodyState(row)?.error }}
                          <button type="button" class="btn btn-xs btn-ghost max-sm:min-h-11" @click="loadBodies(row)">{{ t('common.actions.retry') }}</button>
                        </div>
                        <!-- Retention removed the bodies, and no built-in call folded
                             into the row has any of its own (a row with one is read
                             first, then told apart below). -->
                        <p v-else-if="(row.bodies_removed && !row.call_tool) || (bodyState(row)?.removed && !hasBody(bodyState(row)?.callTool))" class="text-sm text-base-content/70">
                          {{ t('activity.timeline.bodies.removed') }}
                        </p>
                        <template v-else-if="bodyState(row)?.record">
                          <!-- Retention removed this row's bodies; the built-in call
                               folded into it still has its own. -->
                          <p v-if="row.bodies_removed || bodyState(row)?.removed" class="text-sm text-base-content/70 mb-2">
                            {{ t('activity.timeline.bodies.ownRemoved', { tool: bodyState(row)?.callTool?.tool_name }) }}
                          </p>
                          <div class="text-xs font-semibold mb-1">{{ t('activity.timeline.bodies.arguments') }}</div>
                          <pre v-if="hasArguments(row)" class="bg-base-200 rounded p-2 text-xs overflow-auto max-h-64 whitespace-pre-wrap break-all">{{ argumentsText(row) }}</pre>
                          <p v-else class="text-sm text-base-content/70">{{ t('activity.timeline.bodies.noArguments') }}</p>
                          <div class="text-xs font-semibold mt-2 mb-1">
                            {{ t('activity.timeline.bodies.response') }}
                            <span v-if="bodyState(row)?.record?.response_truncated" class="font-normal text-base-content/70">{{ t('activity.timeline.bodies.truncatedNote') }}</span>
                          </div>
                          <pre v-if="bodyState(row)?.record?.response" class="bg-base-200 rounded p-2 text-xs overflow-auto max-h-64 whitespace-pre-wrap break-all">{{ bodyState(row)?.record?.response }}</pre>
                          <p v-else class="text-sm text-base-content/70">{{ t('activity.timeline.bodies.noResponse') }}</p>
                          <p v-if="bodyState(row)?.callToolRemoved" class="text-sm text-base-content/70 mt-2" :data-test="`timeline-variant-removed-${row.index}`">
                            {{ t('activity.timeline.bodies.variantRemoved', { tool: bodyState(row)?.callTool?.tool_name }) }}
                          </p>
                          <!-- The call_tool_* row folded into this call can hold more:
                               the upstream result before the reply was shortened. -->
                          <template v-if="variantResponse(row)">
                            <div class="text-xs font-semibold mt-2 mb-1" :data-test="`timeline-variant-response-${row.index}`">
                              {{ t('activity.timeline.bodies.variantResponse', { tool: bodyState(row)?.callTool?.tool_name }) }}
                            </div>
                            <pre class="bg-base-200 rounded p-2 text-xs overflow-auto max-h-64 whitespace-pre-wrap break-all">{{ variantResponse(row) }}</pre>
                          </template>
                        </template>
                      </div>
                    </td>
                  </tr>
                </template>
              </tbody>
            </table>
          </div>

          <div v-if="page.has_after" class="flex justify-center">
            <button
              type="button"
              class="btn btn-sm btn-ghost max-sm:min-h-11"
              data-test="timeline-load-later"
              :aria-disabled="loading ? 'true' : undefined"
              :class="{ 'btn-disabled': loading }"
              @click="loadLater"
            >{{ after >= TIMELINE_CONTEXT_MAX ? t('activity.timeline.continueLatest') : t('activity.timeline.loadLater') }}</button>
          </div>
        </div>
      </div>

      <!-- FR-064: the same view from the command line. -->
      <div class="card bg-base-100 shadow-sm">
        <div class="card-body py-3 gap-2 max-sm:p-3">
          <div class="text-xs text-base-content/70">{{ t('activity.timeline.cli.heading') }}</div>
          <div class="flex flex-wrap items-center gap-2">
            <code class="flex-1 min-w-0 bg-base-200 rounded px-2 py-1.5 text-xs break-all select-all" data-test="timeline-cli">{{ cliCommand }}</code>
            <button
              type="button"
              class="btn btn-sm btn-outline gap-1 max-sm:min-h-11 border-[var(--ds-border)]"
              data-test="timeline-copy-cli"
              @click="copyCli"
            >
              <UiIcon :name="copied === 'yes' ? 'check' : 'copy'" class="w-4 h-4" />
              {{ copied === 'yes' ? t('activity.timeline.cli.copied') : copied === 'no' ? t('activity.timeline.cli.notCopied') : t('activity.timeline.cli.copy') }}
            </button>
          </div>
        </div>
      </div>
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onUnmounted, reactive, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRoute, type RouteLocationRaw } from 'vue-router'
import api from '@/services/api'
import type {
  ActivityRecord,
  WorkSession,
  WorkSessionTimelineResponse,
  WorkSessionTimelineRow,
} from '@/types/api'
import { useScopeQuery } from '@/composables/useScopeQuery'
import { useScopeLabels } from '@/composables/useScopeLabels'
import { useProfilesStore } from '@/stores/profiles'
import { useAuthStore } from '@/stores/auth'
import { profileEditorLink } from '@/utils/profileRoute'
import { profileSourceLabel } from '@/utils/profiles'
import { activityDurationMs, formatDuration, formatType, statusPresentation } from '@/utils/activity'
import { formatDateTimeMillis, formatTimeMillis } from '@/utils/datetime'
import type { StatusTone } from '@/utils/healthTone'
import {
  TIMELINE_AT_DEFAULT,
  TIMELINE_CONTEXT_DEFAULT,
  TIMELINE_CONTEXT_MAX,
  TIMELINE_CONTEXT_STEP,
  OWNERLESS_NOTE,
  WORK_SESSION_CONNECTIONS_COUNTED,
  callToolCarrier,
  callToolResponseAdds,
  failureNavigation,
  formatSessionDuration,
  isCallToolMirror,
  isRecoveryEvent,
  normalizeTimelineAt,
  sessionCallsPatch,
  sessionTokenName,
  softBreakSegments,
  timelineCallName,
  timelineCliCommand,
  upstreamEventLabel,
} from '@/utils/workSessions'
import StateTag from '@/components/StateTag.vue'
import UiIcon from '@/components/UiIcon.vue'

/** `open-calls`: the session's Tool calls link was followed in this tab. */
const emit = defineEmits<{ (e: 'open-calls', session: string): void }>()
function onCallsClick(event: MouseEvent): void {
  if (event.button === 0 && !event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey) emit('open-calls', sessionId.value)
}

const { t } = useI18n()
const route = useRoute()
const scopeQuery = useScopeQuery('activity')
const profiles = useProfilesStore()
const authStore = useAuthStore()
const { valueLabel } = useScopeLabels()

// ---- address ---------------------------------------------------------------

const sessionId = computed(() => scopeQuery.state.ws || '')
/** A malformed position in a hand-edited address reads as the default. */
const at = computed(() => normalizeTimelineAt(scopeQuery.state.at))

/** The Sessions list this timeline was opened from: the same address without it. */
const listLink = computed<RouteLocationRaw>(() => {
  const query: Record<string, string | string[] | null> = {}
  for (const [key, value] of Object.entries(route.query)) {
    if (value === undefined || key === 'ws' || key === 'at') continue
    query[key] = value as string | string[] | null
  }
  query.view = 'sessions'
  return { path: route.path, query }
})

function goTo(position: string): void {
  scopeQuery.set({ at: position === TIMELINE_AT_DEFAULT ? undefined : position })
}

// ---- page ------------------------------------------------------------------

const before = ref(TIMELINE_CONTEXT_DEFAULT)
const after = ref(TIMELINE_CONTEXT_DEFAULT)
const page = ref<WorkSessionTimelineResponse | null>(null)
/** The position and width of the page on screen, as opposed to the one being asked for. */
const shown = ref({ at: TIMELINE_AT_DEFAULT, before: TIMELINE_CONTEXT_DEFAULT, after: TIMELINE_CONTEXT_DEFAULT })
const loading = ref(false)
const error = ref('')
const notFound = ref(false)
let loadSeq = 0
/** The range of the page, said to a screen reader after more rows were loaded. */
const rangeAnnounced = ref('')
/** Set by "load earlier/later rows" for the request it starts: which end grew. */
let announceRange: '' | 'earlier' | 'later' = ''
/** Scroll to the positioned row after a load that moved the position. */
let scrollToPosition = true

const statusOf = (err: unknown): number | undefined =>
  typeof (err as { status?: unknown })?.status === 'number' ? (err as { status: number }).status : undefined

async function load(): Promise<void> {
  const id = sessionId.value
  if (!id) return
  const seq = ++loadSeq
  const asked = { at: at.value, before: before.value, after: after.value }
  // The request that "load earlier/later rows" started says its range; a
  // step or a refresh that follows does not inherit that.
  const announce = announceRange
  announceRange = ''
  loading.value = true
  try {
    const response = await api.getWorkSessionTimeline(id, asked)
    if (seq !== loadSeq) return
    // Spec 124 US1 scenario 6: a session that never failed opens at its most
    // recent row. The door's default is the first failure, and with none it
    // answers with the earliest row, so an address that names no position
    // moves to the end.
    if (!scopeQuery.state.at && response.session.failures === 0 && response.total_rows > 0) {
      goTo('end')
      return
    }
    // The button that asked (Retry, "Open at the first failure") goes away
    // with the error it belongs to, and the keyboard focus with it.
    const recovered = !!error.value || notFound.value
    page.value = response
    shown.value = asked
    error.value = ''
    notFound.value = false
    if (recovered) void nextTick(() => { if (focusLost()) document.querySelector<HTMLElement>('[data-test="timeline-heading"]')?.focus() })
    rangeAnnounced.value = announce ? t('activity.timeline.nowShowing', { range: rangeText.value }) : ''
    // Bodies belong to the answer they were read with: the core may have
    // masked a response since. The rows that are open are read again.
    bodiesEpoch++
    bodies.clear()
    for (const row of response.rows) if (isExpanded(row)) void loadBodies(row)
    if (scrollToPosition) {
      scrollToPosition = false
      void nextTick(revealPosition)
    }
    if (announce) void nextTick(() => keepFocus(announce))
  } catch (err) {
    if (seq !== loadSeq) return
    rangeAnnounced.value = ''
    page.value = null
    if (statusOf(err) === 404) {
      notFound.value = true
      error.value = ''
    } else {
      notFound.value = false
      error.value = err instanceof Error && err.message ? err.message : t('activity.timeline.loadFailed')
    }
  } finally {
    if (seq === loadSeq) loading.value = false
  }
}

/** Retry reads the same page once: a second press while it is read asks for nothing. */
function retry(): void {
  // Not `disabled` while reading: that would take the keyboard focus away.
  if (loading.value) return
  void load()
}

/**
 * "Load earlier/later rows" goes away once there are no more rows on its side,
 * and takes the keyboard focus with it. Focus then moves to the nearest row of
 * that end of the table: the rows that were asked for start there.
 */
function focusLost(): boolean {
  const active = document.activeElement
  return !active || active === document.body || !active.isConnected
}
function keepFocus(end: 'earlier' | 'later'): void {
  if (!focusLost()) return
  const buttons = document.querySelectorAll<HTMLElement>('[data-test="session-timeline"] [data-test^="timeline-expand-"]')
  const target = end === 'earlier' ? buttons[0] : buttons[buttons.length - 1]
  ;(target ?? document.querySelector<HTMLElement>('[data-test="timeline-heading"]'))?.focus()
}

function revealPosition(): void {
  const el = document.querySelector('[data-test="timeline-row"][data-position="true"]')
  if (el && typeof (el as HTMLElement).scrollIntoView === 'function') {
    ;(el as HTMLElement).scrollIntoView({ block: 'center' })
  }
}

// A new position keeps the amount of context the page has (US1 scenario 4):
// after "load earlier rows", the next failure opens just as wide.
/** Set while a page at `end` is given a fixed anchor: not a new position. */
let reanchoring = false
watch([sessionId, at], () => {
  // Bodies read at the old position go with it, as on Refresh: the core may
  // have masked a response since, and the row can come back on a later page.
  bodiesEpoch++
  bodies.clear()
  if (reanchoring) {
    reanchoring = false
  } else {
    expanded.clear()
    scrollToPosition = true
  }
  void load()
})

/**
 * Reads the page again. Bodies read earlier are dropped with it: the core may
 * mask a response once its sensitive-data scan has finished, and a row that is
 * opened again must show what the door answers now.
 */
function refresh(): void {
  // Not `disabled` while reading: that would take the keyboard focus away.
  if (loading.value) return
  bodiesEpoch++ // an answer still on its way was asked before this refresh
  bodies.clear()
  expanded.clear()
  void load()
}

/** The first or the last stored row of the page: where a page past the door's
 * limit continues from. */
function edgeRowAt(edge: 'first' | 'last'): string | undefined {
  const rows = (page.value?.rows ?? []).filter(row => row.activity?.id)
  const row = edge === 'first' ? rows[0] : rows[rows.length - 1]
  return row?.activity?.id ? `row:${row.activity.id}` : undefined
}

function loadEarlier(): void {
  // Not `disabled` while reading: that would take the keyboard focus away.
  if (loading.value) return
  announceRange = 'earlier'
  if (before.value >= TIMELINE_CONTEXT_MAX) {
    // The door's limit: continue from the earliest row shown, looking back.
    const anchor = edgeRowAt('first')
    if (!anchor) {
      announceRange = ''
      return
    }
    before.value = TIMELINE_CONTEXT_STEP
    after.value = TIMELINE_CONTEXT_DEFAULT
    goTo(anchor)
    return
  }
  before.value = Math.min(before.value + TIMELINE_CONTEXT_STEP, TIMELINE_CONTEXT_MAX)
  loadAround()
}

/**
 * Reads the wider page. `end` is not a fixed row: it moves while a session is
 * running, and a session that had ended when this page was read resumes when
 * its connection makes another call (FR-015). So a page opened there is
 * widened around the row it shows: the rows the operator is reading stay,
 * whatever has arrived since.
 */
function loadAround(): void {
  const current = page.value
  if (shown.value.at === 'end' && current) {
    const positioned = current.rows.find(row => row.index === current.position)
    const anchor = positioned?.activity?.id ? `row:${positioned.activity.id}` : edgeRowAt('last')
    if (anchor) {
      // The same rows around a fixed row: what is open stays open.
      reanchoring = true
      goTo(anchor)
      return
    }
  }
  void load()
}

function loadLater(): void {
  // Not `disabled` while reading: that would take the keyboard focus away.
  if (loading.value) return
  announceRange = 'later'
  if (after.value >= TIMELINE_CONTEXT_MAX) {
    const anchor = edgeRowAt('last')
    if (!anchor) {
      announceRange = ''
      return
    }
    before.value = TIMELINE_CONTEXT_DEFAULT
    after.value = TIMELINE_CONTEXT_STEP
    goTo(anchor)
    return
  }
  after.value = Math.min(after.value + TIMELINE_CONTEXT_STEP, TIMELINE_CONTEXT_MAX)
  loadAround()
}

const session = computed<WorkSession>(() => page.value!.session)

const navigation = computed(() =>
  page.value ? failureNavigation(page.value, shown.value.at) : { label: '', prev: undefined, next: undefined })

const rangeText = computed(() => {
  const rows = page.value?.rows ?? []
  if (rows.length === 0) return t('activity.timeline.range.zero', { total: page.value?.total_rows ?? 0 })
  return t('activity.timeline.range.span', {
    from: rows[0].index + 1,
    to: rows[rows.length - 1].index + 1,
    total: page.value!.total_rows,
  })
})

// ---- session facts ---------------------------------------------------------

interface Fact { label: string; value: string; note?: string; to?: RouteLocationRaw }

/** The summary tells this many connections apart and stops counting there. */
function connectionsText(count: number | undefined): string | undefined {
  if (!count) return undefined
  if (count >= WORK_SESSION_CONNECTIONS_COUNTED) return t('activity.timeline.connections.orMore', { n: WORK_SESSION_CONNECTIONS_COUNTED })
  return t('activity.timeline.connections.count', { count }, count)
}

const facts = computed<Fact[]>(() => {
  const s = session.value
  const out: Fact[] = []
  const token = sessionTokenName(s)
  // A signed-in user of the server edition has a token page of their own and
  // no client roster. A link names its subject only: the page filters do not
  // apply to a timeline and must not narrow the page it leads to.
  const isTenant = authStore.principalKind === 'tenant'
  out.push(token
    ? { label: t('activity.timeline.facts.agentToken'), value: token, to: isTenant ? { path: '/my/tokens' } : scopeQuery.linkTo('tokens', { token, profile: '', client: '' }) }
    : { label: t('activity.timeline.facts.agentToken'), value: '—' })
  if (s.client_id) {
    out.push({
      label: t('activity.timeline.facts.client'),
      value: valueLabel('client', s.client_id),
      note: s.client_name ? t('activity.attribution.reported', { name: s.client_name }) : undefined,
      to: isTenant ? undefined : scopeQuery.linkTo('clients', { client: s.client_id, profile: '', token: '' }),
    })
  } else {
    // No client: the surface below says how the calls came in, once. A name
    // alone is what the caller said about itself, marked as in the Calls view.
    out.push({ label: t('activity.timeline.facts.client'), value: s.client_name ? t('activity.attribution.reported', { name: s.client_name }) : '—' })
  }
  out.push({ label: t('activity.timeline.facts.project'), value: s.project_name || '—' })
  if (s.run_name) out.push({ label: t('activity.timeline.facts.run'), value: s.run_name })
  if (s.surface) out.push({ label: t('activity.timeline.facts.surface'), value: s.surface })
  // Administrators only: absent for a scoped caller.
  if (s.profile) {
    const source = profileSourceLabel(s.profile_source)
    out.push({ label: t('activity.timeline.facts.profile'), value: profiles.titleFor(s.profile), note: source || undefined, to: profileEditorLink(s.profile) })
  }
  out.push({ label: t('activity.timeline.facts.started'), value: formatDateTimeMillis(s.started_at) })
  out.push(s.ended_at
    ? { label: t('activity.timeline.facts.ended'), value: formatDateTimeMillis(s.ended_at) }
    : { label: t('activity.timeline.facts.lastActivity'), value: formatDateTimeMillis(s.last_activity_at) })
  out.push({
    label: t('activity.timeline.facts.duration'),
    value: formatSessionDuration(s.duration_ms),
    note: connectionsText(s.connection_count),
  })
  out.push({ label: t('activity.timeline.facts.calls'), value: String(s.attempts) })
  out.push({
    label: t('activity.timeline.facts.failures'),
    value: String(s.failures),
    note: s.policy_blocks > 0 ? t('activity.sessionsPanel.blockedCount', { count: s.policy_blocks }, s.policy_blocks) : undefined,
  })
  // Lifetime facts: they stay when retention has removed the failed rows.
  if (s.first_failure_at) out.push({ label: t('activity.timeline.facts.firstFailure'), value: formatDateTimeMillis(s.first_failure_at) })
  if (s.last_failure) {
    const f = s.last_failure
    const where = f.server && f.tool ? `${f.server}:${f.tool}` : (f.tool || f.server || '')
    const why = f.reason || (f.policy_block ? t('activity.sessionsPanel.reason.blocked') : '')
    out.push({
      label: t('activity.timeline.facts.lastFailure'),
      value: formatDateTimeMillis(f.at),
      note: [why, f.error_class, f.error_code, where].filter(Boolean).join(' · ') || undefined,
    })
  }
  return out
})

/**
 * FR-065: this session's rows in the Tool calls view. The page filters do not
 * narrow a timeline, so they are not carried to the calls view either, where
 * they would hide rows of the session that is on screen.
 */
const callsLink = computed(() =>
  scopeQuery.linkTo('activity', { ...sessionCallsPatch(sessionId.value), profile: '', client: '', token: '' }))

const scopeNote = computed(() => {
  const applied = scopeQuery.chips.value.some(chip => chip.name === 'profile' || chip.name === 'client' || chip.name === 'token')
  return applied ? t('activity.timeline.scopeNote') : ''
})

// ---- rows ------------------------------------------------------------------

// Result and Duration fold away below `sm` (640 px). A cell that spans the row
// must span exactly the columns that are shown: a wider colspan adds phantom
// columns, and a fixed-layout table then gives them the subject's width.
// Tailwind's `sm` is 40rem, not 640px: the two differ when the browser's
// default font size is not 16px.
const SM_QUERY = '(min-width: 40rem)'
const media = typeof window !== 'undefined' && typeof window.matchMedia === 'function' ? window.matchMedia(SM_QUERY) : null
const wide = ref(media ? media.matches : true)
const onMedia = (event: MediaQueryListEvent): void => { wide.value = event.matches }
media?.addEventListener?.('change', onMedia)
const columnCount = computed(() => (wide.value ? 5 : 3))

const isBoundary = (row: WorkSessionTimelineRow): boolean =>
  row.kind === 'session_start' || row.kind === 'session_end'

function rowClass(row: WorkSessionTimelineRow): string[] {
  const classes: string[] = []
  if (isBoundary(row)) classes.push('timeline-row-boundary')
  else if (row.kind === 'upstream_event') classes.push('timeline-row-event', isRecoveryEvent(row.activity) ? 'timeline-row-recovery' : '')
  if (row.failed) classes.push(row.policy_block ? 'timeline-row-blocked' : 'timeline-row-failed')
  if (page.value && row.index === page.value.position) classes.push('timeline-row-position')
  return classes.filter(Boolean)
}

/**
 * A call is named server:tool. A built-in (retrieve_tools, code_execution...)
 * is MCPProxy's own and keeps its name; a call_tool_* row, which the door no
 * longer serves, would be named by the tool it called.
 */
function toolLabel(row: WorkSessionTimelineRow): string {
  return timelineCallName(row.kind, row.activity)
}

/** A word for the rows that are not a plain tool call. */
function kindLabel(row: WorkSessionTimelineRow): string {
  switch (row.kind) {
    case 'call': return ''
    case 'internal_call':
      // A call_tool_* row named by the tool it called reads like that call.
      if (isCallToolMirror(row.activity) && toolLabel(row).includes(':')) return ''
      return row.activity?.server_name ? t('activity.timeline.kind.builtInWith', { server: row.activity.server_name }) : t('activity.timeline.kind.builtIn')
    case 'policy_decision': return t('activity.timeline.kind.policyDecision')
    case 'prompt': return t('activity.timeline.kind.prompt')
    default: return row.activity ? formatType(row.activity.type) : ''
  }
}

const eventCount = (row: WorkSessionTimelineRow): number => {
  const count = Number(row.activity?.metadata?.count)
  return Number.isFinite(count) ? count : 0
}
const eventLastAt = (row: WorkSessionTimelineRow): string => {
  const last = row.activity?.metadata?.last_at
  return typeof last === 'string' && last ? formatTimeMillis(last, '') : ''
}
/** The diagnostic code of a row: an event keeps it as `code`, a failed call as `error_code`. */
const eventCode = (row: WorkSessionTimelineRow): string => {
  const meta = row.activity?.metadata
  const code = row.kind === 'upstream_event' ? meta?.code : meta?.error_code
  return typeof code === 'string' ? code : ''
}

/** The line under the row's subject: the fixed message of an event, the error of a failed call. */
function rowMessage(row: WorkSessionTimelineRow): string {
  const a = row.activity
  if (!a) return ''
  // A problem carries its fixed text as the row's error; a recovery, which is
  // no error, carries it in the metadata.
  if (row.kind === 'upstream_event') return a.error_message || (typeof a.metadata?.message === 'string' ? a.metadata.message : '')
  // A refusal by MCPProxy keeps its explanation as the decision's reason.
  if (row.failed || a.status === 'error' || rowStatus(a) === 'blocked') return a.error_message || decisionReason(row)
  return ''
}

/**
 * A call that ended in an error but is not a failure of the session: the row
 * of the failure itself is next to it and already prints the same text.
 */
function isRepeatedError(row: WorkSessionTimelineRow): boolean {
  if (row.kind === 'upstream_event' || row.failed || row.policy_block) return false
  return row.activity?.status === 'error' && rowMessage(row) !== ''
}

function decisionReason(row: WorkSessionTimelineRow): string {
  const reason = row.kind === 'policy_decision' ? row.activity?.metadata?.reason : undefined
  return typeof reason === 'string' ? reason : ''
}

/**
 * The status of a row as every reader takes it: a decision stored by an old
 * version says `block`, which storage counts as `blocked` (isBlockingDecision).
 */
function rowStatus(a: ActivityRecord | undefined | null): string {
  if (!a) return ''
  return a.type === 'policy_decision' && (a.status as string) === 'block' ? 'blocked' : a.status
}

function resultLabel(row: WorkSessionTimelineRow): string {
  if (row.kind === 'upstream_event') return isRecoveryEvent(row.activity) ? t('activity.timeline.result.recovered') : t('activity.timeline.result.event')
  // A call shed by a limit is counted with the policy blocks, but its
  // recorded result is "rejected": the row says what its details say.
  if (row.policy_block && row.activity?.status !== 'rejected') return t('activity.timeline.result.blocked')
  return row.activity ? statusPresentation(rowStatus(row.activity)).label : ''
}

/** Colour is spent on what needs attention: a success is plain text. */
function resultTone(row: WorkSessionTimelineRow): StatusTone | undefined {
  if (row.kind === 'upstream_event') return isRecoveryEvent(row.activity) ? 'ok' : 'review'
  if (row.policy_block) return 'review'
  const tone = row.activity ? statusPresentation(rowStatus(row.activity)).tone : 'muted'
  if (tone === 'error') return 'error'
  if (tone === 'warning') return 'review'
  if (tone === 'neutral') return 'off'
  return row.failed ? 'error' : undefined
}

function durationText(row: WorkSessionTimelineRow): string {
  if (!row.activity || row.kind === 'upstream_event') return ''
  const ms = activityDurationMs(row.activity)
  return ms === undefined ? '' : formatDuration(ms)
}

/** The full message of a row, in its details: an event already prints its own in the row. */
function detailMessage(row: WorkSessionTimelineRow): string {
  if (row.kind === 'upstream_event') return ''
  return row.activity?.error_message || decisionReason(row)
}

/** The error the folded call_tool_* row recorded, when it is not the call row's. */
function variantError(row: WorkSessionTimelineRow): string {
  const ct = bodyState(row)?.callTool ?? row.call_tool
  const err = ct?.error_message
  return err && err !== row.activity?.error_message ? err : ''
}

function detailFacts(row: WorkSessionTimelineRow): { label: string; value: string }[] {
  const a = row.activity
  if (!a) return []
  const out: { label: string; value: string }[] = [
    { label: t('activity.timeline.details.time'), value: formatDateTimeMillis(row.at) },
    { label: t('activity.timeline.details.type'), value: formatType(a.type) },
    { label: t('activity.timeline.details.status'), value: statusPresentation(rowStatus(a)).label },
  ]
  // A refused call has no class of its own in the stored row; the session
  // summary files it under proxy_policy, so the row carries that name too.
  const errorClass = a.error_class || (row.policy_block ? 'proxy_policy' : '')
  if (errorClass) out.push({ label: t('activity.timeline.details.errorClass'), value: errorClass })
  if (row.kind !== 'upstream_event' && eventCode(row)) out.push({ label: t('activity.timeline.details.errorCode'), value: eventCode(row) })
  // The Duration column folds away below sm; the details always have it.
  if (durationText(row)) out.push({ label: t('activity.timeline.details.duration'), value: durationText(row) })
  // The call_tool_* variant that carried the call, and how long that call
  // took end to end (the time the agent waited), next to the upstream time.
  // The body read may bring a call_tool_* row the page did not have yet.
  const carrier = callToolCarrier(a, bodyState(row)?.callTool ?? row.call_tool)
  if (carrier) {
    out.push({ label: t('activity.timeline.details.calledThrough'), value: carrier.variant })
    if (carrier.endToEndMs !== undefined) out.push({ label: t('activity.timeline.details.endToEnd'), value: formatDuration(carrier.endToEndMs) })
  }
  if (a.fault_domain) out.push({ label: t('activity.timeline.details.fault'), value: a.fault_domain })
  if (a.upstream_http_status) out.push({ label: t('activity.timeline.details.upstreamHttpStatus'), value: String(a.upstream_http_status) })
  if (a.block_reason) out.push({ label: t('activity.timeline.details.blockReason'), value: a.block_reason })
  if (row.kind === 'upstream_event') {
    if (typeof a.metadata?.kind === 'string') out.push({ label: t('activity.timeline.details.event'), value: a.metadata.kind })
    if (eventCode(row)) out.push({ label: t('activity.timeline.details.code'), value: eventCode(row) })
    if (eventCount(row) > 1) {
      out.push({ label: t('activity.timeline.details.repeats'), value: String(eventCount(row)) })
      if (a.metadata?.first_at) out.push({ label: t('activity.timeline.details.firstAt'), value: formatDateTimeMillis(a.metadata.first_at) })
      if (a.metadata?.last_at) out.push({ label: t('activity.timeline.details.lastAt'), value: formatDateTimeMillis(a.metadata.last_at) })
    }
  }
  if (a.request_id) out.push({ label: t('activity.timeline.details.requestId'), value: a.request_id })
  out.push({ label: t('activity.timeline.details.rowId'), value: a.id })
  return out
}

// ---- bodies, on request ----------------------------------------------------

interface BodyState { loading: boolean; error?: string; record?: ActivityRecord; callTool?: ActivityRecord; removed?: boolean; callToolRemoved?: boolean }
const expanded = reactive(new Set<string>())
const bodies = reactive(new Map<string, BodyState>())
/** Raised by Refresh: a body answer asked for before it is dropped. */
let bodiesEpoch = 0

const rowKey = (row: WorkSessionTimelineRow): string => row.activity?.id ?? `i${row.index}`
const isExpanded = (row: WorkSessionTimelineRow): boolean => expanded.has(rowKey(row))
const bodyState = (row: WorkSessionTimelineRow): BodyState | undefined => bodies.get(rowKey(row))
/** True once the bodies of any row were shown: the CLI needs --include-bodies for the same view. */
const hasBody = (record?: ActivityRecord): boolean =>
  !!record && ((!!record.arguments && Object.keys(record.arguments).length > 0) || !!record.response)
const bodiesShown = computed(() => (page.value?.rows ?? []).some(row =>
  isExpanded(row) && ((!row.bodies_removed && hasBody(bodyState(row)?.record)) || hasBody(bodyState(row)?.callTool))))

function toggle(row: WorkSessionTimelineRow): void {
  const key = rowKey(row)
  if (expanded.has(key)) {
    expanded.delete(key)
    return
  }
  expanded.add(key)
  if (!bodies.has(key)) void loadBodies(row)
}

async function loadBodies(row: WorkSessionTimelineRow): Promise<void> {
  const id = row.activity?.id
  // Retention kept the row without its bodies, and an event has none: no request.
  // (A call_tool_* row folded into it may still have its own.)
  if (!id || (row.bodies_removed && !row.call_tool) || row.kind === 'upstream_event') return
  const key = rowKey(row)
  const session = sessionId.value
  const epoch = bodiesEpoch
  const current = (): boolean => session === sessionId.value && epoch === bodiesEpoch
  bodies.set(key, { loading: true })
  try {
    const response = await api.getWorkSessionTimeline(session, { at: `row:${id}`, before: 0, after: 0, include_bodies: true })
    if (!current()) return
    const fresh = response?.rows?.find(r => r.activity?.id === id)
    // A call_tool_* row shown on its own when the page was read may since have
    // been folded into its call's row (pairing at start).
    const folded = !fresh && response?.rows?.some(r => r.call_tool?.id === id)
    if (folded) bodies.set(key, { loading: false, error: t('activity.timeline.bodies.folded') })
    else if (!fresh?.activity) bodies.set(key, { loading: false, error: t('activity.timeline.bodies.gone') })
    // Retention may have removed the bodies since the page was read.
    else if (fresh.bodies_removed && !hasBody(fresh.call_tool)) bodies.set(key, { loading: false, removed: true })
    else bodies.set(key, { loading: false, record: fresh.activity, callTool: fresh.call_tool, removed: fresh.bodies_removed, callToolRemoved: fresh.call_tool_bodies_removed })
  } catch (err) {
    if (!current()) return
    bodies.set(key, {
      loading: false,
      error: statusOf(err) === 400 || statusOf(err) === 404
        ? t('activity.timeline.bodies.gone')
        : (err instanceof Error && err.message ? err.message : t('activity.timeline.bodies.loadFailed')),
    })
  }
}

/** The response the folded call_tool_* row recorded, when it differs from the call's. */
const variantResponse = (row: WorkSessionTimelineRow): string => {
  const state = bodyState(row)
  const response = state?.callTool?.response
  return response && callToolResponseAdds(response, state?.record?.response) ? response : ''
}

/**
 * The arguments of a row: its own, else those the call_tool_* row folded into
 * it recorded (a call the limiter shed is stored without them).
 */
const rowArguments = (row: WorkSessionTimelineRow): Record<string, any> | undefined => {
  const own = bodyState(row)?.record?.arguments
  if (own && Object.keys(own).length > 0) return own
  const folded = bodyState(row)?.callTool?.arguments
  return folded && Object.keys(folded).length > 0 ? folded : undefined
}
const hasArguments = (row: WorkSessionTimelineRow): boolean => rowArguments(row) !== undefined
const argumentsText = (row: WorkSessionTimelineRow): string => JSON.stringify(rowArguments(row) ?? {}, null, 2)

// ---- the same view from the command line (FR-064) --------------------------

// The command of the page ON SCREEN: while another position or width is on
// its way, it still names the rows the operator is looking at.
const cliCommand = computed(() => timelineCliCommand({
  id: sessionId.value,
  at: shown.value.at,
  before: shown.value.before,
  after: shown.value.after,
  includeBodies: bodiesShown.value,
}))

/** '' until the button is used; then whether the browser took the text. */
const copied = ref<'' | 'yes' | 'no'>('')
let copiedTimer: ReturnType<typeof setTimeout> | null = null
// "Copied" is about the command that was copied: another one on screen (a
// step, more rows, a row opened) is not the one in the clipboard.
watch(cliCommand, () => {
  if (copiedTimer) clearTimeout(copiedTimer)
  copiedTimer = null
  copied.value = ''
})
let copySeq = 0
async function copyCli(): Promise<void> {
  // The write can end late (a permission prompt). Its outcome is about the
  // command it was given: when another one is on screen by then, or a newer
  // copy was started, it says nothing.
  const command = cliCommand.value
  const seq = ++copySeq
  const current = (): boolean => seq === copySeq && command === cliCommand.value
  try {
    await navigator.clipboard.writeText(command)
    if (!current()) return
    copied.value = 'yes'
  } catch {
    if (!current()) return
    // The browser refused (no permission, not a secure context): the command
    // is selectable next to the button, and the button says so.
    copied.value = 'no'
  }
  if (copiedTimer) clearTimeout(copiedTimer)
  copiedTimer = setTimeout(() => { copied.value = '' }, copied.value === 'yes' ? 1500 : 4000)
}

onUnmounted(() => {
  loadSeq++
  copySeq++
  if (copiedTimer) clearTimeout(copiedTimer)
  media?.removeEventListener?.('change', onMedia)
})

void load()
</script>

<style scoped>
/* Rows are told apart by more than colour: a failed row has a solid bar on its
   leading edge, the positioned row an outline, an event its icon and wording.
   The --status-* tokens exist for the two default themes only; in the other
   themes the row takes a tint of the theme's own semantic colour instead. */
.session-timeline {
  --tl-error: var(--status-error, var(--tone-error));
  --tl-error-soft: var(--status-error-soft, color-mix(in oklab, var(--color-error) 16%, var(--color-base-100)));
  --tl-review: var(--status-review, var(--tone-warning));
  --tl-review-soft: var(--status-review-soft, color-mix(in oklab, var(--color-warning) 18%, var(--color-base-100)));
  --tl-ok: var(--status-ok, var(--tone-success));
  --tl-ok-soft: var(--status-ok-soft, color-mix(in oklab, var(--color-success) 16%, var(--color-base-100)));
}
.timeline-row-failed > td { background: var(--tl-error-soft); }
.timeline-row-failed > td:first-child { box-shadow: inset 3px 0 0 var(--tl-error); }
.timeline-row-blocked > td { background: var(--tl-review-soft); }
.timeline-row-blocked > td:first-child { box-shadow: inset 3px 0 0 var(--tl-review); }
.timeline-row-event > td { background: var(--tl-review-soft); }
.timeline-row-event > td:first-child { box-shadow: inset 3px 0 0 var(--tl-review); }
.timeline-row-event.timeline-row-recovery > td { background: var(--tl-ok-soft); }
.timeline-row-event.timeline-row-recovery > td:first-child { box-shadow: inset 3px 0 0 var(--tl-ok); }
.timeline-row-boundary > td { background: var(--color-base-200); border-top: 1px solid var(--ds-border, var(--color-base-300)); border-bottom: 1px solid var(--ds-border, var(--color-base-300)); }
.timeline-row-position { outline: 2px solid var(--color-primary); outline-offset: -2px; }
.timeline-row-detail > td { background: var(--color-base-200); }
</style>
