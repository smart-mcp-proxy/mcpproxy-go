<template>
  <div class="space-y-6" data-test="tools-page">
    <!-- Page Header -->
    <div class="flex flex-wrap justify-between items-start gap-4">
      <div>
        <h1 class="text-3xl font-bold">{{ t('tools.view.title') }}</h1>
        <p class="text-base-content/70 mt-1">{{ t('tools.view.subtitle') }}</p>
      </div>
      <div class="flex items-center gap-3">
        <div v-if="stats" class="badge badge-outline badge-lg">
          {{ t('tools.view.toolsBadge', { count: stats.total }, stats.total) }}
        </div>
        <!-- Spec 134 FR-055: grouped by server (default) or today's flat table.
             Two real buttons, so Tab and Enter or Space switch it; the choice is
             stored in the browser. -->
        <div class="join" role="group" :aria-label="t('tools.view.layoutAria')" data-test="tools-layout">
          <button
            v-for="option in LAYOUT_OPTIONS"
            :key="option.value"
            type="button"
            class="btn btn-sm btn-outline join-item min-h-11 sm:min-h-8"
            :aria-pressed="layout === option.value"
            :data-test="`tools-layout-${option.value}`"
            @click="setLayout(option.value)"
          >{{ option.label }}</button>
        </div>
        <button @click="loadTools" class="btn btn-sm btn-outline min-h-11 sm:min-h-8" :disabled="loading" :aria-label="t('tools.view.refresh')" :title="t('tools.view.refresh')" data-test="tools-refresh">
          <svg class="w-4 h-4" :class="{ 'animate-spin': loading }" fill="none" stroke="currentColor" viewBox="0 0 24 24">
            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M4 4v5h.582m15.356 2A8.001 8.001 0 004.582 9m0 0H9m11 11v-5h-.581m0 0a8.003 8.003 0 01-15.357-2m15.357 2H15" />
          </svg>
        </button>
      </div>
    </div>

    <!-- Summary Stat Cards -->
    <!-- Two columns on a phone so the four statistics never scroll sideways. -->
    <div v-if="stats" class="stats shadow bg-base-100 w-full max-sm:grid max-sm:grid-cols-2 max-sm:[grid-auto-flow:row] max-sm:overflow-visible">
      <button
        type="button"
        :class="['stat text-left transition-colors cursor-pointer hover:bg-base-200/60', activeStatCard === 'total' ? 'bg-base-200 ring-2 ring-inset ring-primary/40' : '']"
        data-test="stat-total"
        @click="selectStatCard('total')"
      >
        <div class="stat-title">{{ t('tools.view.statTotal') }}</div>
        <div class="stat-value text-2xl">{{ stats.total }}</div>
      </button>
      <button
        type="button"
        :class="['stat text-left transition-colors cursor-pointer hover:bg-base-200/60', activeStatCard === 'enabled' ? 'bg-base-200 ring-2 ring-inset ring-primary/40' : '']"
        data-test="stat-enabled"
        @click="selectStatCard('enabled')"
      >
        <div class="stat-title">{{ t('tools.view.statEnabled') }}</div>
        <div class="stat-value text-2xl text-success">{{ stats.enabled }}</div>
      </button>
      <button
        type="button"
        :class="['stat text-left transition-colors cursor-pointer hover:bg-base-200/60', activeStatCard === 'disabled' ? 'bg-base-200 ring-2 ring-inset ring-primary/40' : '']"
        data-test="stat-disabled"
        @click="selectStatCard('disabled')"
      >
        <div class="stat-title">{{ t('tools.view.statDisabled') }}</div>
        <div class="stat-value text-2xl text-warning">{{ stats.disabled }}</div>
      </button>
      <!-- Spec 109 FR-027: this card is a link to the review queue, not an
           in-page filter toggle — "needs review" means something to act on
           elsewhere, not another way to slice this table. -->
      <router-link
        to="/review"
        class="stat text-left transition-colors hover:bg-base-200/60"
        data-test="stat-pending"
      >
        <div class="stat-title">{{ t('tools.view.statNeedsReview') }}</div>
        <div class="stat-value text-2xl" :class="stats.pending_approval > 0 ? 'text-error' : ''">
          {{ stats.pending_approval }}
        </div>
      </router-link>
    </div>

    <!-- Partial-error banner -->
    <div v-if="partial && failedServers.length > 0" class="alert alert-warning">
      <svg class="w-5 h-5" fill="none" stroke="currentColor" viewBox="0 0 24 24">
        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 9v2m0 4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
      </svg>
      <div>
        <div class="font-medium">{{ t('tools.view.partialResults') }}</div>
        <div class="text-sm">{{ t('tools.view.failedServers', { servers: failedServers.join(', ') }) }}</div>
      </div>
    </div>

    <!-- Filters -->
    <div class="card bg-base-100 shadow-md">
      <div class="card-body py-4">
        <div class="flex flex-wrap gap-4 items-end">
          <!-- Spec 108-j J6: view the catalogue as a client or a profile. It
               only looks: it never changes what that subject can access. Both
               choices write the same URL parameters the header Viewing chip
               writes (useScopeQuery), and choosing one clears the other
               because GET /tools takes one subject at a time. -->
          <div v-if="viewAsAvailable" class="form-control min-w-[160px]">
            <label class="label py-1" for="tools-view-as">
              <span class="label-text text-xs">{{ t('tools.view.viewAs') }}</span>
            </label>
            <select
              id="tools-view-as"
              class="select select-bordered select-sm"
              :value="viewAsSelectValue"
              data-test="tools-view-as-select"
              @change="pickViewAs(($event.target as HTMLSelectElement).value)"
            >
              <option value="">{{ t('tools.view.nobody') }}</option>
              <optgroup v-if="!isTenant && clientOptions.length > 0" :label="t('tools.view.clientsGroup')">
                <option v-for="client in clientOptions" :key="client.id" :value="`client:${client.id}`">{{ client.display_name }}</option>
              </optgroup>
              <optgroup v-if="profilesStore.profiles.length > 0" :label="t('tools.view.profilesGroup')">
                <option v-for="profile in profilesStore.profiles" :key="profile.name" :value="`profile:${profile.name}`">{{ profile.title || profile.name }}</option>
              </optgroup>
              <option v-if="viewAsSelectOrphan" :value="viewAsSelectValue">{{ viewAsSelectOrphan }}</option>
            </select>
          </div>

          <!-- Search -->
          <div class="form-control flex-1 min-w-[200px]">
            <label class="label py-1">
              <span class="label-text text-xs">{{ t('tools.view.search') }}</span>
            </label>
            <div class="relative">
              <input
                v-model="searchQuery"
                type="text"
                :placeholder="t('tools.view.searchPlaceholder')"
                class="input input-bordered input-sm w-full pl-8"
                data-test="tools-search"
              />
              <svg class="absolute left-2.5 top-2 w-4 h-4 text-base-content/40" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M21 21l-6-6m2-5a7 7 0 11-14 0 7 7 0 0114 0z" />
              </svg>
            </div>
          </div>

          <!-- Server filter -->
          <div class="form-control min-w-[140px]">
            <label class="label py-1">
              <span class="label-text text-xs">{{ t('tools.view.server') }}</span>
            </label>
            <select v-model="filterServer" class="select select-bordered select-sm" :aria-label="t('tools.view.filterByServer')" data-test="filter-server">
              <option value="">{{ t('tools.view.allServers') }}</option>
              <option v-for="srv in availableServers" :key="srv" :value="srv">{{ srv }}</option>
            </select>
          </div>

          <!-- Spec 134 FR-056: shortcut for every row that carries a label. -->
          <label class="label cursor-pointer gap-2 py-1 min-h-11 sm:min-h-0 self-end">
            <input v-model="onlyExceptions" type="checkbox" class="checkbox checkbox-sm" data-test="tools-only-exceptions" />
            <span class="label-text text-sm">{{ t('tools.view.onlyExceptions') }}</span>
          </label>

          <button
            type="button"
            class="btn btn-sm btn-outline min-h-11 sm:min-h-8"
            :aria-expanded="moreFiltersOpen"
            aria-controls="tools-more-filters"
            data-test="tools-more-filters-toggle"
            @click="moreFiltersOpen = !moreFiltersOpen"
          >{{ t('tools.view.moreFilters') }}<span v-if="advancedFilterCount > 0" class="badge badge-sm ml-1">{{ advancedFilterCount }}</span></button>

          <!-- Clear Filters -->
          <button v-if="hasActiveFilters" @click="clearFilters" class="btn btn-sm btn-outline min-h-11 sm:min-h-8">
            {{ t('tools.view.clearFilters') }}
          </button>
        </div>

        <!-- Status, Tier and Approval keep their parameters (status, tier with
             the risk alias, approval). v-show keeps them mounted; the panel
             opens by itself when a link has set one of them. New filters (for
             example tool labels) belong in this panel. -->
        <div v-show="moreFiltersOpen" id="tools-more-filters" class="flex flex-wrap gap-4 items-end mt-3 pt-3 border-t border-[var(--ds-border)]" data-test="tools-more-filters">
          <!-- Status filter -->
          <div class="form-control min-w-[130px]">
            <label class="label py-1">
              <span class="label-text text-xs">{{ t('tools.view.status') }}</span>
            </label>
            <select v-model="filterStatus" class="select select-bordered select-sm" :aria-label="t('tools.view.filterByStatus')" data-test="filter-status">
              <option value="">{{ t('tools.view.all') }}</option>
              <option value="enabled">{{ t('tools.details.enabled') }}</option>
              <option value="disabled">{{ t('tools.details.disabled') }}</option>
              <option value="config_denied">{{ t('tools.view.configDenied') }}</option>
            </select>
          </div>

          <!-- Tier filter. Spec 109 FR-028/X11: "Tier" (not "Risk" — risk
               stays the scan-score term), values from the server-computed
               `tier` field, never derived locally. `?risk=` stays a query
               alias for `?tier=` for old bookmarks/links. -->
          <div class="form-control min-w-[120px]">
            <label class="label py-1">
              <span class="label-text text-xs">{{ t('tools.details.tier') }}</span>
            </label>
            <select v-model="filterTier" class="select select-bordered select-sm" :aria-label="t('tools.view.filterByTier')" data-test="filter-tier">
              <option value="">{{ t('tools.view.all') }}</option>
              <option value="read">{{ t('tools.view.tierRead') }}</option>
              <option value="write">{{ t('tools.view.tierWrite') }}</option>
              <option value="destructive">{{ t('tools.view.tierDestructive') }}</option>
              <option value="unannotated">{{ t('tools.view.tierUnannotated') }}</option>
            </select>
          </div>

          <!-- Approval filter -->
          <div class="form-control min-w-[120px]">
            <label class="label py-1">
              <span class="label-text text-xs">{{ t('tools.details.approval') }}</span>
            </label>
            <!-- Spec 109 FR-027: one review-state vocabulary everywhere
                 (Web/macOS/CLI/review payload) — no "awaiting" (it duplicated
                 pending+changed with a different name). -->
            <select v-model="filterApproval" class="select select-bordered select-sm" :aria-label="t('tools.view.filterByApproval')" data-test="filter-approval">
              <option value="">{{ t('tools.view.all') }}</option>
              <option value="approved">{{ t('tools.view.approvalApproved') }}</option>
              <option value="pending">{{ t('tools.view.approvalPending') }}</option>
              <option value="changed">{{ t('tools.view.approvalChanged') }}</option>
            </select>
          </div>

          <!-- Callable filter (administrator View as only; page-local, no URL
               parameter): it narrows the rows already loaded. -->
          <div v-if="viewAsAdmin" class="form-control" data-test="tools-show-filter-wrap">
            <span class="label py-1"><span class="label-text text-xs">{{ t('tools.view.show') }}</span></span>
            <div class="join" role="group" :aria-label="t('tools.view.showTools')" data-test="tools-show-filter">
              <button
                v-for="option in SHOW_OPTIONS"
                :key="option.value"
                type="button"
                class="btn btn-sm btn-outline join-item min-h-11 sm:min-h-8"
                :aria-pressed="showFilter === option.value"
                :data-test="`tools-show-${option.value}`"
                @click="showFilter = option.value"
              >{{ option.label }}</button>
            </div>
          </div>
        </div>

        <!-- Spec 108-j J4: the profile/client/token chips (removable), with the
             disabled variants for a value Tools cannot apply. -->
        <div class="mt-2 empty:hidden" data-test="tools-view-as"><ViewAs :conflict="scopeConflict" /></div>
        <div v-if="scopeQuery" class="mt-2" data-test="tools-scope-chips">
          <ScopeChips
            page="tools"
            :scope-query="scopeQuery"
            :disabled="disabledScope"
            :conflicting="scopeConflict ? ['client', 'profile'] : []"
            :unavailable="scopeUnavailableNames"
          />
        </div>

        <!-- Active filter chips -->
        <div v-if="hasActiveFilters" class="flex flex-wrap gap-2 mt-2 pt-2 border-t border-base-300">
          <span class="text-xs text-base-content/60">{{ t('tools.view.activeFilters') }}</span>
          <span v-if="searchQuery" class="badge badge-sm badge-outline">{{ t('tools.view.chipSearch', { value: searchQuery }) }}</span>
          <span v-if="filterServer" class="badge badge-sm badge-outline">{{ t('tools.view.chipServer', { value: filterServer }) }}</span>
          <span v-if="filterStatus" class="badge badge-sm badge-outline">{{ t('tools.view.chipStatus', { value: filterStatus }) }}</span>
          <span v-if="filterTier" class="badge badge-sm badge-outline">{{ t('tools.view.chipTier', { value: filterTier }) }}</span>
          <span v-if="filterApproval" class="badge badge-sm badge-outline">{{ t('tools.view.chipApproval', { value: toolApprovalLabel(filterApproval) }) }}</span>
          <span v-if="onlyExceptions" class="badge badge-sm badge-outline">{{ t('tools.view.onlyExceptions') }}</span>
          <span v-if="viewAsAdmin && showFilter !== 'all'" class="badge badge-sm badge-outline">{{ t('tools.view.chipShow', { value: showFilter === 'callable' ? t('tools.view.callable') : t('tools.view.notCallable') }) }}</span>
        </div>
      </div>
    </div>

    <!-- Spec 108-j J6/J14 (FR-032): what the viewed subject can do. A status
         region, in words: a view must never look like it edits the subject's
         access. -->
    <div v-if="viewAsActive && !scopeError" role="status" class="alert flex-wrap items-start shadow-md" data-test="tools-view-as-banner">
      <div class="flex-1 min-w-0 space-y-1">
        <div class="font-medium" data-test="tools-view-as-summary">{{ viewAsBannerText }}</div>
        <div v-if="disabledServerNote" class="text-sm" data-test="tools-view-as-disabled-note">
          {{ disabledServerNote }}
          <router-link v-if="disabledServersLink" :to="disabledServersLink" class="link link-primary">{{ t('tools.view.seeThem') }}</router-link>
        </div>
        <div class="text-xs opacity-80">{{ t('tools.view.viewAsNote', { subject: viewAsSubjectLabel }) }}</div>
      </div>
    </div>

    <!-- Batch action bar -->
    <!-- Sticky: a selection made far down a long grouped list keeps its bar in view. -->
    <div v-if="selectedKeys.size > 0" class="alert shadow-md sticky top-2 z-20" data-test="tools-batch-bar">
      <div class="flex items-center gap-3 w-full flex-wrap">
        <span class="font-medium" data-test="tools-selected-count">{{ t('tools.view.selectedTools', { count: selectedKeys.size, servers: t('tools.view.serversCount', { count: selectedServerCount }, selectedServerCount) }, selectedKeys.size) }}<template v-if="hiddenSelectedCount > 0">{{ ' ' + t('tools.view.otherPages', { total: hiddenSelectedCount }) }}</template></span>
        <button
          @click="batchEnable(true)"
          :disabled="batchLoading || viewAsActive"
          :title="viewAsActive ? LEAVE_VIEW_AS : undefined"
          class="btn btn-sm btn-outline min-h-11 sm:min-h-8"
          data-test="batch-enable"
        >
          <span v-if="batchLoading" class="loading loading-spinner loading-xs"></span>
          {{ t('tools.view.enableSelected') }}
        </button>
        <button
          @click="batchEnable(false)"
          :disabled="batchLoading || viewAsActive"
          :title="viewAsActive ? LEAVE_VIEW_AS : undefined"
          class="btn btn-sm btn-outline min-h-11 sm:min-h-8"
          data-test="batch-disable"
        >
          <span v-if="batchLoading" class="loading loading-spinner loading-xs"></span>
          {{ t('tools.view.disableSelected') }}
        </button>
        <button
          @click="batchApproval('approve')"
          :disabled="batchLoading || viewAsActive || !hasApprovableSelection"
          :title="viewAsActive ? LEAVE_VIEW_AS : undefined"
          class="btn btn-sm btn-primary min-h-11 sm:min-h-8"
          data-test="batch-approve"
        >
          <span v-if="batchLoading" class="loading loading-spinner loading-xs"></span>
          {{ t('tools.view.approve') }}
        </button>
        <button
          @click="batchApproval('reject')"
          :disabled="batchLoading || viewAsActive || !hasApprovableSelection"
          :title="viewAsActive ? LEAVE_VIEW_AS : undefined"
          class="btn btn-sm btn-outline min-h-11 sm:min-h-8"
          data-test="batch-reject"
        >
          <span v-if="batchLoading" class="loading loading-spinner loading-xs"></span>
          {{ t('tools.view.reject') }}
        </button>
        <button @click="selectedKeys.clear()" class="btn btn-sm btn-outline min-h-11 sm:min-h-8 ml-auto" data-test="batch-clear">
          {{ t('tools.view.clearSelection') }}
        </button>
      </div>
    </div>

    <!-- Batch result summary -->
    <div v-if="batchResult" class="alert" :class="batchResult.failed > 0 ? 'alert-warning' : 'alert-success'">
      <svg class="w-5 h-5" fill="none" stroke="currentColor" viewBox="0 0 24 24">
        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M13 16h-1v-4h-1m1-4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
      </svg>
      <div class="flex-1">
        <div class="font-medium">{{ t('tools.view.batchComplete', { succeeded: batchResult.succeeded, failed: batchResult.failed }) }}</div>
        <div v-if="batchResult.failedTools.length > 0" class="text-sm mt-1">
          {{ t('tools.view.batchFailed', { tools: batchResult.failedTools.join(', ') }) }}
        </div>
      </div>
      <button @click="batchResult = null" class="btn btn-sm btn-ghost">{{ t('tools.view.dismiss') }}</button>
    </div>

    <!-- Table card -->
    <div class="card bg-base-100 shadow-md">
      <div class="card-body p-0">
        <!-- Spec 108-j J18 (rule 8): GET /tools takes one subject at a time, so
             both applied means no request at all, never one silently dropped. -->
        <div v-if="scopeConflict" class="text-center py-12 px-4 space-y-3" data-test="tools-view-as-conflict">
          <h2 class="text-lg font-semibold">{{ t('tools.view.conflictHeading') }}</h2>
          <p class="text-sm text-base-content/70">{{ t('tools.view.conflictIntro') }}</p>
          <div class="flex flex-wrap justify-center gap-2">
            <button type="button" class="btn btn-sm btn-primary" data-test="tools-view-as-keep-client" @click="resolveConflict('client')">{{ t('tools.view.viewAsLabel', { label: conflictClientLabel }) }}</button>
            <button type="button" class="btn btn-sm btn-primary" data-test="tools-view-as-keep-profile" @click="resolveConflict('profile')">{{ t('tools.view.viewAsLabel', { label: conflictProfileLabel }) }}</button>
          </div>
        </div>

        <!-- Loading -->
        <div v-else-if="loading && allTools.length === 0" class="flex justify-center py-12">
          <span class="loading loading-spinner loading-lg"></span>
        </div>

        <!-- Spec 108-j J19: a refused view-as never blanks the page. -->
        <div v-else-if="scopeError" role="alert" class="alert alert-warning m-4" data-test="tools-scope-error">
          <span>{{ scopeError }}</span>
          <button type="button" class="btn btn-sm btn-ghost" data-test="tools-scope-error-clear" @click="clearViewAs">{{ t('tools.view.clearFilter') }}</button>
        </div>

        <!-- Error -->
        <div v-else-if="error" class="alert alert-error m-4">
          <svg class="w-5 h-5" fill="none" stroke="currentColor" viewBox="0 0 24 24">
            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 8v4m0 4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
          </svg>
          <span>{{ error }}</span>
          <button @click="loadTools" class="btn btn-sm btn-ghost">{{ t('common.actions.retry') }}</button>
        </div>

        <!-- Empty state -->
        <div v-else-if="filteredTools.length === 0 && !loading" class="text-center py-12 text-base-content/60">
          <svg class="w-16 h-16 mx-auto mb-4 opacity-30" fill="none" stroke="currentColor" viewBox="0 0 24 24">
            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M10.325 4.317c.426-1.756 2.924-1.756 3.35 0a1.724 1.724 0 002.573 1.066c1.543-.94 3.31.826 2.37 2.37a1.724 1.724 0 001.065 2.572c1.756.426 1.756 2.924 0 3.35a1.724 1.724 0 00-1.066 2.573c.94 1.543-.826 3.31-2.37 2.37a1.724 1.724 0 00-2.572 1.065c-.426 1.756-2.924 1.756-3.35 0a1.724 1.724 0 00-2.573-1.066c-1.543.94-3.31-.826-2.37-2.37a1.724 1.724 0 00-1.065-2.572c-1.756-.426-1.756-2.924 0-3.35a1.724 1.724 0 001.066-2.573c-.94-1.543.826-3.31 2.37-2.37.996.608 2.296.07 2.572-1.065z" />
          </svg>
          <!-- Audit F11: a bare "No matching tools" cannot be told apart from a
               typo, an empty catalogue, or a server still waiting in quarantine.
               When a search ran, name the query, the scope it actually covered,
               and a next step. -->
          <div v-if="searchQuery" data-test="tools-empty-search">
            <p class="text-lg">{{ t('tools.view.noMatch', { query: searchQuery }) }}</p>
            <!-- Zero scope has TWO causes and they need opposite advice.
                 "Clear your filters" is itself a false claim when there was
                 nothing to filter: with every server quarantined or none
                 connected, GET /api/v1/tools returns an empty catalogue and no
                 filter is responsible for it. Split on allTools. -->
            <!-- States the OBSERVED catalogue and nothing else. Round-3 review:
                 "no connected server is exposing any" was itself unsupportable —
                 GET /api/v1/tools returns success with an empty list and
                 `partial: true` when a server's tool fetch FAILED
                 (internal/httpapi/server.go), which is "we could not read them",
                 not "there are none". That case gets its own clause instead of a
                 wrong cause. -->
            <p v-if="allTools.length === 0" class="text-sm mt-1">
              {{ t('tools.view.noToolsToSearch') }}<template v-if="partial"> {{ t('tools.view.partialNote') }}</template>
            </p>
            <p v-else-if="searchScope.length === 0" class="text-sm mt-1">
              {{ t('tools.view.nothingInScope') }}
            </p>
            <p v-else class="text-sm mt-1">
              {{ t('tools.view.searched', { count: searchScope.length, servers: t('tools.view.serversCount', { count: searchScopeServerCount }, searchScopeServerCount) }, searchScope.length) }}<template v-if="!filterStatus">{{ t('tools.view.disabledIncluded') }}</template>.
              {{ t('tools.view.everyWord') }}
            </p>
            <p v-if="quarantinedServerCount > 0" class="text-sm mt-1">
              <i18n-t keypath="tools.view.quarantined" :plural="quarantinedServerCount" scope="parent">
                <template #count>{{ quarantinedServerCount }}</template>
                <template #link><router-link to="/review" class="link">{{ t('tools.view.reviewQueueLink') }}</router-link></template>
              </i18n-t>
            </p>
          </div>
          <template v-else-if="viewAsActive && allTools.length === 0">
            <p class="text-lg" data-test="tools-view-as-empty">{{ viewAsEmptyText }}</p>
            <p class="text-sm mt-1">{{ t('tools.view.clearFilterHint') }}</p>
          </template>
          <template v-else>
            <p class="text-lg">
              {{ hasActiveFilters ? t('tools.view.noMatching') : t('tools.view.noTools') }}
            </p>
            <p class="text-sm mt-1">
              {{ hasActiveFilters ? t('tools.view.tryAdjusting') : t('tools.view.connectServers') }}
            </p>
          </template>
          <div class="mt-4 space-x-2">
            <button v-if="viewAsActive && allTools.length === 0" type="button" class="btn btn-outline btn-sm" @click="clearViewAs">{{ t('tools.view.clearFilter') }}</button>
            <button v-else-if="hasActiveFilters" @click="clearFilters" class="btn btn-outline btn-sm">{{ t('tools.view.clearFilters') }}</button>
            <router-link v-else to="/servers" class="btn btn-primary btn-sm">{{ t('tools.view.manageServers') }}</router-link>
          </div>
        </div>

        <!-- Grouped (default): one collapsible section per server, built only
             from the rows this caller was sent. -->
        <div v-else-if="layout === 'grouped'" data-test="tools-grouped">
          <div class="flex flex-wrap items-center gap-3 px-3 py-2 border-b border-[var(--ds-border)]">
            <label class="flex items-center gap-2 text-sm cursor-pointer min-h-11 sm:min-h-0">
              <input
                type="checkbox"
                class="checkbox checkbox-sm"
                :aria-label="t('tools.view.selectAllAria')"
                :checked="allPageSelected"
                :indeterminate="somePageSelected && !allPageSelected"
                :disabled="viewAsActive"
                :title="viewAsActive ? LEAVE_VIEW_AS : undefined"
                data-test="tools-select-all"
                @change="toggleSelectAll"
              />
              <span>{{ t('tools.view.selectAllAria') }}<span class="text-base-content/60">{{ t('tools.view.includingCollapsed') }}</span></span>
            </label>
          </div>
          <ToolGroupSection
            v-for="group in pageGroups"
            :key="group.server"
            :group="group"
            :info="serverInfoFor(group.server)"
            :expanded="isSectionExpanded(group)"
            :selected-keys="selectedKeys"
            :tool-key="toolKey"
            :view-as-active="viewAsActive"
            :view-as-admin="viewAsAdmin"
            :leave-view-as="LEAVE_VIEW_AS"
            @toggle="toggleSection(group)"
            @select="toggleSelect"
            @details="openDetail"
          />
        </div>

        <!-- Flat list: today's table, all seven sort keys. -->
        <div v-else class="overflow-x-auto">
          <table class="table table-sm" data-test="tools-table">
            <thead>
              <tr>
                <th class="w-10">
                  <input
                    type="checkbox"
                    class="checkbox checkbox-sm"
                    :aria-label="t('tools.view.selectAllAria')"
                    :checked="allPageSelected"
                    :indeterminate="somePageSelected && !allPageSelected"
                    :disabled="viewAsActive"
                    :title="viewAsActive ? LEAVE_VIEW_AS : undefined"
                    @change="toggleSelectAll"
                    data-test="tools-select-all"
                  />
                </th>
                <th class="cursor-pointer hover:bg-base-200 select-none" tabindex="0" :aria-sort="ariaSort('name')" @click="sortBy('name')" @keydown.enter.prevent="sortBy('name')" @keydown.space.prevent="sortBy('name')">
                  {{ t('tools.view.colTool') }} {{ getSortIndicator('name') }}
                </th>
                <th class="cursor-pointer hover:bg-base-200 select-none" tabindex="0" :aria-sort="ariaSort('server_name')" @click="sortBy('server_name')" @keydown.enter.prevent="sortBy('server_name')" @keydown.space.prevent="sortBy('server_name')">
                  {{ t('tools.view.colServer') }} {{ getSortIndicator('server_name') }}
                </th>
                <th v-if="viewAsAdmin">{{ t('tools.details.access') }}</th>
                <th :class="viewAsAdmin ? 'hidden lg:table-cell' : ''">{{ t('tools.details.description') }}</th>
                <th :class="viewAsAdmin ? 'hidden lg:table-cell' : ''" class="cursor-pointer hover:bg-base-200 select-none" tabindex="0" :aria-sort="ariaSort('tier')" @click="sortBy('tier')" @keydown.enter.prevent="sortBy('tier')" @keydown.space.prevent="sortBy('tier')">
                  {{ t('tools.details.tier') }} {{ getSortIndicator('tier') }}
                </th>
                <th class="cursor-pointer hover:bg-base-200 select-none" tabindex="0" :aria-sort="ariaSort('approval_status')" @click="sortBy('approval_status')" @keydown.enter.prevent="sortBy('approval_status')" @keydown.space.prevent="sortBy('approval_status')">
                  {{ t('tools.details.approval') }} {{ getSortIndicator('approval_status') }}
                </th>
                <th class="cursor-pointer hover:bg-base-200 select-none" tabindex="0" :aria-sort="ariaSort('enabled')" @click="sortBy('enabled')" @keydown.enter.prevent="sortBy('enabled')" @keydown.space.prevent="sortBy('enabled')">
                  {{ t('tools.view.colEnabled') }} {{ getSortIndicator('enabled') }}
                </th>
                <th class="cursor-pointer hover:bg-base-200 select-none" tabindex="0" :aria-sort="ariaSort('usage')" @click="sortBy('usage')" @keydown.enter.prevent="sortBy('usage')" @keydown.space.prevent="sortBy('usage')">
                  {{ t('tools.view.colUsage') }} {{ getSortIndicator('usage') }}
                </th>
                <th class="cursor-pointer hover:bg-base-200 select-none" :class="viewAsAdmin ? 'hidden lg:table-cell' : ''" tabindex="0" :aria-sort="ariaSort('last_used')" @click="sortBy('last_used')" @keydown.enter.prevent="sortBy('last_used')" @keydown.space.prevent="sortBy('last_used')">
                  {{ t('tools.view.colLastUsed') }} {{ getSortIndicator('last_used') }}
                </th>
              </tr>
            </thead>
            <tbody>
              <tr
                v-for="tool in paginatedTools"
                :key="toolKey(tool)"
                class="hover cursor-pointer"
                :class="{ 'bg-primary/5': selectedKeys.has(toolKey(tool)), 'bg-base-200/70': viewAsAdmin && !isCallable(tool) }"
                :data-not-callable="viewAsAdmin && !isCallable(tool) ? 'true' : undefined"
                tabindex="0"
                :aria-label="t('tools.group.detailsAria', { name: tool.name })"
                @click="openDetail(tool, $event.currentTarget as HTMLElement)"
                @keydown.enter.self.prevent="openDetail(tool, $event.currentTarget as HTMLElement)"
                @keydown.space.self.prevent="openDetail(tool, $event.currentTarget as HTMLElement)"
                data-test="tool-row"
              >
                <td @click.stop>
                  <input
                    type="checkbox"
                    class="checkbox checkbox-sm"
                    :aria-label="t('tools.group.selectAria', { name: tool.name })"
                    :checked="selectedKeys.has(toolKey(tool))"
                    :disabled="viewAsActive"
                    @change="toggleSelect(tool)"
                  />
                </td>
                <td>
                  <code class="text-xs bg-base-200 px-1.5 py-0.5 rounded">{{ tool.name }}</code>
                </td>
                <td>
                  <router-link
                    :to="serverDetailPath(tool.server_name)"
                    class="link link-primary text-sm font-medium"
                    @click.stop
                  >
                    {{ tool.server_name }}
                  </router-link>
                </td>
                <!-- Spec 108-j J6: the subject's verdict for this tool. The state
                     and the reason are words (never opacity alone) and are not
                     dimmed; only the secondary cells of a tool the subject
                     cannot call are. -->
                <td v-if="viewAsAdmin" :data-test="`tools-row-access-${rowId(tool)}`">
                  <div class="flex flex-wrap items-center gap-1">
                    <span class="badge badge-sm whitespace-nowrap" :class="accessBadgeClass(tool)">{{ accessState(tool) }}</span>
                    <span v-if="!isCallable(tool)" class="text-xs" data-test="tools-access-reason">{{ accessReasonLabel(tool.access?.reason, tool) }}</span>
                    <button
                      v-if="!isCallable(tool)"
                      type="button"
                      class="btn btn-ghost btn-xs min-h-6 min-w-6"
                      :aria-label="t('tools.details.whyAria', { name: tool.name })"
                      :data-test="`tools-why-${rowId(tool)}`"
                      @click.stop="openWhy(tool)"
                    >{{ t('tools.details.why') }}</button>
                  </div>
                </td>
                <td :class="viewAsAdmin ? 'hidden lg:table-cell' : ''">
                  <!-- Descriptions are clipped to keep the row height stable;
                       without a title the clipped half was unreadable without
                       opening the tool (audit F36) — expose the full text on
                       hover/focus instead of losing it entirely. -->
                  <div
                    class="max-w-[16rem] truncate text-sm text-base-content/70"
                    :title="tool.description || undefined"
                  >
                    {{ tool.description || '—' }}
                  </div>
                </td>
                <td :class="viewAsAdmin ? 'hidden lg:table-cell' : ''">
                  <span class="badge badge-sm" :class="getTierBadgeClass(tool)">
                    {{ getTierLabel(tool) }}
                  </span>
                  <span v-if="viewAsAdmin && tool.profile_tier && tool.profile_tier !== tool.tier" class="block text-xs mt-0.5" data-test="tools-profile-tier">{{ t('tools.details.asTier', { tier: tool.profile_tier }) }}</span>
                </td>
                <td>
                  <span v-if="tool.approval_status" class="badge badge-sm whitespace-nowrap" :class="getApprovalBadgeClass(tool.approval_status)">
                    {{ toolApprovalLabel(tool.approval_status) }}
                  </span>
                  <span v-else class="text-base-content/30 text-xs">—</span>
                  <!-- Spec 109 FR-027 (link map "Tools row with pending/changed"):
                       a plain path, not useScopeQuery.linkTo — /review/:server is
                       a path-param route with no sticky parameters. -->
                  <!-- UX-07: Enabled is configuration. A pending or changed tool is
                       enabled yet held, so agents cannot call it until it is approved. -->
                  <span
                    v-if="isApprovable(tool)"
                    class="badge badge-warning badge-outline badge-xs ml-1 whitespace-nowrap"
                    :title="t('tools.details.heldTitle')"
                    data-test="tool-held-cue"
                  >{{ t('tools.details.held') }}</span>
                  <router-link
                    v-if="isApprovable(tool)"
                    :to="reviewPath(tool.server_name, tool.approval_status as 'pending' | 'changed')"
                    class="link link-primary text-xs ml-1"
                    data-test="tool-review-link"
                    @click.stop
                  >{{ t('tools.details.review') }}</router-link>
                  <!-- Compact hold evidence: reason icon + TPA ids + overflow. -->
                  <ToolHoldEvidence :tool="tool" />
                </td>
                <td>
                  <span v-if="tool.config_denied" class="badge badge-sm badge-error">{{ t('tools.details.configDenied') }}</span>
                  <span v-else-if="tool.disabled" class="badge badge-sm badge-warning">{{ t('tools.details.disabled') }}</span>
                  <span v-else class="badge badge-sm badge-success">{{ t('tools.details.enabled') }}</span>
                </td>
                <td class="text-sm text-right">
                  <router-link
                    v-if="tool.usage && toolCallsLink(tool)"
                    :to="toolCallsLink(tool)!"
                    class="link"
                    data-test="tool-calls-link"
                    @click.stop
                  >
                    {{ tool.usage }}
                  </router-link>
                  <span v-else>{{ tool.usage || 0 }}</span>
                </td>
                <td class="text-sm text-base-content/60" :class="viewAsAdmin ? 'hidden lg:table-cell' : ''">
                  <span v-if="tool.last_used">{{ formatRelativeTime(tool.last_used) }}</span>
                  <span v-else class="text-base-content/30">{{ t('tools.group.never') }}</span>
                </td>
              </tr>
            </tbody>
          </table>
        </div>

          <!-- Pagination -->
          <div v-if="totalPages > 1 && showResults" class="flex flex-wrap justify-between items-center gap-2 px-4 py-3 border-t border-base-300" data-test="tools-pager">
            <div class="text-sm text-base-content/60">
              {{ t('tools.view.showing', { from: (currentPage - 1) * pageSize + 1, to: Math.min(currentPage * pageSize, orderedTools.length), total: orderedTools.length }) }}
            </div>
            <div class="join">
              <button @click="currentPage = 1" :disabled="currentPage === 1" class="join-item btn btn-sm">«</button>
              <button @click="currentPage = Math.max(1, currentPage - 1)" :disabled="currentPage === 1" class="join-item btn btn-sm">‹</button>
              <button class="join-item btn btn-sm">{{ currentPage }} / {{ totalPages }}</button>
              <button @click="currentPage = Math.min(totalPages, currentPage + 1)" :disabled="currentPage === totalPages" class="join-item btn btn-sm">›</button>
              <button @click="currentPage = totalPages" :disabled="currentPage === totalPages" class="join-item btn btn-sm">»</button>
            </div>
            <div class="form-control">
              <select v-model.number="pageSize" class="select select-bordered select-sm" :aria-label="t('tools.view.rowsPerPageAria')">
                <option :value="25">{{ t('tools.view.perPage', { total: 25 }) }}</option>
                <option :value="50">{{ t('tools.view.perPage', { total: 50 }) }}</option>
                <option :value="100">{{ t('tools.view.perPage', { total: 100 }) }}</option>
              </select>
            </div>
          </div>
      </div>
    </div>

    <!-- Tool Detail dialog: opened by a flat row or by the Details button of a
         grouped row. A native <dialog> (BaseDialog): the browser traps focus,
         Escape closes it and focus returns to what opened it. -->
    <BaseDialog :open="selectedTool !== null" :title="selectedTool?.name ?? ''" wide test-id="tool-details-dialog" @close="closeDetail">
      <template v-if="selectedTool">
        <router-link :to="serverDetailPath(selectedTool.server_name)" class="link link-primary text-sm" data-test="tool-details-server-link">
          {{ selectedTool.server_name }}
        </router-link>
        <ToolDetails
          :tool="selectedTool"
          :view-as-admin="viewAsAdmin"
          :calls-link="toolCallsLink(selectedTool)"
          @why="openWhy(selectedTool)"
        />
      </template>
      <template #actions>
        <button type="button" class="btn btn-sm btn-outline min-h-11 sm:min-h-8" data-test="tool-details-close" @click="closeDetail">{{ t('common.actions.close') }}</button>
      </template>
    </BaseDialog>

    <!-- Spec 108-j J6/J17 (FR-046): "Why?" from a view-as row. -->
    <AccessExplainer
      :open="explain !== null"
      :subject="explain?.subject ?? { kind: 'client', name: '' }"
      :tool="explain?.tool"
      @close="explain = null"
    />

    <!-- Hints Panel -->
    <CollapsibleHintsPanel :hints="toolsHints" />
  </div>
</template>

<script setup lang="ts">
import UiIcon from '@/components/UiIcon.vue'
import BaseDialog from '@/components/BaseDialog.vue'
import ToolDetails from '@/components/tools/ToolDetails.vue'
import ToolGroupSection from '@/components/tools/ToolGroupSection.vue'
import ToolHoldEvidence from '@/components/tools/ToolHoldEvidence.vue'
import { serverDetailPath, reviewPath } from '@/utils/serverRoute'
import { tierLabel, toolApprovalLabel } from '@/utils/toolQuarantine'
import { formatRelativeTime, groupToolsByServer, hasToolException, type SectionServerInfo } from '@/utils/toolsGrouping'
import { ref, computed, nextTick, onMounted, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRoute } from 'vue-router'
import { isScopeParamAvailable, useScopeQuery } from '@/composables/useScopeQuery'
import CollapsibleHintsPanel from '@/components/CollapsibleHintsPanel.vue'
import AccessExplainer from '@/components/AccessExplainer.vue'
import ScopeChips from '@/components/scope/ScopeChips.vue'
import ViewAs from '@/components/ViewAs.vue'
import type { Hint } from '@/components/CollapsibleHintsPanel.vue'
import type { GlobalTool, GlobalToolsStats, ViewAsCounts } from '@/types/api'
import { accessReasonLabel, accessStateLabel } from '@/utils/accessReason'
import { tierPhrase } from '@/utils/profiles'
import { pickScopeParams, scopeParamsKey } from '@/utils/scopeParams'
import api from '@/services/api'
import { incarnationArgs } from '@/utils/incarnation'
import { useAuthStore } from '@/stores/auth'
import { useClientsStore } from '@/stores/clients'
import { useProfilesStore } from '@/stores/profiles'
import { useSystemStore } from '@/stores/system'
import { useServersStore } from '@/stores/servers'

const systemStore = useSystemStore()
const serversStore = useServersStore()
const authStore = useAuthStore()
const clientsStore = useClientsStore()
const profilesStore = useProfilesStore()
const { t } = useI18n()

// Quarantined servers contribute no tools to GET /api/v1/tools (#1064), so they
// are silently outside every search on this page. App.vue already fetches the
// server list app-wide; this only reads the count so the empty state can say so.
const quarantinedServerCount = computed(() => serversStore.serverCount.quarantined)
// Undefined when the view is mounted without a router — several unit suites do
// exactly that, and a query prefill is not worth making them install one.
const route = useRoute() as ReturnType<typeof useRoute> | undefined
// Spec 109-k: the row "Calls" link (url-filter-contract.md link map). Guarded
// the same way as `route` above — several unit suites mount this view with no
// router installed, and useScopeQuery() itself calls useRoute()/useRouter().
const scopeQuery = route ? useScopeQuery('tools') : undefined

/** `/activity?view=calls&tool=<server:tool>` for a tool row's "Calls" link
 * (url-filter-contract.md link map: "Tools row" -> "Calls"). Null when no
 * router is installed (unit-test harnesses that mount Tools.vue standalone). */
function toolCallsLink(tool: GlobalTool) {
  if (!scopeQuery) return null
  return scopeQuery.linkTo('activity', { view: 'calls', tool: `${tool.server_name}:${tool.name}` })
}

// ---- State ----
const allTools = ref<GlobalTool[]>([])
const stats = ref<GlobalToolsStats | null>(null)
// Spec 108 FR-032: set only for a non-administrator `profile=` view-as.
const viewAsCounts = ref<ViewAsCounts | null>(null)
// Spec 108-j J19: a refused view-as (404 or 403), shown inline with a way out.
const scopeError = ref<string | null>(null)
const partial = ref(false)
const failedServers = ref<string[]>([])
const loading = ref(false)
const error = ref<string | null>(null)
const selectedTool = ref<GlobalTool | null>(null)

// ---- Spec 108-j: view-as (profile / client scope) ----
//
// `client` and `profile` are the URL parameters the header Viewing chip and the
// "View as" select write. GET /tools takes ONE subject, so both applied is a
// conflict (rule 8: no request, a two-button state), and a value the endpoint
// cannot take (`-` unattributed, or a client from a non-administrator) is a
// disabled chip that is never sent (rule 5). The chips come from
// useScopeQuery, which already hides a parameter the build does not advertise
// (rule 7); the REST names come from its toRest() through pickScopeParams.
const LEAVE_VIEW_AS = t('tools.view.leaveViewAs')
const UNATTRIBUTED_NOTE = t('tools.view.unattributedNote')
const TENANT_CLIENT_NOTE = t('tools.view.tenantClientNote')

const isTenant = computed(() => authStore.principalKind === 'tenant')
const chipValue = (name: string): string => scopeQuery?.chips.value.find(chip => chip.name === name)?.value ?? ''

const disabledScope = computed<Record<string, string>>(() => {
  const out: Record<string, string> = {}
  if (chipValue('client') === '-') out.client = UNATTRIBUTED_NOTE
  else if (chipValue('client') && isTenant.value) out.client = TENANT_CLIENT_NOTE
  if (chipValue('profile') === '-') out.profile = UNATTRIBUTED_NOTE
  return out
})

/** The subject the request will carry: the values from toRest(), minus the two
 * Tools cannot apply. */
const appliedScope = computed<{ client?: string; profile?: string }>(() => {
  if (!scopeQuery) return {}
  const rest = pickScopeParams(scopeQuery.toRest())
  const out: { client?: string; profile?: string } = {}
  if (rest.client && !disabledScope.value.client) out.client = rest.client
  if (rest.profile && !disabledScope.value.profile) out.profile = rest.profile
  return out
})
const scopeConflict = computed(() => Boolean(appliedScope.value.client && appliedScope.value.profile))
const requestScope = computed(() => (scopeConflict.value ? {} : appliedScope.value))
const viewAsActive = computed(() => Boolean(requestScope.value.client || requestScope.value.profile))
// An administrator sees every row with its verdict; a tenant's profile view is
// the visible rows only plus a count (no reason, no "Why?").
const viewAsAdmin = computed(() => viewAsActive.value && !isTenant.value)
const requestKey = computed(() => scopeParamsKey(requestScope.value) + (scopeConflict.value ? '!' : ''))

// The server answered /status but the wait timed out first: the filters stay
// hidden (rule 7) and the page fetches unfiltered, with a disabled chip.
const scopeWaitTimedOut = ref(false)
const scopeUnavailableNames = computed(() => {
  if (!scopeWaitTimedOut.value || !route) return []
  return (['client', 'profile'] as const).filter(name => {
    const raw = route.query[name]
    return typeof raw === 'string' && raw !== '' && !isScopeParamAvailable(name)
  })
})

const viewAsAvailable = computed(() => isScopeParamAvailable('profile') || isScopeParamAvailable('client'))
const clientOptions = computed(() => clientsStore.clients.filter(client => client.credential_state !== 'none'))
const viewAsSelectValue = computed(() => {
  if (scopeConflict.value) return ''
  if (appliedScope.value.client) return `client:${appliedScope.value.client}`
  if (appliedScope.value.profile) return `profile:${appliedScope.value.profile}`
  return ''
})
// A subject in the URL that is not in the loaded lists still shows in the select.
const viewAsSelectOrphan = computed(() => {
  const value = viewAsSelectValue.value
  if (!value) return ''
  const [kind, id] = [value.slice(0, value.indexOf(':')), value.slice(value.indexOf(':') + 1)]
  const known = kind === 'client' ? clientOptions.value.some(client => client.id === id) : profilesStore.profiles.some(profile => profile.name === id)
  return known ? '' : id
})

function pickViewAs(value: string) {
  if (!scopeQuery) return
  if (value.startsWith('client:')) scopeQuery.set({ client: value.slice(7), profile: undefined })
  else if (value.startsWith('profile:')) scopeQuery.set({ profile: value.slice(8), client: undefined })
  else scopeQuery.set({ client: undefined, profile: undefined })
}

function clearViewAs() {
  scopeQuery?.clear(['client', 'profile'])
}

function resolveConflict(keep: 'client' | 'profile') {
  scopeQuery?.clear([keep === 'client' ? 'profile' : 'client'])
}

const profileLabelFor = (name: string) => profilesStore.titleFor(name)
const clientLabelFor = (id: string) => clientsStore.clients.find(client => client.id === id)?.display_name ?? id
const conflictClientLabel = computed(() => clientLabelFor(appliedScope.value.client ?? ''))
const conflictProfileLabel = computed(() => profileLabelFor(appliedScope.value.profile ?? ''))

/** "Work · Read-only": a profile's title and what its tier cap means. */
function profilePhrase(name: string): string {
  const title = profilesStore.titleFor(name)
  const p = profilesStore.byName.get(name)
  const tier = tierPhrase(p?.max_tier, p?.tool_counts)
  return tier ? `${title} · ${tier}` : title
}

const viewAsSubjectLabel = computed(() => {
  const { client, profile } = requestScope.value
  return client ? clientLabelFor(client) : t('tools.view.profileSubject', { name: profileLabelFor(profile ?? '') })
})

// Spec 108-j J6: the numbers are computed from the rows the administrator got.
const viewAsCountsFromRows = computed(() => {
  let visible = 0
  let callable = 0
  let hidden = 0
  for (const tool of allTools.value) {
    const access = tool.access
    if (!access) { visible++; callable++; continue }
    if (access.visible) visible++
    else hidden++
    if (access.callable) callable++
  }
  return { visible, callable, hidden }
})

const viewAsBannerText = computed(() => {
  const { client, profile } = requestScope.value
  if (isTenant.value) {
    const hidden = viewAsCounts.value?.hidden ?? 0
    return t('tools.view.hiddenByProfile', { count: hidden }, hidden)
  }
  const counts = viewAsCountsFromRows.value
  const pending = loading.value && allTools.value.length === 0
  let who: string
  if (client) {
    const profileName = clientsStore.clients.find(row => row.id === client)?.profile
    who = profileName
      ? t('tools.view.viewingAsWithProfile', { name: clientLabelFor(client), profile: profilePhrase(profileName) })
      : t('tools.view.viewingAs', { name: clientLabelFor(client) })
  } else {
    who = t('tools.view.viewingAsProfile', { profile: profilePhrase(profile ?? '') })
  }
  if (pending) return t('tools.view.bannerLoading', { who })
  return t('tools.view.bannerCounts', { who, visible: counts.visible, callable: counts.callable, hidden: counts.hidden })
})

const viewAsEmptyText = computed(() => {
  if (isTenant.value) return t('tools.view.noToolsVisible')
  return t('tools.view.canSeeNoTools', { subject: `${viewAsSubjectLabel.value[0].toUpperCase()}${viewAsSubjectLabel.value.slice(1)}` })
})

// J14 (#1437 item 2): a disabled server's tools may or may not be in the listing
// (the last-known set can linger after a disable), so say so instead of implying
// the list is whole.
const disabledServerNote = computed(() => {
  const count = serversStore.serverCount.disabled
  if (!viewAsActive.value || count === 0) return ''
  return t('tools.view.disabledServerNote', { count }, count)
})
const disabledServersLink = computed(() => (scopeQuery ? scopeQuery.linkTo('servers', { status: 'disabled' }) : null))

const SHOW_OPTIONS = [
  { value: 'all', label: t('tools.view.all') },
  { value: 'callable', label: t('tools.view.callable') },
  { value: 'not_callable', label: t('tools.view.notCallable') },
] as const
// Page-local, never in the URL: it only narrows the rows already loaded.
const showFilter = ref<'all' | 'callable' | 'not_callable'>('all')

const isCallable = (tool: GlobalTool): boolean => tool.access?.callable !== false
const accessState = (tool: GlobalTool): string => accessStateLabel(tool.access ?? { visible: true, callable: true })
const accessBadgeClass = (tool: GlobalTool): string => {
  if (isCallable(tool)) return 'badge-success'
  return tool.access?.visible ? 'badge-warning' : 'badge-error'
}
// A tool the subject cannot call is marked by a tinted row (`bg-base-200/70`) and,
// above all, by the state and reason words in its Access cell. Opacity is not used:
// it multiplies the alpha of every cell and drops the row's text under AA contrast.
const rowId = (tool: GlobalTool): string => `${tool.server_name}__${tool.name}`

const explain = ref<{ subject: { kind: 'client' | 'profile'; name: string }; tool: string } | null>(null)
function openWhy(tool: GlobalTool) {
  const { client, profile } = requestScope.value
  const subject = client ? { kind: 'client' as const, name: client } : { kind: 'profile' as const, name: profile ?? '' }
  explain.value = { subject, tool: `${tool.server_name}:${tool.name}` }
}

// ---- Filters ----
const searchQuery = ref('')
const filterServer = ref('')
const filterStatus = ref('')
const filterTier = ref('')
const filterApproval = ref('')
// Spec 134 FR-056: show only rows that carry an exception label. Page-local.
const onlyExceptions = ref(false)
// "More filters" holds Status, Tier and Approval; it opens by itself when a
// link has set one of them.
const moreFiltersOpen = ref(false)
const advancedFilterCount = computed(() => [filterStatus.value, filterTier.value, filterApproval.value, showFilter.value !== 'all' ? showFilter.value : ''].filter(Boolean).length)
// Any change to one of them (a deep link on the same page included) shows the panel.
watch([filterStatus, filterTier, filterApproval, showFilter], () => { if (advancedFilterCount.value > 0) moreFiltersOpen.value = true })

// Debounce search
let searchTimer: ReturnType<typeof setTimeout> | null = null
watch(searchQuery, () => {
  if (searchTimer) clearTimeout(searchTimer)
  searchTimer = setTimeout(() => { currentPage.value = 1 }, 300)
})

// ---- Sort ----
type SortCol = 'name' | 'server_name' | 'tier' | 'approval_status' | 'enabled' | 'usage' | 'last_used'
const sortColumn = ref<SortCol>('name')
const sortDirection = ref<'asc' | 'desc'>('asc')

function sortBy(col: SortCol) {
  if (sortColumn.value === col) {
    sortDirection.value = sortDirection.value === 'asc' ? 'desc' : 'asc'
  } else {
    sortColumn.value = col
    sortDirection.value = col === 'usage' || col === 'last_used' ? 'desc' : 'asc'
  }
}

function ariaSort(col: SortCol): 'ascending' | 'descending' | 'none' {
  if (sortColumn.value !== col) return 'none'
  return sortDirection.value === 'asc' ? 'ascending' : 'descending'
}

function getSortIndicator(col: SortCol): string {
  if (sortColumn.value !== col) return ''
  return sortDirection.value === 'asc' ? '↑' : '↓'
}

// ---- Pagination ----
const currentPage = ref(1)
const pageSize = ref(25)

// ---- Selection ----
const selectedKeys = ref(new Set<string>())

// A selection is bound to the incarnation its row was listed for (Spec 116
// FR-017, review round 2): after a remove and re-add, a same-named row of the
// replacement has a different key, so a refresh never carries the old
// server's selection over to it.
function toolKey(tool: GlobalTool): string {
  const base = `${tool.server_name}\x00${tool.name}`
  return tool.server_incarnation ? `${base}\x00${tool.server_incarnation}` : base
}

// After a reload, keep only the selections whose row (same incarnation) is
// still listed.
function pruneSelection() {
  const present = new Set(allTools.value.map(toolKey))
  for (const k of [...selectedKeys.value]) {
    if (!present.has(k)) selectedKeys.value.delete(k)
  }
}

const allPageSelected = computed(() =>
  paginatedTools.value.length > 0 && paginatedTools.value.every(t => selectedKeys.value.has(toolKey(t)))
)

const somePageSelected = computed(() =>
  paginatedTools.value.some(t => selectedKeys.value.has(toolKey(t)))
)

function toggleSelectAll() {
  if (allPageSelected.value) {
    paginatedTools.value.forEach(t => selectedKeys.value.delete(toolKey(t)))
  } else {
    paginatedTools.value.forEach(t => selectedKeys.value.add(toolKey(t)))
  }
}

function toggleSelect(tool: GlobalTool) {
  const k = toolKey(tool)
  if (selectedKeys.value.has(k)) {
    selectedKeys.value.delete(k)
  } else {
    selectedKeys.value.add(k)
  }
}

// ---- Batch actions ----
const batchLoading = ref(false)
const batchResult = ref<{ succeeded: number; failed: number; failedTools: string[] } | null>(null)

async function batchEnable(enabled: boolean) {
  if (batchLoading.value || selectedKeys.value.size === 0) return
  batchLoading.value = true
  batchResult.value = null

  const targets = allTools.value.filter(t => selectedKeys.value.has(toolKey(t)))
  let succeeded = 0
  let failed = 0
  const failedTools: string[] = []

  for (const tool of targets) {
    try {
      // Spec 116 FR-017: bound to the incarnation the row was listed for, so a
      // stale selection is refused (409 server_replaced) after a same-name re-add.
      const resp = await api.setToolEnabled(tool.server_name, tool.name, enabled, ...incarnationArgs(tool.server_incarnation))
      if (resp.success) {
        succeeded++
        // Update local state immediately so row reflects change
        tool.disabled = !enabled
      } else {
        failed++
        failedTools.push(`${tool.server_name}:${tool.name} (${resp.error || t('tools.view.failedShort')})`)
      }
    } catch (err) {
      failed++
      failedTools.push(`${tool.server_name}:${tool.name}`)
    }
  }

  batchResult.value = { succeeded, failed, failedTools }
  selectedKeys.value.clear()
  batchLoading.value = false

  // Refresh to get authoritative server state
  await loadTools()
}

// ---- Batch approve / reject (multi-server fan-out) ----
// A tool is "approvable" when it is awaiting a decision: pending (brand-new) or
// changed (rug-pull). Already-approved tools are silently skipped so the action
// never errors when a mixed selection includes them.
function isApprovable(tool: GlobalTool): boolean {
  return tool.approval_status === 'pending' || tool.approval_status === 'changed'
}

const hasApprovableSelection = computed(() =>
  allTools.value.some(t => selectedKeys.value.has(toolKey(t)) && isApprovable(t))
)

async function batchApproval(action: 'approve' | 'reject') {
  if (batchLoading.value || !hasApprovableSelection.value) return
  batchLoading.value = true
  batchResult.value = null

  // Group the approvable tools in the selection by server, then fan out one
  // call per server — the page spans multiple servers but each approve/block
  // endpoint is per-server.
  const byServer = new Map<string, string[]>()
  // Spec 116 FR-017: each server's decision is bound to the incarnation its
  // rows were listed for (one listing reads one incarnation per server).
  const incarnationOf = new Map<string, number | undefined>()
  for (const tool of allTools.value) {
    if (!selectedKeys.value.has(toolKey(tool)) || !isApprovable(tool)) continue
    const names = byServer.get(tool.server_name) || []
    names.push(tool.name)
    byServer.set(tool.server_name, names)
    if (!incarnationOf.has(tool.server_name)) incarnationOf.set(tool.server_name, tool.server_incarnation)
  }

  let toolCount = 0
  byServer.forEach(names => { toolCount += names.length })

  const failedServers: string[] = []
  await Promise.all(
    Array.from(byServer.entries()).map(async ([server, names]) => {
      try {
        const bound = incarnationArgs(incarnationOf.get(server))
        const resp = action === 'approve'
          ? await api.approveTools(server, names, ...bound)
          : await api.blockTools(server, names, ...bound)
        if (!resp.success) {
          failedServers.push(`${server} (${resp.error || t('tools.view.failedShort')})`)
        }
      } catch (err) {
        failedServers.push(`${server} (${err instanceof Error ? err.message : t('tools.view.failedShort')})`)
      }
    })
  )

  const okServers = byServer.size - failedServers.length
  const servers = t('tools.view.serversCount', { count: byServer.size }, byServer.size)
  if (failedServers.length === 0) {
    systemStore.addToast({
      type: 'success',
      title: action === 'approve' ? t('tools.view.toastApprovedTitle') : t('tools.view.toastRejectedTitle'),
      message: action === 'approve'
        ? t('tools.view.toastApproved', { count: toolCount, servers }, toolCount)
        : t('tools.view.toastRejected', { count: toolCount, servers }, toolCount),
    })
  } else {
    systemStore.addToast({
      type: 'error',
      title: action === 'approve' ? t('tools.view.toastApprovedErrors') : t('tools.view.toastRejectedErrors'),
      message: t('tools.view.toastErrors', { ok: okServers, count: byServer.size, failed: failedServers.join(', ') }, byServer.size),
    })
  }

  selectedKeys.value.clear()
  batchLoading.value = false

  // Refresh to get authoritative approval state + stats.
  await loadTools()
}

// ---- Computed: available filter options ----
const availableServers = computed(() => {
  const s = new Set<string>()
  allTools.value.forEach(t => s.add(t.server_name))
  return Array.from(s).sort()
})

const hasActiveFilters = computed(() =>
  !!searchQuery.value || !!filterServer.value || !!filterStatus.value || !!filterTier.value || !!filterApproval.value || onlyExceptions.value || (viewAsAdmin.value && showFilter.value !== 'all')
)

// Clickable stat cards (parity with Servers page): each card drives the
// status filter and toggles off when its active card is clicked again. The
// "Needs review" card (Spec 109 FR-027) is a plain link to /review, not one of
// these — it never sets filterApproval.
type StatCard = 'total' | 'enabled' | 'disabled'

// Review round 4: Total must only read as active when the table is truly
// unfiltered. An approval-only filter (filterStatus empty) still narrows the
// table, so none of Total/Enabled/Disabled correctly describes it — return
// null rather than defaulting to 'total'.
// Round-9 fix: that filterApproval guard must only suppress TOTAL, not
// Enabled/Disabled. It used to run before the filterStatus checks, so it
// always won whenever an approval filter was set — activeStatCard() was
// null no matter what filterStatus held. That made selectStatCard's toggle
// condition (`activeStatCard.value === card`) permanently false for
// 'enabled'/'disabled': clicking the Enabled/Disabled stat card while an
// approval filter is active still applied filterStatus (so the table did
// filter), but the card never rendered as active and a second click ran the
// same no-op branch again instead of toggling off. filterStatus === 'enabled'
// / 'disabled' fully describes the row regardless of any additional approval
// filter, so those checks must run first; only fall through to the
// filterApproval-only null when filterStatus is empty.
const activeStatCard = computed<StatCard | null>(() => {
  if (filterStatus.value === 'enabled') return 'enabled'
  if (filterStatus.value === 'disabled') return 'disabled'
  if (filterApproval.value || onlyExceptions.value) return null
  return 'total'
})

function selectStatCard(card: StatCard) {
  // Toggle: re-clicking the active card resets to the unfiltered "total" view.
  // Also clears filterApproval (review round 1): Total is the row's "reset"
  // gesture (clearFilters clears both too), and leaving an approval filter
  // in place after Total is clicked filtered the table with no visible way
  // to tell from the stat row.
  if (card === 'total' || activeStatCard.value === card) {
    filterStatus.value = ''
    filterApproval.value = ''
    onlyExceptions.value = false
    return
  }
  filterStatus.value = card // 'enabled' | 'disabled'
}

// ---- Tier (Spec 109 FR-028/X11): `tool.tier` comes from the backend
// (contracts.AnnotationTier) — never computed here. An unannotated tool is
// labelled "Unannotated", never silently shown as "write" (the X11 bug this
// replaces: the old local getRisk() defaulted anything without hints to
// "write").
function getTier(tool: GlobalTool): string {
  return tool.tier || 'unannotated'
}

function getTierLabel(tool: GlobalTool): string {
  return tierLabel(getTier(tool))
}

function getTierBadgeClass(tool: GlobalTool): string {
  const t = getTier(tool)
  if (t === 'destructive') return 'badge-error'
  if (t === 'write') return 'badge-warning'
  if (t === 'read') return 'badge-success'
  return 'badge-ghost'
}

function getApprovalBadgeClass(status: string): string {
  if (status === 'approved') return 'badge-success'
  if (status === 'pending') return 'badge-warning'
  if (status === 'changed') return 'badge-error'
  return 'badge-ghost'
}

// ---- Computed: filtering ----
// The population the search runs against: every filter EXCEPT the search box.
// Split out so the empty state can name a scope that is literally true even when
// a stat card or dropdown is also narrowing the list. All the filters are ANDed,
// so pulling the search to the end leaves the result identical.
const searchScope = computed(() => {
  let tools = allTools.value

  if (filterServer.value) {
    tools = tools.filter(t => t.server_name === filterServer.value)
  }

  if (filterStatus.value === 'enabled') {
    tools = tools.filter(t => !t.disabled && !t.config_denied)
  } else if (filterStatus.value === 'disabled') {
    tools = tools.filter(t => t.disabled && !t.config_denied)
  } else if (filterStatus.value === 'config_denied') {
    tools = tools.filter(t => t.config_denied)
  }

  if (filterTier.value) {
    tools = tools.filter(t => getTier(t) === filterTier.value)
  }

  if (filterApproval.value) {
    tools = tools.filter(t => t.approval_status === filterApproval.value)
  }

  if (onlyExceptions.value) {
    tools = tools.filter(hasToolException)
  }

  if (viewAsAdmin.value && showFilter.value !== 'all') {
    tools = tools.filter(t => (showFilter.value === 'callable' ? isCallable(t) : !isCallable(t)))
  }

  return tools
})

const filteredTools = computed(() => {
  // Audit F11: the whole query used to have to appear as one contiguous
  // substring of a single field, so "context7 documentation" matched nothing
  // while "documentation" matched it. Match each whitespace-separated term
  // independently instead (AND across terms, OR across fields). This is a strict
  // superset of the old behaviour -- if the whole query was a substring of a
  // field, so is every one of its terms -- so no result that matched before can
  // disappear. Still a substring filter, not BM25: this page is an inventory,
  // and the ranked index search is a separate surface.
  if (!searchQuery.value) return searchScope.value

  const terms = searchQuery.value.toLowerCase().split(/\s+/).filter(Boolean)
  return searchScope.value.filter(t => {
    const name = t.name.toLowerCase()
    const description = (t.description || '').toLowerCase()
    const server = t.server_name.toLowerCase()
    return terms.every(term =>
      name.includes(term) || description.includes(term) || server.includes(term)
    )
  })
})

// Scope actually covered by the search, for the empty state.
const searchScopeServerCount = computed(
  () => new Set(searchScope.value.map(t => t.server_name)).size
)

// ---- Computed: sorting ----
const sortedTools = computed(() => {
  const list = [...filteredTools.value]
  const col = sortColumn.value
  const dir = sortDirection.value

  list.sort((a, b) => {
    let av: string | number
    let bv: string | number

    switch (col) {
      case 'name':
        av = a.name; bv = b.name; break
      case 'server_name':
        av = a.server_name; bv = b.server_name; break
      case 'tier':
        av = getTier(a); bv = getTier(b); break
      case 'approval_status':
        av = a.approval_status || ''; bv = b.approval_status || ''; break
      case 'enabled': {
        // sort: enabled first in asc
        const ae = (!a.disabled && !a.config_denied) ? 1 : 0
        const be = (!b.disabled && !b.config_denied) ? 1 : 0
        av = ae; bv = be; break
      }
      case 'usage':
        av = a.usage || 0; bv = b.usage || 0; break
      case 'last_used':
        av = a.last_used ? new Date(a.last_used).getTime() : 0
        bv = b.last_used ? new Date(b.last_used).getTime() : 0
        break
      default:
        av = ''; bv = ''
    }

    if (typeof av === 'number' && typeof bv === 'number') {
      return dir === 'asc' ? av - bv : bv - av
    }
    const as = String(av); const bs = String(bv)
    return dir === 'asc' ? as.localeCompare(bs) : bs.localeCompare(as)
  })

  return list
})

// ---- Computed: pagination ----
// Grouped: sections ordered like the Servers page, tools by name inside a
// section. Flat: the sort the column headers chose.
const groupedOrder = computed(() => {
  const byName = [...filteredTools.value].sort((a, b) => a.name.localeCompare(b.name))
  return groupToolsByServer(byName, serverInfoFor).flatMap(group => group.tools)
})
const orderedTools = computed(() => (layout.value === 'flat' ? sortedTools.value : groupedOrder.value))

const totalPages = computed(() => Math.ceil(orderedTools.value.length / pageSize.value))

const paginatedTools = computed(() => {
  const start = (currentPage.value - 1) * pageSize.value
  return orderedTools.value.slice(start, start + pageSize.value)
})

// ---- Grouped layout (Spec 134 FR-055) ----
// Sections come from the rows returned to this caller and from nothing else. The
// server list is read only to look up the health of a server that already has a
// returned row; a server without one gets no section, and one the caller cannot
// read health for gets no pill.
type LayoutMode = 'grouped' | 'flat'
const LAYOUT_OPTIONS: { value: LayoutMode; label: string }[] = [
  { value: 'grouped', label: t('tools.view.layoutGrouped') },
  { value: 'flat', label: t('tools.view.layoutFlat') },
]
const LAYOUT_STORAGE_KEY = 'mcpproxy.tools.layout'
function readLayout(): LayoutMode {
  try {
    return window.localStorage.getItem(LAYOUT_STORAGE_KEY) === 'flat' ? 'flat' : 'grouped'
  } catch {
    return 'grouped'
  }
}
const layout = ref<LayoutMode>(readLayout())
function setLayout(value: LayoutMode) {
  layout.value = value
  try {
    window.localStorage.setItem(LAYOUT_STORAGE_KEY, value)
  } catch {
    // Private windows may refuse storage; the choice still holds for this visit.
  }
}
watch(layout, () => { currentPage.value = 1 })

const serverInfoByName = computed(() => {
  const map = new Map<string, SectionServerInfo>()
  for (const server of serversStore.servers) {
    map.set(server.name, {
      enabled: server.enabled,
      quarantined: server.quarantined,
      status: server.health?.status ?? null,
      level: server.health?.level ?? null,
      usable: server.health?.usable ?? null,
    })
  }
  return map
})
function serverInfoFor(name: string): SectionServerInfo | undefined {
  return serverInfoByName.value.get(name)
}

const showResults = computed(() => !scopeConflict.value && !scopeError.value && !error.value && !(loading.value && allTools.value.length === 0) && filteredTools.value.length > 0)

const totalByServer = computed(() => {
  const map = new Map<string, number>()
  for (const tool of filteredTools.value) map.set(tool.server_name, (map.get(tool.server_name) ?? 0) + 1)
  return map
})
const pageGroups = computed(() =>
  groupToolsByServer(paginatedTools.value, serverInfoFor).map(group => ({
    ...group,
    total: totalByServer.value.get(group.server) ?? group.tools.length,
  }))
)

// Collapse state is per session (not stored). Without a choice of the user's, a
// server that is not usable starts collapsed, unless a search or filter is on:
// then every section with a match is open so a match is never hidden.
const sectionChoice = ref(new Map<string, boolean>())
const filtering = computed(() => hasActiveFilters.value || viewAsActive.value || showFilter.value !== 'all')
// A new search or filter overrides earlier open/close choices, so a match is
// never hidden inside a section the user closed before searching.
watch([searchQuery, filterServer, filterStatus, filterTier, filterApproval, onlyExceptions, showFilter, requestKey], () => { sectionChoice.value.clear() })
function isSectionExpanded(group: { server: string; rank: number }): boolean {
  const chosen = sectionChoice.value.get(group.server)
  if (chosen !== undefined) return chosen
  return filtering.value || group.rank === 1
}
function toggleSection(group: { server: string; rank: number }) {
  sectionChoice.value.set(group.server, !isSectionExpanded(group))
}

// The batch bar counts what is selected, collapsed or not, and across pages.
const selectedServerCount = computed(() => new Set(allTools.value.filter(t => selectedKeys.value.has(toolKey(t))).map(t => t.server_name)).size)
const hiddenSelectedCount = computed(() => {
  const onPage = new Set(paginatedTools.value.map(toolKey))
  return [...selectedKeys.value].filter(k => !onPage.has(k)).length
})

// ---- Methods ----
// Every load takes a ticket and only the latest applies: choosing another
// subject, removing a chip or a refresh must never let an older answer for the
// previous subject land afterwards (R1).
let loadSeq = 0

async function loadTools() {
  if (!scopeReady) await scopeReadyPromise
  const seq = ++loadSeq
  // Rule 8 (J18): two subjects means no request at all.
  if (scopeConflict.value) {
    allTools.value = []
    stats.value = null
    viewAsCounts.value = null
    scopeError.value = null
    error.value = null
    loading.value = false
    return
  }

  loading.value = true
  error.value = null
  scopeError.value = null
  const scope = requestScope.value
  const scoped = Boolean(scope.client || scope.profile)

  try {
    const resp = scoped ? await api.getGlobalTools(scope) : await api.getGlobalTools()
    if (seq !== loadSeq) return
    if (resp.success && resp.data) {
      allTools.value = resp.data.tools || []
      pruneSelection()
      stats.value = resp.data.stats
      partial.value = resp.data.partial || false
      failedServers.value = resp.data.failed_servers || []
      viewAsCounts.value = resp.data.counts ?? null
    } else {
      error.value = resp.error || t('tools.view.loadFailed')
    }
  } catch (err) {
    if (seq !== loadSeq) return
    const status = (err as { status?: number } | null)?.status
    if (scoped && (status === 404 || status === 403)) {
      // J19: a refused view-as is an inline message with a way out, never a
      // blanked page. The rows of the previous subject are dropped so they are
      // not mistaken for this one's.
      allTools.value = []
      stats.value = null
      viewAsCounts.value = null
      scopeError.value = status === 403
        ? t('tools.view.requiresAdmin')
        : scope.client ? t('tools.view.clientNotFound') : t('tools.view.profileNotFound')
    } else {
      error.value = err instanceof Error ? err.message : t('tools.view.unknownError')
    }
  } finally {
    if (seq === loadSeq) loading.value = false
  }
}

// ---- Detail dialog (Spec 134 FR-056) ----
let detailOpener: HTMLElement | null = null

function openDetail(tool: GlobalTool, opener?: HTMLElement) {
  selectedTool.value = tool
  detailOpener = opener ?? null
}

function closeDetail() {
  selectedTool.value = null
  const opener = detailOpener
  detailOpener = null
  // The native dialog returns focus itself; this covers an opener that was
  // re-rendered while the dialog was open.
  void nextTick(() => { if (opener && opener.isConnected && document.activeElement !== opener) opener.focus() })
}

function clearFilters() {
  searchQuery.value = ''
  filterServer.value = ''
  filterStatus.value = ''
  filterTier.value = ''
  filterApproval.value = ''
  onlyExceptions.value = false
  showFilter.value = 'all'
  currentPage.value = 1
}

// Reset page when filters/sort change
watch([filterServer, filterStatus, filterTier, filterApproval, sortColumn, sortDirection, showFilter, onlyExceptions], () => {
  currentPage.value = 1
})

// A shrinking result (another view-as subject, a refresh) must never strand the
// table on a page past the end: zero rows and no pager (F2.2).
watch(() => Math.ceil(orderedTools.value.length / pageSize.value), (pages) => {
  if (currentPage.value > pages) currentPage.value = Math.max(1, pages)
})

// Live QA fix (Spec 109-k, FR-080 "router.replace on change"): the controls
// above only ever READ the URL (applyQueryParam()) — clearing a filter, or
// picking a new one, updated the table but left the address bar showing the
// stale query, so a copied/bookmarked URL silently reapplied it on reload
// (SC-009's URL round-trip). searchQuery gets its own watcher just below,
// rather than joining this one: it changes on every keystroke, and the two
// need to stay independent of each other's timing.
watch([filterServer, filterStatus, filterTier, filterApproval], () => {
  if (!scopeQuery) return
  scopeQuery.set({
    server: filterServer.value || undefined,
    status: filterStatus.value || undefined,
    tier: filterTier.value || undefined,
    // `risk` is only ever a read-side alias (url-filter-contract.md rule 6);
    // once resolved into `filterTier` the canonical `tier` param is what gets
    // written back, so a stale `?risk=` left over from an old link does not
    // linger next to it.
    risk: undefined,
    approval: filterApproval.value || undefined,
  })
})

watch(searchQuery, value => {
  if (!scopeQuery) return
  scopeQuery.set({ q: value || undefined })
})

// Also reset when pageSize changes
watch(pageSize, () => { currentPage.value = 1 })

// ---- Hints ----
const toolsHints = computed<Hint[]>(() => [
  {
    icon: 'search',
    title: t('tools.view.hints.overviewTitle'),
    description: t('tools.view.hints.overviewDescription'),
    sections: [
      {
        title: t('tools.view.hints.auditTitle'),
        list: [
          t('tools.view.hints.searchBy'),
          t('tools.view.hints.filterBy'),
          t('tools.view.hints.sort'),
          t('tools.view.hints.select'),
        ],
      },
      {
        title: t('tools.view.hints.cliTitle'),
        codeBlock: {
          language: 'bash',
          code: '# List all tools across all servers\nmcpproxy tools list\n\n# Filter by status\nmcpproxy tools list --status disabled\n\n# Disable tools in bulk\nmcpproxy tools disable server1:tool_a server2:tool_b',
        },
      },
    ],
  },
])

// ---- Lifecycle ----
onMounted(() => {
  // Tools is the canonical search surface (audit F20): the header box and the
  // retired /search route both arrive here with ?q=, so the query has to
  // prefill the filter rather than being silently dropped. Spec 109-k: the
  // rest of the contract's Tools-page parameters (`server`, `tier`/`risk`,
  // `status`, `approval` — url-filter-contract.md "Parameters", all
  // client-side here per the contract) are read the same way, so a deep link
  // (Home/Server-card links, a Clients row "Tools it sees", ...) actually
  // narrows the page instead of landing on the unfiltered table.
  applyQueryParam()
  // The Viewing chip and the sidebar normally load these lists; a direct visit
  // to a view-as URL must not wait for them to name the subject.
  if (!profilesStore.loaded && !profilesStore.loading) void profilesStore.fetchProfiles()
  if (!isTenant.value && clientsStore.clients.length === 0) void clientsStore.refreshPresence()
  void firstLoad()
})

// Spec 108-j J3 (rule 1): a URL that names a subject must not fetch before
// GET /status has said whether the build supports it, or the first request goes
// out unfiltered and every row flashes before the refetch. A URL with no scope
// parameter does not wait at all.
// Rule-1 ready gate (F2.1/F3.1/F4.1): every loader waits for the startup
// /status wait to finish, so no control, refresh or SSE event can send an
// unfiltered request while the first filtered one is still pending.
let scopeReady = false
let releaseScopeReady: () => void = () => {}
const scopeReadyPromise = new Promise<void>(resolve => { releaseScopeReady = resolve })
let scopeWatchArmed = false
async function firstLoad() {
  const urlHasScope = Boolean(route && ['profile', 'client', 'token'].some(name => {
    const raw = route.query[name]
    return typeof raw === 'string' && raw !== ''
  }))
  if (urlHasScope) {
    await systemStore.waitForScopeFeatures()
    // The wait is over: any named param still unavailable gets the disabled
    // chip, including when /status answered but did not advertise it (F5.2).
    scopeWaitTimedOut.value = true
  }
  scopeReady = true
  releaseScopeReady()
  scopeWatchArmed = true
  await loadTools()
}

// The applied subject changed (a chip removed, the header chip, the select, or
// the feature list arriving after the first fetch): refetch under it.
watch(requestKey, () => {
  if (!scopeWatchArmed) return
  showFilter.value = 'all'
  currentPage.value = 1
  selectedKeys.value.clear()
  // The rows of the previous subject must not be read as this one's while the
  // new answer is pending, and an open Details would show the old verdict.
  selectedTool.value = null
  explain.value = null
  allTools.value = []
  stats.value = null
  partial.value = false
  failedServers.value = []
  void loadTools()
})

// A second search/filter from elsewhere while Tools is already open is a
// route query change, not a remount — without this watch the controls would
// appear to do nothing (this is exactly the gap the audit found: a URL nav
// after the initial mount had no effect either).
watch(
  () => route?.query,
  () => applyQueryParam(),
  { deep: true }
)

function applyQueryParam() {
  const q = route?.query
  if (!q) return
  const str = (v: unknown): string => (typeof v === 'string' ? v : '')

  const query = str(q.q)
  if (query && query !== searchQuery.value) {
    searchQuery.value = query
    currentPage.value = 1
  }

  // Symmetric by design (zcode review round 1, F3, matching Activity.vue's
  // applyRouteFilters): set from the query param when present AND cleared
  // when absent. Vue Router reuses this component across a same-route
  // navigation (no remount), so a "set only if present" read left a stale
  // filter in force after a later URL dropped the param — and the write-back
  // watch below then resurrected it into a URL that had just been cleared.
  filterServer.value = str(q.server)
  filterStatus.value = str(q.status)
  filterApproval.value = str(q.approval)

  // `?risk=` stays a query alias for `?tier=` for old bookmarks/links
  // (url-filter-contract.md rule 6); an explicit `tier` wins if somehow both
  // are present.
  filterTier.value = str(q.tier) || str(q.risk)
}
</script>
