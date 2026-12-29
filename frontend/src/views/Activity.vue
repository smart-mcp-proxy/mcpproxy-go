<template>
  <div class="space-y-6">
    <!-- Page Header with Summary -->
    <div class="flex flex-wrap justify-between items-start gap-4">
      <div>
        <h1 class="text-3xl font-bold">{{ t('activity.page.title') }}</h1>
        <p class="text-base-content/70 mt-1">{{ t('activity.page.subtitle') }}</p>
      </div>
      <div class="flex items-center gap-4">
        <!-- Auto-refresh Toggle -->
        <div class="form-control">
          <label class="label cursor-pointer gap-2">
            <span class="label-text text-sm">{{ t('activity.page.autoRefresh') }}</span>
            <input type="checkbox" v-model="autoRefresh" class="toggle toggle-sm toggle-primary" />
          </label>
        </div>
        <!-- Connection Status -->
        <div class="flex items-center gap-2">
          <div class="badge" :class="systemStore.connected ? 'badge-success' : 'badge-error'">
            <span class="w-2 h-2 rounded-full mr-1" :class="systemStore.connected ? 'bg-success animate-pulse' : 'bg-error'"></span>
            {{ systemStore.connected ? t('activity.page.live') : t('activity.page.disconnected') }}
          </div>
        </div>
        <!-- Manual Refresh -->
        <button v-if="!autoRefresh" @click="loadActivities" class="btn btn-sm max-sm:min-h-11 btn-ghost" :disabled="loading">
          <svg class="w-4 h-4" :class="{ 'animate-spin': loading }" fill="none" stroke="currentColor" viewBox="0 0 24 24">
            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M4 4v5h.582m15.356 2A8.001 8.001 0 004.582 9m0 0H9m11 11v-5h-.581m0 0a8.003 8.003 0 01-15.357-2m15.357 2H15" />
          </svg>
        </button>
      </div>
    </div>

    <!--
      Activity views (Spec 109-k, FR-070): Tool calls / Sessions / System
      events / All, in the URL as `?view=`, defaulting to "calls" — a fresh
      /activity used to render every type mixed together (29 rows of tool
      calls, policy decisions and 20 separate quarantine rows) instead of
      just the calls the user made.
    -->
    <div class="tabs tabs-boxed w-fit" role="tablist" data-test="activity-view-tabs">
      <button
        v-for="tab in activityViewTabs"
        :key="tab.id"
        type="button"
        role="tab"
        :aria-selected="activeView === tab.id"
        :class="['tab max-sm:h-11', activeView === tab.id ? 'tab-active' : '']"
        :data-test="`activity-view-tab-${tab.id}`"
        @click="setView(tab.id)"
      >
        {{ tab.label }}
      </button>
    </div>

    <!-- Spec 108-j J4/J5 (FR-031, rules 5, 7, 8): the profile/client/token
         filters of the page as removable chips, in every view (the Sessions
         view is narrowed by the same three). -->
    <!-- Spec 124: a session timeline is one session, whoever made it; the
         control says its values are not applied while one is open. -->
    <div class="empty:hidden" data-test="activity-view-as"><ViewAs :not-applied="timelineOpen" /></div>
    <div v-if="scopeChipsVisible" data-test="activity-scope-chips">
      <ScopeChips page="activity" :scope-query="scopeQuery" :disabled="timelineOpen ? TIMELINE_SCOPE_NOT_APPLIED : undefined" :unavailable="scopeUnavailableNames" />
    </div>

    <!-- Spec 124: the work-session list, or one session's failure timeline
         when the address names one (`ws`, `at`). -->
    <SessionsPanel v-if="activeView === 'sessions'" :sessions="sessionsRaw" :auto-refresh="autoRefresh" @open-calls="resetUnaddressedCallFilters" />

    <!-- Rule 5 (zcode review round 1, F4): from/to/server/tool/status/type/
         auth_type are "not applicable here" in Sessions — shown as disabled
         chips rather than silently vanishing (the strip below is v-show
         hidden for this view). -->
    <div
      v-if="activeView === 'sessions' && sessionsDisabledChips.length > 0"
      data-test="activity-sessions-disabled-filters"
      class="flex flex-wrap items-center gap-2"
    >
      <span class="text-xs text-base-content/50">{{ t('activity.sessionsDisabled.label') }}</span>
      <span
        v-for="chip in sessionsDisabledChips"
        :key="chip.key"
        :data-test="`activity-sessions-disabled-chip-${chip.kind}`"
        class="badge badge-sm badge-ghost opacity-60"
        :title="t('activity.sessionsDisabled.title')"
      >
        {{ chip.label }}
      </span>
    </div>

    <!--
      Compact header strip (default view). Five stat cards plus a nine-control
      filter grid pushed the first activity row below the fold; the default is
      now ONE line — the total, the counts that want attention, and a Filters
      toggle. Active filters stay visible as dismissable chips even collapsed,
      so the list is never silently narrowed.
    -->
    <!-- Spec 124: nothing on the strip narrows one session's timeline, so it
         is put away while one is open; the Sessions list has it. -->
    <div v-show="!timelineOpen" ref="filterStripEl" class="card bg-base-100 shadow-sm relative" data-test="activity-filter-strip">
      <div class="card-body py-3 gap-1">
        <div class="flex flex-wrap items-center gap-x-3 gap-y-2">
          <!-- Counts: total muted; only non-zero error/blocked/rejected speak up. -->
          <div
            v-if="summaryParts.length > 0 && activeView !== 'sessions'"
            data-test="activity-compact-summary"
            class="flex flex-wrap items-center gap-x-2 gap-y-1"
          >
            <template v-for="(part, idx) in summaryParts" :key="part.key">
              <span v-if="idx > 0" class="text-base-content/25" aria-hidden="true">·</span>
              <button
                v-if="part.filterable"
                type="button"
                :data-test="`activity-compact-${part.key}`"
                :class="[
                  'text-sm hover:underline underline-offset-2 transition-colors max-sm:min-h-11 max-sm:inline-flex max-sm:items-center',
                  summaryToneClass(part.tone),
                  filterStatus === part.status && part.status !== '' ? 'font-semibold underline' : '',
                ]"
                :aria-pressed="filterStatus === part.status"
                :title="part.key === 'blocked' && activeView === 'calls' ? BLOCKED_CALLS_TITLE : undefined"
                @click="applySummaryFilter(part)"
              >
                {{ part.label }}
              </button>
              <!-- No status filters to "calls", so this one only reports. -->
              <span
                v-else
                :data-test="`activity-compact-${part.key}`"
                :class="['text-sm', summaryToneClass(part.tone)]"
                :title="t('activity.summary.callsTitle')"
              >
                {{ part.label }}
              </span>
            </template>
            <!-- The Tool calls view leaves out approvals, scans and system events. Say so, one click from all of them. -->
            <button
              v-if="hiddenEventCount > 0"
              type="button"
              class="link link-hover text-sm max-sm:min-h-11 max-sm:inline-flex max-sm:items-center"
              style="color: var(--ds-brand-text)"
              data-test="activity-show-all-events"
              :title="t('activity.summary.showAllEventsTitle')"
              @click="showAllEvents"
            >{{ t('activity.summary.showAllEvents') }}</button>
          </div>

          <div class="flex-1"></div>

          <!--
            Repeat folding (F5, #1046). On by default: the table is scanned, and
            a hundred identical rows carry one row of information. The toggle is
            the escape hatch for an operator who wants the raw log, and it turns
            itself off when the table is sorted by something other than time,
            where "consecutive" means nothing.
          -->
          <button
            type="button"
            v-show="activeView !== 'sessions'"
            data-test="activity-group-toggle"
            class="btn btn-sm btn-outline gap-2 max-sm:min-h-11 border-[var(--ds-border)]"
            :disabled="!groupingApplies"
            :aria-pressed="groupRepeats && groupingApplies"
            :title="groupingApplies
              ? t('activity.group.titleOn')
              : t('activity.group.titleOff')"
            @click="groupRepeats = !groupRepeats"
          >
            <svg class="w-4 h-4" fill="none" stroke="currentColor" viewBox="0 0 24 24">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M4 6h16M4 12h16M4 18h7" />
            </svg>
            <span :class="groupRepeats && groupingApplies ? '' : 'opacity-60'">{{ t('activity.group.label') }}</span>
            <span
              v-if="foldedRowCount > 0"
              data-test="activity-folded-count"
              class="badge badge-xs badge-neutral"
              :title="t('activity.group.foldedTitle', { count: foldedRowCount }, foldedRowCount)"
            >
              −{{ foldedRowCount }}
            </span>
          </button>

          <ActivitySortControl v-show="activeView !== 'sessions'" :column="sortColumn" :direction="sortDirection" @update="setSort" />

          <!-- Filters toggle — opens ONE popover with every filter setter. -->
          <button
            type="button"
            data-test="activity-filters-toggle"
            ref="filtersToggleEl"
            class="btn btn-sm btn-outline gap-2 max-sm:min-h-11 border-[var(--ds-border)]"
            aria-haspopup="dialog"
            aria-controls="activity-filter-popover"
            :aria-expanded="showFilterPanel"
            @click="toggleFilterPopover"
          >
            <svg class="w-4 h-4" fill="none" stroke="currentColor" viewBox="0 0 24 24">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M3 4a1 1 0 011-1h16a1 1 0 011 1v2.586a1 1 0 01-.293.707l-6.414 6.414a1 1 0 00-.293.707V17l-4 4v-6.586a1 1 0 00-.293-.707L3.293 7.293A1 1 0 013 6.586V4z" />
            </svg>
            {{ t('activity.filters.toggle') }}
            <span
              v-if="filterBadgeCount > 0"
              data-test="activity-filters-count"
              class="badge badge-xs badge-neutral"
            >
              {{ filterBadgeCount }}
            </span>
            <svg
              class="w-3 h-3 transition-transform"
              :class="showFilterPanel ? 'rotate-180' : ''"
              fill="none"
              stroke="currentColor"
              viewBox="0 0 24 24"
            >
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M19 9l-7 7-7-7" />
            </svg>
          </button>

          <!-- Export is not a filter — it belongs on the strip, not inside the grid.
               Spec 107 FR-041/T088: /activity/export is the core (admin-only)
               door; a tenant principal has no export target yet. -->
          <div v-if="authStore.principalKind !== 'tenant' && activeView !== 'sessions'" class="dropdown dropdown-end">
            <div tabindex="0" role="button" class="btn btn-sm btn-outline max-sm:min-h-11 border-[var(--ds-border)]">
              <svg class="w-4 h-4 mr-1" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 10v6m0 0l-3-3m3 3l3-3m2 8H7a2 2 0 01-2-2V5a2 2 0 012-2h5.586a1 1 0 01.707.293l5.414 5.414a1 1 0 01.293.707V19a2 2 0 01-2 2z" />
              </svg>
              {{ t('activity.export.label') }}
            </div>
            <ul tabindex="0" class="dropdown-content z-[1] menu p-2 shadow-lg bg-base-200 rounded-box w-40">
              <li><a @click="exportActivities('json')">{{ t('activity.export.json') }}</a></li>
              <li><a @click="exportActivities('csv')">{{ t('activity.export.csv') }}</a></li>
            </ul>
          </div>
        </div>

        <!-- Active filters: one row of removable chips, fixed height, with an
             overflow list (Spec 134 FR-047). -->
        <ActivityFilterChips v-show="activeView !== 'sessions'" :scope-active="scopeChipsVisible" :chips="activeChips" @remove="clearChip" @clear-all="clearFilters" />
      </div>

      <!--
        The filter popover (Spec 134 FR-047). It opens OVER the page: nothing
        below it moves. Summary tiles, every filter setter and the legend are
        inside, unchanged from the inline panel it replaces.
      -->
      <div
        v-if="showFilterPanel"
        id="activity-filter-popover"
        ref="filterPopoverEl"
        role="dialog"
        :aria-label="t('activity.filters.popoverAria')"
        tabindex="-1"
        data-test="activity-filter-popover"
        @focusout="onPopoverFocusOut"
        class="absolute left-0 right-0 top-full mt-1 z-[var(--z-dropdown)] bg-base-100 border border-[var(--ds-border)] rounded-box shadow-lg max-h-[75vh] overflow-y-auto p-4 space-y-4"
      >
        <div v-if="summary" class="grid grid-cols-2 sm:grid-cols-3 lg:grid-cols-6 gap-2" data-test="activity-tiles">
      <button
        type="button"
        data-test="kpi-card-total"
        :class="['stat text-left transition-colors cursor-pointer hover:bg-base-200/60 rounded-box border border-[var(--ds-border)] px-3 py-2 max-sm:min-h-11', filterStatus === '' ? 'bg-base-200 ring-2 ring-inset ring-primary/40' : '']"
        :aria-pressed="filterStatus === ''"
        :title="t('activity.summary.totalTitle')"
        @click="filterStatus = ''"
      >
        <!--
          Rows in the window, not calls: the status tiles beside it are a split
          of this, and a security scan or a quarantine auto-approval is one of
          these and not one of those (F1/F24, #1046).
        -->
        <div class="stat-title">{{ t('activity.summary.events') }}</div>
        <div class="stat-value text-2xl">{{ summary.total_count }}</div>
        <div class="stat-desc">{{ t('activity.summary.callCount', { count: summary.call_count }, summary.call_count) }}</div>
      </button>
      <button
        v-for="tile in statusTiles"
        :key="tile.status"
        type="button"
        :data-test="`kpi-card-${tile.status}`"
        :class="['stat text-left transition-colors cursor-pointer hover:bg-base-200/60 rounded-box border border-[var(--ds-border)] px-3 py-2 max-sm:min-h-11', filterStatus === tile.status ? 'bg-base-200 ring-2 ring-inset ring-primary/40' : '']"
        :aria-pressed="filterStatus === tile.status"
        :title="tile.title"
        @click="filterStatus = filterStatus === tile.status ? '' : tile.status"
      >
        <div class="stat-title">{{ tile.label }}</div>
        <!-- Only error and blocked spend colour; success is the norm. -->
        <div class="stat-value text-2xl" :class="statTileValueClass(tile.tone)">{{ tile.count }}</div>
      </button>
        </div>

        <div data-test="activity-filter-panel">
        <div class="flex flex-wrap gap-4 items-end">
          <!-- Type Filter (Multi-select dropdown) -->
          <div class="form-control min-w-[180px]">
            <label class="label py-1">
              <span class="label-text text-xs">{{ t('activity.filters.type') }}</span>
            </label>
            <div class="dropdown dropdown-bottom">
              <div
                tabindex="0"
                role="button"
                class="select select-bordered select-sm w-full text-left flex items-center justify-between"
              >
                <span v-if="selectedTypes.length === 0">{{ t('activity.filters.allTypes') }}</span>
                <span v-else-if="selectedTypes.length === activityTypes.length">{{ t('activity.filters.allTypes') }}</span>
                <span v-else class="truncate">{{ t('activity.filters.selected', { n: selectedTypes.length }) }}</span>
                <svg class="w-4 h-4 shrink-0" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                  <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M19 9l-7 7-7-7" />
                </svg>
              </div>
              <ul tabindex="0" class="dropdown-content z-[10] menu p-2 shadow-lg bg-base-200 rounded-box w-56">
                <li class="menu-title flex flex-row justify-between items-center">
                  <span>{{ t('activity.filters.eventTypes') }}</span>
                  <button
                    v-if="selectedTypes.length > 0"
                    @click.stop="clearTypeFilter"
                    class="btn btn-xs max-sm:min-h-11 btn-ghost"
                  >
                    {{ t('activity.filters.clear') }}
                  </button>
                </li>
                <li v-for="type in activityTypes" :key="type.value">
                  <label class="label cursor-pointer justify-start gap-2 py-1">
                    <input
                      type="checkbox"
                      :checked="selectedTypes.includes(type.value)"
                      @change="toggleTypeFilter(type.value)"
                      class="checkbox checkbox-sm"
                    />
                    <UiIcon :name="type.icon" class="w-5 h-5" />
                    <span>{{ type.label }}</span>
                  </label>
                </li>
              </ul>
            </div>
          </div>

          <!-- Server Filter -->
          <div class="form-control min-w-[150px]">
            <label class="label py-1">
              <span class="label-text text-xs">{{ t('activity.filters.server') }}</span>
            </label>
            <select v-model="filterServer" class="select select-bordered select-sm" :aria-label="t('activity.filters.serverAria')">
              <option value="">{{ t('activity.filters.allServers') }}</option>
              <option v-for="server in availableServers" :key="server" :value="server">
                {{ server }}
              </option>
            </select>
          </div>

          <!-- Status Filter -->
          <div class="form-control min-w-[120px]">
            <label class="label py-1">
              <span class="label-text text-xs">{{ t('activity.filters.status') }}</span>
            </label>
            <select v-model="filterStatus" class="select select-bordered select-sm" :aria-label="t('activity.filters.statusAria')">
              <option value="">{{ t('activity.filters.all') }}</option>
              <option value="success">{{ t('activity.status.success') }}</option>
              <option value="error">{{ t('activity.status.error') }}</option>
              <option value="blocked">{{ t('activity.status.blocked') }}</option>
              <option value="rejected">{{ t('activity.status.rejected') }}</option>
              <!--
                The residual of the status partition (F2): rows whose outcome is
                not a tool-call status. Selectable, so the "Other / internal"
                tile behaves like every other tile in the row.
              -->
              <option :value="OTHER_STATUS">{{ t('activity.filters.otherStatus') }}</option>
            </select>
          </div>

          <!-- Auth Type Filter (Spec 028) -->
          <div class="form-control min-w-[120px]">
            <label class="label py-1">
              <span class="label-text text-xs">{{ t('activity.filters.auth') }}</span>
            </label>
            <select v-model="filterAuthType" class="select select-bordered select-sm" :aria-label="t('activity.filters.authAria')">
              <option value="">{{ t('activity.filters.all') }}</option>
              <option value="admin">{{ t('activity.filters.authAdmin') }}</option>
              <option value="agent">{{ t('activity.filters.authAgent') }}</option>
            </select>
          </div>

          <!-- Agent Name Filter (Spec 028) -->
          <div v-if="filterAuthType === 'agent'" class="form-control min-w-[150px]">
            <label class="label py-1">
              <span class="label-text text-xs">{{ t('activity.filters.agent') }}</span>
            </label>
            <select v-model="filterAgentName" class="select select-bordered select-sm" :aria-label="t('activity.filters.agentAria')">
              <option value="">{{ t('activity.filters.allAgents') }}</option>
              <option v-for="agent in availableAgents" :key="agent" :value="agent">
                {{ agent }}
              </option>
            </select>
          </div>

          <!-- Sensitive Data Filter (Spec 026) -->
          <div class="form-control min-w-[140px]">
            <label class="label py-1">
              <span class="label-text text-xs">{{ t('activity.filters.sensitiveData') }}</span>
            </label>
            <select v-model="filterSensitiveData" class="select select-bordered select-sm" :aria-label="t('activity.filters.sensitiveDataAria')">
              <option value="">{{ t('activity.filters.all') }}</option>
              <option value="true">{{ t('activity.filters.detected') }}</option>
              <option value="false">{{ t('activity.filters.clean') }}</option>
            </select>
          </div>

          <!-- Severity Filter (Spec 026) -->
          <div v-if="filterSensitiveData === 'true'" class="form-control min-w-[120px]">
            <label class="label py-1">
              <span class="label-text text-xs">{{ t('activity.filters.severity') }}</span>
            </label>
            <select v-model="filterSeverity" class="select select-bordered select-sm" :aria-label="t('activity.filters.severityAria')">
              <option value="">{{ t('activity.filters.all') }}</option>
              <option value="critical">{{ t('activity.severity.critical') }}</option>
              <option value="high">{{ t('activity.severity.high') }}</option>
              <option value="medium">{{ t('activity.severity.medium') }}</option>
              <option value="low">{{ t('activity.severity.low') }}</option>
            </select>
          </div>

          <!-- Session Filter -->
          <div class="form-control min-w-[180px]">
            <label class="label py-1">
              <span class="label-text text-xs">{{ t('activity.filters.session') }}</span>
            </label>
            <select v-model="filterSession" class="select select-bordered select-sm" :aria-label="t('activity.filters.sessionAria')">
              <option value="">{{ t('activity.filters.allSessions') }}</option>
              <option v-for="session in availableSessions" :key="session.id" :value="session.id">
                {{ session.label }}
              </option>
            </select>
          </div>

          <!-- Spec 108-j J5: Profile / Client / Token (plus "Unattributed"). Each
               shows only when the page registers it and the build advertises
               it, and writes the same URL parameter the header chip writes. -->
          <ScopeFilterSelects page="activity" :scope-query="scopeQuery" allow-unattributed />

          <!-- Date Range Filter. The native control renders in the OS locale,
               so the hint states the format the table itself prints (F35). -->
          <div class="form-control min-w-[160px]">
            <label class="label py-1" for="activity-filter-from">
              <span class="label-text text-xs">{{ t('activity.filters.from') }}</span>
            </label>
            <input
              id="activity-filter-from"
              type="datetime-local"
              v-model="filterStartDate"
              class="input input-bordered input-sm"
              :title="dateTimeFormatHint"
              :aria-label="t('activity.filters.fromAria')"
            />
          </div>
          <div class="form-control min-w-[160px]">
            <label class="label py-1" for="activity-filter-to">
              <span class="label-text text-xs">{{ t('activity.filters.to') }}</span>
            </label>
            <input
              id="activity-filter-to"
              type="datetime-local"
              v-model="filterEndDate"
              class="input input-bordered input-sm"
              :title="dateTimeFormatHint"
              :aria-label="t('activity.filters.toAria')"
            />
          </div>

          <!-- Clear Filters -->
          <button
            v-if="hasActiveFilters"
            @click="clearFilters"
            class="btn btn-sm max-sm:min-h-11 btn-ghost"
          >
            {{ t('activity.filters.clearFilters') }}
          </button>
        </div>

        <!--
          Column legend (F26, #1046). The Intent column paints its word beside
          the glyph, so this is a reference for it; the Sensitive column has no
          room for a word, and a column of bare ☢️ / ⚠️ badges is decodable only
          by someone who already knows the scale. Colour and glyph must never be
          the only encoding (WCAG 1.4.1).
        -->
        <div
          data-test="activity-legend"
          class="flex flex-wrap gap-x-6 gap-y-2 pt-3 mt-2 border-t border-base-300 text-xs text-base-content/60"
        >
          <div class="flex flex-wrap items-center gap-x-3 gap-y-1">
            <span class="font-medium text-base-content/70">{{ t('activity.legend.intent') }}</span>
            <span v-for="entry in INTENT_LEGEND" :key="entry.term" :title="entry.description">
              <UiIcon :name="entry.icon" class="w-4 h-4 inline" /> {{ entry.term }}
            </span>
          </div>
          <div class="flex flex-wrap items-center gap-x-3 gap-y-1">
            <span class="font-medium text-base-content/70">{{ t('activity.legend.sensitiveData') }}</span>
            <span v-for="entry in SENSITIVE_LEGEND" :key="entry.term" :title="entry.description">
              <UiIcon :name="entry.icon" class="w-4 h-4 inline" /> {{ entry.term }}
            </span>
            <span class="opacity-70">{{ t('activity.legend.sensitiveCount') }}</span>
          </div>
        </div>
        </div>

        <div class="flex justify-end">
          <button type="button" class="btn btn-sm max-sm:min-h-11 btn-primary max-sm:min-h-11" data-test="activity-filters-close" @click="closeFilterPopover(true)">{{ t('common.actions.done') }}</button>
        </div>
      </div>
    </div>


    <!-- Activity Table -->
    <div v-show="activeView !== 'sessions'" class="card bg-base-100 shadow-md" data-test="activity-results-card">
      <div class="card-body max-sm:p-3">
        <!-- UX audit F30: the table auto-refreshes, so a screen reader is told
             how many rows it now holds. Rendered in every state — including the
             empty one — so "no records" is announced too. -->
        <p
          class="sr-only"
          role="status"
          aria-live="polite"
          aria-atomic="true"
          data-test="activity-live-region"
        >
          {{ t('activity.table.liveRegion', { shown: displayRows.length, total: sortedActivities.length }) }}
        </p>

        <!-- Contradictory server/tool (rule 8, zcode review round 1, F2): no
             REST request can express both, so none is issued. -->
        <div v-if="scopeConflict" class="alert alert-warning" data-test="activity-scope-conflict">
          <svg class="w-5 h-5" fill="none" stroke="currentColor" viewBox="0 0 24 24">
            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 8v4m0 4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
          </svg>
          <span>{{ t('activity.table.scopeConflict', { server: filterServer, tool: filterTool }) }}</span>
          <button class="btn btn-sm max-sm:min-h-11 btn-ghost" data-test="activity-scope-conflict-clear" @click="clearFilters">{{ t('activity.table.clearFilters') }}</button>
        </div>

        <!-- Loading State -->
        <div v-else-if="loading && activities.length === 0" class="flex justify-center py-12">
          <span class="loading loading-spinner loading-lg"></span>
        </div>

        <!-- Error State -->
        <div v-else-if="error" class="alert alert-error">
          <svg class="w-5 h-5" fill="none" stroke="currentColor" viewBox="0 0 24 24">
            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 8v4m0 4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
          </svg>
          <span>{{ error }}</span>
          <button @click="loadActivities" class="btn btn-sm max-sm:min-h-11 btn-ghost">{{ t('common.actions.retry') }}</button>
        </div>

        <!-- Empty State -->
        <div v-else-if="filteredActivities.length === 0" class="text-center py-12 text-base-content/60">
          <svg class="w-16 h-16 mx-auto mb-4 opacity-30" fill="none" stroke="currentColor" viewBox="0 0 24 24">
            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M9 5H7a2 2 0 00-2 2v12a2 2 0 002 2h10a2 2 0 002-2V7a2 2 0 00-2-2h-2M9 5a2 2 0 002 2h2a2 2 0 002-2M9 5a2 2 0 012-2h2a2 2 0 012 2" />
          </svg>
          <p class="text-lg">{{ hasActiveFilters || scopeApplied ? t('activity.table.emptyFiltered') : t('activity.table.empty') }}</p>
          <p class="text-sm mt-1">{{ hasActiveFilters || scopeApplied ? t('activity.table.emptyFilteredHint') : t('activity.table.emptyHint') }}</p>
          <!-- T168: a refused attempt is a `policy_decision` row. The Tool calls
               view lists it by default; a Type filter without "Policy decision"
               hides it, so when the window holds some, say so. -->
          <div v-if="showBlockedOffer" class="mt-3" data-test="activity-empty-blocked-offer">
            <p class="text-sm">{{ t('activity.table.blockedOffer') }}</p>
            <button
              type="button"
              class="btn btn-sm max-sm:min-h-11 btn-outline mt-2"
              data-test="activity-empty-show-blocked"
              @click="showBlockedAttempts"
            >
              {{ t('activity.table.showBlocked', { count: blockedAttemptCount }, blockedAttemptCount) }}
            </button>
          </div>
        </div>

        <!-- Activity Table.
             UX audit F14: below `md` the secondary columns fold away so Status
             — the column that tells you a call FAILED — stays on screen at
             390px instead of being clipped off the right edge. -->
        <div v-else>
          <div class="overflow-x-auto">
          <!-- table-fixed below sm: with only Time/Details/Status left, fixed columns
               guarantee the row fits a 390px viewport instead of letting one long
               tool name push Status off the edge (F14). -->
          <table class="table table-sm w-full" :class="isCalls ? 'table-fixed max-sm:[&_td]:px-1.5 max-sm:[&_th]:px-1.5' : 'table-fixed sm:table-auto'" data-test="activity-table">
            <caption class="sr-only">
              {{ t('activity.table.caption') }}
            </caption>
            <thead>
              <tr>
                <th class="cursor-pointer hover:bg-base-200" :class="isCalls ? 'w-[4.75rem] sm:w-[11rem]' : ''" @click="sortBy('timestamp')">
                  {{ t('activity.table.time') }} {{ getSortIndicator('timestamp') }}
                </th>
                <!-- Calls view (Spec 134 FR-045): time, tool, result, client, duration
                     and the row-open action. Everything else is in the row detail. -->
                <template v-if="isCalls">
                  <th data-test="activity-col-tool">{{ t('activity.table.tool') }}</th>
                  <th class="cursor-pointer hover:bg-base-200 w-[5rem] sm:w-24 xl:w-32" data-test="activity-col-result" @click="sortBy('status')">
                    {{ t('activity.table.result') }} {{ getSortIndicator('status') }}
                  </th>
                  <th class="hidden md:table-cell md:w-36 xl:w-48" data-test="activity-col-client">{{ t('activity.table.client') }}</th>
                  <th class="hidden sm:table-cell sm:w-28 cursor-pointer hover:bg-base-200 whitespace-nowrap" data-test="activity-col-duration" @click="sortBy('duration_ms')">
                    {{ t('activity.table.duration') }} {{ getSortIndicator('duration_ms') }}
                  </th>
                </template>
                <template v-else>
                <th class="cursor-pointer hover:bg-base-200" :class="typeColumnClass" @click="sortBy('type')">
                  {{ t('activity.table.type') }} {{ getSortIndicator('type') }}
                </th>
                <th class="hidden sm:table-cell cursor-pointer hover:bg-base-200" @click="sortBy('server_name')">
                  {{ t('activity.table.server') }} {{ getSortIndicator('server_name') }}
                </th>
                <!-- Spec 108-j J10: who made the call and under which profile.
                     Folded away below lg (1024px); the detail drawer carries the same
                     chips in an "Attribution" section. From lg to xl the card is
                     ~670-790px with the sidebar open, so while Scope shows there,
                     Type and Duration fold instead (typeColumnClass). -->
                <th v-if="hasScopeColumn" class="hidden lg:table-cell" data-test="activity-scope-col">{{ t('activity.table.scope') }}</th>
                <th>{{ t('activity.table.details') }}</th>
                <th v-if="hasSensitiveColumn" class="hidden lg:table-cell">{{ t('activity.table.sensitive') }}</th>
                <!-- Intent carries the declared reason, not a 52px icon slot. -->
                <th v-if="hasIntentColumn" class="hidden lg:table-cell min-w-[11rem]">{{ t('activity.table.intent') }}</th>
                <!-- A `success` row renders an sr-only label (zero width); floor the
                     column at the widest pill (F14 follow-up). -->
                <th class="cursor-pointer hover:bg-base-200 min-w-[5.5rem]" @click="sortBy('status')">
                  {{ t('activity.table.status') }} {{ getSortIndicator('status') }}
                </th>
                <!-- A run's span ("120ms – 4.2s") must not wrap and clip (109-k scenario 6). -->
                <th class="cursor-pointer hover:bg-base-200 min-w-[4.5rem] whitespace-nowrap" :class="durationColumnClass" @click="sortBy('duration_ms')">
                  {{ t('activity.table.duration') }} {{ getSortIndicator('duration_ms') }}
                </th>
                </template>
                <!-- Row-open chevron. Kept at every width: it is the actual
                     named, keyboard-operable control for the row (F30). -->
                <th class="w-12 max-sm:w-14"><span class="sr-only">{{ t('activity.table.openDetails') }}</span></th>
              </tr>
            </thead>
            <!--
              One template over DISPLAY ROWS, not over records: a collapsed run
              and an expanded run's members render through the same cells, so
              there is exactly one copy of this markup to keep correct.
            -->
            <tbody>
              <!-- Clicking the row is a shortcut for the chevron button in the
                   last cell; that button is what carries the accessible name and
                   the keyboard path, so the row stays a plain <tr> rather than
                   a focusable pseudo-control with row semantics (F30). -->
              <tr
                v-for="row in displayRows"
                :key="row.key"
                :data-test="row.member ? 'activity-run-member' : 'activity-row'"
                class="hover cursor-pointer focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-[-2px]"
                :class="{
                  'bg-base-200': selectedActivity?.id === row.activity.id,
                  'bg-base-200/30': row.member,
                }"
                @click="selectActivity(row.activity)"
              >
                <td class="whitespace-nowrap" :class="row.member ? 'pl-8 sm:pr-2' : ''">
                  <!-- The full stamp needs ~10rem; on a phone that wrapped onto
                       three lines and squeezed Status off the row (F14), so the
                       narrow layout keeps the wall-clock time and the relative
                       age, and the date stays one breakpoint up. -->
                  <div class="hidden sm:block tabular-nums" :class="row.member ? 'text-xs' : 'text-sm'">{{ formatTimestamp(row.activity.timestamp) }}</div>
                  <div class="text-sm sm:hidden">{{ formatTimeOfDay(row.activity.timestamp) }}</div>
                  <div class="text-xs text-base-content/60" :class="isCalls ? 'whitespace-normal' : ''">
                    {{ formatRelativeTime(row.activity.timestamp) }}
                    <!-- "over 1440h" stays whole; the line may break before it -->
                    <span v-if="row.runSpan" class="break-words">· {{ row.runSpan.replace(/ /g, '\u00a0') }}</span>
                  </div>
                </td>
                <!-- Calls view: the tool as `server:tool`, with the run marker, the
                     code_execution marker and the same fallbacks the Details
                     column printed for a record with no tool. -->
                <td v-if="isCalls" class="max-w-0 w-full" data-test="activity-cell-tool">
                  <div class="flex items-center gap-1.5 min-w-0 max-sm:flex-wrap">
                    <span
                      v-if="isChildCall(row.activity)"
                      data-test="activity-child-badge"
                      class="badge badge-xs badge-ghost shrink-0 font-normal text-base-content/60"
                      :title="t('activity.row.subCallTitle')"
                    >{{ t('activity.row.viaCodeExecution') }}</span>
                    <span
                      v-if="isCodeExecutionActivity(row.activity)"
                      data-test="activity-parent-badge"
                      class="text-sm opacity-60 shrink-0"
                      :title="t('activity.row.sandboxedTitle')"
                    ><UiIcon name="puzzle" class="w-4 h-4" :label="t('activity.row.sandboxedLabel')" /></span>
                    <span
                      v-if="row.activity.type === 'tool_quarantine_change' && row.runCount > 1"
                      class="text-sm truncate"
                      :title="quarantineBatchSummary(row.activity, row.runCount)"
                      data-test="activity-quarantine-batch-summary"
                    >{{ quarantineBatchSummary(row.activity, row.runCount) }}</span>
                    <code v-else-if="row.activity.tool_name" class="text-sm bg-base-200 px-2 py-1 rounded min-w-0 max-w-full break-all" :title="toolLabel(row.activity)" data-test="activity-tool-label">{{ toolLabel(row.activity) }}</code>
                    <span
                      v-else-if="isPreflightActivity(row.activity) && formatPreflightSummary(row.activity.metadata)"
                      class="text-sm truncate"
                      :title="formatPreflightSummary(row.activity.metadata)"
                    >{{ formatPreflightSummary(row.activity.metadata) }}</span>
                    <span
                      v-else-if="row.activity.type === 'profile_change' && credentialLifecycleSummary(row.activity.metadata)"
                      class="text-sm truncate"
                      :title="credentialLifecycleSummary(row.activity.metadata)"
                      data-test="activity-credential-lifecycle"
                    >{{ credentialLifecycleSummary(row.activity.metadata) }}</span>
                    <span v-else-if="row.activity.type === 'instructions_change' && instructionsActivitySummary(row.activity.metadata)" class="text-sm truncate" :title="instructionsActivitySummary(row.activity.metadata)" data-test="activity-instructions-summary">{{ instructionsActivitySummary(row.activity.metadata) }}</span>
                    <span v-else-if="row.activity.metadata?.action" class="text-sm truncate">{{ row.activity.metadata.action }}</span>
                    <span v-else-if="!isCallType(row.activity)" class="text-sm truncate" data-test="activity-tool-type">{{ formatType(row.activity.type) }}</span>
                    <code v-else-if="isCodeExecutionActivity(row.activity)" class="text-sm bg-base-200 px-2 py-1 rounded truncate">code_execution</code>
                    <span v-else class="text-base-content/40">-</span>
                    <button
                      v-if="row.runCount > 1"
                      type="button"
                      data-test="activity-run-count"
                      class="badge badge-sm badge-ghost shrink-0 gap-1 hover:bg-base-300 max-sm:min-h-11 max-sm:px-3"
                      :aria-expanded="isRunExpanded(row.key)"
                      :title="isRunExpanded(row.key)
                        ? t('activity.row.collapseRun')
                        : t('activity.row.expandRun', { count: row.runCount }, row.runCount)"
                      @click.stop="toggleRun(row.key)"
                    >
                      ×{{ row.runCount }}
                      <span aria-hidden="true">{{ isRunExpanded(row.key) ? '▾' : '▸' }}</span>
                    </button>
                    <!-- A folded run shows the LEAD's reason; say when members differ. -->
                    <span
                      v-if="row.reasonsVary"
                      data-test="activity-run-reasons-vary"
                      class="text-xs text-base-content/40 shrink-0"
                      :title="t('activity.row.reasonsVaryCalls')"
                    >+…</span>
                  </div>
                </td>
                <template v-if="!isCalls">
                <td :class="typeColumnClass">
                  <div class="flex flex-col gap-1">
                    <div class="flex items-center gap-2">
                      <UiIcon :name="getTypeIcon(row.activity.type)" class="w-5 h-5" />
                      <span class="text-sm">{{ formatType(row.activity.type) }}</span>
                    </div>
                    <!--
                      code_execution linkage: a sub-call names the run that
                      dispatched it, a parent advertises that it fans out. Both
                      markers are the entry point to the drawer's navigation.
                      The child badge is CONTEXT, not an alert — ghost, not accent.
                      The parent badge appears here only when the Details column
                      is not already printing "code_execution"; otherwise the row
                      carries a single puzzle glyph beside that text instead.
                    -->
                    <span
                      v-if="isChildCall(row.activity)"
                      data-test="activity-child-badge"
                      class="badge badge-xs badge-ghost w-fit font-normal text-base-content/60"
                      :title="t('activity.row.subCallTitle')"
                    >
                      {{ t('activity.row.viaCodeExecution') }}
                    </span>
                    <span
                      v-else-if="showParentBadgeInTypeColumn(row.activity)"
                      data-test="activity-parent-badge"
                      class="badge badge-xs badge-ghost w-fit font-normal text-base-content/60"
                      :title="t('activity.row.sandboxedTitle')"
                    >
                      <UiIcon name="puzzle" class="w-3 h-3 inline" /> <span data-i18n-ignore>code_execution</span>
                    </span>
                  </div>
                </td>
                <td class="hidden sm:table-cell">
                  <router-link
                    v-if="row.activity.server_name"
                    :to="serverDetailPath(row.activity.server_name)"
                    class="link link-hover font-medium"
                    @click.stop
                  >
                    {{ row.activity.server_name }}
                  </router-link>
                  <span v-else class="text-base-content/40">-</span>
                </td>
                <td v-if="hasScopeColumn" class="hidden lg:table-cell max-w-[11rem]">
                  <AttributionChips :record="row.activity" :test-id="row.activity.id" stacked />
                </td>
                <td>
                  <div class="max-w-[6rem] sm:max-w-xs truncate flex items-center gap-1.5">
                    <!-- Wherever the Type column folds away (below `sm`, F14; below
                         `xl` beside Scope), the row keeps its type as the glyph
                         in front of the details. -->
                    <span
                      class="text-sm shrink-0"
                      :class="typeGlyphClass"
                      :title="formatType(row.activity.type)"
                    ><UiIcon :name="getTypeIcon(row.activity.type)" class="w-4 h-4" /></span>
                    <!--
                      The parent marker, when the Details text already says
                      "code_execution": a quiet glyph instead of a second copy of
                      the word one column to the left.
                    -->
                    <span
                      v-if="isCodeExecutionActivity(row.activity) && !showParentBadgeInTypeColumn(row.activity)"
                      data-test="activity-parent-badge"
                      class="text-sm opacity-50 shrink-0"
                      :title="t('activity.row.sandboxedTitle')"
                    >
                      <UiIcon name="puzzle" class="w-4 h-4" :label="t('activity.row.sandboxedLabel')" />
                    </span>
                    <!--
                      Acceptance scenario 6 (Spec 109-k): a folded
                      tool_quarantine_change run reports the batch — one
                      member's tool name would silently stand in for the
                      other thirteen (runIdentity() ignores tool_name for
                      exactly this type, see BATCH_FOLD_TYPES).
                    -->
                    <span
                      v-if="row.activity.type === 'tool_quarantine_change' && row.runCount > 1"
                      class="text-sm"
                      data-test="activity-quarantine-batch-summary"
                    >
                      {{ quarantineBatchSummary(row.activity, row.runCount) }}
                    </span>
                    <code v-else-if="row.activity.tool_name" class="text-sm bg-base-200 px-2 py-1 rounded truncate">
                      {{ row.activity.tool_name }}
                    </code>
                    <!--
                      Spec 098: a preflight is set-scoped, so server/tool are
                      empty by construction — the verdict summary is what makes
                      the row readable.
                    -->
                    <span
                      v-else-if="isPreflightActivity(row.activity) && formatPreflightSummary(row.activity.metadata)"
                      class="text-sm"
                      :title="formatPreflightSummary(row.activity.metadata)"
                    >
                      {{ formatPreflightSummary(row.activity.metadata) }}
                    </span>
                    <span
                      v-else-if="row.activity.type === 'profile_change' && credentialLifecycleSummary(row.activity.metadata)"
                      class="text-sm truncate"
                      :title="credentialLifecycleSummary(row.activity.metadata)"
                      data-test="activity-credential-lifecycle"
                    >
                      {{ credentialLifecycleSummary(row.activity.metadata) }}
                    </span>
                    <span v-else-if="row.activity.type === 'policy_change' && row.activity.policy_change" class="text-sm truncate" :title="policyChangeSummary(row.activity.policy_change)" data-test="activity-policy-change-row-summary">
                      {{ policyChangeSummary(row.activity.policy_change) }}
                    </span>
                    <span v-else-if="row.activity.type === 'instructions_change' && instructionsActivitySummary(row.activity.metadata)" class="text-sm" data-test="activity-instructions-summary">
                      {{ instructionsActivitySummary(row.activity.metadata) }}
                    </span>
                    <span v-else-if="row.activity.metadata?.action" class="text-sm">
                      {{ row.activity.metadata.action }}
                    </span>
                    <span v-else class="text-base-content/40">-</span>
                    <!--
                      The run marker (F5): "×12" is the whole compression, and it
                      is also the control that undoes it. Ghost, not accent — a
                      repeat is normal, not an alert.
                    -->
                    <button
                      v-if="row.runCount > 1"
                      type="button"
                      data-test="activity-run-count"
                      class="badge badge-sm badge-ghost shrink-0 gap-1 hover:bg-base-300"
                      :aria-expanded="isRunExpanded(row.key)"
                      :title="isRunExpanded(row.key)
                        ? t('activity.row.collapseRun')
                        : t('activity.row.expandRun', { count: row.runCount }, row.runCount)"
                      @click.stop="toggleRun(row.key)"
                    >
                      ×{{ row.runCount }}
                      <span aria-hidden="true">{{ isRunExpanded(row.key) ? '▾' : '▸' }}</span>
                    </button>
                  </div>
                </td>
                <!-- Sensitive Data column (Spec 026) -->
                <td v-if="hasSensitiveColumn" class="hidden lg:table-cell">
                  <div
                    v-if="row.activity.has_sensitive_data"
                    class="tooltip tooltip-top"
                    :data-tip="(row.activity.detection_types || []).join(', ')"
                  >
                    <span class="badge badge-sm gap-1" :class="getSeverityBadgeClass(row.activity.max_severity)">
                      <UiIcon :name="getSeverityIcon(row.activity.max_severity)" class="w-4 h-4" />
                      {{ row.activity.detection_types?.length || 0 }}
                      <!--
                        The badge is a glyph and a number; without this the column
                        is colour+glyph only (F26, #1046 / WCAG 1.4.1). The filter
                        panel carries the visible legend.
                      -->
                      <span class="sr-only">
                        {{ t('activity.row.sensitiveDetected', { severity: row.activity.max_severity || t('activity.severity.unknown') }) }}
                      </span>
                    </span>
                  </div>
                  <span v-else class="text-base-content/40">-</span>
                </td>
                <!--
                  Intent column (Spec 024: US5). The REASON is what an operator
                  wants; the operation type is a glyph AND its word in front of
                  it — the glyph alone was an unlabelled emoji nobody could decode
                  (F26, #1046). The old coloured `read` pill spent semantic colour
                  on the most common case and clipped its own icon.
                -->
                <td v-if="hasIntentColumn" class="hidden lg:table-cell max-w-[18rem]">
                  <div
                    v-if="intentOf(row.activity).present"
                    data-test="activity-intent"
                    class="flex items-center gap-1.5 min-w-0"
                    :title="intentOf(row.activity).title"
                  >
                    <UiIcon v-if="intentOf(row.activity).icon" :name="intentOf(row.activity).icon as UiIconName" class="w-4 h-4 shrink-0" />
                    <span data-test="activity-intent-label" class="text-xs font-medium shrink-0">
                      {{ intentOf(row.activity).label }}
                    </span>
                    <span
                      v-if="intentOf(row.activity).reason"
                      data-test="activity-intent-reason"
                      class="text-xs text-base-content/70 truncate"
                    >
                      {{ intentOf(row.activity).reason }}
                    </span>
                    <!--
                      A folded run shows the LEAD's reason. When members worded
                      theirs differently the row has to say so rather than let one
                      reason speak for twelve calls.
                    -->
                    <span
                      v-if="row.reasonsVary"
                      data-test="activity-run-reasons-vary"
                      class="text-xs text-base-content/40 shrink-0"
                      :title="t('activity.row.reasonsVaryExpand')"
                    >
                      +…
                    </span>
                  </div>
                  <span v-else class="text-base-content/40">-</span>
                </td>
                </template>
                <!--
                  Status: success is the norm — ~90% of rows — and gets NO mark at
                  all, so the two rows that need a human are the only marked ones
                  in the column (F5, #1046). Screen readers still hear it.
                -->
                <td class="whitespace-nowrap">
                  <!--
                    max-w-full + truncate, because the label is not a closed
                    set: an unmapped status falls through to a ghost pill
                    carrying the RAW value (`quarantined` measured 100px in a
                    93px cell at 390px, where the table is `table-fixed`).
                    Sizing the column to today's longest known label would only
                    hold until the next status is added, so let the pill clip
                    itself and keep the full value in the title.
                  -->
                  <span
                    v-if="statusPresentation(row.activity.status).pill"
                    data-test="activity-status"
                    :title="statusPresentation(row.activity.status).label"
                    :class="[statusPresentation(row.activity.status).className, 'max-w-full truncate']"
                  >
                    {{ statusPresentation(row.activity.status).label }}
                  </span>
                  <svg
                    v-else
                    data-test="activity-status-icon"
                    class="inline-block h-4 w-4 text-success"
                    viewBox="0 0 20 20"
                    fill="currentColor"
                    aria-hidden="true"
                  >
                    <title>{{ t('activity.status.success') }}</title>
                    <path fill-rule="evenodd" d="M16.7 5.3a1 1 0 010 1.4l-7.5 7.5a1 1 0 01-1.4 0L3.3 9.7a1 1 0 111.4-1.4l3.8 3.8 6.8-6.8a1 1 0 011.4 0z" clip-rule="evenodd" />
                  </svg>
                  <span v-if="!statusPresentation(row.activity.status).pill" data-test="activity-status" class="sr-only">
                    {{ statusPresentation(row.activity.status).label }}
                  </span>
                  <!-- Inline "Why?" only from xl: with the sidebar open the card is ~700px at 1024px and the
                       extra button pushed Status and Duration past it (Spec 108-j QA.2). The detail drawer
                       carries the same entry point at every width. -->
                  <button
                    v-if="canExplain(row.activity)"
                    type="button"
                    class="btn btn-ghost btn-xs min-h-6 hidden xl:inline-flex ml-1"
                    :data-test="`activity-row-why-${row.activity.id}`"
                    :aria-label="t('activity.row.whyAria', { tool: row.activity.tool_name })"
                    @click.stop="openExplain(row.activity)"
                  >{{ t('activity.row.why') }}</button>
                  <!-- The Sensitive column's at-a-glance mark; the detail has the rest. -->
                  <span
                    v-if="isCalls && row.activity.has_sensitive_data"
                    data-test="activity-sensitive-mark"
                    class="inline-flex align-middle ml-1"
                    :class="row.activity.max_severity === 'critical' ? 'text-error' : 'text-warning'"
                    :title="t('activity.row.sensitiveDetected', { severity: row.activity.max_severity || t('activity.severity.unknown') })"
                  >
                    <UiIcon :name="getSeverityIcon(row.activity.max_severity)" class="w-4 h-4" />
                    <span class="text-xs ml-0.5" aria-hidden="true">{{ row.activity.detection_types?.length || 0 }}</span>
                    <span class="sr-only">{{ t('activity.row.sensitiveDetectedWithTypes', { severity: row.activity.max_severity || t('activity.severity.unknown'), n: row.activity.detection_types?.length || 0 }) }}</span>
                  </span>
                </td>
                <td v-if="isCalls" class="hidden md:table-cell" data-test="activity-cell-client">
                  <AttributionChips :record="row.activity" :test-id="row.activity.id" client-only stacked />
                </td>
                <td class="whitespace-nowrap" :class="isCalls ? 'hidden sm:table-cell' : durationColumnClass">
                  <!-- A run reports the SPAN its members took, not one member's. -->
                  <span v-if="row.runDuration" class="text-sm whitespace-nowrap" :title="t('activity.row.runCalls', { count: row.runCount }, row.runCount)">
                    {{ row.runDuration }}
                  </span>
                  <span v-else-if="activityDurationMs(row.activity) !== undefined" class="text-sm whitespace-nowrap" data-test="activity-duration">
                    {{ formatDuration(activityDurationMs(row.activity)!) }}
                  </span>
                  <span v-else class="text-base-content/40">-</span>
                </td>
                <td class="w-12 max-sm:w-14">
                  <button
                    class="btn btn-xs max-sm:min-h-11 btn-ghost max-sm:min-h-11 max-sm:min-w-11"
                    :aria-label="t('activity.row.openDetailsAria', { type: formatType(row.activity.type), time: formatTimestamp(row.activity.timestamp) })"
                    :data-test="`activity-open-${row.activity.id}`"
                    @click.stop="selectActivity(row.activity)"
                  >
                    <svg class="w-4 h-4" fill="none" stroke="currentColor" viewBox="0 0 24 24" aria-hidden="true">
                      <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M9 5l7 7-7 7" />
                    </svg>
                  </button>
                </td>
              </tr>
            </tbody>
          </table>
          </div>

          <!-- Pagination -->
          <div v-if="totalPages > 1" class="flex justify-between items-center mt-4 pt-4 border-t border-base-300">
            <!--
              The page is a page of RUNS, so the paginator counts runs — and
              names the rows behind them, because "1-25 of 40" beside a 200-row
              log would be its own small lie.
            -->
            <div class="text-sm text-base-content/60" data-test="activity-pagination-summary">
              {{ t('activity.pagination.showing', { from: (currentPage - 1) * pageSize + 1, to: Math.min(currentPage * pageSize, runs.length), total: runs.length }) }}
              <span v-if="foldedRowCount > 0">
                {{ t('activity.pagination.folded', { count: sortedActivities.length }, sortedActivities.length) }}
              </span>
            </div>
            <div class="join">
              <button
                @click="currentPage = 1"
                :disabled="currentPage === 1"
                class="join-item btn btn-sm max-sm:min-h-11"
              >
                «
              </button>
              <button
                @click="currentPage = Math.max(1, currentPage - 1)"
                :disabled="currentPage === 1"
                class="join-item btn btn-sm max-sm:min-h-11"
              >
                ‹
              </button>
              <button class="join-item btn btn-sm max-sm:min-h-11">
                {{ currentPage }} / {{ totalPages }}
              </button>
              <button
                @click="currentPage = Math.min(totalPages, currentPage + 1)"
                :disabled="currentPage === totalPages"
                class="join-item btn btn-sm max-sm:min-h-11"
              >
                ›
              </button>
              <button
                @click="currentPage = totalPages"
                :disabled="currentPage === totalPages"
                class="join-item btn btn-sm max-sm:min-h-11"
              >
                »
              </button>
            </div>
            <div class="form-control">
              <select
                v-model.number="pageSize"
                class="select select-bordered select-sm"
                :aria-label="t('activity.pagination.rowsPerPage')"
              >
                <option :value="10">{{ t('activity.pagination.perPage', { n: 10 }) }}</option>
                <option :value="25">{{ t('activity.pagination.perPage', { n: 25 }) }}</option>
                <option :value="50">{{ t('activity.pagination.perPage', { n: 50 }) }}</option>
                <option :value="100">{{ t('activity.pagination.perPage', { n: 100 }) }}</option>
              </select>
            </div>
          </div>
        </div>
      </div>
    </div>

    <!-- Activity Detail Drawer -->
    <!-- Spec 108-j J8 (FR-046): the access explainer for a blocked row. It
         evaluates the CURRENT configuration and says so. -->
    <AccessExplainer
      :open="explain !== null"
      :subject="explain?.subject ?? { kind: 'client', name: '' }"
      :tool="explain?.tool"
      :title="t('activity.drawer.whyBlockedTitle')"
      :note="explain?.note"
      @close="explain = null"
    />

    <div class="drawer drawer-end">
      <input id="activity-detail-drawer" type="checkbox" class="drawer-toggle" v-model="showDetailDrawer" />
      <div class="drawer-side z-50">
        <label for="activity-detail-drawer" :aria-label="t('activity.drawer.closeSidebar')" class="drawer-overlay"></label>
        <div ref="detailPanelEl" tabindex="-1" class="bg-base-100 w-full max-w-[500px] min-h-full p-6 focus:outline-none" data-test="activity-detail-panel">
          <div v-if="selectedActivity" class="space-y-4">
            <!-- Header -->
            <div class="flex justify-between items-start">
              <div>
                <h3 class="text-lg font-bold flex items-center gap-2">
                  <UiIcon :name="getTypeIcon(selectedActivity.type)" class="w-6 h-6" />
                  {{ formatType(selectedActivity.type) }}
                </h3>
                <p class="text-sm text-base-content/60">{{ formatTimestamp(selectedActivity.timestamp) }}</p>
              </div>
              <button @click="closeDetailDrawer" class="btn btn-sm max-sm:min-h-11 btn-circle btn-ghost">
                <svg class="w-5 h-5" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                  <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M6 18L18 6M6 6l12 12" />
                </svg>
              </button>
            </div>

            <!-- Status — same quiet-success treatment as the table column. -->
            <div class="flex items-center gap-2">
              <span class="text-sm text-base-content/60">{{ t('activity.drawer.status') }}</span>
              <span
                data-test="activity-detail-status"
                :class="statusPresentation(selectedActivity.status).className"
              >
                {{ statusPresentation(selectedActivity.status).label }}
              </span>
            </div>

            <!-- Metadata -->
            <div class="space-y-3">
              <div v-if="selectedActivity.id" class="flex gap-2">
                <span class="text-sm text-base-content/60 w-24 shrink-0">{{ t('activity.drawer.id') }}</span>
                <code class="text-xs bg-base-200 px-2 py-1 rounded break-all">{{ selectedActivity.id }}</code>
              </div>
              <!-- Spec 134 FR-049: the cells the calls table no longer has. -->
              <div class="flex gap-2" data-test="activity-detail-type">
                <span class="text-sm text-base-content/60 w-24 shrink-0">{{ t('activity.drawer.type') }}</span>
                <span class="text-sm flex items-center gap-1.5">
                  <UiIcon :name="getTypeIcon(selectedActivity.type)" class="w-4 h-4" />{{ formatType(selectedActivity.type) }}
                </span>
              </div>
              <div v-if="detailsSummary(selectedActivity)" class="flex gap-2" data-test="activity-detail-details">
                <span class="text-sm text-base-content/60 w-24 shrink-0">{{ t('activity.drawer.details') }}</span>
                <span class="text-sm break-words min-w-0">{{ detailsSummary(selectedActivity) }}</span>
              </div>
              <div v-if="selectedActivity.server_name" class="flex gap-2">
                <span class="text-sm text-base-content/60 w-24 shrink-0">{{ t('activity.drawer.server') }}</span>
                <router-link :to="serverDetailPath(selectedActivity.server_name)" class="link link-primary text-sm">
                  {{ selectedActivity.server_name }}
                </router-link>
                <router-link
                  v-if="selectedActivity.type === 'instructions_change'"
                  :to="serverDetailPath(selectedActivity.server_name, 'instructions')"
                  class="link text-sm"
                  data-test="activity-open-instructions"
                >{{ t('activity.drawer.openInstructions') }}</router-link>
              </div>
              <div v-if="selectedActivity.tool_name" class="flex gap-2">
                <span class="text-sm text-base-content/60 w-24 shrink-0">{{ t('activity.drawer.tool') }}</span>
                <code class="text-sm bg-base-200 px-2 py-1 rounded">{{ selectedActivity.tool_name }}</code>
              </div>
              <div v-if="activityDurationMs(selectedActivity) !== undefined" class="flex gap-2">
                <span class="text-sm text-base-content/60 w-24 shrink-0">{{ t('activity.drawer.duration') }}</span>
                <span class="text-sm" data-test="activity-detail-duration">{{ formatDuration(activityDurationMs(selectedActivity)!) }}</span>
              </div>
              <!--
                Sessions links to Activity with "View Activity"; the way back was
                an id printed as plain text (F25, #1046). Navigation should be
                bidirectional — the drawer both filters this log to the session
                and offers the Sessions page that owns it.
              -->
              <div v-if="selectedActivity.session_id" class="flex gap-2 items-start">
                <span class="text-sm text-base-content/60 w-24 shrink-0">{{ t('activity.drawer.session') }}</span>
                <div class="flex flex-wrap items-center gap-2 min-w-0">
                  <code class="text-xs bg-base-200 px-2 py-1 rounded break-all">{{ selectedActivity.session_id }}</code>
                  <button
                    type="button"
                    data-test="activity-filter-by-session"
                    class="btn btn-xs max-sm:min-h-11 btn-outline"
                    @click="filterBySession(selectedActivity)"
                  >
                    {{ t('activity.drawer.filterThisLog') }}
                  </button>
                  <router-link
                    data-test="activity-view-session"
                    class="btn btn-xs max-sm:min-h-11 btn-outline"
                    :to="{ name: 'sessions' }"
                  >
                    {{ t('activity.drawer.openSessions') }}
                  </router-link>
                </div>
              </div>
              <!-- Spec 124: this row in its session's timeline, with the rows
                   and upstream events around it. Not for a row of a type the
                   timeline never holds (a client request, a skill row). -->
              <div v-if="hasTimelineRow(selectedActivity)" class="flex gap-2 items-start">
                <span class="text-sm text-base-content/60 w-24 shrink-0">{{ t('activity.drawer.timeline') }}</span>
                <router-link
                  data-test="activity-open-timeline"
                  class="btn btn-xs max-sm:min-h-11 btn-outline"
                  :to="timelineLinkFor(selectedActivity)"
                  @click="onOpenTimelineClick"
                >
                  {{ t('activity.drawer.openInTimeline') }}
                </router-link>
              </div>
              <div v-if="selectedActivity.source" class="flex gap-2">
                <span class="text-sm text-base-content/60 w-24 shrink-0">{{ t('activity.drawer.source') }}</span>
                <span class="badge badge-sm badge-outline">{{ selectedActivity.source }}</span>
              </div>
              <div v-if="selectedActivity.request_id" class="flex gap-2">
                <span class="text-sm text-base-content/60 w-24 shrink-0">{{ t('activity.drawer.requestId') }}</span>
                <code class="text-xs bg-base-200 px-2 py-1 rounded break-all">{{ selectedActivity.request_id }}</code>
              </div>
              <div v-if="selectedActivity.parent_id" class="flex gap-2">
                <span class="text-sm text-base-content/60 w-24 shrink-0">{{ t('activity.drawer.parentCall') }}</span>
                <code class="text-xs bg-base-200 px-2 py-1 rounded break-all">{{ selectedActivity.parent_id }}</code>
              </div>
            </div>

            <!-- Spec 108-j J10/J8/J9: who made the call, under which profile, and
                 for a blocked call the two ways forward. Below md this is the
                 only place the chips and the actions appear. -->
            <div class="space-y-2" data-test="activity-drawer-attribution">
              <h4 class="text-sm font-semibold text-base-content/70">{{ t('activity.drawer.attribution') }}</h4>
              <AttributionChips :record="selectedActivity" :test-id="`drawer-${selectedActivity.id}`" />
              <div v-if="canExplain(selectedActivity) || profileAction(selectedActivity)" class="flex flex-wrap items-center gap-2">
                <router-link
                  v-if="profileAction(selectedActivity)"
                  :to="profileAction(selectedActivity)!.to"
                  class="btn btn-sm max-sm:min-h-11 btn-outline"
                  :data-test="`activity-allow-in-profile-${selectedActivity.id}`"
                >{{ profileAction(selectedActivity)!.label }}</router-link>
                <span
                  v-else-if="missingProfileName(selectedActivity)"
                  class="text-sm text-base-content/60"
                  data-test="activity-profile-missing"
                >{{ t('activity.drawer.profileMissing', { profile: missingProfileName(selectedActivity) }) }}</span>
                <button
                  v-if="canExplain(selectedActivity)"
                  type="button"
                  class="btn btn-sm max-sm:min-h-11 btn-outline"
                  :data-test="`activity-why-${selectedActivity.id}`"
                  @click="openExplain(selectedActivity)"
                >{{ t('activity.row.why') }}</button>
              </div>
            </div>

            <!--
              code_execution call chain. Parent -> children is a parent_id
              filter (server-side too, so sub-calls beyond the loaded page are
              included); child -> parent is an exact request_id lookup.
            -->
            <div
              v-if="isCodeExecutionActivity(selectedActivity) || isChildCall(selectedActivity)"
              class="flex flex-wrap items-center gap-2"
            >
              <button
                v-if="isCodeExecutionActivity(selectedActivity) && selectedActivity.request_id"
                data-test="activity-view-subcalls"
                class="btn btn-sm max-sm:min-h-11 btn-outline"
                @click="viewSubCalls(selectedActivity)"
              >
                {{ t('activity.drawer.viewSubCalls', { n: subCallCount(selectedActivity) }) }}
              </button>
              <button
                v-if="isChildCall(selectedActivity)"
                data-test="activity-view-parent"
                class="btn btn-sm max-sm:min-h-11 btn-outline"
                @click="viewParentCall(selectedActivity)"
              >
                {{ t('activity.drawer.viewParentCall') }}
              </button>
            </div>

            <!-- Sensitive Data Detection (Spec 026) -->
            <div v-if="selectedActivity.has_sensitive_data">
              <h4 class="font-semibold mb-2 text-warning flex items-center gap-2">
                <UiIcon :name="getSeverityIcon(selectedActivity.max_severity)" class="w-4 h-4" />
                {{ t('activity.sensitive.heading') }}
              </h4>
              <div class="alert" :class="selectedActivity.max_severity === 'critical' ? 'alert-error' : 'alert-warning'">
                <div class="flex flex-col gap-2 w-full text-inherit">
                  <div class="flex items-center gap-2">
                    <span class="font-semibold">{{ t('activity.sensitive.severity') }}</span>
                    <span class="badge" :class="getSeverityBadgeClass(selectedActivity.max_severity)">
                      <UiIcon :name="getSeverityIcon(selectedActivity.max_severity)" class="w-3 h-3 inline" /> {{ selectedActivity.max_severity || t('activity.severity.unknown') }}
                    </span>
                  </div>
                  <div class="flex items-center gap-2" data-test="activity-detail-sensitive-count">
                    <span class="font-semibold">{{ t('activity.sensitive.detectionsOnRow') }}</span>
                    <span>{{ selectedActivity.detection_types?.length || 0 }}</span>
                  </div>
                  <div v-if="selectedActivity.detection_types && selectedActivity.detection_types.length > 0" class="flex flex-col gap-1">
                    <span class="font-semibold">{{ t('activity.sensitive.detectionTypes') }}</span>
                    <div class="flex flex-wrap gap-1">
                      <span
                        v-for="dtype in selectedActivity.detection_types"
                        :key="dtype"
                        class="badge badge-sm bg-base-100/20 border-current text-inherit"
                      >
                        {{ dtype }}
                      </span>
                    </div>
                  </div>
                  <div v-if="selectedActivity.metadata?.sensitive_data_detection" class="flex flex-col gap-1">
                    <span class="font-semibold">{{ t('activity.sensitive.detections') }}</span>
                    <div class="text-sm space-y-1">
                      <div
                        v-for="(detection, idx) in (selectedActivity.metadata.sensitive_data_detection.detections || [])"
                        :key="idx"
                        class="flex items-center gap-2 bg-base-100/20 rounded px-2 py-1"
                      >
                        <span class="badge badge-xs" :class="getSeverityBadgeClass(detection.severity)">
                          {{ detection.severity }}
                        </span>
                        <span class="font-mono text-xs text-inherit">{{ detection.type }}</span>
                        <span class="text-inherit/70 text-xs">{{ t('activity.sensitive.inLocation', { location: detection.location }) }}</span>
                        <span v-if="detection.is_likely_example" class="badge badge-xs badge-ghost">{{ t('activity.sensitive.example') }}</span>
                      </div>
                    </div>
                  </div>
                  <!-- The payloads below are masked by the SERVER before this
                       drawer ever sees them (audit F13): a drawer that prints
                       the credential it just flagged leaks it into every
                       screenshot and screen-share. Say so, so the mask does not
                       read as a rendering glitch. -->
                  <div class="text-xs text-inherit/80" data-test="sensitive-mask-note">
                    {{ t('activity.sensitive.maskNoteBefore') }} <code class="font-mono">AKIA…****</code>{{ t('activity.sensitive.maskNoteMiddle') }}
                    <code class="font-mono">mcpproxy activity export --include-bodies</code>{{ t('activity.sensitive.maskNoteAfter') }}
                  </div>
                </div>
              </div>
            </div>

            <!--
              Security scan verdict (F25, #1046). This drawer used to be four
              fields and 80% whitespace for a scan row — no verdict, no findings,
              nowhere to go — while the record carried the whole rollup in
              metadata.findings_summary and a Security page existed to receive
              the click.
            -->
            <div v-if="isSecurityScanActivity(selectedActivity)" data-test="activity-scan-verdict">
              <h4 class="font-semibold mb-2 flex items-center gap-2">
                <UiIcon name="shield" class="w-4 h-4" />
                {{ t('activity.scan.heading') }}
              </h4>
              <div class="bg-base-200 rounded p-3 space-y-3">
                <div class="flex items-center gap-2 flex-wrap">
                  <span class="text-sm text-base-content/60">{{ t('activity.scan.result') }}</span>
                  <span
                    class="badge badge-sm"
                    :class="selectedActivity.status === 'error' ? 'badge-error' : 'badge-success'"
                  >
                    {{ selectedActivity.status === 'error' ? t('activity.scan.failed') : t('activity.scan.completed') }}
                  </span>
                  <span
                    v-if="selectedActivity.status !== 'error' && hasScanFindingsSummary(selectedActivity.metadata)"
                    class="text-sm"
                    :class="scanFindingsTotal(selectedActivity.metadata) > 0 ? 'text-warning' : 'text-base-content/60'"
                  >
                    {{ t('activity.scan.findingCount', { count: scanFindingsTotal(selectedActivity.metadata) }, scanFindingsTotal(selectedActivity.metadata)) }}
                  </span>
                </div>
                <!--
                  A FAILED scan can still carry findings: the debouncer keeps
                  the last non-nil rollup (scan_notify.go), so a storm where
                  some scanners finished and a later one failed settles as
                  "failed" with real findings attached. Hiding them would be the
                  worse error in a security view — they are shown, and told
                  apart from a rollup that describes the whole scan.
                -->
                <div
                  v-if="scanFindingsRollup(selectedActivity.metadata).length > 0"
                  class="flex items-center gap-1 flex-wrap"
                >
                  <span class="text-sm text-base-content/60">
                    {{ selectedActivity.status === 'error' ? t('activity.scan.foundBeforeFailure') : t('activity.scan.bySeverity') }}
                  </span>
                  <span
                    v-for="entry in scanFindingsRollup(selectedActivity.metadata)"
                    :key="entry.severity"
                    class="badge badge-sm"
                    :class="getSeverityBadgeClass(entry.severity)"
                  >
                    {{ entry.severity }} ×{{ entry.count }}
                  </span>
                  <span
                    v-if="selectedActivity.status === 'error'"
                    class="text-xs text-base-content/50 basis-full"
                  >
                    {{ t('activity.scan.incomplete') }}
                  </span>
                </div>
                <!--
                  "Clean" and "we don't know" must not read the same. Only a
                  rollup that is actually present can support the first claim;
                  an absent one (every record written before the producer's
                  map[string]int stopped being silently dropped) gets the
                  second, and a link to the page that can answer it.
                -->
                <p
                  v-else-if="selectedActivity.status !== 'error' && hasScanFindingsSummary(selectedActivity.metadata)"
                  data-test="activity-scan-clean"
                  class="text-sm text-base-content/60"
                >
                  {{ t('activity.scan.clean') }}
                </p>
                <p
                  v-else-if="selectedActivity.status !== 'error'"
                  data-test="activity-scan-no-summary"
                  class="text-sm text-base-content/60"
                >
                  {{ t('activity.scan.noSummary') }}
                </p>
                <div class="flex flex-wrap gap-2 pt-1">
                  <router-link
                    v-if="selectedActivity.server_name"
                    data-test="activity-scan-open-server"
                    class="btn btn-sm max-sm:min-h-11 btn-outline"
                    :to="serverDetailPath(selectedActivity.server_name)"
                  >
                    {{ t('activity.scan.openServer', { server: selectedActivity.server_name }) }}
                  </router-link>
                  <router-link
                    data-test="activity-scan-open-security"
                    class="btn btn-sm max-sm:min-h-11 btn-outline"
                    to="/security"
                  >
                    {{ t('activity.scan.openSecurity') }}
                  </router-link>
                </div>
              </div>
            </div>

            <!-- Preflight verdict (Spec 098) -->
            <div v-if="isPreflightActivity(selectedActivity)">
              <h4 class="font-semibold mb-2 flex items-center gap-2">
                <UiIcon name="send" class="w-4 h-4" />
                {{ t('activity.preflight.heading') }}
              </h4>
              <div class="bg-base-200 rounded p-3 space-y-3">
                <div class="flex items-center gap-2 flex-wrap">
                  <span class="text-sm text-base-content/60">{{ t('activity.preflight.verdict') }}</span>
                  <span
                    class="badge badge-sm"
                    :class="getPreflightVerdictBadgeClass(selectedActivity.metadata?.verdict)"
                  >
                    {{ selectedActivity.metadata?.verdict || t('activity.severity.unknown') }}
                  </span>
                  <span class="text-sm text-base-content/60">
                    {{ t('activity.preflight.toolsChecked', { count: preflightIdsCount(selectedActivity.metadata) }, preflightIdsCount(selectedActivity.metadata)) }}
                  </span>
                </div>
                <div
                  v-if="preflightReasonRollup(selectedActivity.metadata).length > 0"
                  class="flex items-center gap-1 flex-wrap"
                >
                  <span class="text-sm text-base-content/60">{{ t('activity.preflight.reasons') }}</span>
                  <span
                    v-for="entry in preflightReasonRollup(selectedActivity.metadata)"
                    :key="entry.reason"
                    class="badge badge-sm badge-outline"
                  >
                    {{ entry.reason }} <span data-i18n-ignore>x{{ entry.count }}</span>
                  </span>
                </div>
                <div v-if="preflightPerTool(selectedActivity.metadata).length > 0" class="space-y-1">
                  <span class="text-sm text-base-content/60">{{ t('activity.preflight.tools') }}</span>
                  <div
                    v-for="(tool, idx) in preflightPerTool(selectedActivity.metadata)"
                    :key="`${tool.id}-${idx}`"
                    class="flex items-center gap-2 bg-base-100 rounded px-2 py-1 text-sm"
                  >
                    <span
                      class="badge badge-xs"
                      :class="tool.status === 'ready' ? 'badge-success' : 'badge-warning'"
                    >
                      {{ tool.status }}
                    </span>
                    <code class="text-xs break-all">{{ tool.id }}</code>
                    <span v-if="tool.reason" class="text-xs text-base-content/60">{{ tool.reason }}</span>
                  </div>
                </div>
              </div>
            </div>

            <!--
              Policy Decision Details (for blocked activities). A preflight
              record is stored with status "blocked" whenever any tool is
              unavailable, but it is not a policy decision — it renders its own
              verdict section above.
            -->
            <!-- Spec 115 UI-006: a credential issue/revoke record, with the actor and links. -->
            <div v-if="selectedActivity.type === 'profile_change' && credentialLifecycleSummary(selectedActivity.metadata)" data-test="activity-credential-detail" class="space-y-1">
              <h4 class="font-semibold">{{ profileChangeLabel(selectedActivity.metadata) }}</h4>
              <p class="text-sm">{{ credentialLifecycleSummary(selectedActivity.metadata) }}</p>
              <div class="flex flex-wrap gap-x-3 text-sm">
                <router-link v-if="credentialLifecycleLinks(selectedActivity.metadata).identity" class="link" data-test="activity-credential-identity-link" :to="credentialLifecycleLinks(selectedActivity.metadata).identity!">{{ t('activity.drawer.openIdentity') }}</router-link>
                <router-link v-if="credentialLifecycleLinks(selectedActivity.metadata).profile" class="link" data-test="activity-credential-profile-link" :to="`/profiles/${encodeURIComponent(credentialLifecycleLinks(selectedActivity.metadata).profile!)}`">{{ t('activity.drawer.openProfile') }}</router-link>
              </div>
            </div>
            <div v-if="!isPreflightActivity(selectedActivity) && (selectedActivity.type === 'policy_decision' || selectedActivity.status === 'blocked')">
              <h4 class="font-semibold mb-2 text-warning flex items-center gap-2">
                <svg class="w-5 h-5" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                  <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 9v2m0 4h.01m-6.938 4h13.856c1.54 0 2.502-1.667 1.732-3L13.732 4c-.77-1.333-2.694-1.333-3.464 0L3.34 16c-.77 1.333.192 3 1.732 3z" />
                </svg>
                {{ t('activity.policy.heading') }}
              </h4>
              <div class="alert alert-warning">
                <div class="flex flex-col gap-2 w-full">
                  <div class="flex items-center gap-2">
                    <span class="font-semibold">{{ t('activity.policy.decision') }}</span>
                    <span class="badge badge-warning" data-test="activity-policy-decision">{{ policyDecisionLabel(selectedActivity.metadata?.decision || selectedActivity.status) }}</span>
                  </div>
                  <div v-if="selectedActivity.metadata?.reason" class="flex flex-col gap-1">
                    <span class="font-semibold">{{ t('activity.policy.reason') }}</span>
                    <span class="text-sm">{{ selectedActivity.metadata.reason }}</span>
                  </div>
                  <div v-else-if="selectedActivity.metadata?.policy_rule" class="flex flex-col gap-1">
                    <span class="font-semibold">{{ t('activity.policy.policyRule') }}</span>
                    <span class="text-sm">{{ selectedActivity.metadata.policy_rule }}</span>
                  </div>
                  <div v-else class="text-sm italic">
                    {{ t('activity.policy.blockedByPolicy') }}
                  </div>
                </div>
              </div>
              <!-- Spec 149 FR-045 / FR-046: the rule that refused the call, its
                   link and Fix this. Only a row carrying policy_rule: the server
                   leaves it out for a reader that may not see the rule. -->
              <div v-if="selectedActivity.policy_rule" class="mt-3 rounded-box border border-base-300 p-3">
                <h5 class="font-semibold text-sm mb-2">{{ t('activity.policyChange.heading') }}</h5>
                <RuleReference :key="selectedActivity.id" :refusal="selectedActivity.policy_rule" :decision-id="selectedActivity.id" :can-fix="isPolicyRefusal(selectedActivity.status)" />
              </div>
            </div>

            <!-- Spec 149 FR-046: one attempt to change the policy. -->
            <div v-if="selectedActivity.type === 'policy_change' && selectedActivity.policy_change" class="space-y-2" data-test="activity-policy-change">
              <h4 class="font-semibold">{{ t('activity.policyChange.heading') }}</h4>
              <dl class="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-sm">
                <dt class="font-semibold">{{ t('activity.policyChange.outcome') }}</dt>
                <dd data-test="activity-policy-change-outcome">{{ policyChangeOutcomeText(selectedActivity.policy_change.outcome) }}</dd>
                <dt class="font-semibold">{{ t('activity.policyChange.door') }}</dt>
                <dd>{{ selectedActivity.policy_change.door }}</dd>
                <template v-if="selectedActivity.policy_change.actor_kind || selectedActivity.policy_change.actor_name">
                  <dt class="font-semibold">{{ t('activity.policyChange.by') }}</dt>
                  <dd>{{ [selectedActivity.policy_change.actor_kind, selectedActivity.policy_change.actor_name].filter(Boolean).join(' ') }}</dd>
                </template>
                <template v-if="selectedActivity.policy_change.base">
                  <dt class="font-semibold">{{ t('activity.policyChange.base') }}</dt>
                  <dd>{{ t('activity.policyChange.revisionLabel', { n: selectedActivity.policy_change.base }) }}</dd>
                </template>
                <template v-if="selectedActivity.policy_change.revision">
                  <dt class="font-semibold">{{ t('activity.policyChange.new') }}</dt>
                  <dd>{{ t('activity.policyChange.revisionLabel', { n: selectedActivity.policy_change.revision }) }}</dd>
                </template>
                <template v-if="selectedActivity.policy_change.label">
                  <dt class="font-semibold">{{ t('activity.policyChange.label') }}</dt>
                  <dd>{{ LABEL_TEXT[selectedActivity.policy_change.label] ?? selectedActivity.policy_change.label }}</dd>
                </template>
                <template v-if="selectedActivity.policy_change.proposal_id">
                  <dt class="font-semibold">{{ t('activity.policyChange.proposal') }}</dt>
                  <dd><code class="text-xs">{{ selectedActivity.policy_change.proposal_id }}</code></dd>
                </template>
              </dl>
              <p v-if="policyChangeSummaryText(selectedActivity.policy_change)" class="text-xs opacity-80" data-test="activity-policy-change-summary">{{ policyChangeSummaryText(selectedActivity.policy_change) }}</p>
              <p v-if="selectedActivity.policy_change.error" role="status" class="text-sm text-error break-words" data-test="activity-policy-change-error">{{ selectedActivity.policy_change.error }}</p>
              <div class="flex flex-wrap gap-x-3 text-sm">
                <router-link v-if="policyChangeLinks(selectedActivity.policy_change).revision" class="link" :to="policyChangeLinks(selectedActivity.policy_change).revision!" data-test="activity-policy-change-revision-link">{{ t('activity.policyChange.openDiff', { revision: selectedActivity.policy_change.revision }) }}</router-link>
                <router-link v-if="policyChangeLinks(selectedActivity.policy_change).proposal" class="link" :to="policyChangeLinks(selectedActivity.policy_change).proposal!" data-test="activity-policy-change-proposal-link">{{ t('activity.policyChange.openProposal', { id: selectedActivity.policy_change.proposal_id }) }}</router-link>
              </div>
            </div>

            <!-- Arguments (Request) -->
            <div v-if="selectedActivity.arguments && Object.keys(selectedActivity.arguments).length > 0">
              <h4 class="font-semibold mb-2 flex items-center gap-2">
                {{ t('activity.bodies.requestArguments') }}
                <span class="badge badge-sm badge-info" data-i18n-ignore>JSON</span>
                <span
                  v-if="selectedActivity.has_sensitive_data"
                  class="badge badge-sm badge-warning"
                  :title="t('activity.bodies.maskedTitle')"
                  data-test="arguments-masked-badge"
                >
                  {{ t('activity.bodies.masked') }}
                </span>
              </h4>
              <JsonViewer :data="selectedActivity.arguments" max-height="12rem" />
            </div>

            <!-- Response -->
            <div v-if="selectedActivity.response">
              <h4 class="font-semibold mb-2 flex items-center gap-2">
                {{ t('activity.bodies.responseBody') }}
                <span class="badge badge-sm badge-info" data-i18n-ignore>JSON</span>
                <span v-if="selectedActivity.response_truncated" class="badge badge-sm badge-warning">{{ t('activity.bodies.truncated') }}</span>
                <span
                  v-if="selectedActivity.has_sensitive_data"
                  class="badge badge-sm badge-warning"
                  :title="t('activity.bodies.maskedTitle')"
                  data-test="response-masked-badge"
                >
                  {{ t('activity.bodies.masked') }}
                </span>
              </h4>
              <JsonViewer :data="parseResponseData(selectedActivity.response)" max-height="16rem" />
            </div>

            <!-- Error -->
            <div v-if="selectedActivity.error_message">
              <h4 class="font-semibold mb-2 text-error">{{ t('activity.bodies.errorMessage') }}</h4>
              <div class="alert alert-error">
                <span class="text-sm break-words">{{ selectedActivity.error_message }}</span>
              </div>
            </div>

            <!-- Intent (if present) -->
            <div v-if="selectedActivity.metadata?.intent">
              <h4 class="font-semibold mb-2">{{ t('activity.intent.heading') }}</h4>
              <div class="bg-base-200 rounded p-3 space-y-2">
                <div v-if="selectedActivity.metadata.intent.operation_type" class="flex gap-2">
                  <span class="text-sm text-base-content/60">{{ t('activity.intent.operation') }}</span>
                  <span class="badge badge-sm" :class="getIntentBadgeClass(selectedActivity.metadata.intent.operation_type)">
                    <UiIcon :name="getIntentIcon(selectedActivity.metadata.intent.operation_type)" class="w-3 h-3 inline" /> {{ selectedActivity.metadata.intent.operation_type }}
                  </span>
                </div>
                <div v-if="selectedActivity.metadata.intent.data_sensitivity" class="flex gap-2">
                  <span class="text-sm text-base-content/60">{{ t('activity.intent.sensitivity') }}</span>
                  <span class="text-sm">{{ selectedActivity.metadata.intent.data_sensitivity }}</span>
                </div>
                <div v-if="selectedActivity.metadata.intent.reason" class="flex gap-2">
                  <span class="text-sm text-base-content/60">{{ t('activity.intent.reason') }}</span>
                  <span class="text-sm">{{ selectedActivity.metadata.intent.reason }}</span>
                </div>
              </div>
            </div>

            <!-- Additional Metadata (for debugging/detailed view) -->
            <div v-if="hasAdditionalMetadata(selectedActivity)">
              <h4 class="font-semibold mb-2 flex items-center gap-2">
                {{ t('activity.bodies.additionalDetails') }}
                <span class="badge badge-sm badge-ghost" data-i18n-ignore>JSON</span>
              </h4>
              <JsonViewer :data="getAdditionalMetadata(selectedActivity)" max-height="12rem" />
            </div>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import UiIcon from '@/components/UiIcon.vue'
import type { UiIconName } from '@/utils/uiIcons'
import { activityColumnClasses } from '@/utils/activityColumns'
import { serverDetailPath } from '@/utils/serverRoute'
import { instructionsActivitySummary } from '@/utils/instructions'
import { ref, computed, nextTick, onMounted, onUnmounted, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRoute } from 'vue-router'
import { useSystemStore } from '@/stores/system'
import { useAuthStore } from '@/stores/auth'
import RuleReference from '@/components/policy/RuleReference.vue'
import { isPolicyRefusal, policyChangeLinks, policyChangeOutcomeText, policyChangeSummary, policyDecisionLabel } from '@/utils/policyActivity'
import { LABEL_TEXT, summaryText as policyChangeSummaryRaw } from '@/utils/policySave'
import type { PolicySummary } from '@/types/policy'
import type { ActivityPolicyChange } from '@/types/api'
import api from '@/services/api'
import type { ActivityRecord, ActivitySummaryResponse, MCPSession } from '@/types/api'
import { buildSessionLabels } from '@/utils/sessionLabel'
import { splitScopeTool, useScopeQuery, resolveScopeTime, sessionRestParam } from '@/composables/useScopeQuery'
import { hasTimelineRow } from '@/utils/workSessions'
import SessionsPanel from '@/components/activity/SessionsPanel.vue'
import AttributionChips from '@/components/activity/AttributionChips.vue'
import ActivityFilterChips from '@/components/activity/ActivityFilterChips.vue'
import ActivitySortControl from '@/components/activity/ActivitySortControl.vue'
import { compareActivityDuration, type ActivitySortColumn, type ActivitySortDirection } from '@/utils/activitySort'
import AccessExplainer from '@/components/AccessExplainer.vue'
import ScopeChips from '@/components/scope/ScopeChips.vue'
import ViewAs from '@/components/ViewAs.vue'
import ScopeFilterSelects from '@/components/scope/ScopeFilterSelects.vue'
import { useProfilesStore } from '@/stores/profiles'
import { isScopeParamAvailable } from '@/composables/useScopeQuery'
import { pickScopeParams, scopeParamsKey } from '@/utils/scopeParams'
import { profileEditorLink } from '@/utils/profileRoute'
import { blockedProfileAction, explainSubjectForRecord, type ExplainSubject } from '@/utils/profiles'
import { DATE_TIME_FORMAT_HINT, formatDateTime, formatTime } from '@/utils/datetime'
import {
  buildWorkSessionIndex,
  groupKeyOf as workSessionKeyOf,
  matchesSessionFilter,
  resolveSessionFilter,
} from '@/utils/sessionGrouping'
// Spec 098: preflight records carry their verdict in metadata; the renderers
// are shared (and unit-tested) rather than re-derived in the template.
import {
  ACTIVITY_TYPE_LABELS,
  credentialLifecycleLinks,
  credentialLifecycleSummary,
  profileChangeLabel,
  activeFilterChips,
  activityViewTypes,
  isCallAttemptRow,
  compactSummaryParts,
  formatPreflightSummary,
  formatRunDuration,
  formatRunSpan,
  formatType,
  getIntentBadgeClass,
  getIntentIcon,
  getPreflightVerdictBadgeClass,
  getTypeIcon,
  groupActivityRuns,
  intentPresentation,
  isChildCall,
  isCodeExecutionActivity,
  isOtherStatus,
  isPreflightActivity,
  isSecurityScanActivity,
  preflightIdsCount,
  preflightPerTool,
  preflightReasonRollup,
  quarantineBatchSummary,
  hasScanFindingsSummary,
  scanFindingsRollup,
  scanFindingsTotal,
  showParentBadgeInTypeColumn,
  statusBucketTiles,
  statusPresentation,
  INTENT_LEGEND,
  activityAgentNames,
  matchesAuthFilter,
  OTHER_STATUS,
  SENSITIVE_LEGEND,
  ACTIVITY_VIEW_LABELS,
  activityDurationMs,
  formatDuration,
  type ActiveFilterChip,
  type ActivityRun,
  type CompactSummaryPart,
  type StatusTone,
} from '@/utils/activity'
import type { ActivityView } from '@/types/contracts'
import JsonViewer from '@/components/JsonViewer.vue'

const { t } = useI18n()
const route = useRoute()
const systemStore = useSystemStore()
const authStore = useAuthStore()
const scopeQuery = useScopeQuery('activity')
const profilesStore = useProfilesStore()

// Spec 109-k (activity-scope-filters), FR-070: the four Activity views, in
// the URL as `?view=calls|sessions|system|all`, defaulting to `calls` when
// the URL has no `view` at all — a fresh /activity used to render every
// type mixed together (the audit's 29-row example) instead of "just the
// calls the user made".
type ActivityViewId = ActivityView
const ACTIVITY_VIEW_IDS = Object.keys(ACTIVITY_VIEW_LABELS) as ActivityViewId[]
const activityViewTabs: { id: ActivityViewId; label: string }[] = ACTIVITY_VIEW_IDS.map(id => ({
  id,
  label: ACTIVITY_VIEW_LABELS[id],
}))

const activeView = computed<ActivityViewId>(() => {
  const raw = route.query.view
  const value = typeof raw === 'string' ? raw : ''
  return (ACTIVITY_VIEW_IDS as string[]).includes(value) ? (value as ActivityViewId) : 'calls'
})

/** The calls view has the five-column table (Spec 134 FR-045); System and All keep theirs. */
const isCalls = computed(() => activeView.value === 'calls')

/** `server:tool`, the form every other surface uses; a tool with no server is just its name. */
const toolLabel = (a: ActivityRecord): string => (a.server_name && a.tool_name ? `${a.server_name}:${a.tool_name}` : (a.tool_name ?? ''))

const CALL_TYPES = new Set(['tool_call', 'internal_tool_call', 'policy_decision', 'prompt_get'])
const isCallType = (a: ActivityRecord | null): boolean => Boolean(a && CALL_TYPES.has(a.type))

/** What the Details cell printed, for the row detail (Spec 134 FR-049). */
function policyChangeSummaryText(p: ActivityPolicyChange): string {
  return policyChangeSummaryRaw(p.summary as PolicySummary | undefined)
}

function detailsSummary(a: ActivityRecord): string {
  if (a.tool_name) return a.tool_name
  if (isPreflightActivity(a)) {
    const summary = formatPreflightSummary(a.metadata)
    if (summary) return summary
  }
  if (a.type === 'profile_change') {
    const life = credentialLifecycleSummary(a.metadata)
    if (life) return life
  }
  // Spec 149: an attempt to change the policy (outcome, revisions, proposal).
  if (a.type === 'policy_change' && a.policy_change) return policyChangeSummary(a.policy_change)
  // Spec 146: an instructions review decision (the row never carries the text).
  if (a.type === 'instructions_change') {
    const summary = instructionsActivitySummary(a.metadata)
    if (summary) return summary
  }
  return a.metadata?.action ? String(a.metadata.action) : ''
}

/** Tab click: `router.replace` (FR-080), never a local-only assignment —
 * `calls` is the default so it clears the param instead of writing it back,
 * keeping a bare `/activity` the canonical "Tool calls" URL. Switching views
 * also drops any explicit `type` override left from the multi-select picker
 * below (contract "view" row: an explicit `type` overrides `view`, so
 * leaving a stale one behind would make the tab a no-op) — `selectedTypes`
 * is cleared directly here too, not only in the URL: the reactive
 * `route.query` watch above will clear it a tick later regardless, but doing
 * it synchronously means `effectiveTypes` (and the table it drives) is
 * correct on the very same render as the click. */
function setView(id: ActivityViewId): void {
  // Rule 5 / contract "view" row (zcode review round 1, F4): `type` is
  // ignored (not cleared) in `sessions` — it stays in the URL and renders as
  // a disabled "not applicable here" chip there, since `sessions` has no
  // `type` mapping to override in the first place. Only calls/system/all
  // clear it, where an explicit override left behind really would make the
  // tab a no-op.
  // Spec 124: a tab click also leaves an open session timeline (`ws`, `at`),
  // so "Sessions" always answers with the list.
  const patch: Record<string, string | undefined> = { view: id === 'calls' ? undefined : id, ws: undefined, at: undefined }
  if (id !== 'sessions') {
    selectedTypes.value = []
    patch.type = undefined
  }
  scopeQuery.set(patch)
}

// State
const activities = ref<ActivityRecord[]>([])
const summary = ref<ActivitySummaryResponse | null>(null)
// Whether the summary window holds events that are not calls (approvals, scans, system events). A hint, not a row count.
// Offered only when no filter is on: the summary is not narrowed by the table's filters, and a filter that
// stays on in the All view (status, server, tool, ...) could still hide what the link promises.
const hiddenEventCount = computed(() => (activeView.value === 'calls' && !hasActiveFilters.value && summary.value ? Math.max(0, (summary.value.total_count ?? 0) - (summary.value.call_count ?? 0)) : 0))
// The link removes itself when the view changes, so focus moves to the tab it selected.
async function showAllEvents(): Promise<void> {
  setView('all')
  await nextTick()
  document.querySelector<HTMLElement>('[data-test="activity-view-tab-all"]')?.focus()
}
const loading = ref(false)
const error = ref<string | null>(null)
const selectedActivity = ref<ActivityRecord | null>(null)
const showDetailDrawer = ref(false)
const autoRefresh = ref(true)

// Filters
const selectedTypes = ref<string[]>([])
const filterServer = ref('')
// Spec 109-k: `tool` (url-filter-contract.md "Parameters"). Bare tool name —
// a "server:tool" URL value is split by applyRouteFilters() below, same rule
// as the composable's splitScopeTool().
const filterTool = ref('')
// Rule 8 (zcode review round 1, F2): the URL's `server`/`tool` disagree on
// the server — no REST request can express both. Set by applyRouteFilters()
// below; gates loadActivities() (no request at all) and the table's empty
// state (a distinct "conflicting filters" message, not a silent partial
// request under a URL that named both).
const scopeConflict = ref(false)
const filterSession = ref('')
const filterStatus = ref('')
const filterSensitiveData = ref('') // Spec 026: '' | 'true' | 'false'
const filterSeverity = ref('') // Spec 026: '' | 'critical' | 'high' | 'medium' | 'low'
const filterAuthType = ref('') // Spec 028: '' | 'admin' | 'agent'
const filterAgentName = ref('') // Spec 028: filter by agent token name
const filterStartDate = ref('')
const filterEndDate = ref('')
// zcode review round 1, F5: the raw `from`/`to` URL value (e.g. "-24h") and
// what the datetime-local inputs were just hydrated to from it — lets the
// write-back watch below tell "the user actually edited the date picker"
// from "some unrelated filter changed", so a sticky rolling window survives
// a status/server/etc. change instead of freezing into the instant it
// happened to resolve to at that moment.
const rawFromParam = ref('')
const rawToParam = ref('')
let lastHydratedStartDate = ''
let lastHydratedEndDate = ''
// Sub-call view: the request_id of a code_execution parent. Applied BOTH
// client-side (so the visible list narrows immediately) and as a server-side
// query param (so sub-calls beyond the 200 loaded rows are included).
const filterParentId = ref('')

/** An absolute ISO instant -> the local wall-clock string a `datetime-local`
 * input accepts ("YYYY-MM-DDTHH:mm"). `resolveScopeTime()` already turns a
 * relative shorthand ("-24h") into an absolute instant; a native date input
 * cannot render either form directly (a trailing "Z" or a shorthand string
 * is simply invalid and the control renders blank), so a Usage/Home deep
 * link's `from`/`to` needs this conversion to actually show — and filter —
 * anything. */
function isoToDateTimeLocal(iso: string): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return ''
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`
}

/** The inverse, for the REST request: a `datetime-local` value has no
 * timezone of its own, so the browser's `Date` constructor parses it as
 * LOCAL wall-clock time — exactly what the input showed — and `toISOString`
 * converts that to the absolute instant the backend's `start_time`/
 * `end_time` (RFC 3339) expect. */
function dateTimeLocalToISO(value: string): string | undefined {
  if (!value) return undefined
  const d = new Date(value)
  return Number.isNaN(d.getTime()) ? undefined : d.toISOString()
}

// Spec 109-k (activity-scope-filters): hydrate the filters above from the URL
// — `view`/`type`/`server`/`tool`/`status`/`auth_type`/`session`/`from`/`to`
// (url-filter-contract.md "Parameters"). Deep links (the Tools row "Calls"
// link, the Usage chart-bar links, Server card links, a Sessions-view "View
// Activity" button, ...) used to reach this page with a query string the
// table never read at all, so the log always rendered fully unfiltered no
// matter what the URL said.
//
// Symmetric by design — every field here is set from its query param when
// present and CLEARED when absent, not just "set if present": this page has
// no remount between two deep links to it (Vue Router reuses the component
// for a same-route navigation), so a "View Activity" button clicked from
// inside the Sessions view, or a second Tools-row "Calls" link clicked while
// Activity is already open, used to leave the PREVIOUS filter state in
// force — the table narrowed to the last real filter it had ever seen, not
// the one the current URL names (a verified live-QA-style finding). The
// write-back watch below is exactly the inverse of this function and the two
// converge rather than loop: re-applying the query re-sets refs to the
// values they already have as soon as a round trip settles, which triggers
// nothing further.
/** The session the calls views showed last (the Sessions view has its own address). */
let lastCallsSession = ''
function applyRouteFilters(): void {
  const q = route.query
  const str = (v: unknown): string => (typeof v === 'string' ? v : '')
  if (str(q.view) !== 'sessions') lastCallsSession = str(q.session)

  filterSession.value = str(q.session)
  filterStatus.value = str(q.status)
  filterAuthType.value = str(q.auth_type)

  // `tool` splits per the contract's rule 8: a "server:tool" value carries
  // its own server; an explicit `server` that disagrees is a contradiction —
  // no REST request can express both, so `scopeConflict` gates loadActivities()
  // (no request at all) and the table shows the conflict empty state instead
  // of silently keeping `server` and dropping the mismatched `tool` (zcode
  // review round 1, F2).
  const serverParam = str(q.server)
  const toolParam = str(q.tool)
  if (toolParam) {
    const split = splitScopeTool(toolParam, serverParam || undefined)
    scopeConflict.value = split.conflict === true
    filterServer.value = split.conflict ? serverParam : (split.server ?? '')
    filterTool.value = split.conflict ? toolParam : (split.tool ?? '')
  } else {
    scopeConflict.value = false
    filterServer.value = serverParam
    filterTool.value = ''
  }

  // An explicit `type` always overrides `view`'s calls/system/all mapping
  // (url-filter-contract.md "view" row). `selectedTypes` holds ONLY this
  // explicit override — the view's own types are `effectiveTypes` below,
  // computed from `activeView` reactively rather than copied in here, so
  // switching tabs (which never touches `type`) is not a no-op.
  const typeParam = str(q.type)
  // Assign only a real change: a fresh array of the same values still re-runs
  // `effectiveTypes` and the deep refetch watch below, so every unrelated
  // query-string write (a scope select, a chip) sent the list and the summary
  // twice.
  const nextTypes = typeParam ? typeParam.split(',').map(t => t.trim()).filter(Boolean) : []
  if (nextTypes.length !== selectedTypes.value.length || nextTypes.some((t, i) => t !== selectedTypes.value[i])) {
    selectedTypes.value = nextTypes
  }

  const fromParam = str(q.from)
  rawFromParam.value = fromParam
  filterStartDate.value = fromParam ? isoToDateTimeLocal(resolveScopeTime(fromParam)) : ''
  lastHydratedStartDate = filterStartDate.value
  const toParam = str(q.to)
  rawToParam.value = toParam
  filterEndDate.value = toParam ? isoToDateTimeLocal(resolveScopeTime(toParam)) : ''
  lastHydratedEndDate = filterEndDate.value
}

applyRouteFilters()

// A second deep link while Activity is already open (SessionsPanel's "View
// Activity", a Tools-row "Calls" link clicked from the same tab, an Activity
// row's client/profile/token chip in a future spec, ...) is a route-query
// change, not a remount — without this watch the controls only ever reflect
// whichever link opened the page FIRST. Registered after applyRouteFilters()
// already ran once during setup (immediately above), so the initial values
// it just set never trigger this watch — only a later, genuine URL change
// does.
watch(() => route.query, (query, previous) => {
  applyRouteFilters()
  // Spec 124: a session's Tool calls link was followed, or the Sessions view
  // was left through history (Back or Forward, no click). The new address can
  // differ from the one before in nothing the refetch below watches (two
  // sessions' links carry the same `type`; after a reload only `view`
  // changes), so the calls are read here unless a watch has already started a
  // request.
  const leftSessions = previous?.view === 'sessions' && query.view !== 'sessions'
  if (callsLinkLoadSeq === null && !leftSessions) return
  const before = callsLinkLoadSeq ?? activitiesLoadSeq
  callsLinkLoadSeq = null
  void nextTick(() => { if (activitiesLoadSeq === before && activeView.value !== 'sessions') void loadActivities() })
}, { deep: true })
/** The request counter when a session's Tool calls link was clicked; null otherwise. */
let callsLinkLoadSeq: number | null = null

// Activity types configuration. Derived from the single label map in
// utils/activity so the filter dropdown cannot drift from the Type column
// (#1065 — this list used to be hand-copied and was three types short).
const activityTypes = Object.keys(ACTIVITY_TYPE_LABELS).map(value => ({
  value,
  label: formatType(value),
  icon: getTypeIcon(value),
}))

/** The type filter actually in force: the multi-select's explicit override
 * when present, else whatever the active view implies (`[]` for
 * `all`/`sessions` — no type filter at all). This is what the table and the
 * REST request both use, so a tab switch narrows the real fetch too, not
 * just the 200 rows already loaded.
 *
 * `viewTypes` is computed UNCONDITIONALLY, before the override check —
 * reading `activeView.value` only inside a ternary's untaken branch (i.e.
 * `selectedTypes.value.length > 0 ? selectedTypes.value : activityViewTypes
 * (activeView.value)`) never touches it while an override is active, so Vue
 * never tracks `activeView` as a dependency of this computed at all in that
 * state — a verified bug: switching tabs while `type=` is set in the URL
 * silently kept showing (and re-fetching) the OLD tab's rows, because this
 * computed had nothing telling it to re-run. */
const effectiveTypes = computed<string[]>(() => {
  // Spec 108-j: a call a profile refuses is stored as a `policy_decision`
  // (status `blocked`, with its `block_reason`), not as a `tool_call`. The
  // Tool calls view's types include `policy_decision`, and the request asks
  // for one row per attempt (`attemptsSelection`), so refused attempts are
  // listed by default beside the calls that ran.
  const viewTypes = [...(activityViewTypes(activeView.value) ?? [])]
  return selectedTypes.value.length > 0 ? selectedTypes.value : viewTypes
})

/** The Tool calls view with no explicit type override lists one row per call
 * attempt: the REST `attempts=true` selection (storage.ActivityFilter.Attempts)
 * keeps a refused attempt's `policy_decision` and drops allow verdicts and
 * companion decisions, so paging, `total`, the export and "Group repeats" all
 * see the same rows. An explicit `type=` is taken literally. */
const attemptsSelection = computed(() => activeView.value === 'calls' && selectedTypes.value.length === 0)

// Pagination
const currentPage = ref(1)
const pageSize = ref(25)

// Sorting (Spec 024: US6)
type SortColumn = ActivitySortColumn
type SortDirection = ActivitySortDirection
const sortColumn = ref<SortColumn>('timestamp')
const sortDirection = ref<SortDirection>('desc') // Default: newest first

// Computed
const availableServers = computed(() => {
  const servers = new Set<string>()
  activities.value.forEach(a => {
    if (a.server_name) servers.add(a.server_name)
  })
  return Array.from(servers).sort()
})

// Spec 028: unique agent names from the rows' caller identity
const availableAgents = computed(() => activityAgentNames(activities.value))

// Available sessions with client name and session_id suffix (Spec 024)
interface SessionOption {
  id: string
  label: string
  clientName?: string
  startTime?: string
  workspace?: string
}

// Client identity lives on the session record, not the activity record — an
// activity row only carries session_id. We join the two here so the filter can
// show "Claude Code · 14:32" instead of an opaque "...139c9".
const sessionInfo = ref(new Map<string, { clientName?: string; startTime?: string; workspace?: string }>())

// The raw session records behind that map. Kept because they carry the
// transport -> work session link that groupKeyOf needs (see workSessionIndex).
const sessionsRaw = ref<MCPSession[]>([])

// Session ids we have already tried and failed to resolve. The core keeps only
// the 100 most recent sessions, so an old session's activity rows can outlive
// its record and never become resolvable. Without this set, every refresh would
// see them as "unknown" and refetch forever.
const unresolvableSessions = ref(new Set<string>())

let sessionsInFlight: Promise<void> | null = null
// Set by onMounted: gates the "scope cleared -> refetch unscoped" branch of the
// scope watcher, which also fires immediately during setup.
let sessionsLoadedOnce = false

const loadSessions = async () => {
  // Spec 107 FR-041 / T088: /sessions is an admin-only core door — a tenant
  // principal has no session-name resolution available, so the group keys
  // fall back to raw session ids (still correct, just unlabelled).
  if (authStore.principalKind === 'tenant') return
  // Coalesce: a burst of SSE events must not fan out into N parallel fetches.
  if (sessionsInFlight) return sessionsInFlight

  sessionsInFlight = (async () => {
    try {
      const response = await api.getSessions(100)
      const sessions = response.data?.sessions ?? []
      // While the Sessions view is narrowed by a scope filter, sessionsRaw
      // belongs to loadScopedSessionsForView(): this general fetch is
      // unscoped and would otherwise land last and show every session
      // (live QA failure 1). The name-resolution map below stays unscoped.
      if (!sessionsViewScopeActive()) sessionsRaw.value = sessions
      const next = new Map<string, { clientName?: string; startTime?: string; workspace?: string }>()
      for (const s of sessions) {
        const info = {
          clientName: s.client_name,
          startTime: s.start_time,
          workspace: s.workspace_name,
        }
        // Key by BOTH ids: the work session (Spec 082 — what we group by) and the
        // transport session (so pre-082 activity rows still resolve).
        if (s.work_session_id) {
          const existing = next.get(s.work_session_id)
          // A work session spans many connections; keep the EARLIEST start, since
          // that is when the work began.
          if (!existing || (s.start_time && existing.startTime && s.start_time < existing.startTime)) {
            next.set(s.work_session_id, info)
          }
        }
        next.set(s.id, info)
      }
      sessionInfo.value = next

      // Anything still unknown after a fresh fetch is gone for good (evicted by
      // the 100-session cap). Remember it so we stop asking.
      for (const a of activities.value) {
        const key = groupKeyOf(a)
        if (key && !next.has(key)) {
          unresolvableSessions.value.add(key)
        }
      }
    } catch {
      // Non-fatal: without session metadata the filter degrades to id suffixes,
      // which is exactly the previous behaviour. Never block the activity log.
      // Deliberately NOT marked unresolvable — a transient failure should be
      // retried the next time an unknown session shows up.
    } finally {
      sessionsInFlight = null
    }
  })()

  return sessionsInFlight
}

// The Activity Log is a live page: a client can connect while it is open, and
// SSE will deliver its rows. Those sessions were not in the map we fetched on
// mount, so refresh the join whenever a genuinely new session id appears.
const refreshSessionsIfUnknown = () => {
  const hasUnknown = activities.value.some(a => {
    const key = groupKeyOf(a)
    return key && !sessionInfo.value.has(key) && !unresolvableSessions.value.has(key)
  })
  if (hasUnknown) void loadSessions()
}

/** Rule "sessions" row (Spec 108 FR-031 / url-filter-contract.md): profile,
 * client and token ARE sent to `GET /sessions`, but only once
 * `features.scope_filters` lists them — `scopeQuery.chips` already applies
 * that availability gate (a chip for a hidden param never appears), so
 * reading the values off it here means this can never send one the backend
 * has not advertised. macOS's `ScopeFilter.restRequest` does the identical
 * thing for the same endpoint (`ScopeFilterTests.
 * testSessionsViewCarriesScopeFiltersOnceAvailable`) — Web had no equivalent
 * at all (zcode review round 1, F8). */
const sessionsScopeParams = computed(() => {
  const chips = scopeQuery.chips.value
  const get = (name: string) => chips.find(c => c.name === name)?.value
  return { profile: get('profile'), client: get('client'), token: get('token') }
})

/** The Sessions VIEW's own request: when it is active and at least one
 * scope filter is both available and set, `GET /sessions` is narrowed by it
 * — never the general on-mount `loadSessions()` fetch above, which feeds
 * session-name resolution for every OTHER view too and must stay unscoped. */
/** True when the Sessions view is active and at least one available scope
 * filter is set — the state in which `sessionsRaw` must hold the scoped rows. */
function sessionsViewScopeActive(): boolean {
  if (activeView.value !== 'sessions') return false
  if (authStore.principalKind === 'tenant') return false
  const { profile, client, token } = sessionsScopeParams.value
  return Boolean(profile || client || token)
}

async function loadScopedSessionsForView(): Promise<void> {
  if (!sessionsViewScopeActive()) return
  const { profile, client, token } = sessionsScopeParams.value
  try {
    const response = await api.getSessions(100, undefined, { profile, client, token })
    // Drop a response the user has already navigated/re-filtered away from.
    const now = sessionsScopeParams.value
    if (!sessionsViewScopeActive() || now.profile !== profile || now.client !== client || now.token !== token) return
    sessionsRaw.value = response.data?.sessions ?? []
  } catch {
    // Non-fatal — the unscoped fetch already in sessionsRaw degrades gracefully.
  }
}

watch(
  () => [activeView.value, sessionsScopeParams.value.profile, sessionsScopeParams.value.client, sessionsScopeParams.value.token] as const,
  () => {
    if (sessionsViewScopeActive()) {
      void loadScopedSessionsForView()
    } else if (sessionsLoadedOnce) {
      // Left the scoped state: sessionsRaw still holds the narrowed rows, so
      // refetch the general unscoped list that every other view relies on.
      void loadSessions()
    }
  },
  { immediate: true }
)

// Transport session -> work session, learned from the sessions API and from any
// sibling row that does carry one. A row with no work session of its own is
// folded into its connection's, rather than keying on the raw transport id and
// splitting one client into two entries in the picker.
const workSessionIndex = computed(() => buildWorkSessionIndex(activities.value, sessionsRaw.value))

// A deep link from the Sessions page arrives with a TRANSPORT session id (see
// Sessions.vue), while the picker's options are keyed by work session. Rewrite
// the filter to the work session as soon as the index can tell us what it is —
// otherwise the filter works but the dropdown shows blank, because no option
// equals the value it is bound to.
watch(workSessionIndex, index => {
  if (!filterSession.value) return
  const resolved = resolveSessionFilter(filterSession.value, index)
  if (resolved !== filterSession.value) filterSession.value = resolved
})

// The key an activity row is grouped and filtered by: its WORK session (Spec
// 082) — one client, one project, across reconnects. Rows for which no work
// session is known anywhere still fall back to the transport session.
const groupKeyOf = (a: ActivityRecord): string => workSessionKeyOf(a, workSessionIndex.value)

const availableSessions = computed((): SessionOption[] => {
  const seen = new Map<string, { clientName?: string; startTime?: string; workspace?: string }>()
  activities.value.forEach(a => {
    const key = groupKeyOf(a)
    if (key && !seen.has(key)) {
      const info = sessionInfo.value.get(key) ?? sessionInfo.value.get(a.session_id ?? '')
      seen.set(key, {
        // Prefer the name persisted ON the record: it is that row's own truth and
        // never expires. The /api/v1/sessions lookup is only a fallback for rows
        // written before the name was persisted — and it decays, because just the
        // 100 most recent sessions are kept while activity lives for 90 days.
        clientName: (a.metadata?.client_name as string | undefined) ?? info?.clientName,
        startTime: info?.startTime ?? a.timestamp,
        workspace: info?.workspace,
      })
    }
  })

  const entries = Array.from(seen.entries()).map(([sessionId, info]) => ({
    sessionId,
    clientName: info.clientName,
    startTime: info.startTime,
    workspace: info.workspace,
  }))
  const labels = buildSessionLabels(entries)

  return entries
    .map(e => ({
      id: e.sessionId,
      label: labels.get(e.sessionId) ?? `...${e.sessionId.slice(-5)}`,
      clientName: e.clientName,
      startTime: e.startTime,
      workspace: e.workspace,
    }))
    // Most recent session first — in a session picker, recency beats alphabet.
    // Compare epoch ms, not the ISO strings: those carry a timezone offset
    // ("...+03:00"), so lexical order is not chronological order across offsets.
    // A missing or unparseable start time sorts last; id breaks ties so the
    // order is stable rather than dependent on Map insertion.
    .sort((a, b) => epochOf(b.startTime) - epochOf(a.startTime) || a.id.localeCompare(b.id))
})

/** Epoch ms for sorting; -Infinity for missing/unparseable, so it sorts last. */
const epochOf = (iso?: string): number => {
  if (!iso) return -Infinity
  const t = new Date(iso).getTime()
  return Number.isNaN(t) ? -Infinity : t
}

// Get session label by ID for display in Active Filters
const getSessionLabel = (sessionId: string): string => {
  const session = availableSessions.value.find(s => s.id === sessionId)
  return session?.label || `...${sessionId.slice(-5)}`
}

/** Spec 124: the Sessions list's own filter. It is in the address, so the
 * Filters count and "Clear Filters" account for it in that view. */
/**
 * Spec 124: a session's "Tool calls" link was followed from the Sessions view.
 * "Sensitive data" (with its severity) and "View sub-calls" are not in the
 * address and have no chip in Sessions, so one left from earlier would narrow
 * that session's calls unseen. Only the link does this, and only for a session
 * other than the one the calls view already shows: the tabs, Back, a bookmark
 * and the way back to the same session leave the filters as the user set them.
 * The click also arms the read of that session's calls (see the route watch).
 * "The same session" is the one the calls views showed last: a timeline opened
 * from a call's details has no `session` in its address.
 */
/** The details close when the timeline replaces this view, not when it opens in another tab. */
function onOpenTimelineClick(event: MouseEvent): void {
  if (event.button === 0 && !event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey) closeDetailDrawer()
}

function resetUnaddressedCallFilters(session: string): void {
  callsLinkLoadSeq = activitiesLoadSeq
  if (session === lastCallsSession) return
  filterParentId.value = ''
  filterSensitiveData.value = ''
  filterSeverity.value = ''
}

// Read as the panel reads them: the first value of a repeated parameter.
const sessionsFailedOnly = computed(() => activeView.value === 'sessions' && scopeQuery.state.failed === 'true')
// One session's timeline is open (the Sessions view with `ws` in the address).
const timelineOpen = computed(() => activeView.value === 'sessions' && !!scopeQuery.state.ws)
/** Why the chips of the page filters are marked "not applied" while a timeline is open. */
const TIMELINE_SCOPE_NOT_APPLIED = computed<Record<string, string>>(() => ({
  profile: t('activity.scope.timelineNotApplied'),
  client: t('activity.scope.timelineNotApplied'),
  token: t('activity.scope.timelineNotApplied'),
}))

const hasActiveFilters = computed(() => {
  return sessionsFailedOnly.value || selectedTypes.value.length > 0 || filterServer.value || filterTool.value || filterSession.value || filterStatus.value || filterSensitiveData.value || filterSeverity.value || filterAuthType.value || filterAgentName.value || filterStartDate.value || filterEndDate.value || filterParentId.value
})

// --- compact header ---------------------------------------------------------

/**
 * Whether the filter popover is open (Spec 134 FR-047). The stored choice of
 * the inline panel it replaces is kept: it is per browser, and a storage
 * failure falls back to closed.
 */
const FILTER_PANEL_STORAGE_KEY = 'mcpproxy.activity.filtersExpanded'

const readFilterPanelPref = (): boolean => {
  try {
    return window.localStorage.getItem(FILTER_PANEL_STORAGE_KEY) === 'true'
  } catch {
    return false
  }
}

const showFilterPanel = ref(readFilterPanelPref())

/** Written only when the user opens or closes the popover on purpose (toggle,
 * Done, Escape), never by a light dismissal such as an outside click. */
function persistFilterPanelPref(expanded: boolean) {
  try {
    window.localStorage.setItem(FILTER_PANEL_STORAGE_KEY, expanded ? 'true' : 'false')
  } catch {
    // Preference is a convenience; never let a storage failure break the page.
  }
}

const filtersToggleEl = ref<HTMLElement | null>(null)
const filterPopoverEl = ref<HTMLElement | null>(null)
const filterStripEl = ref<HTMLElement | null>(null)

function closeFilterPopover(returnFocus = false) {
  showFilterPanel.value = false
  persistFilterPanelPref(false)
  if (returnFocus) void nextTick(() => filtersToggleEl.value?.focus())
}

// Focus moves into the popover when the user opens it (not when a stored
// choice reopens it on load), so Tab continues through its controls.
function toggleFilterPopover() {
  showFilterPanel.value = !showFilterPanel.value
  persistFilterPanelPref(showFilterPanel.value)
  if (showFilterPanel.value) void nextTick(() => filterPopoverEl.value?.focus())
}

/** Tabbing out of the popover dismisses it (no focus move): it must not stay open over the results focus enters. */
function onPopoverFocusOut(event: FocusEvent) {
  const next = event.relatedTarget as Node | null
  if (next && filterPopoverEl.value && !filterPopoverEl.value.contains(next) && next !== filtersToggleEl.value) {
    showFilterPanel.value = false
  }
}

function onDocumentClick(event: MouseEvent) {
  if (showFilterPanel.value && filterStripEl.value && !filterStripEl.value.contains(event.target as Node)) {
    showFilterPanel.value = false
  }
}

/** "54 calls · 6 errors · 1 blocked" — zeros omitted. */
const summaryParts = computed(() => compactSummaryParts(summary.value))

// T168: refused attempts (`policy_decision`, status `blocked`) are rows of the
// Tool calls view, so the blocked chip narrows the table to them.
const BLOCKED_CALLS_TITLE = computed(() => t('activity.summary.blockedCallsTitle'))
const blockedAttemptCount = computed(() => summary.value?.blocked_count ?? 0)
// An explicit `type` filter overrides the view's attempts selection, so one that
// excludes `policy_decision` hides refused attempts. The offer drops the type
// override: the view's own rule then lists exactly the blocked attempts the
// header counts (one row per attempt, no companion decision).
function showBlockedAttempts() {
  if (selectedTypes.value.length > 0 && !selectedTypes.value.includes('policy_decision')) {
    // One URL write for both params: two back-to-back router.replace calls each
    // start from the stale route.query and the second would drop the first.
    // The route watcher hydrates both refs from the URL.
    scopeQuery.set({ type: '', status: 'blocked' })
    return
  }
  filterStatus.value = 'blocked'
}
// The Tool calls view lists refused attempts by default; only an explicit type
// filter that leaves out `policy_decision` can hide them, so only then does an
// empty table offer them (#1466).
const showBlockedOffer = computed(
  () => activeView.value === 'calls' && !filterStatus.value && blockedAttemptCount.value > 0 &&
    selectedTypes.value.length > 0 && !selectedTypes.value.includes('policy_decision')
)

/**
 * The status tiles, as a partition of the Events total beside them (F2, #1046).
 * The list — including whether the "Other / internal" tile is warranted — is
 * decided in one pure function so a unit test can assert that the tiles sum to
 * the denominator without mounting anything.
 */
const statusTiles = computed(() => statusBucketTiles(summary.value))

/** Only failures spend colour in the tile row, as in the table's Status column. */
const statTileValueClass = (tone: StatusTone): string => {
  switch (tone) {
    case 'error':
      return 'text-error'
    case 'warning':
      return 'text-warning'
    default:
      return 'text-base-content/70'
  }
}

/** Only error/blocked spend colour; the total and oddities stay quiet. */
const summaryToneClass = (tone: StatusTone): string => {
  switch (tone) {
    case 'error':
      return 'text-error font-medium'
    case 'warning':
      return 'text-warning font-medium'
    case 'neutral':
      return 'text-base-content/70'
    default:
      return 'text-base-content/60'
  }
}

/** Clicking a count drives the Status filter (issue #436, kept from the cards). */
const applySummaryFilter = (part: CompactSummaryPart) => {
  filterStatus.value = filterStatus.value === part.status ? '' : part.status
}

/** Active filters as dismissable chips — visible whether or not the grid is. */
const activeChips = computed(() =>
  activeFilterChips({
    types: selectedTypes.value,
    parentId: filterParentId.value,
    server: filterServer.value,
    tool: filterTool.value,
    status: filterStatus.value,
    authType: filterAuthType.value,
    agentName: filterAgentName.value,
    sensitiveData: filterSensitiveData.value,
    severity: filterSeverity.value,
    session: filterSession.value,
    sessionLabel: filterSession.value ? getSessionLabel(filterSession.value) : undefined,
    startDate: filterStartDate.value,
    endDate: filterEndDate.value,
  })
)

const clearChip = (chip: ActiveFilterChip) => {
  switch (chip.kind) {
    case 'type':
      if (chip.value) toggleTypeFilter(chip.value)
      break
    case 'parent':
      void clearParentFilter()
      break
    case 'server':
      // Removing either side of a server/tool conflict resolves the
      // contradiction (contract rule 8). The conflicting `tool` is the raw
      // "server:tool" value, so split it the way the URL round trip would:
      // one request for what remains, not a stuck empty state.
      if (scopeConflict.value) {
        const split = splitScopeTool(filterTool.value, undefined)
        filterServer.value = split.server ?? ''
        filterTool.value = split.tool ?? ''
        scopeConflict.value = false
      } else {
        filterServer.value = ''
      }
      break
    case 'tool':
      filterTool.value = ''
      scopeConflict.value = false
      break
    case 'status':
      filterStatus.value = ''
      break
    case 'auth':
      filterAuthType.value = ''
      break
    case 'agent':
      filterAgentName.value = ''
      break
    case 'sensitive':
      filterSensitiveData.value = ''
      break
    case 'severity':
      filterSeverity.value = ''
      break
    case 'session':
      filterSession.value = ''
      break
    case 'start':
      filterStartDate.value = ''
      break
    case 'end':
      filterEndDate.value = ''
      break
  }
}

/** Rule 5 / contract "sessions" row (zcode review round 1, F4): from/to,
 * server, tool, status, type and auth_type are all "not applicable here" in
 * Sessions — GET /sessions has no mapping for any of them — so any of these
 * still active from a deep link or a prior tab render as disabled chips
 * rather than vanishing with no explanation. */
const sessionsDisabledChips = computed<ActiveFilterChip[]>(() => {
  if (activeView.value !== 'sessions') return []
  const chips: ActiveFilterChip[] = []
  if (filterStartDate.value) chips.push({ kind: 'start', key: 'start', label: t('activity.disabledChips.from', { value: filterStartDate.value }) })
  if (filterEndDate.value) chips.push({ kind: 'end', key: 'end', label: t('activity.disabledChips.to', { value: filterEndDate.value }) })
  if (filterServer.value) chips.push({ kind: 'server', key: 'server', label: t('activity.disabledChips.server', { value: filterServer.value }) })
  if (filterTool.value) chips.push({ kind: 'tool', key: 'tool', label: t('activity.disabledChips.tool', { value: filterTool.value }) })
  if (filterStatus.value) chips.push({ kind: 'status', key: 'status', label: t('activity.disabledChips.status', { value: filterStatus.value }) })
  if (selectedTypes.value.length > 0) {
    chips.push({ kind: 'type', key: 'type', label: t('activity.disabledChips.type', { value: selectedTypes.value.map(formatType).join(', ') }) })
  }
  if (filterAuthType.value) {
    chips.push({ kind: 'auth', key: 'auth', label: t('activity.disabledChips.auth', { value: filterAuthType.value === 'admin' ? t('activity.filters.authAdmin') : t('activity.filters.authAgent') }) })
  }
  return chips
})

const filteredActivities = computed(() => {
  let result = activities.value

  // Sub-calls of one code_execution run. Kept client-side as well as on the
  // request so the list is correct even if a refresh (SSE, poll) races ahead.
  if (filterParentId.value) {
    result = result.filter(a => a.parent_id === filterParentId.value)
  }

  // Multi-type filter (Spec 024) plus the active view's implied types (Spec
  // 109-k) - OR logic: show activities matching ANY of them.
  if (effectiveTypes.value.length > 0) {
    result = result.filter(a => effectiveTypes.value.includes(a.type))
  }
  if (attemptsSelection.value) {
    result = result.filter(isCallAttemptRow)
  }
  if (filterServer.value) {
    result = result.filter(a => a.server_name === filterServer.value)
  }
  if (filterTool.value) {
    result = result.filter(a => a.tool_name === filterTool.value)
  }
  // Session filter — a WORK session (Spec 082), falling back to the transport
  // session for rows written before it. Accepts either id, so a deep link from
  // the Sessions page (which knows only transport ids) still finds the rows.
  if (filterSession.value) {
    result = result.filter(a => matchesSessionFilter(a, filterSession.value, workSessionIndex.value))
  }
  // "Other / internal" is the residual of the status partition (F2), not a
  // stored value: it selects every row whose status is outside the tool-call
  // vocabulary. Applied client-side because there is nothing to ask the API for.
  if (filterStatus.value === OTHER_STATUS) {
    result = result.filter(a => isOtherStatus(a.status))
  } else if (filterStatus.value) {
    result = result.filter(a => a.status === filterStatus.value)
  }
  // Spec 026: Sensitive data filter
  if (filterSensitiveData.value === 'true') {
    result = result.filter(a => a.has_sensitive_data === true)
  } else if (filterSensitiveData.value === 'false') {
    result = result.filter(a => !a.has_sensitive_data)
  }
  // Spec 026: Severity filter (only when sensitive data filter is active)
  if (filterSeverity.value && filterSensitiveData.value === 'true') {
    result = result.filter(a => a.max_severity === filterSeverity.value)
  }
  // Spec 028: Auth type / agent name filters
  if (filterAuthType.value || filterAgentName.value) {
    result = result.filter(a => matchesAuthFilter(a, filterAuthType.value, filterAgentName.value))
  }
  if (filterStartDate.value) {
    const startTime = new Date(filterStartDate.value).getTime()
    result = result.filter(a => new Date(a.timestamp).getTime() >= startTime)
  }
  if (filterEndDate.value) {
    const endTime = new Date(filterEndDate.value).getTime()
    result = result.filter(a => new Date(a.timestamp).getTime() <= endTime)
  }

  return result
})

// Sorted activities (Spec 024: US6)
const sortedActivities = computed(() => {
  const result = [...filteredActivities.value]
  const col = sortColumn.value
  const dir = sortDirection.value

  result.sort((a, b) => {
    let aVal: string | number | undefined
    let bVal: string | number | undefined

    if (col === 'timestamp') {
      aVal = new Date(a.timestamp).getTime()
      bVal = new Date(b.timestamp).getTime()
    } else if (col === 'duration_ms') {
      return compareActivityDuration(a, b, dir)
    } else {
      aVal = a[col] ?? ''
      bVal = b[col] ?? ''
    }

    if (typeof aVal === 'string' && typeof bVal === 'string') {
      return dir === 'asc' ? aVal.localeCompare(bVal) : bVal.localeCompare(aVal)
    }
    return dir === 'asc' ? (aVal as number) - (bVal as number) : (bVal as number) - (aVal as number)
  })

  return result
})

// --- run folding (F5, #1046) -------------------------------------------------
//
// Twelve consecutive identical calls produced twelve rows repeating the same
// timestamp, the same reason and the same word "Success". Consecutive rows that
// agree on everything the collapsed line prints fold into one expandable run;
// status is part of the run identity, so a run can never hide the one call that
// failed. The grouping itself lives in @/utils/activity and is unit-tested.

const GROUP_REPEATS_STORAGE_KEY = 'mcpproxy.activity.groupRepeats'

const readGroupRepeatsPref = (): boolean => {
  try {
    // Default ON: folding is the point. Only an explicit "false" turns it off.
    return window.localStorage.getItem(GROUP_REPEATS_STORAGE_KEY) !== 'false'
  } catch {
    return true
  }
}

const groupRepeats = ref(readGroupRepeatsPref())

watch(groupRepeats, on => {
  try {
    window.localStorage.setItem(GROUP_REPEATS_STORAGE_KEY, on ? 'true' : 'false')
  } catch {
    // A storage failure must never break the table.
  }
})

/**
 * Adjacency only means "repeated" in time order. Sorted by duration or by
 * server, two neighbouring rows are neighbours by accident, so folding them
 * would invent a run that never happened.
 */
const groupingApplies = computed(() => sortColumn.value === 'timestamp')

/** Run keys the operator has expanded. Cleared whenever the list is refiltered. */
const expandedRuns = ref(new Set<string>())

const isRunExpanded = (key: string): boolean => expandedRuns.value.has(key)

const toggleRun = (key: string) => {
  const next = new Set(expandedRuns.value)
  if (next.has(key)) next.delete(key)
  else next.add(key)
  expandedRuns.value = next
}

const runs = computed(() =>
  groupActivityRuns(sortedActivities.value, groupRepeats.value && groupingApplies.value)
)

/** How many rows the folding removed from the table. 0 when nothing repeated. */
const foldedRowCount = computed(() => sortedActivities.value.length - runs.value.length)

// Empty-column hiding (Spec 109-k, acceptance scenario 6): the "System
// events" view is exactly the rows that never carry sensitive-data
// detections or a declared intent (both are call-record concepts), so the
// two columns rendered nothing but a lone "-" in every row — real estate
// spent on a column with no information in it. Computed from the CURRENT
// page's activities (not the whole loaded set), so switching views hides and
// reveals the columns live rather than freezing whatever the first view saw.
const hasSensitiveColumn = computed(() => sortedActivities.value.some(a => a.has_sensitive_data))
const hasIntentColumn = computed(() =>
  sortedActivities.value.some(a => intentPresentation(a.metadata?.intent as Parameters<typeof intentPresentation>[0]).present)
)

const totalPages = computed(() => Math.ceil(runs.value.length / pageSize.value))

const paginatedRuns = computed(() => {
  const start = (currentPage.value - 1) * pageSize.value
  return runs.value.slice(start, start + pageSize.value)
})

/**
 * One row rendered by the table. A collapsed run, an ordinary row and an
 * expanded run's members are all this shape, so the cell markup exists once.
 */
interface ActivityDisplayRow {
  key: string
  activity: ActivityRecord
  /** >1 only on the lead line of a folded run. */
  runCount: number
  /** True for the 2..n members revealed when a run is expanded. */
  member: boolean
  /** Duration range across the run; empty for a single row. */
  runDuration: string
  /** "over 4m"; empty for a single row or an instantaneous run. */
  runSpan: string
  /** The run's members declared different intent reasons. */
  reasonsVary: boolean
}

const displayRows = computed((): ActivityDisplayRow[] => {
  const rows: ActivityDisplayRow[] = []
  for (const run of paginatedRuns.value as ActivityRun<ActivityRecord>[]) {
    const folded = run.count > 1
    rows.push({
      key: run.key,
      activity: run.lead,
      runCount: run.count,
      member: false,
      runDuration: folded ? formatRunDuration(run.rows) : '',
      runSpan: folded ? formatRunSpan(run.rows) : '',
      reasonsVary: run.reasonsVary,
    })
    if (folded && isRunExpanded(run.key)) {
      for (const activity of run.rows.slice(1)) {
        rows.push({
          key: activity.id,
          activity,
          runCount: 1,
          member: true,
          runDuration: '',
          runSpan: '',
          reasonsVary: false,
        })
      }
    }
  }
  return rows
})

// Load activities
// ---- Spec 108-j: profile / client / token scope -------------------------------

/** The three REST names the page applies right now (rule 7: none while the build
 * does not advertise them; a server/tool conflict is null, so none either). */
// profile/client/token do not depend on the server/tool pair, so read them past
// a conflict: while the URL still carries one (a chip just removed, the
// router.replace not settled) the scope must not drop out and back in, which
// would send a second request (review F1.1). loadActivities() itself still
// issues nothing while `scopeConflict` is set.
const activityScopeParams = computed(() => pickScopeParams(scopeQuery.toRest({ ignoreConflict: true })))
const scopeApplied = computed(() => Object.keys(activityScopeParams.value).length > 0)
const scopeKey = computed(() => scopeParamsKey(activityScopeParams.value))

const SCOPE_URL_NAMES = ['profile', 'client', 'token'] as const
const scopeWaitTimedOut = ref(false)
/** Named in the URL but never advertised (the wait timed out): a disabled
 * "Filter unavailable on this server" chip instead of silence. */
const scopeUnavailableNames = computed(() => {
  if (!scopeWaitTimedOut.value) return []
  return SCOPE_URL_NAMES.filter(name => {
    const raw = route.query[name]
    return typeof raw === 'string' && raw !== '' && !isScopeParamAvailable(name)
  })
})
const urlHasScopeParam = (): boolean => SCOPE_URL_NAMES.some(name => {
  const raw = route.query[name]
  return typeof raw === 'string' && raw !== ''
})

const scopeChipsVisible = computed(() =>
  scopeQuery.chips.value.some(chip => (SCOPE_URL_NAMES as readonly string[]).includes(chip.name)) ||
  SCOPE_URL_NAMES.some(name => typeof route.query[name] === 'string' && route.query[name] !== '' && isScopeParamAvailable(name)) ||
  scopeUnavailableNames.value.length > 0
)
const filterBadgeCount = computed(() =>
  activeChips.value.length + scopeQuery.chips.value.filter(chip => (SCOPE_URL_NAMES as readonly string[]).includes(chip.name)).length +
  (sessionsFailedOnly.value ? 1 : 0)
)

// Rule-1 ready gate (F2.1/F3.1/F4.1): every loader waits for the startup
// /status wait to finish, so no control, refresh or SSE event can send an
// unfiltered request while the first filtered one is still pending.
let scopeReady = false
let releaseScopeReady: () => void = () => {}
const scopeReadyPromise = new Promise<void>(resolve => { releaseScopeReady = resolve })
let scopeWatchArmed = false
async function firstLoad() {
  if (urlHasScopeParam()) {
    await systemStore.waitForScopeFeatures()
    // The wait is over: any named param still unavailable gets the disabled
    // chip, including when /status answered but did not advertise it (F5.2).
    scopeWaitTimedOut.value = true
  }
  scopeReady = true
  releaseScopeReady()
  scopeWatchArmed = true
  await loadActivities()
}

// The applied scope changed: a chip removed, a header chip or select set, or the
// feature list arriving after the first fetch. Not armed before the first load,
// so the wait above never double-fetches.
// Bumped by every parent lookup, every filter or scope change and every
// drawer close: a lookup still paging when the user opens another row, closes
// the drawer or changes what the list shows must not take the selection back.
let parentLookupSeq = 0
watch(showDetailDrawer, open => {
  if (!open) parentLookupSeq++
})
// Moving to another view (Sessions, …) can keep the type and scope.
watch(activeView, () => {
  parentLookupSeq++
})

watch(scopeKey, () => {
  parentLookupSeq++
  if (!scopeWatchArmed) return
  currentPage.value = 1
  loadFromWatch()
})

// One address change can move a scope filter and a REST filter at once (a
// session's Tool calls link drops `profile` and sets `type`): the two watches
// then fire in the same flush, for the same request. The first one reads.
let watchLoadStarted = false
function loadFromWatch(): void {
  if (watchLoadStarted) return
  watchLoadStarted = true
  void nextTick(() => { watchLoadStarted = false })
  void loadActivities()
}

const hasScopeColumn = computed(() =>
  SCOPE_URL_NAMES.some(name => isScopeParamAvailable(name)) || activities.value.some(hasAttribution)
)

// Type/Duration fold only between lg and xl while Scope shows (see activityColumns.ts).
const columnClasses = computed(() => activityColumnClasses(hasScopeColumn.value))
const typeColumnClass = computed(() => columnClasses.value.type)
const typeGlyphClass = computed(() => columnClasses.value.typeGlyph)
const durationColumnClass = computed(() => columnClasses.value.duration)

function hasAttribution(record: ActivityRecord): boolean {
  return Boolean(record.profile || record.client_id || record.client_name || record.token_name)
}

// ---- "Why?" and "Allow in profile..." on a blocked row (J8, J9) ----
const isTenantPrincipal = computed(() => authStore.principalKind === 'tenant')

/** Blocked, with a tool to ask about and a subject to ask for. */
function canExplain(record: ActivityRecord | null): boolean {
  if (!record || isTenantPrincipal.value) return false
  if (record.status !== 'blocked' || !record.server_name || !record.tool_name) return false
  return explainSubjectForRecord(record) !== null
}

const explain = ref<{ subject: ExplainSubject; tool: string; note: string } | null>(null)
function openExplain(record: ActivityRecord) {
  const subject = explainSubjectForRecord(record)
  if (!subject || !record.server_name || !record.tool_name) return
  explain.value = {
    subject,
    tool: `${record.server_name}:${record.tool_name}`,
    note: t('activity.explain.note', { time: formatDateTime(record.timestamp) }),
  }
}

/** The editor link for a profile-blocked record, when its profile still exists. */
function profileAction(record: ActivityRecord | null): { to: ReturnType<typeof profileEditorLink>; label: string } | null {
  if (!record || isTenantPrincipal.value || record.status !== 'blocked' || !record.profile) return null
  if (!profilesStore.byName.has(record.profile)) return null
  const kind = blockedProfileAction(record.block_reason)
  if (kind === 'allow' && record.server_name && record.tool_name) {
    return { to: profileEditorLink(record.profile, `${record.server_name}:${record.tool_name}`), label: t('activity.profileAction.allow') }
  }
  if (kind) return { to: profileEditorLink(record.profile), label: t('activity.profileAction.open') }
  return null
}

/** A blocked record whose profile has been deleted since. */
function missingProfileName(record: ActivityRecord | null): string {
  if (!record || isTenantPrincipal.value || record.status !== 'blocked' || !record.profile) return ''
  if (!blockedProfileAction(record.block_reason) || !profilesStore.loaded) return ''
  return profilesStore.byName.has(record.profile) ? '' : record.profile
}

// Every load takes a ticket and only the latest applies, so a slower answer
// for the previous scope (a chip removed, a header chip set) can never land
// after, and replace, the current one (Spec 108-j R1).
let activitiesLoadSeq = 0

const loadActivities = async () => {
  if (!scopeReady) await scopeReadyPromise
  const seq = ++activitiesLoadSeq
  // Contract "view -> REST" (url-filter-contract.md): `sessions` issues no
  // /activity request at all — `loadSessions()` (its own watch/onMounted
  // calls) is what feeds that view. Skipping it here is also what SC-009's
  // network assertion is actually checking: a page never fires an unfiltered
  // (or, here, simply unnecessary) fetch behind a view it is not showing.
  if (activeView.value === 'sessions') return

  // Rule 8 (zcode review round 1, F2): a contradictory server/tool pair has
  // no REST request that could express both — issue none at all, rather
  // than silently keeping `server` and requesting under a URL that named
  // both filters.
  if (scopeConflict.value) {
    activities.value = []
    loading.value = false
    error.value = null
    return
  }

  loading.value = true
  error.value = null

  // Spec 107 FR-041/FR-043(k), T086/T088: the core `/activity` and
  // `/activity/summary` doors are admin-only and 403 a session principal
  // (contracts/rest-endpoints.md). A tenant principal reads their own,
  // entitled-server-filtered records from GET /user/activity instead — that
  // door has no parent_id/summary support (T086: `{items,total}`,
  // `limit`/`offset` only), so the parent/child drill-down and the 24h
  // summary tiles stay empty for a tenant rather than erroring.
  if (authStore.principalKind === 'tenant') {
    try {
      const response = await api.getUserActivity({ limit: 200 })
      if (response.success && response.data) {
        activities.value = response.data.items || []
      } else {
        error.value = response.error || t('activity.errors.loadActivity')
      }
    } catch (err) {
      error.value = err instanceof Error ? err.message : t('activity.errors.unknown')
    } finally {
      loading.value = false
    }
    return
  }

  // Spec 108-j J2/J13: the profile/client/token the page applies, from the one
  // source (useScopeQuery.toRest), sent to the list, the summary and the export
  // alike so the header counts and a downloaded file match the table.
  const scope = activityScopeParams.value

  try {
    const [activitiesResponse, summaryResponse] = await Promise.all([
      api.getActivities({
        ...scope,
        limit: 200,
        parent_id: filterParentId.value || undefined,
        // Spec 109-k: url-filter-contract.md sends these to REST on Activity
        // (unlike Tools/Servers, where the same names stay client-side) — a
        // URL nav or a filter control must narrow the actual request, not
        // just the local 200-row window. `effectiveTypes` includes the
        // active view's implied types, not just an explicit `type=` override.
        type: effectiveTypes.value.length > 0 ? effectiveTypes.value.join(',') : undefined,
        attempts: attemptsSelection.value || undefined,
        server: filterServer.value || undefined,
        tool: filterTool.value || undefined,
        // Contract "session" row (url-filter-contract.md): a `ws-` prefix is a
        // work session id, anything else a raw MCP transport session id — the
        // CLI's existing sessionQueryParam rule, shared here via
        // useScopeQuery's sessionRestParam so the two never drift apart. Sent
        // to REST (unlike Tools/Servers) so filtering isn't limited to the
        // loaded 200-row window — same trade-off the CLI already accepts: the
        // backend match is exact on the stored session field, so a legacy row
        // predating Spec 082 (no work_session_id recorded) can drop out of a
        // work-session-filtered result here, same as `mcpproxy activity list
        // --session ws-...` already misses it. matchesSessionFilter's
        // client-side pass below still runs, but only narrows the page the
        // server already filtered — it cannot resurrect a row the server
        // excluded.
        ...(filterSession.value ? { [sessionRestParam(filterSession.value)]: filterSession.value } : {}),
        // "Other / internal" is the client-side residual (OTHER_STATUS) —
        // never sent to REST, same rule as the composable's toRest().
        status: filterStatus.value && filterStatus.value !== OTHER_STATUS ? filterStatus.value : undefined,
        // Contract "from"/"to" row: Activity sends these to REST too (a
        // Usage Timeline-bar click's whole point is narrowing the actual
        // request, not just the local 200-row window the date pickers used
        // to only filter client-side).
        start_time: dateTimeLocalToISO(filterStartDate.value),
        end_time: dateTimeLocalToISO(filterEndDate.value),
      }),
      api.getActivitySummary('24h', scope)
    ])

    if (seq !== activitiesLoadSeq) return
    if (activitiesResponse.success && activitiesResponse.data) {
      activities.value = activitiesResponse.data.activities || []
    } else {
      error.value = activitiesResponse.error || t('activity.errors.loadActivities')
    }

    if (summaryResponse.success && summaryResponse.data) {
      summary.value = summaryResponse.data
    }
  } catch (err) {
    if (seq !== activitiesLoadSeq) return
    error.value = err instanceof Error ? err.message : t('activity.errors.unknown')
  } finally {
    if (seq === activitiesLoadSeq) loading.value = false
  }
}

// Clear filters
const clearFilters = () => {
  // First, so the conflict banner leaves in the same tick and the refetch
  // watch (which also tracks scopeConflict) runs loadActivities() once, past
  // its conflict guard.
  scopeConflict.value = false
  selectedTypes.value = []
  filterServer.value = ''
  filterTool.value = ''
  filterSession.value = ''
  filterStatus.value = ''
  filterSensitiveData.value = ''
  filterSeverity.value = ''
  filterAuthType.value = ''
  filterAgentName.value = ''
  filterStartDate.value = ''
  filterEndDate.value = ''
  currentPage.value = 1
  // The write-back watch handles server/tool/status/auth_type/session/from/to;
  // `type` is its own explicit override (see toggleTypeFilter) and is cleared
  // here too so "Clear Filters" removes it from the URL as well as the table —
  // `view` is left alone, since clearing filters should not also leave the tab.
  // Spec 124: in the Sessions view the list's "Failed only" (with its
  // "Include blocked") is a filter too. The order (`sort`) is not one.
  scopeQuery.set(activeView.value === 'sessions'
    ? { type: undefined, failed: undefined, include_blocked: undefined }
    : { type: undefined })

  // The parent filter is the only one narrowed on the SERVER too, so leaving it
  // needs a refetch — the loaded rows are just this run's sub-calls.
  const hadParentFilter = Boolean(filterParentId.value)
  filterParentId.value = ''
  if (hadParentFilter) void loadActivities()
}

/** Sub-calls of this run among the rows we hold. */
const subCallCount = (parent: ActivityRecord): number => {
  if (!parent.request_id) return 0
  return activities.value.filter(a => a.parent_id === parent.request_id).length
}

/**
 * Parent -> children. Narrows the list to this run's sub-calls and refetches
 * with `parent_id` so children outside the loaded page come along.
 */
const viewSubCalls = async (parent: ActivityRecord) => {
  if (!parent.request_id) return
  filterParentId.value = parent.request_id
  currentPage.value = 1
  closeDetailDrawer()
  await loadActivities()
}

/** Leave the sub-call view and restore the normal list. */
const clearParentFilter = async () => {
  if (!filterParentId.value) return
  filterParentId.value = ''
  currentPage.value = 1
  await loadActivities()
}

/**
 * Child -> parent. The parent is never a child of itself, so it cannot be in a
 * parent_id-filtered list: drop the filter, then locate the parent by exact
 * correlation id — from the loaded rows, else straight from the API (the run may
 * be older than the 200 rows we hold).
 */

const viewParentCall = async (child: ActivityRecord) => {
  const parentId = child.parent_id
  if (!parentId) return
  const seq = ++parentLookupSeq
  const stale = () => seq !== parentLookupSeq || !showDetailDrawer.value || selectedActivity.value?.id !== child.id

  const hadParentFilter = Boolean(filterParentId.value)
  filterParentId.value = ''
  currentPage.value = 1

  // The parent is the code_execution row whose own request_id is the child's
  // parent_id: other rows can carry the same id (a REST preflight stores its
  // caller's X-Request-Id as its request_id), so it must also be a
  // code_execution run (the same test as the row's parent badge).
  const isParent = (a: ActivityRecord) => a.request_id === parentId && isCodeExecutionActivity(a)

  let parent = activities.value.find(isParent)
  if (hadParentFilter || !parent) {
    await loadActivities()
    if (stale()) return
    parent = activities.value.find(isParent)
  }

  // Spec 107 FR-041 / cross-review round 2, chunk 4 P2: GET /api/v1/activity
  // is the core, admin-only door (named must-refuse) — even after
  // loadActivities() above has already used the tenant-scoped
  // GET /user/activity, this fallback unconditionally called the forbidden
  // one when the parent was not among the loaded rows. GET /user/activity
  // has no request_id filter (T086), so there is nothing scoped to fall
  // back to for a tenant: skip straight to the "not found" toast below.
  if (!parent && authStore.principalKind !== 'tenant') {
    // request_id also matches a REST row's transport_request_id (the
    // caller's X-Request-Id), so take the row that is the parent, not merely
    // the first match, and page on while newer runs that sent this attempt id
    // as their X-Request-Id fill a page (bounded).
    const pageSize = 100
    let fetched: ActivityRecord | undefined
    for (let offset = 0, page = 0; !fetched && page < 20; offset += pageSize, page++) {
      const response = await api.getActivities({
        // No tool filter: the server matches tool_name, and a run known only
        // by metadata.internal_tool_name would never come back.
        request_id: parentId,
        type: 'internal_tool_call',
        limit: pageSize,
        offset,
      })
      if (stale()) return
      if (!response.success) break
      const found = response.data?.activities ?? []
      fetched = found.find(isParent)
      if (found.length < pageSize || offset + pageSize >= (response.data?.total ?? 0)) break
    }
    if (fetched) {
      parent = fetched
      // Splice it in so the row the drawer describes is also in the table.
      if (!activities.value.some(a => a.id === fetched.id)) {
        activities.value = [fetched, ...activities.value]
      }
    }
  }

  if (parent) {
    selectActivity(parent)
    return
  }

  // Retention (90 days) can outlive a record's parent; say so instead of
  // silently doing nothing, but never blank the table over it.
  systemStore.addToast({
    type: 'warning',
    title: t('activity.parentLookup.title'),
    message: t('activity.parentLookup.message', { id: parentId }),
  })
}

// Toggle type filter (Spec 024: multi-select support). An explicit `type`
// overrides the active view (contract "view" row) and is written straight to
// the URL — the write-back watch above deliberately skips `selectedTypes`
// because only this explicit-override path (and clearTypeFilter() below)
// should ever put a `type=` param next to `view=` (FR-080).
const toggleTypeFilter = (type: string) => {
  const index = selectedTypes.value.indexOf(type)
  if (index >= 0) {
    selectedTypes.value.splice(index, 1)
  } else {
    selectedTypes.value.push(type)
  }
  scopeQuery.set({ type: selectedTypes.value.length > 0 ? selectedTypes.value.join(',') : undefined })
}

// Clear type filter only
const clearTypeFilter = () => {
  selectedTypes.value = []
  scopeQuery.set({ type: undefined })
}

// Sort by column (Spec 024: US6)
const sortBy = (column: SortColumn) => {
  if (sortColumn.value === column) {
    // Toggle direction if same column
    sortDirection.value = sortDirection.value === 'asc' ? 'desc' : 'asc'
  } else {
    // New column - default to descending for timestamp/duration, ascending for others
    sortColumn.value = column
    sortDirection.value = column === 'timestamp' || column === 'duration_ms' ? 'desc' : 'asc'
  }
}

// Get sort indicator for column header
/** The Sort control: any key, either direction (Spec 134 FR-046). */
const setSort = (column: ActivitySortColumn, direction: ActivitySortDirection) => {
  sortColumn.value = column
  sortDirection.value = direction
}

const getSortIndicator = (column: SortColumn): string => {
  if (sortColumn.value !== column) return ''
  return sortDirection.value === 'asc' ? '↑' : '↓'
}

// Select activity for detail view
let detailOpener: HTMLElement | null = null
const detailPanelEl = ref<HTMLElement | null>(null)
const selectActivity = (activity: ActivityRecord) => {
  // Any selection supersedes a parent lookup still paging (the lookup's own
  // final selection comes after its last check).
  parentLookupSeq++
  // Remember the control that opened the detail, so closing returns focus to it
  // and, opening, focus enters the panel (the server, session and profile links
  // now live there, so the keyboard path must reach them).
  const active = document.activeElement
  if (active instanceof HTMLElement && active !== document.body) detailOpener = active
  selectedActivity.value = activity
  showDetailDrawer.value = true
  // The drawer reveals itself with a visibility transition, and a hidden
  // element cannot take focus: retry until it can.
  let attempts = 0
  const focusPanel = () => {
    const panel = detailPanelEl.value
    if (!panel || !showDetailDrawer.value) return
    panel.focus()
    if (document.activeElement !== panel && ++attempts < 12) setTimeout(focusPanel, 50)
  }
  void nextTick(focusPanel)
}

const closeDetailDrawer = () => {
  showDetailDrawer.value = false
  selectedActivity.value = null
  const opener = detailOpener
  detailOpener = null
  if (opener && opener.isConnected) void nextTick(() => opener.focus())
}

/**
 * Session id -> this log, narrowed to that session. The Sessions page has linked
 * INTO the Activity Log since Spec 082; the drawer printed the id back as plain
 * text and offered nothing (F25, #1046). Prefer the work session (Spec 082) and
 * fall back to the transport id, exactly as the filter itself accepts both.
 */
// Spec 124: a session timeline opened from inside the page (a call's detail,
// a list row) replaces what had the focus. Focus follows, to its heading. Not
// on a page load: `ws` already in the address is not a change.
watch(() => route.query.ws, async (id, before) => {
  if (!id || before) return
  await nextTick()
  await nextTick()
  document.querySelector<HTMLElement>('[data-test="timeline-heading"]')?.focus()
})

/** Spec 124: the row's work session, opened at this row. */
const timelineLinkFor = (activity: ActivityRecord) =>
  scopeQuery.linkTo('activity', { view: 'sessions', ws: activity.work_session_id ?? '', at: `row:${activity.id}` })

const filterBySession = (activity: ActivityRecord) => {
  const sessionId = activity.work_session_id || activity.session_id
  if (!sessionId) return
  filterSession.value = sessionId
  currentPage.value = 1
  closeDetailDrawer()
}

// Export activities
const exportActivities = (format: 'json' | 'csv') => {
  const url = api.getActivityExportUrl({
    ...activityScopeParams.value,
    format,
    // Spec 024/109-k: pass comma-separated types for the multi-type filter
    // or the active view's implied types, whichever is in force.
    type: effectiveTypes.value.length > 0 ? effectiveTypes.value.join(',') : undefined,
    attempts: attemptsSelection.value || undefined,
    server: filterServer.value || undefined,
    tool: filterTool.value || undefined,
    // Same session narrowing as loadActivities() (sessionRestParam), so a
    // session-filtered table exports only that session's rows.
    ...(filterSession.value ? { [sessionRestParam(filterSession.value)]: filterSession.value } : {}),
    // "Other / internal" is a client-side residual, not a stored status: the
    // export endpoint matches `status` exactly against the closed vocabulary,
    // so passing it would hand back an empty file. Export unfiltered by status
    // instead — a wider export is recoverable, an empty one looks like "there
    // was nothing there".
    status: filterStatus.value && filterStatus.value !== OTHER_STATUS
      ? filterStatus.value
      : undefined,
    // Exporting from the sub-call view exports that run's sub-calls.
    parent_id: filterParentId.value || undefined,
    start_time: dateTimeLocalToISO(filterStartDate.value),
    end_time: dateTimeLocalToISO(filterEndDate.value),
  })
  window.open(url, '_blank')
}

// SSE event handlers - refresh from API when events arrive
// SSE payloads don't have 'id' field (generated by database), so we refresh from API
const handleActivityEvent = (event: CustomEvent) => {
  if (!autoRefresh.value) return

  const payload = event.detail
  // SSE events indicate new activity - refresh the list from API
  // Check for fields from different event types:
  // - tool_call: server_name, tool_name
  // - internal_tool_call: internal_tool_name, target_server, target_tool
  // - config_change: action, affected_entity
  // - system_start/stop: version, listen_address, reason
  if (payload && (
    payload.server_name || payload.tool_name || payload.type ||
    payload.internal_tool_name || payload.action || payload.version || payload.reason
  )) {
    console.log('Activity event received, refreshing from API:', payload)
    loadActivities()
  }
}

const handleActivityCompleted = (event: CustomEvent) => {
  if (!autoRefresh.value) return

  const payload = event.detail
  // SSE completed events indicate activity finished - refresh from API
  // Check for fields from different event types:
  // - tool_call: server_name, tool_name, status
  // - internal_tool_call: internal_tool_name, target_server, status
  if (payload && (
    payload.server_name || payload.tool_name || payload.status ||
    payload.internal_tool_name || payload.target_server
  )) {
    console.log('Activity completed event received, refreshing from API:', payload)
    loadActivities()
  }
}

// Format helpers. Timestamps use the one house format (UX audit F35) so the
// table no longer prints a US `8/25/2026, 6:51:38 AM` next to `dd/mm/yyyy`
// native date inputs on the same screen.
const formatTimestamp = (timestamp: string): string => formatDateTime(timestamp)

const formatTimeOfDay = (timestamp: string): string => formatTime(timestamp)

const dateTimeFormatHint = DATE_TIME_FORMAT_HINT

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

// Type / status / intent renderers are imported from @/utils/activity so the
// table, the dashboard widget and the unit tests share ONE mapping.

// Parse response data - try to parse as JSON, fallback to string
const parseResponseData = (response: string | object): unknown => {
  if (typeof response === 'object') return response
  try {
    return JSON.parse(response)
  } catch {
    return response
  }
}

// Spec 026: Sensitive data severity helpers
const getSeverityIcon = (severity?: string): UiIconName => {
  const icons: Record<string, UiIconName> = {
    'critical': 'alertOctagon',
    'high': 'alert',
    'medium': 'bolt',
    'low': 'info'
  }
  return icons[severity || ''] || 'alert'
}

const getSeverityBadgeClass = (severity?: string): string => {
  const classes: Record<string, string> = {
    'critical': 'badge-error',
    'high': 'badge-warning',
    'medium': 'badge-info',
    'low': 'badge-ghost'
  }
  return classes[severity || ''] || 'badge-warning'
}

/** Intent as the table renders it: glyph + reason, no coloured pill. */
const intentOf = (activity: ActivityRecord) =>
  intentPresentation(activity.metadata?.intent as Parameters<typeof intentPresentation>[0])

// Check if there's additional metadata beyond what we show in dedicated sections
const hasAdditionalMetadata = (activity: ActivityRecord): boolean => {
  if (!activity.metadata) return false

  // Filter out fields we already show in dedicated sections
  const shownFields = ['intent', 'decision', 'reason', 'policy_rule']
  const additionalKeys = Object.keys(activity.metadata).filter(k => !shownFields.includes(k))

  return additionalKeys.length > 0
}

// Get metadata excluding fields already shown in dedicated sections
const getAdditionalMetadata = (activity: ActivityRecord): Record<string, unknown> => {
  if (!activity.metadata) return {}

  const shownFields = ['intent', 'decision', 'reason', 'policy_rule']
  const result: Record<string, unknown> = {}

  for (const [key, value] of Object.entries(activity.metadata)) {
    if (!shownFields.includes(key)) {
      result[key] = value
    }
  }

  return result
}

// Reset page when filters change. Expanded runs go with it: run keys are the
// lead row's id, and after a refilter the row that led a run may not be in the
// list at all — a stale key would silently expand the wrong run.
watch([effectiveTypes, filterServer, filterTool, filterStatus, filterSensitiveData, filterSeverity, filterAuthType, filterAgentName, filterSession, filterStartDate, filterEndDate, sortColumn, sortDirection, groupRepeats], () => {
  parentLookupSeq++
  currentPage.value = 1
  expandedRuns.value = new Set()
}, { deep: true })

// Spec 109-k: `type`/`server`/`tool`/`status`/`from`/`to` are sent to REST on
// this page (loadActivities() above) — refetch whenever one changes, whether
// it was set by applyRouteFilters() from a URL nav, a filter control, or a
// view-tab switch (effectiveTypes), so the loaded 200-row window never
// disagrees with what the request asked for. Registered after
// applyRouteFilters() already ran during setup (top of this file), so the
// initial values it wrote never trigger this watch — only a later, genuine
// change does; the first fetch is onMounted's explicit call below.
// `scopeConflict` is a source too: a conflict that resolves without any other
// filter ref changing (a URL edit, or "Clear filters" setting everything in one
// tick) must refetch, and a callback runs once per flush so it never doubles up.
watch([effectiveTypes, filterServer, filterTool, filterStatus, filterStartDate, filterEndDate, scopeConflict], () => {
  loadFromWatch()
}, { deep: true })

// Live QA fix (Spec 109-k, FR-080 "router.replace on change"): every filter
// control here mutated its own ref (and, for chips, clearChip() below) but
// none of them wrote back to the URL — clearing the "Tool: read_0" chip
// cleared the table but left `?tool=` in the address bar (SC-009's URL
// round-trip). `view`/`type` are excluded: those are written explicitly by
// setView() and toggleTypeFilter()/clearTypeFilter(), which know whether a
// change is a tab switch (no `type` write) or a manual override (writes
// `type`, never `view`) — a blanket watch here could not tell the two apart.
watch(
  [filterServer, filterTool, filterStatus, filterAuthType, filterSession, filterStartDate, filterEndDate],
  () => {
    scopeQuery.set({
      server: filterServer.value || undefined,
      tool: filterTool.value || undefined,
      status: filterStatus.value || undefined,
      auth_type: filterAuthType.value || undefined,
      session: filterSession.value || undefined,
      // `filterStartDate`/`filterEndDate` are the RAW `datetime-local` control
      // value ("YYYY-MM-DDTHH:mm", no seconds, no timezone) — writing it to
      // the URL verbatim put a naive local-clock string in `from`/`to`,
      // violating the contract's "RFC 3339 or relative" (a URL shared across
      // timezones, or just re-parsed by a stricter client, would silently
      // read a different instant). `dateTimeLocalToISO` is the same
      // conversion loadActivities() already applies before sending
      // start_time/end_time to REST, so the URL and the request agree.
      //
      // F5 (zcode review round 1): this watch fires for ANY tracked filter,
      // not just a date-picker edit — a status/server/etc. change used to
      // freeze a sticky relative `from=-24h` into whatever absolute instant
      // it happened to resolve to at that moment, so a URL bookmarked
      // afterward stopped rolling. Only write the resolved absolute instant
      // when the picker's value has actually changed since the last URL
      // hydration; otherwise keep re-asserting the original raw value
      // (relative or absolute) the URL already carried.
      from: filterStartDate.value === lastHydratedStartDate && rawFromParam.value
        ? rawFromParam.value
        : dateTimeLocalToISO(filterStartDate.value),
      to: filterEndDate.value === lastHydratedEndDate && rawToParam.value
        ? rawToParam.value
        : dateTimeLocalToISO(filterEndDate.value),
    })
  }
)

// Whatever else moved, the page must exist. Folding on, a wider page size, a
// filter that matched less than expected — each can shrink the list under a
// currentPage that was valid a moment ago, and the table then renders nothing
// at all with no hint why. Clamp on the derived count so every path is covered
// by one rule rather than by remembering to reset at each call site. (Zero
// pages means an empty list, which has its own empty state; leave page 1.)
watch(totalPages, pages => {
  if (pages > 0 && currentPage.value > pages) currentPage.value = pages
})

// Clear agent name filter when auth type changes away from "agent"
watch(filterAuthType, (val) => {
  if (val !== 'agent') filterAgentName.value = ''
})

// Keyboard handler for closing drawer
const handleKeydown = (event: KeyboardEvent) => {
  // The access explainer opened from the drawer owns Escape while it is open:
  // closing the drawer too would unmount the "Why?" button the dialog returns
  // focus to and drop focus on <body> (Spec 108-j live QA).
  if (event.key === 'Escape' && showFilterPanel.value && !showDetailDrawer.value && explain.value === null) {
    closeFilterPopover(true)
    return
  }
  // Likewise any dialog opened from the drawer (Fix this, its diff): Escape
  // closes that dialog only, never the drawer under it (Spec 149 review r1).
  if (event.key === 'Escape' && showDetailDrawer.value && explain.value === null && !document.querySelector('dialog[open]')) {
    closeDetailDrawer()
  }
}

// Keep the session join fresh no matter how activities arrived — polling,
// manual refresh, or an SSE event for a client that connected just now. Watching
// the list covers every mutation path; refreshSessionsIfUnknown is a no-op
// unless a genuinely new session id showed up, and coalesces concurrent fetches.
watch(activities, refreshSessionsIfUnknown)

// Lifecycle
onMounted(() => {
  // Filters (incl. `session`, linked from Dashboard/Sessions pages) are
  // already hydrated from the URL by applyRouteFilters() during setup, above
  // (rule 1: read before the first fetch) — this is that first fetch. A URL
  // that names a profile/client/token waits for /status first (Spec 108-j J3),
  // so the first request carries it instead of flashing every row.
  void firstLoad()
  loadSessions()
  sessionsLoadedOnce = true
  if (!profilesStore.loaded && !profilesStore.loading) void profilesStore.fetchProfiles()

  // Listen for SSE activity events
  window.addEventListener('mcpproxy:activity', handleActivityEvent as EventListener)
  window.addEventListener('mcpproxy:activity-started', handleActivityEvent as EventListener)
  window.addEventListener('mcpproxy:activity-completed', handleActivityCompleted as EventListener)
  window.addEventListener('mcpproxy:activity-policy', handleActivityEvent as EventListener)
  window.addEventListener('keydown', handleKeydown)
  document.addEventListener('click', onDocumentClick)
})

onUnmounted(() => {
  // A parent lookup still paging must not toast or fetch on the next page.
  parentLookupSeq++
  window.removeEventListener('mcpproxy:activity', handleActivityEvent as EventListener)
  window.removeEventListener('mcpproxy:activity-started', handleActivityEvent as EventListener)
  window.removeEventListener('mcpproxy:activity-completed', handleActivityCompleted as EventListener)
  window.removeEventListener('mcpproxy:activity-policy', handleActivityEvent as EventListener)
  window.removeEventListener('keydown', handleKeydown)
  document.removeEventListener('click', onDocumentClick)
})
</script>
