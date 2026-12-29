<template>
  <div ref="rootEl" class="space-y-6">
    <!-- Header -->
    <div class="flex items-center gap-4">
      <router-link to="/review" class="btn btn-ghost btn-sm gap-1">
        <svg class="w-4 h-4" fill="none" stroke="currentColor" viewBox="0 0 24 24">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M15 19l-7-7 7-7" />
        </svg>
        {{ $t('security.scanReport.reviewQueue') }}
      </router-link>
      <div class="flex-1">
        <h1 class="text-3xl font-bold">{{ $t('security.scanReport.title') }}</h1>
        <div v-if="report" class="flex items-center gap-2 mt-1">
          <router-link
            :to="{ name: 'server-detail', params: { serverName: report.server_name } }"
            class="link link-primary text-sm"
          >{{ report.server_name }}</router-link>
          <span v-if="report.risk_score !== undefined"
            class="badge"
            :class="riskScoreClass"
          >{{ $t('security.scanReport.risk', { score: report.risk_score }) }}</span>
        </div>
      </div>
    </div>

    <!-- Loading -->
    <div v-if="loading" class="text-center py-12">
      <span class="loading loading-spinner loading-lg"></span>
      <p class="mt-4">{{ $t('security.scanReport.loading') }}</p>
    </div>

    <!-- Error -->
    <div v-else-if="error" class="alert alert-error">
      <div>
        <h3 class="font-bold">{{ $t('common.states.error') }}</h3>
        <div class="text-sm">{{ error }}</div>
      </div>
      <button @click="loadReport" class="btn btn-sm">{{ $t('common.actions.retry') }}</button>
    </div>

    <template v-else-if="report">
      <!-- Metadata Card -->
      <div class="card bg-base-100 shadow-xl">
        <div class="card-body">
          <h2 class="card-title text-lg">{{ $t('security.scanReport.metadata.title') }}</h2>
          <div class="grid grid-cols-1 md:grid-cols-2 gap-4 mt-2">
            <div>
              <div class="text-xs text-base-content/50">{{ $t('security.scanReport.metadata.scanId') }}</div>
              <code class="font-mono text-sm select-all break-all">{{ report.job_id }}</code>
            </div>
            <div>
              <div class="text-xs text-base-content/50">{{ $t('security.scanReport.metadata.status') }}</div>
              <span class="badge badge-sm" :class="statusBadgeClass">{{ reportStatus }}</span>
            </div>
            <div>
              <div class="text-xs text-base-content/50">{{ $t('security.scanReport.metadata.scannedAt') }}</div>
              <span class="text-sm">{{ formatDate(report.scanned_at) }}</span>
            </div>
            <div>
              <div class="text-xs text-base-content/50">{{ $t('security.scanReport.metadata.scanners') }}</div>
              <span class="text-sm">{{ $t('security.scanReport.metadata.scannersLine', { run: report.scanners_run ?? 0, failed: report.scanners_failed ?? 0, total: report.scanners_total ?? 0 }) }}</span>
            </div>
          </div>
        </div>
      </div>

      <!-- Scan Context Card -->
      <div v-if="scanContext" class="card bg-base-100 shadow-xl">
        <div class="card-body">
          <h2 class="card-title text-lg">{{ $t('security.scanReport.context.title') }}</h2>
          <div class="flex flex-wrap gap-2 mt-2">
            <span v-if="scanContext.source_method" class="badge badge-outline badge-sm">
              {{ $t('security.scanReport.context.source', { method: scanContext.source_method }) }}
            </span>
            <span v-if="scanContext.docker_isolation" class="badge badge-info badge-sm">
              {{ $t('security.scanReport.context.dockerIsolated') }}
            </span>
            <span v-if="!scanContext.docker_isolation" class="badge badge-warning badge-sm">
              {{ $t('security.scanReport.context.localNoDocker') }}
            </span>
            <span v-if="scanContext.server_protocol" class="badge badge-outline badge-sm">
              {{ $t('security.scanReport.context.protocol', { protocol: scanContext.server_protocol }) }}
            </span>
            <span v-if="scanContext.total_files" class="badge badge-outline badge-sm">
              {{ $t('security.scanReport.context.files', { count: scanContext.total_files }) }}
            </span>
            <span v-if="scanContext.container_image" class="badge badge-ghost badge-sm font-mono">
              {{ scanContext.container_image }}
            </span>
          </div>
        </div>
      </div>

      <!-- Threat Summary Stats -->
      <div class="flex flex-wrap gap-3">
        <div class="stats shadow bg-base-100">
          <div class="stat py-3 px-4">
            <div class="stat-title text-xs">{{ $t('security.scanReport.threat.dangerous') }}</div>
            <div class="stat-value text-lg text-error">{{ threatCounts.dangerous }}</div>
          </div>
        </div>
        <div class="stats shadow bg-base-100">
          <div class="stat py-3 px-4">
            <div class="stat-title text-xs">{{ $t('security.scanReport.threat.warnings') }}</div>
            <div class="stat-value text-lg text-warning">{{ threatCounts.warnings }}</div>
          </div>
        </div>
        <div class="stats shadow bg-base-100">
          <div class="stat py-3 px-4">
            <div class="stat-title text-xs">{{ $t('security.scanReport.threat.info') }}</div>
            <div class="stat-value text-lg text-info">{{ threatCounts.info }}</div>
          </div>
        </div>
        <div class="stats shadow bg-base-100">
          <div class="stat py-3 px-4">
            <div class="stat-title text-xs">{{ $t('security.scanReport.threat.total') }}</div>
            <div class="stat-value text-lg">{{ threatCounts.total }}</div>
          </div>
        </div>
      </div>

      <!-- Risk score disclaimer -->
      <div v-if="report.risk_score !== undefined" class="alert shadow-sm bg-base-200 border border-base-300">
        <svg class="w-5 h-5 text-base-content/50 shrink-0" fill="none" stroke="currentColor" viewBox="0 0 24 24">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M13 16h-1v-4h-1m1-4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
        </svg>
        <span class="text-xs text-base-content/60">
          {{ $t('security.scanReport.riskDisclaimer') }}
        </span>
      </div>

      <!-- Deep scan (opt-in) availability — Spec 077 US3. Informational ONLY:
           a failed or unavailable deep scanner NEVER changes the baseline
           verdict above, so it is rendered as info, never an error. -->
      <div v-if="report.deep_scan && report.deep_scan.enabled" class="alert alert-info">
        <svg class="w-5 h-5 shrink-0" fill="none" stroke="currentColor" viewBox="0 0 24 24">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M13 16h-1v-4h-1m1-4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
        </svg>
        <div>
          <div class="font-semibold">{{ $t('security.scanReport.deepScan.title') }}</div>
          <span v-if="(report.deep_scan.scanners_failed?.length ?? 0) > 0" class="text-sm">
            {{ $t('security.scanReport.deepScan.unavailable', { count: report.deep_scan.scanners_failed!.length, ids: report.deep_scan.scanners_failed!.map((f: { id: string; reason: string }) => f.id).join(', ') }) }}
          </span>
          <span v-else class="text-sm">{{ $t('security.scanReport.deepScan.ran') }}</span>
        </div>
      </div>

      <!-- Scan incomplete warnings -->
      <div v-if="report.scan_complete === false && report.empty_scan" class="alert alert-warning">
        <svg class="w-6 h-6" fill="none" stroke="currentColor" viewBox="0 0 24 24">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 9v2m0 4h.01m-6.938 4h13.856c1.54 0 2.502-1.667 1.732-3L13.732 4c-.77-1.333-2.694-1.333-3.464 0L3.34 16c-.77 1.333.192 3 1.732 3z" />
        </svg>
        <div>
          <div class="font-semibold">{{ $t('security.scanReport.noFiles.title') }}</div>
          <span>{{ $t('security.scanReport.noFiles.body') }}</span>
        </div>
      </div>
      <div v-else-if="report.scan_complete === false" class="alert alert-error">
        <svg class="w-6 h-6" fill="none" stroke="currentColor" viewBox="0 0 24 24">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 8v4m0 4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
        </svg>
        <div>
          <div class="font-semibold">{{ $t('security.scanReport.incomplete.title') }}</div>
          <span>{{ $t('security.scanReport.incomplete.body', { failed: report.scanners_failed ?? 0, total: report.scanners_total ?? 0 }) }}</span>
        </div>
      </div>

      <!-- Clean state: no findings -->
      <div v-else-if="!report.findings || report.findings.length === 0" class="alert alert-success">
        <svg class="w-6 h-6" fill="none" stroke="currentColor" viewBox="0 0 24 24">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M9 12l2 2 4-4m5.618-4.016A11.955 11.955 0 0112 2.944a11.955 11.955 0 01-8.618 3.04A12.02 12.02 0 003 9c0 5.591 3.824 10.29 9 11.622 5.176-1.332 9-6.03 9-11.622 0-1.042-.133-2.052-.382-3.016z" />
        </svg>
        <span>{{ $t('security.scanReport.clean') }}</span>
      </div>

      <!-- Findings grouped by threat type -->
      <div v-else class="space-y-4">
        <h3 class="text-lg font-semibold">{{ $t('security.scanReport.findings') }}</h3>

        <!-- Spec 088 FR-011: rendered ONLY when a passed ?signal= actually
             matched a finding. With no match we say nothing at all — the link
             is best effort (hold evidence carries no report/finding id), so a
             "nothing matched" notice would claim knowledge we don't have. -->
        <div
          v-if="highlightedFindingCount > 0"
          data-test="signal-highlight-note"
          class="alert alert-info py-2"
        >
          <svg class="w-4 h-4 shrink-0" fill="none" stroke="currentColor" viewBox="0 0 24 24">
            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M13 16h-1v-4h-1m1-4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
          </svg>
          <span class="text-xs">
            <template v-if="highlightLocation">
              {{ $t('security.scanReport.highlightedFromCard') }}
            </template>
            <template v-else>
              {{ $t('security.scanReport.highlighted', { count: highlightedFindingCount }) }}
            </template>
          </span>
        </div>

        <div v-for="group in groupedFindings" :key="group.type"
          data-test="finding-group"
          :data-threat-type="group.type"
          class="collapse collapse-arrow bg-base-100 shadow-md"
          :class="{ 'collapse-open': group.defaultOpen }"
        >
          <input type="checkbox" :checked="group.defaultOpen" />
          <div class="collapse-title font-medium flex items-center gap-2">
            <span>{{ group.label }}</span>
            <span class="badge badge-sm" :class="group.badgeClass">{{ group.findings.length }}</span>
          </div>
          <div class="collapse-content">
            <div class="space-y-2">
              <div v-for="(finding, idx) in group.findings" :key="idx"
                class="collapse collapse-arrow bg-base-200 rounded-lg"
                :class="isFindingHighlighted(finding) ? 'ring-2 ring-primary ring-offset-2 ring-offset-base-100' : ''"
                :data-test="isFindingHighlighted(finding) ? 'finding-highlighted' : undefined"
              >
                <input type="checkbox" :checked="isFindingHighlighted(finding)" />
                <div class="collapse-title py-2 px-4 min-h-0 flex items-center gap-3">
                  <span
                    class="badge badge-sm shrink-0"
                    :class="{
                      'badge-error': finding.threat_level === 'dangerous',
                      'badge-warning': finding.threat_level === 'warning',
                      'badge-info': finding.threat_level === 'info',
                    }"
                  >
                    {{ finding.threat_level }}
                  </span>
                  <span v-if="finding.severity" class="badge badge-xs badge-outline shrink-0 uppercase">
                    {{ finding.severity }}
                  </span>
                  <span class="font-medium text-sm flex-1">
                    {{ finding.rule_id || finding.title }}
                  </span>
                  <span
                    v-if="isFindingHighlighted(finding)"
                    class="badge badge-xs badge-primary shrink-0"
                    :title="highlightLocation ? $t('security.scanReport.finding.fromCardTitle') : $t('security.scanReport.finding.matchedTitle')"
                  >
                    {{ $t('security.scanReport.finding.matched') }}
                  </span>
                  <span
                    v-if="findingHasConsensus(finding)"
                    class="badge badge-xs badge-primary badge-outline shrink-0"
                    :title="$t('security.scanReport.finding.consensusTip', { count: findingSources(finding).length })"
                  >
                    {{ $t('security.scanReport.finding.consensus', { count: findingSources(finding).length }) }}
                  </span>
                  <span v-if="finding.package_name" class="font-mono text-xs text-base-content/50">
                    {{ finding.package_name }}
                  </span>
                  <span v-if="finding.fixed_version" class="badge badge-xs badge-success badge-outline">
                    {{ $t('security.scanReport.finding.fix', { version: finding.fixed_version }) }}
                  </span>
                </div>
                <div class="collapse-content px-4 pb-3">
                  <div class="space-y-2 text-sm">
                    <p class="text-base-content/80">{{ finding.description }}</p>
                    <!-- Evidence -->
                    <div v-if="finding.evidence" class="mt-2">
                      <div class="text-xs text-base-content/50 mb-1">{{ $t('security.scanReport.finding.triggeringContent') }}</div>
                      <pre class="bg-base-300 text-xs p-3 rounded-lg max-h-32 overflow-auto whitespace-pre-wrap break-words border border-base-content/10">{{ finding.evidence }}</pre>
                    </div>
                    <div class="grid grid-cols-2 gap-2 text-xs">
                      <div v-if="finding.rule_id">
                        <span class="text-base-content/50">{{ $t('security.scanReport.finding.rule') }}</span>
                        <code class="ml-1 bg-base-300 px-1 rounded">{{ finding.rule_id }}</code>
                      </div>
                      <div v-if="finding.severity">
                        <span class="text-base-content/50">{{ $t('security.scanReport.finding.cvssSeverity') }}</span>
                        <span class="ml-1 font-medium">{{ finding.severity }}</span>
                        <span v-if="finding.cvss_score" class="ml-1">({{ finding.cvss_score }})</span>
                      </div>
                      <div v-if="finding.package_name">
                        <span class="text-base-content/50">{{ $t('security.scanReport.finding.package') }}</span>
                        <span class="ml-1 font-mono">{{ finding.package_name }}</span>
                        <span v-if="finding.installed_version" class="ml-1 text-base-content/50">{{ $t('security.scanReport.finding.version', { version: finding.installed_version }) }}</span>
                      </div>
                      <div v-if="finding.fixed_version">
                        <span class="text-base-content/50">{{ $t('security.scanReport.finding.fixedIn') }}</span>
                        <span class="ml-1 font-mono text-success">{{ finding.fixed_version }}</span>
                      </div>
                      <div v-if="finding.location">
                        <span class="text-base-content/50">{{ $t('security.scanReport.finding.location') }}</span>
                        <!-- A `server:tool` location links into the server's Tools
                             tab, focused on that tool's card, where the flagged
                             words are marked in the description. Non-tool
                             locations (file paths, "tool:"-prefixed scanner
                             names) parse to null and keep today's inert code. -->
                        <router-link
                          v-if="toolLocationLink(finding.location)"
                          :to="toolLocationLink(finding.location)!"
                          class="ml-1 link link-primary font-mono"
                          data-test="finding-location-link"
                          :title="$t('security.scanReport.finding.locationTitle')"
                        >{{ finding.location }}</router-link>
                        <code v-else class="ml-1 bg-base-300 px-1 rounded">{{ finding.location }}</code>
                      </div>
                      <!-- #2197: which string of the tool the match is in — the
                           description or an input/output-schema field. -->
                      <div
                        v-for="field in findingFields(finding)"
                        :key="field.path"
                        class="col-span-2"
                        data-test="finding-field"
                      >
                        <span class="text-base-content/50">{{ $t('security.scanReport.finding.fieldLabel') }}</span>
                        <code class="ml-1 bg-base-300 px-1 rounded break-all">{{ displayFieldPath(field.path) }}</code>
                        <span v-if="field.checks.length" class="ml-1 text-base-content/50">({{ displayFieldPath(field.checks.join(', ')) }})</span>
                      </div>
                      <div v-if="findingSources(finding).length">
                        <span class="text-base-content/50">{{ findingSources(finding).length > 1 ? $t('security.scanReport.finding.sources') : $t('security.scanReport.finding.source') }}</span>
                        <span class="ml-1">{{ findingSourcesLabel(finding) }}</span>
                      </div>
                    </div>
                    <a
                      v-if="finding.help_uri"
                      :href="finding.help_uri"
                      target="_blank"
                      rel="noopener noreferrer"
                      class="link link-primary text-xs inline-flex items-center gap-1"
                    >
                      {{ $t('security.scanReport.finding.viewAdvisory') }}
                    </a>
                  </div>
                </div>
              </div>
            </div>
          </div>
        </div>
      </div>

      <!-- Supply Chain Audit -->
      <!-- Pass 2 in-progress banner (shown independently of existing findings) -->
      <div v-if="report.pass2_running" class="alert alert-info">
        <span class="loading loading-spinner loading-sm"></span>
        <div>
          <h3 class="font-bold">{{ $t('security.scanReport.supply.inProgressTitle') }}</h3>
          <p class="text-sm">{{ $t('security.scanReport.supply.inProgressBody') }}</p>
        </div>
      </div>
      <!-- CVE/package findings from any pass (flagged by backend) -->
      <div v-if="supplyChainFindings.length > 0" class="space-y-4">
        <div class="collapse collapse-arrow bg-base-100 shadow-md">
          <input type="checkbox" />
          <div class="collapse-title font-medium flex items-center gap-2">
            <span>{{ $t('security.scanReport.supply.cvesTitle') }}</span>
            <span class="badge badge-sm" :class="supplyChainHasDangerous ? 'badge-error' : supplyChainHasWarnings ? 'badge-warning' : 'badge-info'">{{ supplyChainFindings.length }}</span>
          </div>
          <div class="collapse-content">
            <div class="space-y-2">
              <div v-for="(finding, idx) in supplyChainFindings" :key="'sc-' + idx"
                class="collapse collapse-arrow bg-base-200 rounded-lg"
              >
                <input type="checkbox" />
                <div class="collapse-title py-2 px-4 min-h-0 flex items-center gap-3">
                  <span
                    class="badge badge-sm shrink-0"
                    :class="{
                      'badge-error': finding.threat_level === 'dangerous',
                      'badge-warning': finding.threat_level === 'warning',
                      'badge-info': finding.threat_level === 'info',
                    }"
                  >
                    {{ finding.threat_level }}
                  </span>
                  <span v-if="finding.severity" class="badge badge-xs badge-outline shrink-0 uppercase">
                    {{ finding.severity }}
                  </span>
                  <span class="font-medium text-sm flex-1">
                    {{ finding.rule_id || finding.title }}
                  </span>
                  <span
                    v-if="findingHasConsensus(finding)"
                    class="badge badge-xs badge-primary badge-outline shrink-0"
                    :title="$t('security.scanReport.finding.consensusTip', { count: findingSources(finding).length })"
                  >
                    {{ $t('security.scanReport.finding.consensus', { count: findingSources(finding).length }) }}
                  </span>
                  <span v-if="finding.package_name" class="font-mono text-xs text-base-content/50">
                    {{ finding.package_name }}
                  </span>
                  <span v-if="finding.fixed_version" class="badge badge-xs badge-success badge-outline">
                    {{ $t('security.scanReport.finding.fix', { version: finding.fixed_version }) }}
                  </span>
                </div>
                <div class="collapse-content px-4 pb-3">
                  <div class="space-y-2 text-sm">
                    <p class="text-base-content/80">{{ finding.description }}</p>
                    <div v-if="finding.evidence" class="mt-2">
                      <div class="text-xs text-base-content/50 mb-1">{{ $t('security.scanReport.finding.triggeringContent') }}</div>
                      <pre class="bg-base-300 text-xs p-3 rounded-lg max-h-32 overflow-auto whitespace-pre-wrap break-words border border-base-content/10">{{ finding.evidence }}</pre>
                    </div>
                    <div class="grid grid-cols-2 gap-2 text-xs">
                      <div v-if="finding.rule_id">
                        <span class="text-base-content/50">{{ $t('security.scanReport.finding.rule') }}</span>
                        <code class="ml-1 bg-base-300 px-1 rounded">{{ finding.rule_id }}</code>
                      </div>
                      <div v-if="finding.severity">
                        <span class="text-base-content/50">{{ $t('security.scanReport.finding.cvssSeverity') }}</span>
                        <span class="ml-1 font-medium">{{ finding.severity }}</span>
                        <span v-if="finding.cvss_score" class="ml-1">({{ finding.cvss_score }})</span>
                      </div>
                      <div v-if="finding.package_name">
                        <span class="text-base-content/50">{{ $t('security.scanReport.finding.package') }}</span>
                        <span class="ml-1 font-mono">{{ finding.package_name }}</span>
                        <span v-if="finding.installed_version" class="ml-1 text-base-content/50">{{ $t('security.scanReport.finding.version', { version: finding.installed_version }) }}</span>
                      </div>
                      <div v-if="finding.fixed_version">
                        <span class="text-base-content/50">{{ $t('security.scanReport.finding.fixedIn') }}</span>
                        <span class="ml-1 font-mono text-success">{{ finding.fixed_version }}</span>
                      </div>
                      <div v-if="finding.location">
                        <span class="text-base-content/50">{{ $t('security.scanReport.finding.location') }}</span>
                        <!-- A `server:tool` location links into the server's Tools
                             tab, focused on that tool's card, where the flagged
                             words are marked in the description. Non-tool
                             locations (file paths, "tool:"-prefixed scanner
                             names) parse to null and keep today's inert code. -->
                        <router-link
                          v-if="toolLocationLink(finding.location)"
                          :to="toolLocationLink(finding.location)!"
                          class="ml-1 link link-primary font-mono"
                          data-test="finding-location-link"
                          :title="$t('security.scanReport.finding.locationTitle')"
                        >{{ finding.location }}</router-link>
                        <code v-else class="ml-1 bg-base-300 px-1 rounded">{{ finding.location }}</code>
                      </div>
                      <!-- #2197: which string of the tool the match is in — the
                           description or an input/output-schema field. -->
                      <div
                        v-for="field in findingFields(finding)"
                        :key="field.path"
                        class="col-span-2"
                        data-test="finding-field"
                      >
                        <span class="text-base-content/50">{{ $t('security.scanReport.finding.fieldLabel') }}</span>
                        <code class="ml-1 bg-base-300 px-1 rounded break-all">{{ displayFieldPath(field.path) }}</code>
                        <span v-if="field.checks.length" class="ml-1 text-base-content/50">({{ displayFieldPath(field.checks.join(', ')) }})</span>
                      </div>
                      <div v-if="findingSources(finding).length">
                        <span class="text-base-content/50">{{ findingSources(finding).length > 1 ? $t('security.scanReport.finding.sources') : $t('security.scanReport.finding.source') }}</span>
                        <span class="ml-1">{{ findingSourcesLabel(finding) }}</span>
                      </div>
                    </div>
                    <a
                      v-if="finding.help_uri"
                      :href="finding.help_uri"
                      target="_blank"
                      rel="noopener noreferrer"
                      class="link link-primary text-xs inline-flex items-center gap-1"
                    >
                      {{ $t('security.scanReport.finding.viewAdvisory') }}
                    </a>
                  </div>
                </div>
              </div>
            </div>
          </div>
        </div>
      </div>
      <div v-else-if="report.pass2_complete" class="alert alert-success">
        <svg class="w-5 h-5" fill="none" stroke="currentColor" viewBox="0 0 24 24">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M9 12l2 2 4-4m5.618-4.016A11.955 11.955 0 0112 2.944a11.955 11.955 0 01-8.618 3.04A12.02 12.02 0 003 9c0 5.591 3.824 10.29 9 11.622 5.176-1.332 9-6.03 9-11.622 0-1.042-.133-2.052-.382-3.016z" />
        </svg>
        <span>{{ $t('security.scanReport.supply.complete') }}</span>
      </div>

      <!-- Scanned Files: lazy-loaded list of every file the scanners actually
           saw, with suspicious-file markers and inline finding titles. This
           is the most important triage signal alongside the findings list —
           if the scanner only saw `tools.json` (tool_definitions_only mode),
           any "Malicious Code" finding here means very different things from
           the same finding on a real source tree of 100 files. Backend
           endpoint: GET /api/v1/servers/{id}/scan/files (already paginated).
           File CONTENT is not persisted — the temp source dir is cleaned up
           after the scan, so this viewer shows paths + finding attribution
           only. Restoring full content viewing would require persisting the
           extracted source alongside the scan record (separate spec). -->
      <div class="collapse collapse-arrow bg-base-100 shadow-md">
        <input type="checkbox" :checked="filesExpanded" @change="onScannedFilesToggle" />
        <div class="collapse-title font-medium flex items-center gap-2 flex-wrap">
          <span>{{ $t('security.scanReport.files.title') }}</span>
          <span v-if="scanFilesMeta.total > 0" class="badge badge-sm badge-ghost">{{ $t('security.scanReport.files.fileCount', { count: scanFilesMeta.total }) }}</span>
          <span v-if="scanFilesMeta.suspicious_count > 0" class="badge badge-sm badge-error">
            {{ $t('security.scanReport.files.suspicious', { count: scanFilesMeta.suspicious_count }) }}
          </span>
          <span v-if="scanContext?.source_method" class="badge badge-sm badge-outline">{{ scanContext.source_method }}</span>
        </div>
        <div class="collapse-content">
          <div v-if="!filesLoaded && !scanFilesLoading" class="text-sm text-base-content/50 py-2">
            {{ $t('security.scanReport.files.clickToLoad') }}
          </div>
          <div v-else-if="scanFilesLoading && scanFiles.length === 0" class="text-center py-6">
            <span class="loading loading-spinner loading-md"></span>
            <p class="mt-2 text-sm text-base-content/60">{{ $t('security.scanReport.files.loading') }}</p>
          </div>
          <div v-else>
            <!-- Controls: pass selector + suspicious-only filter -->
            <div class="flex flex-wrap items-center gap-3 mb-3 pb-3 border-b border-base-200">
              <div class="join">
                <button
                  class="btn btn-xs join-item"
                  :class="scanFilesPass === 1 ? 'btn-active' : 'btn-ghost'"
                  @click="switchFilesPass(1)"
                >{{ $t('security.scanReport.files.pass1') }}</button>
                <button
                  class="btn btn-xs join-item"
                  :class="scanFilesPass === 2 ? 'btn-active' : 'btn-ghost'"
                  @click="switchFilesPass(2)"
                >{{ $t('security.scanReport.files.pass2') }}</button>
              </div>
              <label class="label cursor-pointer gap-2 py-0">
                <input type="checkbox" v-model="suspiciousOnly" @change="onSuspiciousFilterChange" class="checkbox checkbox-xs" />
                <span class="label-text text-xs">{{ $t('security.scanReport.files.suspiciousOnly') }}</span>
              </label>
              <span v-if="scanContext?.source_path" class="text-xs text-base-content/50 ml-auto font-mono break-all">
                {{ scanContext.source_path }}
              </span>
            </div>

            <!-- Empty / no-files states tailored to scan mode. The wording
                 here matters for triage — "no source files" + a finding on
                 tools.json should NOT make the user think the scan was
                 useless; it just means we ran the AI scanner on the tool
                 definitions only. -->
            <div v-if="scanFiles.length === 0" class="text-sm text-base-content/50 py-4 italic">
              <template v-if="suspiciousOnly">
                {{ $t('security.scanReport.files.noSuspicious') }}
              </template>
              <template v-else-if="scanContext?.source_method === 'tool_definitions_only'">
                {{ $t('security.scanReport.files.noSourceFilesA') }}
                <code class="bg-base-200 px-1 rounded">tools.json</code>
                {{ $t('security.scanReport.files.noSourceFilesB') }}
              </template>
              <template v-else-if="scanContext?.source_method === 'url'">
                {{ $t('security.scanReport.files.urlBased') }}
              </template>
              <template v-else>
                {{ $t('security.scanReport.files.noFilesPass', { pass: scanFilesPass }) }}
              </template>
            </div>

            <!-- File list: terminal-style ASCII tree with suspicious markers
                 + inline finding-title chips. We don't try to render an
                 actual nested tree — paginated flat list keeps the
                 implementation simple and matches the previous version of
                 this viewer (commit 409ca437). -->
            <div v-else class="space-y-1 font-mono text-xs max-h-96 overflow-auto pr-2">
              <div
                v-for="(file, idx) in scanFiles"
                :key="file.path"
                class="flex items-start gap-2 py-0.5"
                :class="file.suspicious ? 'bg-error/5 -mx-2 px-2 rounded' : ''"
              >
                <span class="text-base-content/30 select-none w-4 text-right shrink-0">{{ idx === scanFiles.length - 1 ? '└' : '├' }}</span>
                <span v-if="file.suspicious" class="text-error shrink-0" :title="$t('security.scanReport.files.fileHasFinding')">●</span>
                <span v-else class="text-base-content/20 shrink-0">○</span>
                <code
                  class="break-all"
                  :class="file.suspicious ? 'text-error font-medium' : 'text-base-content/80'"
                >{{ file.path }}</code>
                <div v-if="file.findings && file.findings.length" class="flex flex-wrap gap-1 ml-auto shrink-0">
                  <span
                    v-for="(t, i) in file.findings.slice(0, 3)"
                    :key="i"
                    class="badge badge-xs badge-error badge-outline whitespace-nowrap"
                    :title="t"
                  >{{ truncateFindingTitle(t) }}</span>
                  <span v-if="file.findings.length > 3" class="badge badge-xs badge-ghost">
                    +{{ file.findings.length - 3 }}
                  </span>
                </div>
              </div>
            </div>

            <!-- Pagination: load-more button when has_more, plus a small
                 footer with totals. -->
            <div v-if="scanFiles.length > 0" class="flex items-center justify-between mt-3 pt-2 border-t border-base-200 text-xs text-base-content/60">
              <span>
                {{ $t('security.scanReport.files.showing', { shown: scanFiles.length, total: scanFilesMeta.total }) }}
                <span v-if="scanContext && (scanContext.total_size_bytes ?? 0) > 0">
                  · {{ formatFileSize(scanContext.total_size_bytes) }}
                </span>
              </span>
              <button
                v-if="scanFilesMeta.has_more"
                class="btn btn-xs btn-ghost"
                :disabled="scanFilesLoading"
                @click="loadMoreFiles"
              >
                <span v-if="scanFilesLoading" class="loading loading-spinner loading-xs"></span>
                {{ $t('security.scanReport.files.loadMore') }}
              </button>
            </div>
          </div>
        </div>
      </div>

      <!-- Scanner Execution Logs -->
      <div v-if="report.scanner_statuses && report.scanner_statuses.length > 0" class="collapse collapse-arrow bg-base-100 shadow-md">
        <input type="checkbox" />
        <div class="collapse-title font-medium">
          {{ $t('security.scanReport.logs.title') }}
          <span class="badge badge-sm badge-ghost ml-2">{{ $t('security.scanReport.logs.scanners', { count: report.scanner_statuses.length }) }}</span>
        </div>
        <div class="collapse-content">
          <div class="space-y-4">
            <div v-for="ss in report.scanner_statuses" :key="ss.scanner_id" class="border border-base-300 rounded-lg p-3">
              <div class="flex items-center justify-between mb-2">
                <span class="font-medium">{{ scannerDisplayName(ss.scanner_id) }}</span>
                <div class="flex items-center gap-2">
                  <span class="badge badge-sm" :class="{
                    'badge-success': ss.status === 'completed',
                    'badge-error': ss.status === 'failed',
                    'badge-info': ss.status === 'running',
                    'badge-ghost': !ss.status,
                  }">{{ ss.status || $t('security.scanReport.logs.unknown') }}</span>
                  <span v-if="ss.findings_count" class="text-xs text-base-content/60">{{ $t('security.scanReport.logs.findings', { count: ss.findings_count }) }}</span>
                  <span v-if="ss.exit_code !== undefined && ss.exit_code !== 0" class="text-xs text-error">{{ $t('security.scanReport.logs.exit', { code: ss.exit_code }) }}</span>
                </div>
              </div>
              <div v-if="ss.error" class="text-sm text-error mb-2">{{ ss.error }}</div>
              <div v-if="ss.stdout" class="mb-2">
                <div class="text-xs text-base-content/50 mb-1" data-i18n-ignore>stdout</div>
                <pre class="bg-base-200 text-xs p-3 rounded-lg max-h-48 overflow-auto whitespace-pre-wrap break-words">{{ ss.stdout }}</pre>
              </div>
              <div v-if="ss.stderr">
                <div class="text-xs text-base-content/50 mb-1" data-i18n-ignore>stderr</div>
                <pre class="bg-base-200 text-xs p-3 rounded-lg max-h-48 overflow-auto whitespace-pre-wrap break-words text-warning">{{ ss.stderr }}</pre>
              </div>
              <div v-if="!ss.stdout && !ss.stderr && !ss.error" class="text-xs text-base-content/40 italic">{{ $t('security.scanReport.logs.noOutput') }}</div>
            </div>
          </div>
        </div>
      </div>

      <!-- Server Status & Actions -->
      <div class="card bg-base-100 shadow-xl">
        <div class="card-body py-4">
          <div class="flex items-center justify-between">
            <div class="flex items-center gap-3">
              <span class="text-sm text-base-content/60">{{ $t('security.scanReport.serverStatus.label') }}</span>
              <span v-if="serverStatus === 'loading'" class="loading loading-spinner loading-xs"></span>
              <span v-else class="badge" :class="{
                'badge-success': serverAdminState === 'enabled',
                'badge-warning': serverAdminState === 'disabled',
                'badge-error': serverAdminState === 'quarantined',
              }">{{ serverAdminState }}</span>
            </div>
            <div class="flex gap-2">
              <button
                v-if="serverAdminState === 'enabled' && reportStatus === 'dangerous'"
                @click="quarantineServer"
                :disabled="actionLoading"
                class="btn btn-error btn-sm"
              >
                <span v-if="actionLoading" class="loading loading-spinner loading-xs"></span>
                {{ $t('security.scanReport.serverStatus.quarantine') }}
              </button>
              <button
                v-if="serverAdminState === 'quarantined'"
                @click="approveServer"
                :disabled="actionLoading || hasUnresolvedCritical"
                class="btn btn-success btn-sm"
                :title="hasUnresolvedCritical ? $t('security.scanReport.serverStatus.approveBlockedTip') : $t('security.scanReport.serverStatus.approveTip')"
              >
                <span v-if="actionLoading" class="loading loading-spinner loading-xs"></span>
                {{ $t('security.scanReport.serverStatus.review') }}
              </button>
              <button
                v-if="serverAdminState === 'quarantined' && hasUnresolvedCritical"
                @click="forceApproveServer"
                :disabled="actionLoading"
                data-test="scan-report-force-approve"
                class="btn btn-error btn-sm"
                :title="$t('security.scanReport.serverStatus.forceTip')"
              >
                <span v-if="actionLoading" class="loading loading-spinner loading-xs"></span>
                {{ $t('security.scanReport.serverStatus.reviewDangerous') }}
              </button>
              <button
                v-if="serverAdminState === 'quarantined'"
                @click="rejectServer"
                :disabled="actionLoading"
                class="btn btn-outline btn-warning btn-sm"
                :title="$t('security.scanReport.serverStatus.rejectTip')"
              >
                <span v-if="actionLoading" class="loading loading-spinner loading-xs"></span>
                {{ $t('security.scanReport.serverStatus.reject') }}
              </button>
            </div>
          </div>
        </div>
      </div>
    </template>
  </div>
</template>

<script setup lang="ts">
import { ref, computed, nextTick, onMounted } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import api from '@/services/api'
import { formatDateTime } from '@/utils/datetime'
import { useServersStore } from '@/stores/servers'
import { useSystemStore } from '@/stores/system'
import { displayFieldPath, findingFields } from '@/utils/findingFields'
import { parseToolLocation, toolFocusPath } from '@/utils/toolLocation'
import type { SecurityScanFinding, ThreatType } from '@/types/api'

const serversStore = useServersStore()
const systemStore = useSystemStore()
const { t } = useI18n()
const route = useRoute()
const router = useRouter()

const props = defineProps<{
  jobId: string
}>()

const rootEl = ref<HTMLElement | null>(null)
const loading = ref(false)
const error = ref('')
const report = ref<any>(null)

/**
 * Route for a finding whose `location` names a tool on this report's server, or
 * null when it names something else (a file path, or another scanner's
 * "tool:"/"prompt:"/"resource:" form). `report.server_name` is the strongest
 * available guard, so the parse is anchored to it rather than to a heuristic.
 */
function toolLocationLink(location?: string | null): string | null {
  const parsed = parseToolLocation(location, { expectedServer: report.value?.server_name })
  return parsed ? toolFocusPath(parsed.server, parsed.tool) : null
}
const actionLoading = ref(false)
const serverStatus = ref<'loading' | 'loaded'>('loading')
const serverAdminState = ref('unknown')

const scannerNames: Record<string, string> = {
  'mcp-ai-scanner': 'MCP AI Scanner',
  'trivy': 'Trivy',
  'cisco-mcp-scanner': 'Cisco MCP Scanner',
  'mcp-scan': 'MCP Scan (Invariant)',
}

function scannerDisplayName(id: string): string {
  return scannerNames[id] || id
}

// Spec 077 unified report — a finding's contributing sources. Prefers the
// merged `sources` list; falls back to the single `scanner` id for legacy
// findings that predate multi-source attribution.
function findingSources(finding: SecurityScanFinding): string[] {
  if (finding.sources && finding.sources.length > 0) return finding.sources
  if (finding.scanner) return [finding.scanner]
  return []
}

// True when ≥2 independent scanners agreed on a finding (consensus).
function findingHasConsensus(finding: SecurityScanFinding): boolean {
  return findingSources(finding).length > 1
}

function findingSourcesLabel(finding: SecurityScanFinding): string {
  return findingSources(finding).map(scannerDisplayName).join(', ')
}

// Scan context from the aggregated report (populated from job's ScanContext)
const scanContext = computed(() => {
  return report.value?.scan_context || null
})

// Status display. Spec 077 FR-014 verdict purity: the badge shows the
// tier-driven, baseline-only `verdict` computed server-side with the SAME
// predicate as the server-list status, so this page can never say "dangerous"
// while the server list says "clean" (a tierless deep-scan/external finding
// never moves the verdict). Raw summary counts remain only as a fallback for
// reports served by a core that predates the verdict field.
const reportStatus = computed(() => {
  if (!report.value) return 'unknown'
  if (report.value.scan_complete === false) return 'incomplete'
  if (report.value.empty_scan) return 'empty'
  if (!report.value.findings || report.value.findings.length === 0) return 'clean'
  if (report.value.verdict) return report.value.verdict
  if (report.value.summary?.dangerous > 0) return 'dangerous'
  if (report.value.summary?.warnings > 0) return 'warnings'
  return 'clean'
})

// Threat tiles use the tier-driven buckets (finding_counts) matching the
// server list exactly (Spec 077 FR-014): a tierless deep-scan "dangerous"
// finding counts as a warning on BOTH surfaces. Falls back to the raw
// threat-level summary for pre-Spec-077 payloads.
const threatCounts = computed(() => {
  const r = report.value
  const fc = r?.finding_counts
  if (fc) {
    return { dangerous: fc.dangerous ?? 0, warnings: fc.warning ?? 0, info: fc.info ?? 0, total: fc.total ?? 0 }
  }
  return {
    dangerous: r?.summary?.dangerous ?? 0,
    warnings: r?.summary?.warnings ?? 0,
    info: r?.summary?.info_level ?? 0,
    total: r?.summary?.total ?? 0,
  }
})

const statusBadgeClass = computed(() => {
  switch (reportStatus.value) {
    case 'dangerous': return 'badge-error'
    case 'warnings': return 'badge-warning'
    case 'incomplete': return 'badge-error'
    case 'empty': return 'badge-warning'
    case 'clean': return 'badge-success'
    default: return 'badge-ghost'
  }
})

const riskScoreClass = computed(() => {
  const score = report.value?.risk_score ?? 0
  if (score >= 70) return 'badge-error'
  if (score >= 30) return 'badge-warning'
  return 'badge-success'
})

// --- Hold-evidence → finding highlighting (spec 088 T018 / FR-011) ---
// A held tool change links here with repeatable `?signal=` params carrying the
// FULL raw deterministic check ids (e.g. "tpa.TPA-2026-0001.hidden_instruction").
// Display surfaces may shorten a TPA signal to its signature id; the query never
// does, so the intersection with `findings[].signals` is exact — a shortened
// label or a prefix must NOT match.
//
// The link is best effort by construction: hold evidence carries no report or
// finding identifier (internal/storage/models.go), and a tool-change hold comes
// from a synchronous in-process scan that persists no report at all. Zero
// matches therefore renders the report exactly as it would render without the
// params — no highlight, no banner, no claim.
const highlightSignals = computed<Set<string>>(() => {
  const raw = route.query.signal
  const values = Array.isArray(raw) ? raw : raw == null ? [] : [raw]
  const out = new Set<string>()
  for (const value of values) {
    if (typeof value !== 'string') continue
    const signal = value.trim()
    if (signal) out.add(signal)
  }
  return out
})

// `?location=` (#2197, set by a tool card's "Open in scan report") narrows the
// signal highlight to one `server:tool`, so a rule that fired on several tools
// highlights only the finding the card was showing. It never highlights alone.
const highlightLocation = computed<string>(() => {
  const raw = route.query.location
  const value = Array.isArray(raw) ? raw[0] : raw
  return typeof value === 'string' ? value : ''
})

function isFindingHighlighted(finding: SecurityScanFinding): boolean {
  if (highlightSignals.value.size === 0) return false
  if (highlightLocation.value && finding.location !== highlightLocation.value) return false
  const signals = finding.signals
  if (!signals || signals.length === 0) return false
  return signals.some((s) => typeof s === 'string' && highlightSignals.value.has(s.trim()))
}

const highlightedFindingCount = computed(() => {
  if (highlightSignals.value.size === 0) return 0
  const findings: SecurityScanFinding[] = report.value?.findings ?? []
  return findings.filter((f) => isFindingHighlighted(f)).length
})

// Bring the first matching finding into view once the report has rendered.
// Scoped to this component's subtree (never document-wide) and optional-called
// so environments without scrollIntoView (jsdom) are a no-op.
async function scrollToFirstHighlight() {
  if (highlightSignals.value.size === 0) return
  await nextTick()
  const target = rootEl.value?.querySelector<HTMLElement>('[data-test="finding-highlighted"]')
  target?.scrollIntoView?.({ behavior: 'smooth', block: 'center' })
}

// Threat type grouping. Real CVE/package findings are routed to the dedicated
// Supply Chain Audit section via the `supply_chain_audit` flag instead of the
// `supply_chain` threat type, so they are filtered out of `groupedFindings`.
// 'uncategorized' is rendered as "Other Findings" so AI-scanner output that
// ClassifyThreat can't pattern-match stays visible instead of silently vanishing.
// Any threat_type not listed here (a newer backend, a third-party scanner) is
// folded into 'uncategorized' too — a finding the risk score counts must never
// be missing from this section.
type DisplayThreatType = Exclude<ThreatType, 'supply_chain'>
const threatTypeLabels: Record<DisplayThreatType, string> = {
  tool_poisoning: 'security.scanReport.threatTypes.toolPoisoning',
  prompt_injection: 'security.scanReport.threatTypes.promptInjection',
  exfiltration: 'security.scanReport.threatTypes.exfiltration',
  rug_pull: 'security.scanReport.threatTypes.rugPull',
  malicious_code: 'security.scanReport.threatTypes.maliciousCode',
  uncategorized: 'security.scanReport.threatTypes.uncategorized',
}
// Render order — the keys of threatTypeLabels.
const typeOrder = Object.keys(threatTypeLabels) as DisplayThreatType[]
const dangerousTypes: DisplayThreatType[] = ['tool_poisoning', 'prompt_injection', 'exfiltration', 'rug_pull', 'malicious_code']

function displayThreatType(raw: string | undefined): DisplayThreatType {
  return raw && Object.prototype.hasOwnProperty.call(threatTypeLabels, raw) ? (raw as DisplayThreatType) : 'uncategorized'
}

interface FindingGroup {
  type: DisplayThreatType
  label: string
  findings: SecurityScanFinding[]
  defaultOpen: boolean
  badgeClass: string
}

const groupedFindings = computed<FindingGroup[]>(() => {
  if (!report.value?.findings) return []

  // Pull out CVE/package findings; they render in the Supply Chain Audit section.
  // Everything else is grouped by threat_type regardless of which pass produced it,
  // so AI-scanner findings that only surface during the deep Pass 2 scan land in
  // their proper category instead of the CVE list.
  const nonCveFindings = report.value.findings.filter(
    (f: SecurityScanFinding) => !f.supply_chain_audit
  )

  const groups = new Map<DisplayThreatType, SecurityScanFinding[]>()
  for (const f of nonCveFindings) {
    // Unknown types — and legacy threat_type === 'supply_chain' on a non-CVE
    // finding — fold into 'uncategorized' so they stay visible.
    const type = displayThreatType(f.threat_type)
    if (!groups.has(type)) groups.set(type, [])
    groups.get(type)!.push(f)
  }

  const result: FindingGroup[] = []
  for (const type of typeOrder) {
    const findings = groups.get(type)
    if (!findings) continue
    const hasDangerous = findings.some(f => f.threat_level === 'dangerous')
    result.push({
      type,
      label: t(threatTypeLabels[type]),
      findings,
      // A highlighted finding must not be hidden inside a collapsed group —
      // scrolling to something invisible helps nobody (spec 088 FR-011).
      defaultOpen: dangerousTypes.includes(type) || findings.some((f) => isFindingHighlighted(f)),
      badgeClass: hasDangerous ? 'badge-error' : findings.some(f => f.threat_level === 'warning') ? 'badge-warning' : 'badge-info',
    })
  }
  return result
})

const supplyChainFindings = computed<SecurityScanFinding[]>(() => {
  if (!report.value?.findings) return []
  return report.value.findings.filter((f: SecurityScanFinding) => f.supply_chain_audit === true)
})

const supplyChainHasDangerous = computed(() => {
  return supplyChainFindings.value.some(f => f.threat_level === 'dangerous')
})

const supplyChainHasWarnings = computed(() => {
  return supplyChainFindings.value.some(f => f.threat_level === 'warning')
})

function formatDate(dateStr: string): string {
  return formatDateTime(dateStr)
}

async function loadReport() {
  loading.value = true
  error.value = ''
  try {
    const res = await api.getScanReportByJobId(props.jobId)
    if (res.success && res.data) {
      report.value = res.data
    } else {
      error.value = res.error || t('security.scanReport.errors.loadFailed')
    }
  } catch (e: any) {
    error.value = e.message
  } finally {
    loading.value = false
  }
}

async function loadServerStatus() {
  if (!report.value?.server_name) return
  serverStatus.value = 'loading'
  try {
    const res = await api.getServers()
    if (res.success && res.data?.servers) {
      const server = res.data.servers.find((s: any) => s.name === report.value.server_name)
      if (server?.health?.admin_state) {
        serverAdminState.value = server.health.admin_state
      } else {
        serverAdminState.value = 'unknown'
      }
    }
  } catch {
    serverAdminState.value = 'unknown'
  } finally {
    serverStatus.value = 'loaded'
  }
}

async function quarantineServer() {
  if (!report.value?.server_name) return
  if (!confirm(t('security.scanReport.confirms.quarantine', { name: report.value.server_name }))) return
  actionLoading.value = true
  try {
    await api.quarantineServer(report.value.server_name)
    await loadServerStatus()
  } finally {
    actionLoading.value = false
  }
}

// F-04: Go through the security-aware approval path instead of the legacy
// unquarantine endpoint. hasUnresolvedCritical disables the primary Approve
// button so the user must use Force Approve explicitly. It mirrors the
// backend approval gate (Spec 077 FR-021: hard-tier BASELINE findings only)
// via the tier-driven finding_counts — a tierless deep-scan/external finding
// or a non-blocking soft finding with "critical" severity must not lock the
// Approve button when the backend would accept. Raw summary.critical is only
// a fallback for payloads that predate finding_counts.
//
// UX audit F09: the Force Approve confirmation used to count raw
// summary.critical while this predicate counted finding_counts.dangerous, so a
// server the backend was refusing on two hard-tier findings was offered up as
// "despite 0 critical finding(s)". One number now, shared, and worded with the
// backend's own noun ("dangerous (hard-tier)", the 409 text).
const blockingFindingCount = computed(() => {
  const fc = report.value?.finding_counts
  if (fc) return fc.dangerous ?? 0
  return report.value?.summary?.critical ?? 0
})

const hasUnresolvedCritical = computed(() => blockingFindingCount.value > 0)

async function approveServer() {
  if (!report.value?.server_name) return
  await router.push(`/review/${encodeURIComponent(report.value.server_name)}`)
}

async function forceApproveServer() {
  if (!report.value?.server_name) return
  await router.push(`/review/${encodeURIComponent(report.value.server_name)}`)
}

async function rejectServer() {
  if (!report.value?.server_name) return
  if (!confirm(t('security.scanReport.confirms.reject', { name: report.value.server_name }))) return
  actionLoading.value = true
  try {
    const res = await api.securityReject(report.value.server_name)
    if (!res.success) throw new Error(res.error || t('security.scanReport.errors.rejectFailed'))
    systemStore.addToast({
      type: 'success',
      title: t('security.scanReport.toasts.rejectedTitle'),
      message: t('security.scanReport.toasts.rejectedMessage', { name: report.value.server_name }),
    })
    await loadServerStatus()
  } catch (err) {
    systemStore.addToast({
      type: 'error',
      title: t('security.scanReport.toasts.rejectFailedTitle'),
      message: err instanceof Error ? err.message : t('security.scanReport.errors.unknown'),
    })
  } finally {
    actionLoading.value = false
  }
}

// --- Scanned Files viewer ---
// File viewer is lazy-loaded on first expand to avoid pulling potentially
// 10K+ entries on every report view. Backend is paginated; we load 100 at
// a time and surface a "Load more" button when has_more is set. Only the
// file LIST (paths + per-file finding attribution) is shown — file content
// is not persisted alongside the scan record (the temp source dir is
// cleaned up after the scan), so a content viewer would require either
// re-extracting on demand or persisting source.
interface ScannedFile {
  path: string
  suspicious: boolean
  findings?: string[]
}

const filesExpanded = ref(false)
const filesLoaded = ref(false)
const scanFiles = ref<ScannedFile[]>([])
const scanFilesLoading = ref(false)
const scanFilesPass = ref<1 | 2>(1)
const suspiciousOnly = ref(false)
const scanFilesMeta = ref<{
  total: number
  has_more: boolean
  suspicious_count: number
  offset: number
}>({ total: 0, has_more: false, suspicious_count: 0, offset: 0 })

async function loadScanFiles(offset: number) {
  if (!report.value?.server_name) return
  scanFilesLoading.value = true
  try {
    const response = await api.getScanFiles(
      report.value.server_name,
      100,
      offset,
      scanFilesPass.value,
      suspiciousOnly.value,
    )
    if (response.success && response.data) {
      const incoming = (response.data.files as ScannedFile[]) || []
      scanFiles.value = offset === 0 ? incoming : [...scanFiles.value, ...incoming]
      scanFilesMeta.value = {
        total: response.data.total_files || 0,
        has_more: response.data.has_more || false,
        suspicious_count: response.data.suspicious_count || 0,
        offset: offset + incoming.length,
      }
      filesLoaded.value = true
    }
  } catch {
    // Silently fail — the rest of the report is still useful and the user
    // can retry by toggling the disclosure or switching the pass selector.
  } finally {
    scanFilesLoading.value = false
  }
}

async function onScannedFilesToggle(event: Event) {
  const checkbox = event.target as HTMLInputElement
  filesExpanded.value = checkbox.checked
  if (checkbox.checked && !filesLoaded.value) {
    await loadScanFiles(0)
  }
}

async function loadMoreFiles() {
  await loadScanFiles(scanFilesMeta.value.offset)
}

async function switchFilesPass(pass: 1 | 2) {
  if (scanFilesPass.value === pass) return
  scanFilesPass.value = pass
  scanFiles.value = []
  filesLoaded.value = false
  await loadScanFiles(0)
}

async function onSuspiciousFilterChange() {
  // Reset list and reload when the filter toggles. The backend applies the
  // filter server-side so we don't accidentally hide a "suspicious_count"
  // value from the unfiltered totals.
  scanFiles.value = []
  filesLoaded.value = false
  await loadScanFiles(0)
}

// Heuristic: trim long finding titles so they fit in the inline chip
// without overflowing. The full title is preserved in the chip's title
// attribute (browser-native tooltip).
function truncateFindingTitle(title: string): string {
  if (!title) return ''
  if (title.length <= 28) return title
  return title.slice(0, 26) + '…'
}

function formatFileSize(bytes: number): string {
  if (!bytes || bytes <= 0) return '0 B'
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`
  if (bytes < 1024 * 1024 * 1024) return `${(bytes / (1024 * 1024)).toFixed(1)} MB`
  return `${(bytes / (1024 * 1024 * 1024)).toFixed(1)} GB`
}

onMounted(async () => {
  await loadReport()
  await scrollToFirstHighlight()
  await loadServerStatus()
})
</script>
