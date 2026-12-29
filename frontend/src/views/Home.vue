<template>
  <div class="space-y-4">
    <!-- Notices and warnings (unchanged, first) -->
    <TelemetryBanner />
    <UpdateBanner />
    <!-- One-time notice after the Spec 149 first-start migration (administrators). -->
    <PolicyMigrationNotice v-if="authStore.principalKind !== 'tenant'" :health="policyHealth" @dismissed="loadPolicyHealth" />

    <!-- Spec 101 FR-020: a suspended scan-mode auto-approval is otherwise
         indistinguishable from a quiet install, so degraded signature coverage
         gets an alert with its reason. Nothing is shown when coverage is fine. -->
    <div
      v-if="bundleDegraded"
      class="flex flex-wrap items-center gap-3 rounded border px-4 py-3"
      style="background: var(--status-review-soft); color: var(--status-review); border-color: var(--status-review)"
      role="alert"
      data-test="home-signature-degraded"
    >
      <div class="flex-1 min-w-0">
        <div class="font-semibold">{{ $t('home.signatureDegraded.title') }}<span v-if="bundleDegraded.reason" class="font-mono text-xs font-normal"> ({{ bundleDegraded.reason }})</span></div>
        <div class="text-sm">{{ bundleDegraded.explanation }}</div>
      </div>
      <router-link to="/review" class="btn btn-sm btn-outline max-sm:min-h-11" data-test="home-signature-degraded-link">{{ $t('home.signatureDegraded.openReview') }}</router-link>
    </div>

    <!-- 1. Spec 109 FR-051/FR-001/FR-003, Spec 134 FR-040: the ONE needs-attention
         list. A fresh instance (no server configured) has nothing to be "all
         clear" about, so the Get started card takes its place; any attention
         item still wins (showGettingStarted needs an empty list). -->
    <AttentionList v-if="!showGettingStarted && !holdAllClear" data-test="home-attention-list" />

    <div
      v-if="showGettingStarted"
      class="card bg-base-100 border"
      style="border-color: var(--ds-border)"
      data-test="home-getting-started"
    >
      <div class="card-body p-4 gap-3">
        <div>
          <h3 class="font-bold text-lg">{{ $t('home.gettingStarted.title') }}</h3>
          <p class="text-sm text-base-content/70">{{ $t('home.gettingStarted.description') }}</p>
        </div>
        <ol class="space-y-2 text-sm">
          <li class="flex flex-wrap items-center gap-3">
            <span class="font-medium">{{ $t('home.gettingStarted.addServerStep') }}</span>
            <button type="button" class="btn btn-sm btn-primary max-sm:min-h-11" data-test="home-getting-started-add-server" @click="router.push('/add-server')">{{ $t('home.gettingStarted.addServer') }}</button>
          </li>
          <li class="flex flex-wrap items-center gap-3">
            <span class="font-medium">{{ $t('home.gettingStarted.connectClientStep') }}</span>
            <button type="button" class="btn btn-sm btn-outline max-sm:min-h-11" data-test="home-getting-started-connect-client" @click="router.push('/clients')">{{ $t('home.gettingStarted.connectClient') }}</button>
            <span v-if="clientConnected" class="inline-flex items-center gap-1 text-sm" style="color: var(--status-ok)" data-test="home-getting-started-client-done"><UiIcon name="check" class="w-4 h-4" />{{ $t('home.gettingStarted.clientConnected') }}</span>
          </li>
        </ol>
        <div>
          <button type="button" class="link link-hover text-sm max-sm:min-h-11" data-test="home-getting-started-wizard" @click="onboardingStore.openWizard()">{{ $t('home.gettingStarted.runWizard') }}</button>
        </div>
      </div>
    </div>

    <!-- 2. Usage strip: three figures over a rolling 24 hours. Held until the
         attention and server lists are known and never shown to a tenant or on
         a fresh instance. -->
    <UsageSummaryStrip v-if="showOverview" data-test="home-usage-strip" />

    <!-- 3. Recent activity: five rows and a link to Activity. -->
    <RecentActivity v-if="showOverview" />

    <!-- 4. Usable-tool count and routing mode (moved here from the header,
         spec 134 FR-011). Usable = tools on servers whose health.usable is
         true; the topology below keeps its separately labelled "tools
         available" total. -->
    <p v-if="authStore.principalKind !== 'tenant' && !serversStore.loaded" class="text-sm text-base-content/70" data-test="home-fleet-state">{{ serversStore.loading.error ? $t('home.fleet.serversUnavailable') : $t('home.fleet.loading') }}</p>
    <p v-else-if="authStore.principalKind !== 'tenant'" class="text-sm flex flex-wrap items-baseline gap-x-2 gap-y-1" data-test="home-fleet-line">
      <span><span class="font-bold tabular-nums" data-test="home-fleet-tools">{{ usableTools }}</span> {{ usableToolsLabel }}</span>
      <span class="text-base-content/50" aria-hidden="true">·</span>
      <span>{{ $t('home.fleet.routingMode') }} <span class="font-medium" data-test="home-fleet-mode" :title="modeMeta.detail">{{ modeMeta.label }}</span></span>
      <span v-if="systemStore.routingRestartRequired" class="rounded border px-2 py-0.5 text-xs" style="background: var(--status-review-soft); color: var(--status-review); border-color: var(--status-review)" data-test="home-fleet-pending">{{ $t('home.fleet.restartPending', { mode: pendingModeLabel }) }}</span>
    </p>

    <!-- 5. Shortcuts. Connect, Import, Sessions and Add are admin doors, so a
         tenant sees Browse catalog only (Spec 107 FR-041). One primary button
         per unit: none here; the page's primary actions are the fixes above. -->
    <div class="flex flex-wrap gap-2" data-test="home-shortcuts">
      <template v-if="authStore.principalKind !== 'tenant'">
        <router-link to="/clients" class="btn btn-sm btn-outline max-sm:min-h-11" data-test="home-shortcut-connect"><UiIcon name="plug" class="w-4 h-4" />{{ $t('home.shortcuts.connectClients') }}</router-link>
        <router-link to="/add-server?tab=import" class="btn btn-sm btn-outline max-sm:min-h-11" data-test="home-shortcut-import"><UiIcon name="send" class="w-4 h-4" />{{ $t('home.shortcuts.importFromConfigs') }}</router-link>
        <router-link to="/sessions" class="btn btn-sm btn-outline max-sm:min-h-11" data-test="home-shortcut-sessions"><UiIcon name="eye" class="w-4 h-4" />{{ $t('home.shortcuts.recentSessions') }}</router-link>
        <router-link to="/add-server" class="btn btn-sm btn-outline max-sm:min-h-11" data-test="home-shortcut-add-server"><UiIcon name="plus" class="w-4 h-4" />{{ $t('home.shortcuts.addServer') }}</router-link>
      </template>
      <router-link to="/repositories" class="btn btn-sm btn-outline max-sm:min-h-11" data-test="home-shortcut-catalog"><UiIcon name="search" class="w-4 h-4" />{{ $t('home.shortcuts.browseCatalog') }}</router-link>
    </div>

    <!-- 6. Security-scan summary (was the Security Scan button in the topology). -->
    <div class="card bg-base-100 border" style="border-color: var(--ds-border)" data-test="home-security-scan">
      <div class="card-body p-4 flex-row flex-wrap items-center justify-between gap-3">
        <div class="flex items-center gap-2 min-w-0">
          <UiIcon name="shield" class="w-5 h-5 shrink-0" />
          <span class="font-medium">{{ $t('home.securityScan.title') }}</span>
          <!-- Same facts as before: "Run first scan" or the issue count; no
               "clean" claim, because a scan count that includes running jobs
               cannot show that nothing was found. -->
          <span v-if="securityScannerLoaded && securityTotalScans === 0" class="text-sm" style="color: var(--status-review)">{{ $t('home.securityScan.runFirstScan') }}</span>
          <span v-else-if="securityScannerLoaded && securityTotalFindings > 0" class="text-sm font-medium" style="color: var(--status-review)">{{ $t('home.securityScan.issues', { count: securityTotalFindings }) }}</span>
        </div>
        <router-link to="/security" class="btn btn-sm btn-outline max-sm:min-h-11" data-test="home-security-scan-link">{{ $t('home.securityScan.openScan') }}</router-link>
      </div>
    </div>

    <!-- 7. Token savings: the headline claim (F23, #1046) and the breakdown that
         derives it. It is a PER-REQUEST structural estimate over the current
         tool catalog, not a running total, and says so. -->
    <section v-if="tokenSavingsData" class="space-y-3" aria-labelledby="home-token-savings-title" data-test="dashboard-token-savings-section">
      <div class="flex flex-wrap items-center gap-3">
        <h2 id="home-token-savings-title" class="font-bold">{{ $t('home.tokenSavings.title') }}</h2>
        <button
          v-if="tokenSavingsData.saved_tokens_percentage > 0"
          type="button"
          data-test="dashboard-token-savings-chip"
          class="btn btn-sm btn-outline gap-2 max-sm:min-h-11"
          :title="tokensSavedExplainer"
          @click="openTokenSavingsDetails"
        >
          <span class="font-bold">{{ tokenSavingsData.saved_tokens_percentage >= 99.995 ? '99.99' : tokenSavingsData.saved_tokens_percentage >= 10 ? tokenSavingsData.saved_tokens_percentage.toFixed(1) : tokenSavingsData.saved_tokens_percentage.toFixed(0) }}%</span>
          <span class="font-normal">{{ $t('home.tokenSavings.smallerContext') }}</span>
          <span
            v-if="tokenSavingsData.estimated"
            class="badge badge-ghost badge-sm"
            data-test="dashboard-token-savings-estimate"
            :title="TOKEN_ESTIMATE_TITLE"
          >{{ $t('home.tokenSavings.estimate') }}</span>
        </button>
      </div>
    <!-- Token Savings Collapsible Detail — where the headline chip lands. -->
    <div
      ref="tokenSavingsDetails"
      data-test="dashboard-token-savings-details"
      class="collapse collapse-arrow bg-base-100 border" style="border-color: var(--ds-border)"
    >
      <input type="checkbox" v-model="tokenDetailsOpen" :aria-label="$t('home.tokenSavings.showDetailsAria')" />
      <div class="collapse-title font-medium flex items-center gap-3">
        {{ $t('home.tokenSavings.detailsTitle') }}
        <span class="badge badge-ghost badge-sm ml-auto" data-test="dashboard-token-savings-saved-badge">{{ tokenSavingsData.estimated ? $t('home.tokenSavings.savedEstimate', { amount: formatNumber(tokenSavingsData.saved_tokens) }) : $t('home.tokenSavings.saved', { amount: formatNumber(tokenSavingsData.saved_tokens) }) }}</span>
      </div>
      <div class="collapse-content">
        <div class="grid grid-cols-1 lg:grid-cols-2 gap-6 pt-2">
          <!-- Token Savings Stats -->
          <div>
            <div class="grid grid-cols-3 gap-4">
              <div :title="tokensSavedExplainer">
                <div class="text-sm opacity-60">{{ $t('home.tokenSavings.tokensSavedPerRequest') }}</div>
                <div class="text-2xl font-bold">
                  {{ formatNumber(tokenSavingsData.saved_tokens) }}
                  <span
                    v-if="tokenSavingsData.estimated"
                    class="badge badge-ghost badge-sm align-middle"
                    data-test="dashboard-token-savings-details-estimate"
                    :title="TOKEN_ESTIMATE_TITLE"
                  >{{ $t('home.tokenSavings.estimate') }}</span>
                </div>
                <div class="text-xs opacity-60">{{ $t('home.tokenSavings.reduction', { percent: tokenSavingsData.saved_tokens_percentage.toFixed(1) }) }}</div>
              </div>
              <div>
                <div class="text-sm opacity-60">{{ $t('home.tokenSavings.fullToolList') }}</div>
                <div class="text-xl font-bold">{{ formatNumber(tokenSavingsData.total_server_tool_list_size) }}</div>
                <div class="text-xs opacity-60">{{ $t('home.tokenSavings.allServers') }}</div>
              </div>
              <div>
                <div class="text-sm opacity-60">{{ $t('home.tokenSavings.typicalQuery') }}</div>
                <div class="text-xl font-bold">{{ formatNumber(tokenSavingsData.average_query_result_size) }}</div>
                <div class="text-xs opacity-60">{{ $t('home.tokenSavings.bm25Result') }}</div>
              </div>
            </div>
          </div>

          <!-- Token Distribution Chart -->
          <div>
            <div class="flex items-center justify-center">
              <div class="w-48 h-48">
                <TokenPieChart v-if="pieChartSegments.length > 0" :data="pieChartSegments" />
              </div>
            </div>
            <div class="mt-3 space-y-1.5 max-h-32 overflow-y-auto">
              <div
                v-for="(segment, index) in pieChartSegments"
                :key="index"
                class="flex items-center justify-between text-sm"
              >
                <div class="flex items-center space-x-2 min-w-0">
                  <div class="w-2.5 h-2.5 rounded shrink-0" :style="{ backgroundColor: segment.color }"></div>
                  <span class="truncate text-xs">{{ segment.name }}</span>
                </div>
                <div class="flex items-center space-x-2 shrink-0">
                  <span class="font-mono text-xs">{{ formatNumber(segment.value) }}</span>
                  <span class="text-xs text-base-content/60">({{ segment.percentage.toFixed(1) }}%)</span>
                </div>
              </div>
            </div>
          </div>
        </div>
      </div>
    </div>
    </section>

    <!-- 8. Topology: collapsed by default, remembers its state. Opens in place
         with everything it had when it led the page. Its six buttons are the
         shortcut row and the security scan summary above. -->
    <section class="space-y-3" data-test="home-topology">
      <button
        type="button"
        class="btn btn-sm btn-outline gap-2 max-sm:min-h-11"
        :aria-expanded="topologyOpen ? 'true' : 'false'"
        aria-controls="home-topology-body"
        data-test="home-topology-toggle"
        @click="toggleTopology"
      >
        <UiIcon name="chevronDown" class="w-4 h-4 transition-transform" :class="topologyOpen ? '' : '-rotate-90'" />
        {{ $t('home.topology.toggle') }}
      </button>
      <div v-if="topologyOpen" id="home-topology-body" data-test="home-topology-body" class="space-y-6">
        <div class="grid grid-cols-1 lg:grid-cols-[280px_1fr_280px] gap-0 relative">
      <!-- Left Column: AI Agents / Clients -->
      <div class="flex flex-col justify-center items-center lg:items-end space-y-3 py-6 lg:pr-0">
        <h3 class="text-xs font-bold uppercase tracking-widest text-base-content/60 mb-1 w-full max-w-[260px] text-center lg:text-right">{{ $t('home.topology.aiAgents') }}</h3>

        <!-- Single big clients box. Audit F10: "Connected" is now the same fact
             /sessions shows — a live MCP session — instead of a flag the
             content-read-free connect listing can never set. Each live client
             links to its session row. -->
        <div class="card card-compact bg-base-100 shadow-sm border border-base-300 w-full max-w-[260px]" data-test="dashboard-agents-box">
          <div class="card-body py-3 px-4">
            <div v-if="liveClients.length > 0" class="mb-1">
              <div class="flex items-center gap-2 mb-1">
                <div class="w-2.5 h-2.5 rounded-full bg-success shrink-0"></div>
                <span class="text-xs font-bold uppercase tracking-wide text-base-content/60">{{ $t('home.topology.connected') }}</span>
              </div>
              <router-link
                v-for="client in liveClients"
                :key="client.name"
                to="/sessions"
                class="flex items-baseline justify-between gap-2 text-sm link link-hover"
                :data-test="`dashboard-live-client-${client.name}`"
              >
                <span class="font-medium truncate">{{ client.name }}</span>
                <span class="text-xs text-base-content/60 shrink-0" data-test="dashboard-live-client-age">{{ formatRelativeTime(client.lastActivity) }}</span>
              </router-link>
            </div>
            <div v-if="availableClientNames.length > 0">
              <div class="text-xs text-base-content/60 mt-1" data-test="dashboard-available-clients">
                {{ $t('home.topology.available', { names: availableClientNames.join(', ') }) }}
              </div>
            </div>
            <div v-if="liveClients.length === 0 && availableClientNames.length === 0" class="text-sm text-base-content/60 text-center py-2">
              {{ $t('home.topology.noClients') }}
            </div>
          </div>
        </div>
      </div>

      <!-- Center Column: MCPProxy Hub -->
      <div class="flex flex-col items-center justify-center relative py-6">
        <!-- Connection lines: one fat horizontal line each side, big green running dot -->
        <svg class="absolute inset-0 w-full h-full pointer-events-none hidden lg:block overflow-visible" preserveAspectRatio="none">
          <!-- Left fat line (clients → hub) -->
          <line x1="0" y1="50%" x2="42%" y2="50%" stroke="var(--color-success)" stroke-width="4" stroke-opacity="0.25" />
          <!-- Right fat line (hub → servers) -->
          <line x1="58%" y1="50%" x2="100%" y2="50%" stroke="var(--color-success)" stroke-width="4" stroke-opacity="0.25" />

          <!-- Green dots travel once every 20s cycle, 4 dots total -->
          <!-- Left dot 1: clients → hub -->
          <circle r="7" fill="var(--color-success)" opacity="0">
            <animate attributeName="cx" values="0%;0%;42%;42%" keyTimes="0;0.05;0.15;1" dur="20s" repeatCount="indefinite" />
            <animate attributeName="cy" values="50%;50%;50%;50%" dur="20s" repeatCount="indefinite" />
            <animate attributeName="opacity" values="0;0.9;0.9;0;0" keyTimes="0;0.05;0.13;0.15;1" dur="20s" repeatCount="indefinite" />
          </circle>
          <!-- Left dot 2: clients → hub, staggered -->
          <circle r="6" fill="var(--color-success)" opacity="0">
            <animate attributeName="cx" values="0%;0%;42%;42%" keyTimes="0;0.1;0.2;1" dur="20s" repeatCount="indefinite" />
            <animate attributeName="cy" values="50%;50%;50%;50%" dur="20s" repeatCount="indefinite" />
            <animate attributeName="opacity" values="0;0.7;0.7;0;0" keyTimes="0;0.1;0.18;0.2;1" dur="20s" repeatCount="indefinite" />
          </circle>

          <!-- Right dot 1: servers → hub -->
          <circle r="7" fill="var(--color-success)" opacity="0">
            <animate attributeName="cx" values="100%;100%;58%;58%" keyTimes="0;0.07;0.17;1" dur="20s" repeatCount="indefinite" />
            <animate attributeName="cy" values="50%;50%;50%;50%" dur="20s" repeatCount="indefinite" />
            <animate attributeName="opacity" values="0;0.9;0.9;0;0" keyTimes="0;0.07;0.15;0.17;1" dur="20s" repeatCount="indefinite" />
          </circle>
          <!-- Right dot 2: servers → hub, staggered -->
          <circle r="6" fill="var(--color-success)" opacity="0">
            <animate attributeName="cx" values="100%;100%;58%;58%" keyTimes="0;0.12;0.22;1" dur="20s" repeatCount="indefinite" />
            <animate attributeName="cy" values="50%;50%;50%;50%" dur="20s" repeatCount="indefinite" />
            <animate attributeName="opacity" values="0;0.7;0.7;0;0" keyTimes="0;0.12;0.2;0.22;1" dur="20s" repeatCount="indefinite" />
          </circle>

          <!-- Static green dots at hub connection points -->
          <circle cx="42%" cy="50%" r="5" fill="var(--color-success)" opacity="0.7" />
          <circle cx="58%" cy="50%" r="5" fill="var(--color-success)" opacity="0.7" />
        </svg>

        <!-- Logo Hub -->
        <div class="relative z-10">
          <div class="w-36 h-36 flex items-center justify-center transition-all duration-500"
            :class="systemStore.isRunning ? 'hub-glow' : ''">
            <img :src="logoSvg" alt="MCPProxy" data-i18n-ignore class="w-28 h-28" />
          </div>
          <div class="text-center mt-1 select-none">
            <div class="text-xs font-bold uppercase tracking-wider" :class="systemStore.isRunning ? 'text-primary' : 'text-base-content/60'" data-i18n-ignore>
              MCPProxy
            </div>
            <!-- Audit F06: hidden until a status has arrived. `isRunning`
                 falls back to false while `status` is null, which labelled a
                 running proxy "stopped" in error red behind the auth modal.
                 Same gate as the Docker/quarantine rows below. -->
            <div v-if="systemStore.status !== null" class="text-xs font-medium" :class="systemStore.isRunning ? 'text-success' : 'text-error'"
                 data-test="overview-proxy-state">
              {{ systemStore.isRunning ? $t('home.topology.active') : $t('home.topology.stopped') }}
            </div>
            <div v-if="uptime" class="text-xs text-base-content/60">{{ uptime }}</div>
          </div>
        </div>

        <!-- Security Status -->
        <div class="z-10 w-full max-w-[300px] space-y-2 mt-4">
          <!-- Docker Isolation (hidden until status has been fetched to avoid
               flashing a false "disabled" state on initial page load) -->
          <div v-if="dockerStatus" class="flex items-center gap-2 text-xs px-3 py-2 rounded border"
               :style="cueStyle(dockerStatus.available)" data-test="home-cue-docker">
            <svg class="w-4 h-4 shrink-0" fill="none" stroke="currentColor" viewBox="0 0 24 24">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2"
                    d="M20 7l-8-4-8 4m16 0l-8 4m8-4v10l-8 4m0-10L4 7m8 4v10M4 7v10l8 4" />
            </svg>
            <span v-if="dockerStatus.available" class="font-medium">{{ $t('home.topology.dockerActive') }}</span>
            <span v-else class="font-medium">{{ $t('home.topology.dockerDisabled') }}</span>
          </div>

          <!-- Quarantine (hidden until config fetch completes) -->
          <div v-if="quarantineEnabled !== null" class="flex items-center gap-2 text-xs px-3 py-2 rounded border"
               :style="cueStyle(quarantineEnabled)" data-test="home-cue-quarantine">
            <svg class="w-4 h-4 shrink-0" fill="none" stroke="currentColor" viewBox="0 0 24 24">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2"
                    d="M9 12l2 2 4-4m5.618-4.016A11.955 11.955 0 0112 2.944a11.955 11.955 0 01-8.618 3.04A12.02 12.02 0 003 9c0 5.591 3.824 10.29 9 11.622 5.176-1.332 9-6.03 9-11.622 0-1.042-.133-2.052-.382-3.016z" />
            </svg>
            <span v-if="quarantineEnabled" class="font-medium">{{ $t('home.topology.quarantineActive') }}</span>
            <span v-else class="font-medium">{{ $t('home.topology.quarantineDisabled') }}</span>
          </div>

          <!-- Activity Log link -->
          <router-link to="/activity" class="flex items-center gap-2 text-xs px-3 py-2 min-h-11 rounded border hover:bg-base-200 transition-colors" style="border-color: var(--ds-border)" data-test="home-topology-activity-link">
            <svg class="w-4 h-4 shrink-0 opacity-60" fill="none" stroke="currentColor" viewBox="0 0 24 24">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M15 12a3 3 0 11-6 0 3 3 0 016 0z" />
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M2.458 12C3.732 7.943 7.523 5 12 5c4.478 0 8.268 2.943 9.542 7-1.274 4.057-5.064 7-9.542 7-4.477 0-8.268-2.943-9.542-7z" />
            </svg>
            <span class="font-medium">{{ $t('home.topology.activityLog') }}</span>
          </router-link>
        </div>
      </div>

      <!-- Right Column: Upstream Servers -->
      <div class="flex flex-col justify-center items-center lg:items-start space-y-3 py-6 lg:pl-4">
        <h3 class="text-xs font-bold uppercase tracking-widest text-base-content/60 mb-1 w-full max-w-[240px] text-center lg:text-left">{{ $t('home.topology.upstreamServers') }}</h3>

        <!-- Connected servers card -->
        <router-link to="/servers" class="card card-compact bg-base-100 shadow-sm border border-base-300 w-full max-w-[240px] hover:shadow-md transition-shadow">
          <div class="card-body py-3 px-4">
            <div class="flex items-center gap-2">
              <div class="w-2.5 h-2.5 rounded-full bg-success shrink-0"></div>
              <!-- Audit F06: `servers` starts empty, so an unfetched list read
                   as a confident "0 connected / 0 tools available". `loaded` is
                   set in the single applyServerList funnel, which both the
                   fetch and the SSE path go through. -->
              <span class="text-2xl font-bold leading-none" data-test="overview-connected-count">{{ serversStore.loaded ? serversStore.serverCount.connected : '—' }}</span>
              <span class="text-sm opacity-60">{{ $t('home.topology.connectedLower') }}</span>
            </div>
            <div class="text-sm mt-1">
              <span class="font-bold" data-test="overview-tool-count">{{ serversStore.loaded ? serversStore.totalTools : '—' }}</span>
              <span class="opacity-60"> {{ $t('home.topology.toolsAvailable') }}</span>
            </div>
            <div
              v-if="disabledCount > 0"
              class="text-xs text-base-content/60 mt-0.5"
            >
              {{ $t('home.topology.disabled', { count: disabledCount }) }}
            </div>
          </div>
        </router-link>

        <!-- Quarantine card -->
        <router-link
          v-if="serversStore.serverCount.quarantined > 0"
          to="/servers"
          class="card card-compact border w-full max-w-[240px] hover:shadow-md transition-shadow"
          style="background: var(--status-review-soft); color: var(--status-review); border-color: var(--status-review)"
          data-test="home-quarantine-card"
        >
          <div class="card-body py-3 px-4">
            <div class="flex items-center gap-2">
              <svg class="w-4 h-4 shrink-0" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 15v2m-6 4h12a2 2 0 002-2v-6a2 2 0 00-2-2H6a2 2 0 00-2 2v6a2 2 0 002 2zm10-10V7a4 4 0 00-8 0v4h8z" />
              </svg>
              <span class="text-lg font-bold leading-none">{{ serversStore.serverCount.quarantined }}</span>
              <span class="text-sm">{{ $t('home.topology.inQuarantine') }}</span>
            </div>
          </div>
        </router-link>

      </div>
        </div>
      </div>
    </section>

    <!-- CLI and agent hints: the last panel, outside the collapsed topology. -->
    <CollapsibleHintsPanel :hints="dashboardHints" />

    <!-- Modals -->
    <OnboardingWizard :show="onboardingStore.wizardOpen" @close="onboardingStore.closeWizard" />
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, ref, watch, onMounted, onUnmounted } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRouter } from 'vue-router'
import { useServersStore } from '@/stores/servers'
import { useSystemStore } from '@/stores/system'
import { useAuthStore } from '@/stores/auth'
import { useAttentionStore } from '@/stores/attention'
import { useSecurityScannerStatus, refreshSecurityScannerStatus } from '@/composables/useSecurityScannerStatus'
import api from '@/services/api'
import logoSvg from '@/assets/logo.svg'
import CollapsibleHintsPanel from '@/components/CollapsibleHintsPanel.vue'
import TelemetryBanner from '@/components/TelemetryBanner.vue'
import UpdateBanner from '@/components/UpdateBanner.vue'
import PolicyMigrationNotice from '@/components/policy/PolicyMigrationNotice.vue'
import type { PolicyHealth } from '@/types/policy'
import TokenPieChart from '@/components/TokenPieChart.vue'
import OnboardingWizard from '@/components/OnboardingWizard.vue'
import AttentionList from '@/components/AttentionList.vue'
import UsageSummaryStrip from '@/components/UsageSummaryStrip.vue'
import RecentActivity from '@/components/RecentActivity.vue'
import UiIcon from '@/components/UiIcon.vue'
import { usableToolCount } from '@/utils/fleetCounts'
import { routingModeMeta } from '@/utils/routingMode'
import { useOnboardingStore } from '@/stores/onboarding'
import type { Hint } from '@/components/CollapsibleHintsPanel.vue'
import type { ClientStatus } from '@/types'
import { liveClientsFromSessions } from '@/utils/sessionLabel'
import { formatRelativeTime } from '@/utils/activity'
import { formatSignatureBundle } from '@/utils/signatureBundle'

const serversStore = useServersStore()
const systemStore = useSystemStore()
const onboardingStore = useOnboardingStore()
const authStore = useAuthStore()
const attentionStore = useAttentionStore()

const router = useRouter()
const { t, locale } = useI18n()


// Auto-refresh interval
let refreshInterval: ReturnType<typeof setInterval> | null = null

// --- Client statuses ---
const clientStatuses = ref<ClientStatus[]>([])

// Audit F10: "Connected" means a live MCP session, the same fact /sessions and
// the macOS tray render. `ClientStatus.connected` cannot be used here — the
// stat-only connect listing leaves it false for every client by design.
const liveClients = computed(() => liveClientsFromSessions(recentSessions.value))

// Everything else installed on this machine that COULD be connected. A client
// currently holding a live session is not repeated here.
const availableClientNames = computed(() => {
  const live = new Set(liveClients.value.map(c => c.name))
  return clientStatuses.value
    .filter(c => c.supported && c.exists)
    .map(c => c.name)
    .filter(name => !live.has(name))
})

const loadClientStatuses = async () => {
  // Spec 107 FR-041 / T088: /connect is admin-only (client-config content
  // read across the whole fleet host) — a tenant principal never has a
  // client-connect surface to project this onto.
  if (authStore.principalKind === 'tenant') return
  try {
    const response = await api.getConnectStatus()
    if (response.success && response.data) {
      clientStatuses.value = Array.isArray(response.data) ? response.data : []
    }
  } catch {
    // Connect endpoint may not exist yet - graceful degradation
  }
}

// --- Security status ---
const dockerStatus = ref<{available: boolean, version?: string} | null>(null)
// quarantineEnabled is null until the config fetch completes so the template
// can skip rendering the "Quarantine disabled" warning on initial load. A
// plain `false` default would briefly display the warning before data arrives.
const quarantineEnabled = ref<boolean | null>(null)

// Security scanner totals for the "Security Scan" dashboard chip (F-12).
// We reuse the shared composable so we don't double-fetch /security/overview.
const {
  totalFindings: securityTotalFindings,
  totalScans: securityTotalScans,
  loaded: securityScannerLoaded,
  signatureBundle: securitySignatureBundle,
} = useSecurityScannerStatus()

// Spec 101 FR-020: non-null only while signature coverage is degraded.
const bundleDegraded = computed(() =>
  authStore.principalKind === 'tenant'
    ? null
    : formatSignatureBundle(securitySignatureBundle?.value)?.degraded ?? null
)

const loadSecurityStatus = async () => {
  // Spec 107 FR-041 / T088: /docker/status and /config are admin-only core
  // doors — a tenant principal's dashboard has no docker/quarantine chip to
  // fill in.
  if (authStore.principalKind === 'tenant') return
  try {
    // Docker status from dedicated endpoint. The badge reads "active" only when
    // Docker isolation is genuinely in effect: the user enabled it AND a real
    // Docker daemon is reachable. docker_available now reflects a genuine daemon
    // probe (MCP-2478) — we must NOT fake it from connected stdio servers, which
    // do not imply isolation is on.
    const dockerResponse = await api.getDockerStatus()
    if (dockerResponse.success && dockerResponse.data) {
      const daemonAvailable = dockerResponse.data.docker_available ?? false
      const isolationEnabled = dockerResponse.data.isolation_enabled ?? false
      dockerStatus.value = { available: daemonAvailable && isolationEnabled }
    }
  } catch {
    // Docker endpoint may not exist - treat as unavailable
    dockerStatus.value = { available: false }
  }

  try {
    // Quarantine status from config endpoint
    const configResponse = await api.getConfig()
    if (configResponse.success && configResponse.data) {
      const cfg = configResponse.data.config
      // quarantine_enabled defaults to true when omitted (nil)
      quarantineEnabled.value = cfg?.quarantine_enabled ?? true
    }
  } catch {
    // Fallback: assume enabled (safe default)
    quarantineEnabled.value = true
  }
}

// --- Uptime ---
// Track when we first saw the server running via SSE
const serverFirstSeen = ref<number>(0)

watch(() => systemStore.isRunning, (running: boolean) => {
  if (running && !serverFirstSeen.value) {
    serverFirstSeen.value = Date.now()
  }
}, { immediate: true })

// Audit F36: uptime used to be measured from the moment THIS PAGE first saw the
// core running, so every reload reset it and the hub read "just started"
// indefinitely — a stuck state, not a fact. The core now reports its own
// start time (`started_at` on /status and every SSE status frame); the
// page-local first-seen fallback is kept only for older cores that omit it.
const uptime = computed(() => {
  if (!systemStore.isRunning) return ''

  const startedAt = systemStore.status?.started_at
  if (startedAt && startedAt > 0) {
    return formatUptime(Math.floor(Date.now() / 1000) - startedAt)
  }

  if (serverFirstSeen.value) {
    return formatUptime(Math.floor((Date.now() - serverFirstSeen.value) / 1000))
  }

  return t('home.topology.uptime.online')
})

function formatUptime(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds < 0) return t('home.topology.uptime.online')
  if (seconds < 60) return t('home.topology.uptime.seconds', { total: Math.max(seconds, 1) })
  if (seconds < 3600) return t('home.topology.uptime.minutes', { total: Math.floor(seconds / 60) })
  if (seconds < 86400) return t('home.topology.uptime.hours', { total: Math.floor(seconds / 3600) })
  return t('home.topology.uptime.days', { total: Math.floor(seconds / 86400) })
}

// --- Recent Sessions ---
const recentSessions = ref<any[]>([])

const loadSessions = async () => {
  // Spec 107 FR-041 / T088: /sessions is an admin-only core door (fleet-wide
  // MCP session list).
  if (authStore.principalKind === 'tenant') return
  try {
    // status=active + a roomier limit (audit F10): an unfiltered top-5 can be
    // filled entirely by closed sessions and hide every live client.
    const response = await api.getSessions(25, 'active')
    if (response.success && response.data) {
      recentSessions.value = response.data.sessions || []
    }
  } catch {
    // Silently fail
  }
}

// --- Token Savings ---
const tokenSavingsData = ref<any>(null)

const loadTokenSavings = async () => {
  // Spec 107 FR-041 / T088: /stats/tokens is an admin-only core door
  // (fleet-wide token-savings aggregate).
  if (authStore.principalKind === 'tenant') return
  try {
    const response = await api.getTokenStats()
    if (response.success && response.data) {
      tokenSavingsData.value = response.data
    }
  } catch {
    // Silently fail
  }
}

// --- Token savings: the headline claim, and the panel that derives it --------
//
// F23 (#1046). The figure is a STRUCTURAL estimate over the current tool
// catalog, not a running total of savings realised so far — which is why it does
// not move when calls are made. That was invisible: no tooltip, no window, no
// drill-down. The chip now carries this text and opens the breakdown below.
const tokensSavedExplainer = t('home.tokenSavings.explainer')

// Same wording as Usage.vue and the macOS Home. Kept local because hoisting it
// into a shared constant touches Usage.vue (follow-up).
const TOKEN_ESTIMATE_TITLE = t('home.tokenSavings.estimateTitle')

const tokenDetailsOpen = ref(false)
const tokenSavingsDetails = ref<HTMLElement | null>(null)

const openTokenSavingsDetails = () => {
  tokenDetailsOpen.value = true
  // Let the collapse expand before scrolling, or the target moves under us.
  nextTick(() => {
    tokenSavingsDetails.value?.scrollIntoView?.({ behavior: 'smooth', block: 'center' })
  })
}

// --- Fresh instance (no server configured) ---
//
// "All clear" with zero servers is false reassurance, so the getting-started
// card takes its place. The trigger is "no server configured" alone; the client
// state is a checklist step. Any attention item wins, and nothing renders until
// both the server list and the attention list have loaded.
const showGettingStarted = computed(
  () =>
    authStore.principalKind !== 'tenant' &&
    serversStore.loaded &&
    serversStore.serverCount.total === 0 &&
    attentionStore.loaded &&
    attentionStore.count === 0
)

// While the server count is still unknown an empty attention list would flash
// "All clear" only to be replaced by the card, so hold the list back. A failed
// server fetch does not hold it back forever.
const holdAllClear = computed(
  () =>
    authStore.principalKind !== 'tenant' &&
    attentionStore.loaded &&
    attentionStore.count === 0 &&
    !serversStore.loaded &&
    !serversStore.loading.error
)

// Usage strip and recent activity wait until both lists are known, so a fresh
// instance never flashes them before the Get started card replaces them.
const showOverview = computed(
  () =>
    authStore.principalKind !== 'tenant' &&
    attentionStore.loaded &&
    serversStore.loaded &&
    !showGettingStarted.value
)

// Usable tools: tools on servers whose health says they are usable (moved from
// the header, spec 134 FR-011).
const usableTools = computed(() => usableToolCount(serversStore.servers))
// The tool noun lives in a separate span from the bold count (kept for the
// existing hooks), so the plural form is picked with CLDR rather than a
// vue-i18n pipe message that would have to repeat the number.
const usableToolsLabel = computed(() => t(`home.fleet.usableToolsLabel.${new Intl.PluralRules(locale.value).select(usableTools.value)}`))
const modeMeta = computed(() => routingModeMeta(systemStore.routingMode))
const pendingModeLabel = computed(() => routingModeMeta(systemStore.pendingRoutingMode).label)

// Protection cues: soft status tones, never solid blocks.
const cueStyle = (ok: boolean) =>
  ok
    ? 'background: var(--status-ok-soft); color: var(--status-ok); border-color: var(--status-ok)'
    : 'background: var(--status-review-soft); color: var(--status-review); border-color: var(--status-review)'

// The topology section is collapsed by default and remembers its state.
const TOPOLOGY_KEY = 'mcpproxy.home.topology'
function readTopologyOpen(): boolean {
  try {
    return localStorage.getItem(TOPOLOGY_KEY) === 'open'
  } catch {
    return false
  }
}
const topologyOpen = ref(readTopologyOpen())
function toggleTopology() {
  topologyOpen.value = !topologyOpen.value
  try {
    localStorage.setItem(TOPOLOGY_KEY, topologyOpen.value ? 'open' : 'closed')
  } catch {
    // Storage may be unavailable; the section still opens for this visit.
  }
}

const clientConnected = computed(() => onboardingStore.hasConnectedClient || liveClients.value.length > 0)

// --- Disabled server count ---
//
// Disabled and quarantined must be MUTUALLY EXCLUSIVE here (audit finding F27,
// #1046): the rail shows both, and a server that is both was counted twice,
// reading as two problems needing two decisions. The old formula
// (total − connected − quarantined) was wrong in the other direction too — an
// ENABLED server that simply cannot connect was reported as "disabled", which
// hides the actual fault behind an administrative word. Ask the question
// directly instead: switched off, and not already spoken for by quarantine.
const disabledCount = computed(() => serversStore.serverCount.disabled)


// --- Formatters ---
const formatNumber = (num: number): string => {
  if (num >= 1000000) return `${(num / 1000000).toFixed(1)}M`
  if (num >= 1000) return `${(num / 1000).toFixed(1)}K`
  return num.toString()
}

// --- Pie chart ---
const pieChartColors = [
  '#3b82f6', '#10b981', '#f59e0b', '#ec4899', '#8b5cf6',
  '#06b6d4', '#ef4444', '#14b8a6', '#f97316', '#a855f7',
  '#6366f1', '#84cc16', '#f43f5e', '#0ea5e9', '#22c55e', '#eab308',
]

const pieChartSegments = computed(() => {
  if (!tokenSavingsData.value?.per_server_tool_list_sizes) return []

  const sizes = tokenSavingsData.value.per_server_tool_list_sizes
  const entries = Object.entries(sizes).sort((a, b) => (b[1] as number) - (a[1] as number))
  const total = entries.reduce((sum, [, value]) => sum + (value as number), 0)

  let offset = 0
  return entries.map(([name, value], index) => {
    const numValue = value as number
    const percentage = total > 0 ? (numValue / total) * 100 : 0
    const segment = {
      name,
      value: numValue,
      percentage,
      offset,
      color: pieChartColors[index % pieChartColors.length],
    }
    offset += percentage
    return segment
  })
})

// --- Dashboard hints ---
const dashboardHints = computed<Hint[]>(() => {
  const hints: Hint[] = []

  hints.push({
    icon: 'lightbulb',
    title: t('home.hints.cli.title'),
    description: t('home.hints.cli.description'),
    sections: [
      {
        title: t('home.hints.cli.viewAllServers'),
        codeBlock: {
          language: 'bash',
          code: `# List all upstream servers\nmcpproxy upstream list`,
        },
      },
      {
        title: t('home.hints.cli.searchTools'),
        codeBlock: {
          language: 'bash',
          code: `# Search across all server tools\nmcpproxy tools search "your query"\n\n# List tools from specific server\nmcpproxy tools list --server=server-name`,
        },
      },
      {
        title: t('home.hints.cli.connectClients'),
        codeBlock: {
          language: 'bash',
          code: `# Register MCPProxy in Claude Desktop\nmcpproxy connect claude-desktop\n\n# List all detected clients\nmcpproxy connect --list`,
        },
      },
    ],
  })

  hints.push({
    icon: 'bot',
    title: t('home.hints.agents.title'),
    description: t('home.hints.agents.description'),
    sections: [
      {
        title: t('home.hints.agents.promptsTitle'),
        list: [
          t('home.hints.agents.prompt1'),
          t('home.hints.agents.prompt2'),
          t('home.hints.agents.prompt3'),
          t('home.hints.agents.prompt4'),
        ],
      },
      {
        title: t('home.hints.agents.claudeTitle'),
        text: t('home.hints.agents.claudeText'),
        codeBlock: {
          language: 'json',
          code: `{
  "mcpServers": {
    "mcpproxy": {
      "command": "mcpproxy",
      "args": ["serve"],
      "env": {}
    }
  }
}`,
        },
      },
    ],
  })

  return hints
})

// Policy health, for the one-time migration notice. Administrators only: any
// refusal (a scoped session) just means there is no notice to show.
const policyHealth = ref<PolicyHealth | null>(null)
async function loadPolicyHealth() {
  if (authStore.principalKind === 'tenant') return
  try {
    policyHealth.value = (await api.getPolicy()).health
  } catch {
    policyHealth.value = null
  }
}

// --- Lifecycle ---
onMounted(() => {
  void loadPolicyHealth()
  loadClientStatuses()
  loadTokenSavings()
  loadSessions()
  loadSecurityStatus()
  attentionStore.fetchAttention()
  // Populate security scanner totals for the Security Scan chip (F-12).
  // Spec 107 FR-041 / cross-review round 2, chunk 4 P1: /security/overview
  // is an admin-only core door (named must-refuse, rest-endpoints.md §8) —
  // unlike its five sibling loaders above, this call had no
  // `principalKind === 'tenant'` guard, so a tenant drew a 403 here on every
  // mount and every 30s refresh.
  if (authStore.principalKind !== 'tenant') {
    void refreshSecurityScannerStatus()
  }
  serversStore.fetchServers()

  // Auto-refresh every 30 seconds
  refreshInterval = setInterval(() => {
    loadClientStatuses()
    loadTokenSavings()
    loadSessions()
    loadSecurityStatus()
    if (authStore.principalKind !== 'tenant') {
      void refreshSecurityScannerStatus()
    }
    // Review finding F2: a transient GET /attention failure (on mount, or a
    // fetch whose ticket loses a race to a newer-but-failed one) otherwise
    // left `attentionStore.loaded` false forever — the Home list, header
    // pill and sidebar badge all stay blank with no visible error and no
    // recovery short of an unrelated SSE event or a route remount. Silent so
    // a routine background retry never flashes a loading state.
    attentionStore.fetchAttention(true)
  }, 30000)

  systemStore.connectEventSource()

  // Adaptive onboarding wizard (Spec 046): auto-show on first Web UI load
  // when the user has not yet engaged with the wizard and at least one
  // predicate (any client connected? any server configured?) is false.
  onboardingStore.fetchState().then((state) => {
    if (state?.should_show_wizard) {
      onboardingStore.openWizard()
    }
  })
})

onUnmounted(() => {
  if (refreshInterval) {
    clearInterval(refreshInterval)
    refreshInterval = null
  }
})
</script>

<style scoped>
/* Hub glow animation when MCPProxy is active — uses drop-shadow to follow the logo shape */
@keyframes hubGlow {
  0%, 100% {
    filter: drop-shadow(0 4px 8px color-mix(in oklch, var(--color-primary) 15%, transparent)) drop-shadow(0 2px 4px color-mix(in oklch, var(--color-primary) 10%, transparent));
  }
  50% {
    filter: drop-shadow(0 6px 16px color-mix(in oklch, var(--color-primary) 30%, transparent)) drop-shadow(0 3px 8px color-mix(in oklch, var(--color-primary) 15%, transparent));
  }
}

.hub-glow {
  animation: hubGlow 3s ease-in-out infinite;
}
</style>
