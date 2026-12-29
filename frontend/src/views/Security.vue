<template>
  <div class="space-y-6">
    <!-- Page Header -->
    <div class="flex justify-between items-center">
      <div>
        <h1 class="text-3xl font-bold">{{ $t('security.view.title') }}</h1>
        <p class="text-base-content/70 mt-1">{{ $t('security.view.subtitle') }}</p>
      </div>
      <div class="flex gap-2">
        <!-- The offline baseline scanner is built in and always runs, so this
             action is never gated on Docker or on an installed deep scanner
             (mirrors the per-server Scan Now button, spec 088 FR-016). -->
        <div class="tooltip" :data-tip="scanAllTooltip(overview?.docker_available)">
          <button
            @click="startScanAll"
            :disabled="loading || scanAllRunning"
            class="btn btn-primary"
            data-test="scan-all-button"
          >
            <span v-if="scanAllRunning" class="loading loading-spinner loading-sm"></span>
            {{ scanAllRunning ? $t('security.view.scanning') : $t('security.view.scanAll') }}
          </button>
        </div>
        <button @click="refresh" :disabled="loading" class="btn btn-outline">
          <span v-if="loading" class="loading loading-spinner loading-sm"></span>
          {{ loading ? $t('security.view.refreshing') : $t('common.actions.refresh') }}
        </button>
      </div>
    </div>

    <!-- Deep scan is the master switch for every Docker scanner below (Spec
         077 US3). It is controllable HERE, not only in Settings: this page is
         where an operator discovers that an "enabled" scanner never ran, so
         this page is where the fix has to live. Settings keeps its copy of
         the same toggle; both write the same deep-scan config field, so the
         two controls can never disagree for more than one refresh. -->
    <div class="card bg-base-100 shadow" data-test="deep-scan-card">
      <div class="card-body py-4">
        <div class="flex items-start justify-between gap-4 flex-wrap">
          <div class="min-w-0">
            <h3 class="font-semibold flex items-center gap-2">
              {{ $t('security.view.deepScan') }}
              <span class="badge badge-sm" :class="deepScanEnabled ? 'badge-success' : 'badge-ghost'" data-test="deep-scan-state">
                {{ deepScanEnabled === null ? '…' : deepScanEnabled ? $t('security.view.on') : $t('security.view.off') }}
              </span>
            </h3>
            <p class="text-sm text-base-content/70 mt-1" data-test="deep-scan-summary">
              {{ deepScanSummary(deepScanEnabled, enabledScannerCount) }}
            </p>
            <p class="text-xs text-base-content/50 mt-1">
              {{ $t('security.view.baselineNote') }}
              {{ $t('security.view.alsoIn') }} <router-link to="/settings?tab=security" class="link" data-test="deep-scan-settings-link">{{ $t('security.view.settingsAccessKeys') }}</router-link>.
            </p>
            <div v-if="deepScanEnabled && overview && overview.docker_available === false" class="alert alert-warning mt-2 py-2 text-sm" data-test="deep-scan-docker-warning">
              {{ $t('security.view.dockerDeepScanWarning') }}
            </div>
          </div>
          <label class="flex items-center gap-2 shrink-0 cursor-pointer">
            <span v-if="deepScanBusy" class="loading loading-spinner loading-xs"></span>
            <input
              type="checkbox"
              class="toggle toggle-primary"
              data-test="deep-scan-toggle"
              :checked="deepScanEnabled === true"
              :disabled="deepScanBusy || deepScanEnabled === null"
              @change="setDeepScan($event)"
            />
          </label>
        </div>
      </div>
    </div>

    <!-- Scan All Progress Card -->
    <div v-if="queueProgress && queueProgress.status !== 'idle'" class="card bg-base-100 shadow-xl">
      <div class="card-body">
        <h2 class="card-title text-lg">{{ $t('security.view.progress.title') }}</h2>
        <p class="text-sm text-base-content/70">
          <template v-if="queueProgress.skipped">{{ $t('security.view.progress.lineSkipped', { completed: queueProgress.completed || 0, total: queueProgress.total || 0, running: queueProgress.running || 0, skipped: queueProgress.skipped }) }}</template>
          <template v-else>{{ $t('security.view.progress.line', { completed: queueProgress.completed || 0, total: queueProgress.total || 0, running: queueProgress.running || 0 }) }}</template>
          <span class="ml-2 font-mono text-base-content/50">{{ scanAllElapsedStr }}</span>
        </p>

        <!-- Progress bar -->
        <div class="w-full bg-base-200 rounded-full h-4 mt-2">
          <div
            class="h-4 rounded-full transition-all duration-500"
            :class="queueProgress.status === 'cancelled' ? 'bg-warning' : 'bg-primary'"
            :style="{ width: queueProgressPercent + '%' }"
          ></div>
        </div>
        <p class="text-xs text-base-content/50 mt-1">{{ queueProgressPercent }}%</p>

        <!-- Items table -->
        <div v-if="queueProgress.items?.length" class="overflow-x-auto mt-4">
          <table class="table table-sm">
            <thead>
              <tr>
                <th>{{ $t('security.view.progress.server') }}</th>
                <th>{{ $t('security.view.progress.status') }}</th>
                <th>{{ $t('security.view.progress.error') }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="item in queueProgress.items" :key="item.server_name">
                <td class="font-mono text-sm">{{ item.server_name }}</td>
                <td>
                  <span class="badge badge-sm" :class="queueItemBadgeClass(item.status)">{{ item.status }}</span>
                </td>
                <td class="text-xs text-base-content/60">{{ item.error || item.skip_reason || '' }}</td>
              </tr>
            </tbody>
          </table>
        </div>

        <!-- Cancel button -->
        <div class="card-actions justify-end mt-2" v-if="queueProgress.status === 'running'">
          <button @click="cancelAllScans" class="btn btn-sm btn-warning btn-outline">{{ $t('security.view.progress.cancelAll') }}</button>
        </div>
        <div v-else class="text-sm text-base-content/50 mt-2">
          {{ $t('security.view.progress.batchStatus', { status: queueProgress.status }) }}
        </div>
      </div>
    </div>

    <!-- Overview Stats.
         Until the first /security/overview lands, `overview` is {} and every
         tile used to render a hard `0` — a security page stating "0 findings"
         before it has looked is worse than one that admits it is still looking
         (audit F15). Skeletons hold the layout instead. -->
    <div class="stats shadow bg-base-100 w-full" data-test="security-overview-stats">
      <template v-if="!overviewLoaded">
        <div v-for="tile in PENDING_STAT_TILES" :key="tile" class="stat" data-test="overview-stat-skeleton">
          <div class="stat-title">{{ $t(tile) }}</div>
          <div class="stat-value">
            <span class="skeleton inline-block h-8 w-12 align-middle" aria-hidden="true"></span>
            <span class="sr-only">{{ $t('security.view.stats.loading') }}</span>
          </div>
        </div>
      </template>
      <template v-else>
        <div class="stat">
          <div class="stat-title">{{ $t('security.view.stats.scannersInstalled') }}</div>
          <div class="stat-value">{{ overview.scanners_installed || 0 }}</div>
        </div>
        <div class="stat">
          <div class="stat-title">{{ $t('security.view.stats.totalScans') }}</div>
          <div class="stat-value">{{ overview.total_scans || 0 }}</div>
        </div>
        <div class="stat">
          <div class="stat-title">{{ $t('security.view.stats.activeScans') }}</div>
          <div class="stat-value" :class="overview.active_scans > 0 ? 'text-warning' : ''">{{ overview.active_scans || 0 }}</div>
        </div>
        <div class="stat">
          <div class="stat-title">{{ $t('security.view.stats.findings') }}</div>
          <div class="stat-value" :class="totalFindings > 0 ? 'text-error' : 'text-success'">{{ totalFindings }}</div>
          <div class="stat-desc" v-if="overview.findings_by_severity">
            {{ $t('security.view.stats.severity', { critical: overview.findings_by_severity.critical || 0, high: overview.findings_by_severity.high || 0 }) }}
          </div>
        </div>
      </template>
      <!-- Offline TPA signature corpus (spec 086 FR-019 / #938): which
           signatures are live, where they came from, and how fresh they are. -->
      <div v-if="signatureBundle" class="stat" data-test="signature-bundle-stat">
        <div class="stat-title">{{ signatureBundle.title }}</div>
        <div class="stat-value" :class="signatureBundle.tone">{{ signatureBundle.value }}</div>
        <div class="stat-desc truncate" :class="signatureBundle.tone" :title="signatureBundle.tooltip">
          {{ signatureBundle.detail }}
        </div>
      </div>
    </div>

    <!-- Spec 101 FR-020: degraded-coverage alert + bundle identity panel. -->
    <SignatureBundleStatus :bundle="overview?.signature_bundle" />

    <!-- Docker unavailable warning (only after overview has loaded). Scanning
         still works: only the optional deep scanners need Docker. -->
    <div v-if="overviewLoaded && overview.docker_available === false" class="alert alert-warning" data-test="docker-unavailable-alert">
      <svg class="w-5 h-5 shrink-0" fill="none" stroke="currentColor" viewBox="0 0 24 24">
        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 9v2m0 4h.01m-6.938 4h13.856c1.54 0 2.502-1.667 1.732-2.5L13.732 4c-.77-.833-1.964-.833-2.732 0L4.082 16.5c-.77.833.192 2.5 1.732 2.5z" />
      </svg>
      <span>{{ $t('security.view.docker.unavailable') }}</span>
    </div>

    <!-- Docker isolation nudge: show only when Docker is available, global
         isolation is OFF, user has at least one stdio server, and the user
         hasn't dismissed this banner before. -->
    <div v-if="showIsolationNudge" class="alert alert-info">
      <svg class="w-5 h-5 shrink-0" fill="none" stroke="currentColor" viewBox="0 0 24 24">
        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M13 16h-1v-4h-1m1-4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
      </svg>
      <div class="flex-1">
        <div class="font-bold">{{ $t('security.view.docker.isolationOff') }}</div>
        <div class="text-sm">
          {{ $t('security.view.docker.nudge', { count: stdioServerCount }) }}
        </div>
      </div>
      <div class="flex gap-2">
        <button @click="enableIsolationFromNudge" :disabled="togglingIsolation" class="btn btn-sm btn-primary">
          <span v-if="togglingIsolation" class="loading loading-spinner loading-xs"></span>
          {{ $t('security.view.docker.enable') }}
        </button>
        <a :href="DOCKER_ISOLATION_DOCS_URL" target="_blank" rel="noopener noreferrer" class="btn btn-sm btn-ghost">{{ $t('security.view.docker.learnMore') }}</a>
        <button @click="dismissIsolationNudge" class="btn btn-sm btn-ghost">{{ $t('security.view.docker.dismiss') }}</button>
      </div>
    </div>

    <!-- Docker isolation toggle card: shown whenever Docker is available.
         We don't show it when Docker is missing because the existing
         "Docker not running" alert above already covers that case. -->
    <div v-if="overviewLoaded && overview.docker_available === true" class="card bg-base-100 shadow-xl">
      <div class="card-body flex-row justify-between items-center gap-4 flex-wrap">
        <div class="flex-1 min-w-64">
          <h2 class="card-title text-lg">{{ $t('security.view.docker.isolationTitle') }}</h2>
          <p class="text-sm text-base-content/70">
            {{ $t('security.view.docker.isolationDescription') }}
          </p>
          <p class="text-xs text-base-content/50 mt-1">
            {{ $t('security.view.docker.isolated', { isolated: isolatedServerCount, count: stdioServerCount }) }}
            <a :href="DOCKER_ISOLATION_DOCS_URL" target="_blank" rel="noopener noreferrer" class="link link-hover">
              {{ $t('security.view.docker.learnMore') }}
            </a>
          </p>
        </div>
        <div class="flex items-center gap-3">
          <span v-if="togglingIsolation" class="loading loading-spinner loading-sm"></span>
          <span class="text-sm text-base-content/60">{{ isolationEnabled ? $t('security.view.docker.on') : $t('security.view.docker.off') }}</span>
          <input
            type="checkbox"
            class="toggle toggle-primary"
            :checked="isolationEnabled"
            :disabled="togglingIsolation"
            @change="onIsolationToggle"
          />
        </div>
      </div>
    </div>

    <!-- Loading (first load only, avoid collapsing page on refresh actions) -->
    <div v-if="loading && !initialized" class="text-center py-12">
      <span class="loading loading-spinner loading-lg"></span>
      <p class="mt-4">{{ $t('security.view.loadingData') }}</p>
    </div>

    <!-- Error -->
    <div v-else-if="error" class="alert alert-error">
      <div>
        <h3 class="font-bold">{{ $t('common.states.error') }}</h3>
        <div class="text-sm">{{ error }}</div>
      </div>
      <button @click="refresh" class="btn btn-sm">{{ $t('common.actions.retry') }}</button>
    </div>

    <template v-else>
      <!-- Available Scanners -->
      <div class="card bg-base-100 shadow-xl">
        <div class="card-body">
          <h2 class="card-title">{{ $t('security.view.scanners.title') }}</h2>
          <p class="text-sm text-base-content/70 mb-4">{{ $t('security.view.scanners.description') }}</p>

          <div v-if="scanners.length === 0" class="text-center py-8 text-base-content/50">
            {{ $t('security.view.scanners.none') }}
          </div>

          <div v-else class="overflow-x-auto">
            <table class="table table-zebra">
              <thead>
                <tr>
                  <th>{{ $t('security.view.scanners.scanner') }}</th>
                  <th>{{ $t('security.view.scanners.vendor') }}</th>
                  <th>{{ $t('security.view.scanners.inputs') }}</th>
                  <th>{{ $t('security.view.scanners.status') }}</th>
                  <th>{{ $t('security.view.scanners.actions') }}</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="scanner in scanners" :key="scanner.id">
                  <td>
                    <div class="font-bold">{{ scanner.name }}</div>
                    <div class="text-sm text-base-content/50">{{ scanner.description }}</div>
                  </td>
                  <td>
                    <a v-if="scanner.homepage" :href="scanner.homepage" target="_blank" rel="noopener noreferrer" class="link link-primary">
                      {{ scanner.vendor }}
                    </a>
                    <span v-else>{{ scanner.vendor }}</span>
                  </td>
                  <td>
                    <div class="flex flex-wrap gap-1">
                      <span v-for="input in scanner.inputs" :key="input" class="badge badge-sm badge-outline">{{ input }}</span>
                    </div>
                  </td>
                  <td>
                    <div class="flex flex-col gap-1">
                      <!-- The truth badge: an "enabled" scanner that the off
                           deep-scan layer will never run must not read as a
                           green "enabled" — that lie is what this page is for. -->
                      <span
                        v-if="scannerWontRun(scanner, deepScanEnabled)"
                        class="badge badge-sm badge-warning badge-outline whitespace-nowrap tooltip tooltip-right"
                        :data-tip="$t('security.view.scanners.wontRunTip')"
                        data-test="wont-run-badge"
                      >
                        {{ $t('security.view.scanners.wontRun') }}
                      </span>
                      <span v-else class="badge badge-sm gap-1" :class="statusBadgeClass(scanner.status)">
                        <span v-if="scanner.status === 'pulling'" class="loading loading-spinner loading-xs"></span>
                        {{ scannerDisplayStatus(scanner.status) }}
                      </span>
                      <!-- Error details -->
                      <span v-if="scanner.status === 'error' && scanner.error_message" class="text-xs text-error max-w-xs" :title="scanner.error_message">
                        {{ scanner.error_message }}
                      </span>
                      <!-- Pulling hint with image name -->
                      <span v-else-if="scanner.status === 'pulling'" class="text-xs text-info max-w-xs truncate font-mono" :title="scanner.image_override || scanner.docker_image">
                        {{ $t('security.view.scanners.pulling', { image: scanner.image_override || scanner.docker_image }) }}
                      </span>
                      <!-- Missing required API key hint -->
                      <span v-else-if="scannerNeedsApiKey(scanner)" class="text-xs text-warning">
                        {{ $t('security.view.scanners.apiKeyRequired') }}
                      </span>
                    </div>
                  </td>
                  <td>
                    <div class="flex gap-2 items-center">
                      <input
                        type="checkbox"
                        class="toggle toggle-sm toggle-primary"
                        :checked="scanner.status !== 'available' && scanner.status !== 'error'"
                        :disabled="installing === scanner.id || scanner.status === 'pulling'"
                        @change="toggleScanner(scanner)"
                      />
                      <span v-if="installing === scanner.id" class="loading loading-spinner loading-xs"></span>
                      <button
                        v-if="scanner.status === 'error'"
                        @click="retryScanner(scanner)"
                        :disabled="installing === scanner.id"
                        class="btn btn-sm btn-error btn-outline"
                      >
                        {{ $t('common.actions.retry') }}
                      </button>
                      <button
                        v-else-if="scannerNeedsApiKey(scanner)"
                        @click="openConfigDialog(scanner)"
                        :disabled="scanner.status === 'pulling'"
                        class="btn btn-sm btn-warning btn-outline"
                      >
                        {{ $t('security.view.scanners.setApiKey') }}
                      </button>
                      <button
                        v-else
                        @click="openConfigDialog(scanner)"
                        :disabled="scanner.status === 'pulling'"
                        class="btn btn-sm btn-outline"
                      >
                        {{ $t('security.view.scanners.configure') }}
                      </button>
                    </div>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </div>

      <!-- Scan History -->
      <div class="card bg-base-100 shadow-xl">
        <div class="card-body">
          <div>
            <h2 class="card-title">{{ $t('security.view.history.title') }}</h2>
            <p class="text-sm text-base-content/70 mb-4">{{ $t('security.view.history.subtitle') }}</p>
          </div>

          <div v-if="historyLoading && scanHistory.length === 0" class="text-center py-8">
            <span class="loading loading-spinner loading-md"></span>
            <p class="mt-2 text-sm text-base-content/50">{{ $t('security.view.history.loading') }}</p>
          </div>

          <div v-else-if="scanHistory.length === 0" class="text-center py-8 text-base-content/50">
            {{ $t('security.view.history.empty') }}
          </div>

          <div v-else class="overflow-x-auto">
            <table class="table table-zebra">
              <thead>
                <tr>
                  <th class="cursor-pointer select-none" @click="toggleSort('server_name')">
                    {{ $t('security.view.history.server') }} {{ sortIndicator('server_name') }}
                  </th>
                  <th class="cursor-pointer select-none" @click="toggleSort('started_at')">
                    {{ $t('security.view.history.date') }} {{ sortIndicator('started_at') }}
                  </th>
                  <th class="cursor-pointer select-none" @click="toggleSort('status')">
                    {{ $t('security.view.history.status') }} {{ sortIndicator('status') }}
                  </th>
                  <th class="cursor-pointer select-none" @click="toggleSort('findings_count')">
                    {{ $t('security.view.history.findings') }} {{ sortIndicator('findings_count') }}
                  </th>
                  <th></th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="scan in scanHistory" :key="scan.id">
                  <td>
                    <router-link :to="`/servers/${encodeURIComponent(scan.server_name)}`" class="link link-primary font-medium">
                      {{ scan.server_name }}
                    </router-link>
                    <div v-if="scan.pass === 2" class="text-xs text-base-content/50">{{ $t('security.view.history.pass2') }}</div>
                  </td>
                  <td>
                    <span class="tooltip" :data-tip="scan.started_at">
                      {{ timeAgo(scan.started_at) }}
                    </span>
                  </td>
                  <td>
                    <span class="badge badge-sm" :class="scanStatusBadge(scan.status)">
                      <span v-if="scan.status === 'running'" class="loading loading-spinner loading-xs mr-1"></span>
                      {{ scan.status }}
                    </span>
                  </td>
                  <td>
                    <span :class="{ 'font-bold': (scan.findings_count || 0) > 0 }">{{ scan.findings_count || 0 }}</span>
                  </td>
                  <td>
                    <router-link
                      v-if="scan.status === 'completed'"
                      :to="scanReportPath(scan.id)"
                      class="link link-primary text-sm whitespace-nowrap"
                    >
                      {{ $t('security.view.history.details') }}
                    </router-link>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>

          <!-- Pagination -->
          <div v-if="historyTotalPages > 1" class="flex justify-between items-center mt-4 pt-4 border-t border-base-300">
            <div class="text-sm text-base-content/60">
              {{ $t('security.view.history.showing', { from: (historyPage - 1) * HISTORY_PAGE_SIZE + 1, to: Math.min(historyPage * HISTORY_PAGE_SIZE, historyTotal), total: historyTotal }) }}
            </div>
            <div class="join">
              <button @click="historyPage = 1" :disabled="historyPage === 1" class="join-item btn btn-sm">&#xAB;</button>
              <button @click="historyPage = Math.max(1, historyPage - 1)" :disabled="historyPage === 1" class="join-item btn btn-sm">&#x2039;</button>
              <button class="join-item btn btn-sm">{{ historyPage }} / {{ historyTotalPages }}</button>
              <button @click="historyPage = Math.min(historyTotalPages, historyPage + 1)" :disabled="historyPage === historyTotalPages" class="join-item btn btn-sm">&#x203A;</button>
              <button @click="historyPage = historyTotalPages" :disabled="historyPage === historyTotalPages" class="join-item btn btn-sm">&#xBB;</button>
            </div>
          </div>
        </div>
      </div>
    </template>

    <!-- Configure Scanner Dialog -->
    <dialog ref="configDialog" class="modal">
      <div class="modal-box max-w-lg">
        <h3 class="font-bold text-lg">{{ $t('security.view.configDialog.title', { name: configScanner?.name }) }}</h3>
        <p class="text-sm text-base-content/60 mt-1">{{ $t('security.view.configDialog.description') }}</p>
        <div class="py-4 space-y-4" v-if="configScanner">
          <!-- Required env vars -->
          <div v-for="env in (configScanner.required_env || [])" :key="env.key" class="form-control">
            <label class="label">
              <span class="label-text font-medium">{{ env.label }}</span>
              <span class="badge badge-sm badge-error">{{ $t('security.view.configDialog.required') }}</span>
            </label>
            <input
              v-model="configValues[env.key]"
              :type="env.secret ? 'password' : 'text'"
              :placeholder="configuredPlaceholder(env.key)"
              class="input input-bordered"
            />
          </div>
          <!-- Optional env vars -->
          <div v-for="env in (configScanner.optional_env || [])" :key="env.key" class="form-control">
            <label class="label">
              <span class="label-text">{{ env.label }}</span>
              <span class="badge badge-sm badge-ghost">{{ $t('security.view.configDialog.optional') }}</span>
            </label>
            <input
              v-model="configValues[env.key]"
              :type="env.secret ? 'password' : 'text'"
              :placeholder="configuredPlaceholder(env.key)"
              class="input input-bordered"
            />
          </div>
          <!-- Docker image override -->
          <div class="divider text-xs">{{ $t('security.view.configDialog.dockerImage') }}</div>
          <div class="form-control">
            <label class="label">
              <span class="label-text">{{ $t('security.view.configDialog.dockerImage') }}</span>
              <span class="badge badge-sm badge-ghost">{{ $t('security.view.configDialog.optional') }}</span>
            </label>
            <input
              v-model="configDockerImage"
              type="text"
              :placeholder="configScanner?.image_override || configScanner?.docker_image || $t('security.view.configDialog.defaultImagePlaceholder')"
              class="input input-bordered input-sm font-mono"
            />
            <label class="label" v-if="configScanner?.docker_image">
              <span class="label-text-alt text-base-content/40">{{ $t('security.view.configDialog.defaultImage', { image: configScanner.docker_image }) }}</span>
            </label>
          </div>
          <!-- Custom env var -->
          <div class="divider text-xs">{{ $t('security.view.configDialog.addCustomVariable') }}</div>
          <div class="flex gap-2">
            <input v-model="customEnvKey" type="text" placeholder="OPENAI_API_KEY" data-i18n-ignore class="input input-bordered input-sm flex-1" />
            <input v-model="customEnvValue" type="password" :placeholder="$t('security.view.configDialog.value')" class="input input-bordered input-sm flex-1" />
            <button @click="addCustomEnv" :disabled="!customEnvKey || !customEnvValue" class="btn btn-sm btn-outline">{{ $t('security.view.configDialog.add') }}</button>
          </div>
          <!-- Show existing configured vars -->
          <div v-if="Object.keys(configValues).length > 0" class="mt-2">
            <div class="text-xs text-base-content/50 mb-1">{{ $t('security.view.configDialog.configuredVariables') }}</div>
            <div v-for="(val, key) in configValues" :key="key" class="flex items-center gap-2 text-sm py-1">
              <code class="font-mono text-xs bg-base-200 px-2 py-0.5 rounded">{{ key }}</code>
              <span class="text-base-content/50">{{ val.startsWith('${keyring:') ? $t('security.view.configDialog.storedInKeyring') : $t('security.view.configDialog.set') }}</span>
              <button @click="delete configValues[key]" class="btn btn-ghost btn-xs text-error" data-i18n-ignore>x</button>
            </div>
          </div>
        </div>
        <div class="modal-action">
          <button @click="closeConfigDialog" class="btn">{{ $t('common.actions.cancel') }}</button>
          <button @click="saveConfig" class="btn btn-primary">{{ $t('common.actions.save') }}</button>
        </div>
      </div>
      <form method="dialog" class="modal-backdrop"><button>{{ $t('common.actions.close') }}</button></form>
    </dialog>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, watch, onMounted, onUnmounted } from 'vue'
import { useI18n } from 'vue-i18n'
import api from '@/services/api'
import { refreshSecurityScannerStatus } from '@/composables/useSecurityScannerStatus'
import { useSystemStore } from '@/stores/system'
import { scanReportPath } from '@/utils/serverRoute'
import { formatSignatureBundle } from '@/utils/signatureBundle'
import SignatureBundleStatus from '@/components/security/SignatureBundleStatus.vue'
import { deepScanSummary, enabledDockerScanners, scanAllTooltip, scannerWontRun } from './security/deepScanState'

const systemStore = useSystemStore()
const { t } = useI18n()

// Link to the canonical docs. Using the main-branch blob URL keeps this
// working for anyone reading the shipped UI — the in-app router has no
// route for arbitrary markdown docs, and we want to avoid hardcoding a
// version-specific URL that would go stale on the next release.
const DOCKER_ISOLATION_DOCS_URL = 'https://github.com/smart-mcp-proxy/mcpproxy-go/blob/main/docs/docker-isolation.md'

// Nudge dismissal is intentionally stored client-side in localStorage (not
// in the server config) — it's a UI preference, not a policy setting, and
// it's fine if it resets when the user clears browser data. Matches the
// guidance in the spec to avoid inventing a new config-file schema.
const NUDGE_DISMISSED_KEY = 'mcpproxy.dockerIsolationNudgeDismissed'

const loading = ref(false)
const initialized = ref(false)
const error = ref('')
const scanners = ref<any[]>([])
const overview = ref<any>({})
// overviewLoaded stays false until the first successful /security/overview
// response arrives. Template guards like the "Docker not running" banner use
// this to avoid flashing a false warning while the initial request is still
// in flight (overview.docker_available is undefined before the fetch lands).
const overviewLoaded = ref(false)
// Titles rendered above the loading skeletons, so the tiles keep their labels
// (and their width) while the numbers are still unknown.
const PENDING_STAT_TILES = [
  'security.view.stats.scannersInstalled',
  'security.view.stats.totalScans',
  'security.view.stats.activeScans',
  'security.view.stats.findings',
] as const
const installing = ref<string | null>(null)

// Deep-scan master state. `null` until the config loads, so the truth badges
// stay quiet instead of flickering an accusation on every page load.
const deepScanEnabled = ref<boolean | null>(null)
const deepScanBusy = ref(false)
const enabledScannerCount = computed(() => enabledDockerScanners(scanners.value))

// Scan history state
const scanHistory = ref<any[]>([])
const historyLoading = ref(false)
const historySort = ref('started_at')
const historyOrder = ref('desc')
const historyTotal = ref(0)
const historyPage = ref(1)
const HISTORY_PAGE_SIZE = 20
const historyTotalPages = computed(() => Math.max(1, Math.ceil(historyTotal.value / HISTORY_PAGE_SIZE)))

// The sentinel the core substitutes for a literal scanner env value on every
// API serialization path (scanner.RedactedEnvValue, #1166 round 10 P3). It is
// truthy on purpose so "is this variable set?" still answers correctly here;
// saveConfig must never send it back, or the mask would overwrite the secret.
const REDACTED_ENV_VALUE = '***'

// Scan All state
const scanAllRunning = ref(false)
const scanAllStartTime = ref<number>(0)
const scanAllElapsed = ref(0)
let scanAllElapsedTimer: ReturnType<typeof setInterval> | null = null
const queueProgress = ref<any>(null)
let queuePollTimer: ReturnType<typeof setInterval> | null = null

const scanAllElapsedStr = computed(() => {
  const s = scanAllElapsed.value
  if (s < 60) return `${s}s`
  const m = Math.floor(s / 60)
  const sec = s % 60
  return `${m}m ${sec}s`
})

// Config dialog
const configDialog = ref<HTMLDialogElement>()
const configScanner = ref<any>(null)
const configValues = ref<Record<string, string>>({})
const customEnvKey = ref('')
const customEnvValue = ref('')
const configDockerImage = ref('')

const totalFindings = computed(() => overview.value?.findings_by_severity?.total || 0)

// Offline TPA signature corpus descriptor (spec 086 FR-019 / GH #938). Null on
// an older daemon that does not report `signature_bundle`, so the stat is
// simply absent rather than rendering a misleading zero.
const signatureBundle = computed(() => formatSignatureBundle(overview.value?.signature_bundle))

// Docker isolation state — populated from /api/v1/config + /api/v1/servers.
const isolationEnabled = ref(false)
const stdioServerCount = ref(0)
const isolatedServerCount = ref(0)
const togglingIsolation = ref(false)
const nudgeDismissed = ref<boolean>(
  // Read once synchronously on setup — template bindings are reactive via
  // dismissIsolationNudge() flipping the ref.
  typeof window !== 'undefined' && window.localStorage?.getItem(NUDGE_DISMISSED_KEY) === '1'
)

// showIsolationNudge is the conjunction the spec calls for: Docker present,
// isolation off, ≥1 stdio server, not dismissed. We gate on overviewLoaded
// so the banner doesn't flash during the initial fetch.
const showIsolationNudge = computed(() =>
  overviewLoaded.value &&
  overview.value?.docker_available === true &&
  !isolationEnabled.value &&
  stdioServerCount.value > 0 &&
  !nudgeDismissed.value
)

async function loadIsolationState() {
  try {
    const [cfgRes, serversRes] = await Promise.all([
      api.getConfig(),
      api.getServers(),
    ])
    if (cfgRes.success && cfgRes.data) {
      // config is typed as `any` server-side; docker_isolation.enabled may
      // be absent for very old configs, in which case we treat it as off.
      isolationEnabled.value = Boolean(cfgRes.data.config?.docker_isolation?.enabled)
    }
    if (serversRes.success && serversRes.data?.servers) {
      const servers = serversRes.data.servers
      const stdio = servers.filter((s: any) => s.protocol === 'stdio')
      stdioServerCount.value = stdio.length
      // "Isolated" means the server is stdio AND global isolation is on AND
      // the per-server opt-out (isolation.enabled=false) is not set. We
      // can't see the per-server isolation block from the Server endpoint
      // today, so this is a best-effort count that matches the common
      // case: global-on implies all stdio servers are isolated.
      isolatedServerCount.value = isolationEnabled.value ? stdio.length : 0
    }
  } catch {
    // Non-fatal: the banner just won't show. Page's main refresh() already
    // reports errors on the actual scanner endpoints.
  }
}

async function setDockerIsolation(enabled: boolean) {
  togglingIsolation.value = true
  try {
    const res = await api.setDockerIsolationEnabled(enabled)
    if (!res.success) {
      systemStore.addToast({
        type: 'error',
        title: t('security.view.toast.dockerFailedTitle'),
        message: res.error || t('security.view.toast.unknownError'),
      })
      return false
    }
    isolationEnabled.value = enabled
    // Refresh the isolated count immediately so the toggle card reflects
    // the new state without waiting for the next full page refresh.
    isolatedServerCount.value = enabled ? stdioServerCount.value : 0
    systemStore.addToast({
      type: 'success',
      title: enabled ? t('security.view.toast.dockerEnabledTitle') : t('security.view.toast.dockerDisabledTitle'),
      message: enabled
        ? t('security.view.toast.dockerEnabledMessage')
        : t('security.view.toast.dockerDisabledMessage'),
    })
    return true
  } catch (e: any) {
    systemStore.addToast({
      type: 'error',
      title: t('security.view.toast.dockerFailedTitle'),
      message: e?.message || String(e),
    })
    return false
  } finally {
    togglingIsolation.value = false
  }
}

async function onIsolationToggle(event: Event) {
  const target = event.target as HTMLInputElement
  await setDockerIsolation(target.checked)
}

async function enableIsolationFromNudge() {
  const ok = await setDockerIsolation(true)
  if (ok) {
    // The nudge disappears automatically (isolationEnabled is now true),
    // but also set the dismissed flag so a later disable doesn't resurrect
    // the banner uninvited.
    dismissIsolationNudge()
  }
}

function dismissIsolationNudge() {
  nudgeDismissed.value = true
  try {
    window.localStorage?.setItem(NUDGE_DISMISSED_KEY, '1')
  } catch {
    // localStorage can throw in private-mode Safari — safe to ignore,
    // banner will simply reappear next session.
  }
}

const queueProgressPercent = computed(() => {
  const p = queueProgress.value
  if (!p || !p.total) return 0
  return Math.round(((p.completed || 0) + (p.failed || 0) + (p.skipped || 0)) / p.total * 100)
})

function queueItemBadgeClass(status: string) {
  switch (status) {
    case 'completed': return 'badge-success'
    case 'running': return 'badge-info'
    case 'failed': return 'badge-error'
    case 'skipped': return 'badge-ghost'
    case 'cancelled': return 'badge-warning'
    default: return 'badge-ghost'
  }
}

function statusBadgeClass(status: string) {
  switch (status) {
    case 'configured': return 'badge-success'
    case 'installed': return 'badge-success'
    case 'pulling': return 'badge-info'
    case 'available': return 'badge-ghost'
    case 'error': return 'badge-error'
    default: return 'badge-ghost'
  }
}

function scannerDisplayStatus(status: string): string {
  switch (status) {
    case 'installed':
    case 'configured':
      return t('security.view.scanners.enabled')
    case 'pulling':
      return t('security.view.scanners.pullingImage')
    case 'available':
      return t('security.view.scanners.disabled')
    case 'error':
      return t('security.view.scanners.failed')
    default:
      return status
  }
}

function scannerNeedsApiKey(scanner: any): boolean {
  if (scanner.status !== 'installed' && scanner.status !== 'configured') return false
  if (!scanner.required_env?.length) return false
  const configured = scanner.configured_env || {}
  return scanner.required_env.some((env: any) => !configured[env.key])
}

async function refresh() {
  loading.value = true
  error.value = ''
  try {
    const [scannersRes, overviewRes, configRes] = await Promise.all([
      api.listScanners(),
      api.getSecurityOverview(),
      api.getConfig(),
    ])
    if (configRes.success) {
      deepScanEnabled.value = configRes.data?.config?.security?.deep_scan?.enabled === true
    }
    if (scannersRes.success) {
      const list = (scannersRes.data || []) as any[]
      // Defensive sort: the backend already returns scanners alphabetically
      // by ID, but sorting here guarantees the UI stays stable even if a
      // caller hits an older backend or a proxy reorders the JSON.
      list.sort((a, b) => String(a.id).localeCompare(String(b.id)))
      scanners.value = list
    }
    if (overviewRes.success) {
      overview.value = overviewRes.data || {}
      overviewLoaded.value = true
    }
  } catch (e: any) {
    error.value = e.message
  } finally {
    loading.value = false
    initialized.value = true
  }
}

// Flip the deep-scan master layer. Hot-reloaded
// by the core — the same key Settings writes, so the two controls can never
// disagree for more than one refresh.
async function setDeepScan(event: Event) {
  const input = event.target as HTMLInputElement
  const on = input.checked
  deepScanBusy.value = true
  try {
    const res = await api.patchConfig({ security: { deep_scan: { enabled: on } } })
    if (!res.success) {
      throw new Error(res.error || t('security.view.toast.configRejected'))
    }
    deepScanEnabled.value = on
    systemStore.addToast({
      type: 'success',
      title: on ? t('security.view.toast.deepScanOnTitle') : t('security.view.toast.deepScanOffTitle'),
      message: on
        ? t('security.view.toast.deepScanOnMessage')
        : t('security.view.toast.deepScanOffMessage'),
    })
  } catch (e: any) {
    // The browser flipped the checkbox before the PATCH failed, and Vue sees
    // an unchanged :checked prop — snap the DOM back explicitly so the
    // toggle, badge and summary cannot disagree.
    input.checked = deepScanEnabled.value === true
    systemStore.addToast({ type: 'error', title: t('security.view.toast.deepScanChangeFailedTitle'), message: e.message })
  } finally {
    deepScanBusy.value = false
  }
}

// A Settings tab (or another window) can flip the same config field; refresh
// the card whenever this tab regains focus so the truth badges cannot go
// stale for longer than a glance away.
async function refreshDeepScanOnFocus() {
  try {
    const res = await api.getConfig()
    if (res.success) {
      deepScanEnabled.value = res.data?.config?.security?.deep_scan?.enabled === true
    }
  } catch {
    // Non-fatal: the next full refresh will catch up.
  }
}

async function toggleScanner(scanner: any) {
  installing.value = scanner.id
  try {
    // 'available' → enable. Any other non-error status → disable.
    // 'error' is handled by the dedicated Retry button (retryScanner).
    if (scanner.status === 'available') {
      const res = await api.installScanner(scanner.id)
      if (!res.success) {
        error.value = t('security.view.errors.enableFailed', { error: res.error })
      }
    } else if (scanner.status !== 'error') {
      await api.removeScanner(scanner.id)
    }
    await refresh()
    // Refresh shared scanner-status cache so other pages (Servers,
    // ServerDetail) update their scan-button visibility immediately.
    await refreshSecurityScannerStatus()
  } finally {
    installing.value = null
  }
}

// retryScanner re-runs the enable flow for a scanner that previously failed
// (typically because a Docker pull did not succeed). This is bound to the
// "Retry" button that shows up next to error-state scanners.
async function retryScanner(scanner: any) {
  installing.value = scanner.id
  try {
    const res = await api.installScanner(scanner.id)
    if (!res.success) {
      error.value = t('security.view.errors.retryFailed', { error: res.error })
    }
    await refresh()
    await refreshSecurityScannerStatus()
  } finally {
    installing.value = null
  }
}

function openConfigDialog(scanner: any) {
  configScanner.value = scanner
  // Pre-populate with existing configured values
  const existing = scanner.configured_env || {}
  configValues.value = { ...existing }
  customEnvKey.value = ''
  customEnvValue.value = ''
  configDockerImage.value = scanner.image_override || ''
  configDialog.value?.showModal()
}

function closeConfigDialog() {
  configDialog.value?.close()
}

function configuredPlaceholder(key: string): string {
  const existing = configScanner.value?.configured_env?.[key]
  if (existing) {
    if (existing.startsWith('${keyring:')) return t('security.view.configDialog.storedInKeyringPlaceholder')
    return t('security.view.configDialog.configuredPlaceholder')
  }
  return key
}

function addCustomEnv() {
  if (customEnvKey.value && customEnvValue.value) {
    configValues.value[customEnvKey.value] = customEnvValue.value
    customEnvKey.value = ''
    customEnvValue.value = ''
  }
}

async function saveConfig() {
  if (!configScanner.value) return
  // Only send non-empty values that aren't keyring references or the core's
  // redaction sentinel (new values). Sending the sentinel back would store
  // '***' as the scanner's real API key.
  const toSend: Record<string, string> = {}
  for (const [k, v] of Object.entries(configValues.value)) {
    if (v && v !== REDACTED_ENV_VALUE && !v.startsWith('${keyring:')) {
      toSend[k] = v
    }
  }
  const hasEnv = Object.keys(toSend).length > 0
  const hasImage = configDockerImage.value && configDockerImage.value !== (configScanner.value?.image_override || '')
  if (hasEnv || hasImage) {
    await api.configureScanner(configScanner.value.id, toSend, configDockerImage.value || undefined)
  }
  closeConfigDialog()
  await refresh()
}

function toggleSort(field: string) {
  if (historySort.value === field) {
    historyOrder.value = historyOrder.value === 'desc' ? 'asc' : 'desc'
  } else {
    historySort.value = field
    historyOrder.value = 'desc'
  }
  historyPage.value = 1
  loadHistory()
}

function sortIndicator(field: string): string {
  if (historySort.value !== field) return ''
  return historyOrder.value === 'desc' ? '\u25BC' : '\u25B2'
}

function scanStatusBadge(status: string) {
  switch (status) {
    case 'completed': return 'badge-success'
    case 'running': return 'badge-info'
    case 'failed': return 'badge-error'
    case 'cancelled': return 'badge-warning'
    default: return 'badge-ghost'
  }
}

function timeAgo(dateStr: string): string {
  if (!dateStr) return '-'
  const diff = Date.now() - new Date(dateStr).getTime()
  const mins = Math.floor(diff / 60000)
  if (mins < 1) return t('security.scanHistory.relative.justNow')
  if (mins < 60) return t('security.scanHistory.relative.minutesAgo', { minutes: mins })
  const hours = Math.floor(mins / 60)
  if (hours < 24) return t('security.scanHistory.relative.hoursAgo', { hours })
  const days = Math.floor(hours / 24)
  return t('security.scanHistory.relative.daysAgo', { days })
}

async function loadHistory() {
  historyLoading.value = true
  try {
    const offset = (historyPage.value - 1) * HISTORY_PAGE_SIZE
    const res = await api.listScanHistory({
      sort: historySort.value,
      order: historyOrder.value,
      limit: HISTORY_PAGE_SIZE,
      offset,
    })
    if (res.success && res.data) {
      scanHistory.value = res.data.scans || []
      historyTotal.value = res.data.total || 0
    }
  } catch {
    // Ignore history load errors
  } finally {
    historyLoading.value = false
  }
}

watch(historyPage, () => loadHistory())

async function startScanAll() {
  scanAllRunning.value = true
  scanAllStartTime.value = Date.now()
  scanAllElapsed.value = 0
  scanAllElapsedTimer = setInterval(() => {
    scanAllElapsed.value = Math.floor((Date.now() - scanAllStartTime.value) / 1000)
  }, 1000)
  try {
    const res = await api.scanAll()
    if (!res.success) {
      error.value = t('security.view.errors.batchStartFailed', { error: res.error })
      scanAllRunning.value = false
      if (scanAllElapsedTimer) { clearInterval(scanAllElapsedTimer); scanAllElapsedTimer = null }
      return
    }
    queueProgress.value = res.data
    // Start polling
    startQueuePolling()
  } catch (e: any) {
    error.value = e.message
    scanAllRunning.value = false
  }
}

function startQueuePolling() {
  stopQueuePolling()
  queuePollTimer = setInterval(async () => {
    try {
      const res = await api.getQueueProgress()
      if (res.success && res.data) {
        queueProgress.value = res.data
        // Stop polling when done
        if (res.data.status === 'completed' || res.data.status === 'cancelled') {
          stopQueuePolling()
          if (scanAllElapsedTimer) { clearInterval(scanAllElapsedTimer); scanAllElapsedTimer = null }
          scanAllRunning.value = false
          // Auto-refresh page data
          await refresh()
        }
      }
    } catch {
      // Ignore polling errors
    }
  }, 3000)
}

function stopQueuePolling() {
  if (queuePollTimer) {
    clearInterval(queuePollTimer)
    queuePollTimer = null
  }
}

async function cancelAllScans() {
  try {
    await api.cancelAllScans()
    // Progress will update via polling
  } catch (e: any) {
    error.value = e.message
  }
}

// Listener for live scanner status updates (background image pulls).
// The system store forwards security.scanner_changed SSE events as a
// CustomEvent on window so we don't have to wire an EventSource here.
function handleScannerChanged(e: Event) {
  const detail = (e as CustomEvent).detail
  if (!detail) return
  // Apply the update inline so the user sees an instant transition from
  // "pulling…" to "enabled" without waiting for a full refetch.
  const idx = scanners.value.findIndex((s: any) => s.id === detail.scanner_id)
  if (idx >= 0) {
    scanners.value[idx] = {
      ...scanners.value[idx],
      status: detail.status,
      error_message: detail.error || '',
    }
  }
  // Then do a full refresh for overview counters + shared caches.
  refresh()
  refreshSecurityScannerStatus()
}

onMounted(async () => {
  // Listeners first, before any await: an unmount during startup runs the
  // cleanup in onUnmounted immediately, and a listener added after that
  // resumption would leak with nothing left to remove it.
  window.addEventListener('mcpproxy:scanner-changed', handleScannerChanged)
  window.addEventListener('focus', refreshDeepScanOnFocus)
  await Promise.all([refresh(), loadHistory(), loadIsolationState()])
  // Check if a batch scan is already running
  try {
    const res = await api.getQueueProgress()
    if (res.success && res.data && res.data.status === 'running') {
      queueProgress.value = res.data
      scanAllRunning.value = true
      startQueuePolling()
    }
  } catch {
    // Ignore
  }
})

onUnmounted(() => {
  stopQueuePolling()
  if (scanAllElapsedTimer) { clearInterval(scanAllElapsedTimer); scanAllElapsedTimer = null }
  window.removeEventListener('mcpproxy:scanner-changed', handleScannerChanged)
  window.removeEventListener('focus', refreshDeepScanOnFocus)
})
</script>
