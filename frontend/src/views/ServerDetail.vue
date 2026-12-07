<template>
  <div ref="rootEl" class="space-y-6 touch-44">
    <!-- Loading State -->
    <div v-if="loading" class="text-center py-12">
      <span class="loading loading-spinner loading-lg"></span>
      <p class="mt-4">Loading server details...</p>
    </div>

    <!-- Error State -->
    <div v-else-if="error" class="alert alert-error">
      <svg class="w-6 h-6" fill="none" stroke="currentColor" viewBox="0 0 24 24">
        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 8v4m0 4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
      </svg>
      <div>
        <h3 class="font-bold">Failed to load server details</h3>
        <div class="text-sm">{{ error }}</div>
      </div>
      <button @click="loadServerDetails" class="btn btn-sm">
        Try Again
      </button>
    </div>

    <!-- Server Not Found -->
    <div v-else-if="!server" class="text-center py-12">
      <svg class="w-16 h-16 mx-auto mb-4 opacity-50" fill="none" stroke="currentColor" viewBox="0 0 24 24">
        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M5 12h14M5 12a2 2 0 01-2-2V6a2 2 0 012-2h14a2 2 0 012 2v4a2 2 0 01-2 2M5 12a2 2 0 00-2 2v4a2 2 0 002 2h14a2 2 0 002-2v-4a2 2 0 00-2-2" />
      </svg>
      <h3 class="text-xl font-semibold mb-2">Server not found</h3>
      <p class="text-base-content/70 mb-4">
        The server "{{ serverName }}" was not found.
      </p>
      <router-link to="/servers" class="btn btn-primary">
        Back to Servers
      </router-link>
    </div>

    <!-- Server Details -->
    <div v-else>
      <!-- Header (Spec 134 FR-030): the persistent summary, once: name, status,
           reason, primary action; every other action lives in Actions. -->
      <div class="flex flex-col lg:flex-row lg:justify-between lg:items-start gap-4">
        <div class="min-w-0">
          <div class="breadcrumbs text-sm mb-2 overflow-y-visible">
            <ul>
              <li><router-link to="/servers">Servers</router-link></li>
              <li>{{ displayName }}</li>
            </ul>
          </div>
          <h1 class="text-3xl font-bold break-words" :title="server.name">{{ displayName }}</h1>
          <div class="mt-2 flex flex-wrap items-center gap-x-3 gap-y-1">
            <span data-test="server-status-badge">
              <StatusPill v-if="server.health?.status || isSleeping" :status="server.health?.status" :sleeping="isSleeping" />
              <span v-else :class="['badge badge-lg', statusBadgeClass]">{{ statusBadgeText }}</span>
            </span>
            <span v-if="reasonLine" class="text-sm text-base-content/80 min-w-0 [overflow-wrap:anywhere]" data-test="server-detail-reason">{{ reasonLine }}</span>
          </div>
        </div>

        <div class="flex flex-wrap items-center gap-2">
          <button
            v-if="primaryAction && primaryKind"
            type="button"
            class="btn btn-primary min-h-11"
            :disabled="actionLoading"
            data-test="server-detail-primary-action"
            @click="runPrimaryAction"
          >
            <span v-if="actionLoading" class="loading loading-spinner loading-xs"></span>
            {{ primaryLabel }}
          </button>
          <div class="dropdown lg:dropdown-end">
            <div tabindex="0" role="button" class="btn btn-outline min-h-11" data-test="server-actions-menu">
              Actions
              <svg class="w-4 h-4" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M19 9l-7 7-7-7" />
              </svg>
            </div>
            <ul tabindex="0" class="dropdown-content menu bg-base-100 rounded-box z-[1] w-52 p-2 shadow">
              <li>
                <button @click="toggleEnabled" :disabled="actionLoading">
                  <span v-if="actionLoading" class="loading loading-spinner loading-xs"></span>
                  {{ server.enabled ? 'Disable' : 'Enable' }}
                </button>
              </li>
              <li v-if="server.enabled">
                <button @click="restartServer" :disabled="actionLoading">
                  <span v-if="actionLoading" class="loading loading-spinner loading-xs"></span>
                  {{ isHttpProtocol ? 'Reconnect' : 'Restart' }}
                </button>
              </li>
              <li v-if="canSignIn">
                <button @click="startSignIn" :disabled="actionLoading" data-test="server-detail-menu-login">
                  <span v-if="actionLoading" class="loading loading-spinner loading-xs"></span>
                  {{ !server.health?.sign_in_url && (server.authenticated || server.connected) ? 'Sign in again' : 'Sign in' }}
                </button>
              </li>
              <li v-if="server.enabled && server.connected">
                <button @click="discoverTools" :disabled="actionLoading">
                  <span v-if="actionLoading" class="loading loading-spinner loading-xs"></span>
                  Discover Tools
                </button>
              </li>
              <li>
                <button @click="server.quarantined ? handleApproveClick() : quarantineServer()" :disabled="actionLoading">
                  <span v-if="actionLoading" class="loading loading-spinner loading-xs"></span>
                  {{ server.quarantined ? 'Review' : 'Quarantine' }}
                </button>
              </li>
              <li>
                <button @click="openRename" :disabled="actionLoading" data-test="server-detail-menu-rename">
                  Rename…
                </button>
              </li>
              <li>
                <button @click="refreshData" :disabled="actionLoading">
                  <span v-if="actionLoading" class="loading loading-spinner loading-xs"></span>
                  Refresh
                </button>
              </li>
            </ul>
          </div>
        </div>
      </div>

      <ServerFacts :server="server" :admin-state="adminStateLabel" :admin-state-desc="adminStateDesc" :admin-tone="adminStateTone" :tool-count="serverTools.length" :disabled-tools="blockedToolCount" :primary-action="alertsRegionHasContent ? primaryAction : ''" :primary-label="primaryLabel" @go="goToAttention" />

      <!-- Alerts -->
      <div class="space-y-4" id="server-alerts" ref="alertsRegion" tabindex="-1" data-test="server-alerts">
        <!-- MCP-1821 — calm OAuth Sign-in CTA. Takes precedence over the red
             ErrorPanel whenever the server simply needs the user to sign in
             (health.action==='login' or an MCPX_OAUTH_* code). -->
        <SignInPanel
          v-if="signInState"
          :server-name="server.name"
          :state="signInState"
          :docs-url="server.diagnostic?.docs_url"
          :quarantined="server.quarantined"
          :loading="actionLoading"
          :detail="server.health?.sign_in_url ? server.health?.detail : undefined"
          :sign-in-url="server.health?.sign_in_url"
          @login="triggerOAuth"
        />

        <!-- Spec 044 — structured diagnostic panel (shown when a diagnostic
             with warn/error severity is attached). Replaces the generic
             last_error alert for those cases. -->
        <ErrorPanel
          v-else-if="showDiagnosticPanel"
          :diagnostic="server.diagnostic"
          :server-name="server.name"
          :reconnecting="server.health?.status === 'connecting' && server.health?.level === 'degraded'"
          :reconnecting-detail="server.health?.detail"
          @fixed="handleDiagnosticFixed"
        />

        <!-- Issue #1076 — carries the same quarantine guard as the ErrorPanel
             above it. Without it, suppressing the diagnostic panel would just
             fall through to here and print the identical fault in a different
             red box, directly above the calm quarantine banner. -->
        <div
          v-else-if="server.last_error && !quarantineSuppressesFaultAlerts"
          data-test="server-detail-generic-error"
          class="alert alert-error"
        >
          <svg class="w-6 h-6" fill="none" stroke="currentColor" viewBox="0 0 24 24">
            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 8v4m0 4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
          </svg>
          <div>
            <h3 class="font-bold">Server Error</h3>
            <div class="text-sm">{{ server.last_error }}</div>
          </div>
        </div>

        <!-- Security Quarantine banner (Spec 088 US3). A quarantined server can
             be in four very different situations; the copy, tone and offered
             actions come from deriveQuarantineBannerState, which reads ONLY
             facts the payload carries (trust mode, quarantine flag, scan
             summary). A failed scan is a precaution, never a threat verdict. -->
        <div
          v-if="quarantineBanner"
          data-test="security-quarantine-banner"
          class="soft-banner-wrap flex flex-col sm:flex-row sm:items-center gap-3 rounded px-4 py-3"
          :class="quarantineBannerAlertClass"
        >
          <svg class="w-6 h-6 shrink-0" fill="none" stroke="currentColor" viewBox="0 0 24 24">
            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 9v2m0 4h.01m-6.938 4h13.856c1.54 0 2.502-1.667 1.732-2.5L13.732 4c-.77-.833-1.732-.833-2.5 0L3.732 16.5c-.77.833.192 2.5 1.732 2.5z" />
          </svg>
          <div
            data-test="quarantine-banner-state"
            :data-state="quarantineBanner.state"
            class="flex-1 min-w-0"
          >
            <h3 data-test="quarantine-banner-headline" class="font-bold">{{ quarantineBanner.headline }}</h3>
            <div data-test="quarantine-banner-detail" class="text-sm">{{ quarantineBanner.detail }}</div>
            <!-- Latest scan outcome, when one exists (FR-014). Read-only mirror
                 of `security_scan`; absent entirely until a scan has run. A
                 legacy `not_scanned` status is equivalent to absence
                 (data-model.md) — never render it as an outcome. -->
            <div
              v-if="server.security_scan && server.security_scan.status !== 'not_scanned'"
              data-test="quarantine-scan-summary"
              class="text-sm mt-1 flex flex-wrap items-center gap-x-3 gap-y-1"
            >
              <span class="badge badge-sm badge-outline">{{ server.security_scan.status }}</span>
              <span>Risk score {{ server.security_scan.risk_score ?? 0 }}/100</span>
              <span v-if="server.security_scan.finding_counts">
                {{ server.security_scan.finding_counts.dangerous ?? 0 }} dangerous &bull;
                {{ server.security_scan.finding_counts.warning ?? 0 }} warning &bull;
                {{ server.security_scan.finding_counts.info ?? 0 }} info
              </span>
              <span v-if="server.security_scan.last_scan_at" class="opacity-70">
                {{ formatRelativeTime(server.security_scan.last_scan_at) }}
              </span>
            </div>
          </div>
          <div class="flex items-center gap-2 flex-wrap">
            <router-link
              v-if="quarantineBannerHas('view-report') && latestScanReportPath"
              :to="latestScanReportPath"
              data-test="quarantine-action-view-report"
              class="btn btn-sm btn-outline"
            >View report</router-link>
            <button
              v-else-if="quarantineBannerHas('view-report')"
              type="button"
              data-test="quarantine-action-view-report"
              class="btn btn-sm btn-outline"
              @click="openSecurityTab"
            >View report</button>
            <button
              v-if="quarantineBannerHas('retry-scan')"
              type="button"
              data-test="quarantine-action-retry-scan"
              class="btn btn-sm btn-outline"
              :disabled="scanLoading"
              @click="runScanFromBanner"
            >Retry scan</button>
            <button
              v-if="quarantineBannerHas('run-scan')"
              type="button"
              data-test="quarantine-action-run-scan"
              class="btn btn-sm btn-outline"
              :disabled="scanLoading"
              @click="runScanFromBanner"
            >Run scan</button>
            <button
              v-if="quarantineBannerHas('approve')"
              type="button"
              data-test="quarantine-action-approve"
              @click="handleApproveClick"
              :disabled="actionLoading"
              class="btn btn-sm btn-outline"
            >
              <span v-if="actionLoading" class="loading loading-spinner loading-xs"></span>
              Review &amp; approve
            </button>
          </div>
        </div>
      </div>

      <!-- Tabs (Spec 134 FR-030): Tools, Review and scans, Skills, Logs, Configuration. -->
      <div class="tabs tabs-border overflow-x-auto" role="tablist" aria-label="Server sections">
        <button
          role="tab" :aria-selected="activeTab === 'tools'"
          :class="['tab tab-lg min-h-11', activeTab === 'tools' ? 'tab-active' : '']"
          @click="activeTab = 'tools'"
        >
          Tools ({{ serverTools.length }})
        </button>
        <!-- Spec 088 US4 (FR-016): the deterministic offline baseline scanner always runs, so the scan part is
             always present. Spec 134: Review and the scan part (the former Security tab) share this tab; the
             dot and the spinner of the scan state stay on it. -->
        <button
          role="tab" :aria-selected="reviewScansActive"
          data-test="review-tab"
          :class="['tab tab-lg min-h-11', reviewScansActive ? 'tab-active' : '']"
          @click="openReviewScans"
        >
          <span class="flex items-center gap-2">
            <span
              v-if="securityScanStatus === 'scanning'"
              class="loading loading-spinner loading-xs"
            ></span>
            <span
              v-else
              data-test="security-tab-dot"
              class="inline-block w-2.5 h-2.5 rounded-full"
              :class="securityDotClass"
            ></span>
            Review and scans{{ securityTabSuffix }}
          </span>
        </button>
        <!-- Spec 125: shown when skills are on and the server supports them (or has records); never for a tenant. -->
        <button v-if="skillsTabVisible" role="tab" :aria-selected="activeTab === 'skills'" data-test="skills-tab" :class="['tab tab-lg min-h-11', activeTab === 'skills' ? 'tab-active' : '']" @click="activeTab = 'skills'">Skills</button>
        <!-- Spec 146: upstream instructions review; administrators only (the core sends instructions_status to them alone). -->
        <button v-if="instructionsTabShown" role="tab" :aria-selected="activeTab === 'instructions'" data-test="instructions-tab" :class="['tab tab-lg min-h-11', activeTab === 'instructions' ? 'tab-active' : '']" @click="activeTab = 'instructions'">
          <span class="flex items-center gap-2">Instructions<span v-if="instructionsHeld" class="inline-block w-2.5 h-2.5 rounded-full bg-warning" data-test="instructions-tab-dot" aria-label="needs review"></span></span>
        </button>
        <button
          role="tab" :aria-selected="activeTab === 'logs'"
          :class="['tab tab-lg min-h-11', activeTab === 'logs' ? 'tab-active' : '']"
          @click="activeTab = 'logs'"
        >
          Logs
        </button>
        <button
          role="tab" :aria-selected="activeTab === 'config'"
          :class="['tab tab-lg min-h-11', activeTab === 'config' ? 'tab-active' : '']"
          @click="activeTab = 'config'"
        >
          Configuration
        </button>
      </div>

      <!-- Tab Content -->
      <div class="mt-6">
        <!-- Tools Tab -->
        <div v-if="activeTab === 'tools'">
          <div v-if="toolsLoading" class="text-center py-8">
            <span class="loading loading-spinner loading-lg"></span>
            <p class="mt-2">Loading tools...</p>
          </div>

          <div v-else-if="toolsError" class="alert alert-error">
            <svg class="w-6 h-6" fill="none" stroke="currentColor" viewBox="0 0 24 24">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 8v4m0 4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
            </svg>
            <span>{{ toolsError }}</span>
            <button @click="loadTools" class="btn btn-sm">Retry</button>
          </div>

          <!-- UX audit F08: this list is empty for three different reasons and
               used to say the same thing for all of them. A quarantined
               server's tool definitions are WITHHELD by design (kept out of the
               state snapshot and the search index — internal/runtime/tool_quarantine.go),
               not absent, and blaming the disconnection is doubly misleading
               because the disconnection is itself part of the quarantine. The
               Security tab meanwhile asks the operator to review those very
               definitions, so "blocked" must stop reading as "empty". -->
          <div v-else-if="serverTools.length === 0" data-test="server-tools-empty" class="text-center py-8">
            <svg class="w-16 h-16 mx-auto mb-4 opacity-50" fill="none" stroke="currentColor" viewBox="0 0 24 24">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M10.325 4.317c.426-1.756 2.924-1.756 3.35 0a1.724 1.724 0 002.573 1.066c1.543-.94 3.31.826 2.37 2.37a1.724 1.724 0 001.065 2.572c1.756.426 1.756 2.924 0 3.35a1.724 1.724 0 00-1.066 2.573c.94 1.543-.826 3.31-2.37 2.37a1.724 1.724 0 00-2.572 1.065c-.426 1.756-2.924 1.756-3.35 0a1.724 1.724 0 00-2.573-1.066c-1.543.94-3.31-.826-2.37-2.37a1.724 1.724 0 00-1.065-2.572c-1.756-.426-1.756-2.924 0-3.35a1.724 1.724 0 001.066-2.573c-.94-1.543.826-3.31 2.37-2.37.996.608 2.296.07 2.572-1.065z" />
            </svg>
            <h3 class="text-xl font-semibold mb-2">{{ toolsEmptyHeading }}</h3>
            <p class="text-base-content/70">{{ toolsEmptyBody }}</p>
            <button
              v-if="server.quarantined"
              type="button"
              data-test="server-tools-empty-security"
              class="btn btn-sm btn-outline mt-4"
              @click="activeTab = 'review'"
            >Open Review</button>
          </div>

          <div v-else class="space-y-4">
            <!-- Flagged tool descriptions (TPA inline findings, phase 1).
                 Reads the scan report that onMounted already loads for every
                 tab — no extra request — and renders nothing when the server
                 has no tool-level findings. -->
            <FlaggedToolsPanel
              :groups="flaggedToolGroups"
              :present-tools="presentToolNames"
              @show-in-description="showToolInDescription"
            />

            <!-- Tool Quarantine Panel (Spec 032) -->
            <div v-if="quarantinedTools.length > 0" data-test="tool-quarantine-banner" class="soft-banner-wrap tone-review flex flex-col sm:flex-row sm:items-center gap-3 rounded px-4 py-3 mb-4">
              <svg class="w-6 h-6 shrink-0" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 9v2m0 4h.01m-6.938 4h13.856c1.54 0 2.502-1.667 1.732-3L13.732 4c-.77-1.333-2.694-1.333-3.464 0L3.34 16c-.77 1.333.192 3 1.732 3z" />
              </svg>
              <div class="flex-1">
                <h3 class="font-bold">Tool Quarantine</h3>
                <div class="text-sm">
                  {{ quarantinedTools.length }} tool(s) require approval before they can be used by AI agents.
                </div>
                <!-- MCP-2917: subtle, dismissible hint explaining where pending
                     tools come from and how to opt out of tool-level approval.
                     Spec 088 FR-021: the deprecated `skip_quarantine` advice is
                     gone — trust mode is the supported control, so the hint
                     routes to the selector on the Configuration tab. -->
                <div
                  v-if="!quarantineHintDismissed"
                  data-test="quarantine-hint"
                  class="text-xs opacity-70 mt-1 flex items-start gap-1"
                >
                  <span>
                    Pending tools come from tool-level quarantine. How this server's tool changes
                    get approved is governed by its trust mode —
                    <button
                      type="button"
                      data-test="quarantine-hint-trust-mode"
                      class="link link-hover font-medium"
                      @click="activeTab = 'config'"
                    >set it on the Configuration tab</button>.
                    <strong>Scan</strong> approves new tools automatically only on a clean security
                    scan and holds changes for review; <strong>Auto</strong> trusts them without scanning.
                  </span>
                  <button
                    type="button"
                    data-test="quarantine-hint-dismiss"
                    @click="quarantineHintDismissed = true"
                    class="btn btn-ghost btn-xs px-1 -mt-0.5"
                    aria-label="Dismiss hint"
                  >✕</button>
                </div>
              </div>
              <div class="flex items-center gap-2">
                <!-- Spec 088 FR-011: hold evidence points at the server's latest
                     scan report, but this server has never been scanned (the
                     `security_scan` field is omitted entirely until it has), so
                     offer the scan instead of a dead link. -->
                <button
                  v-if="heldEvidenceNeedsScan"
                  type="button"
                  data-test="hold-evidence-run-scan"
                  @click="runScanFromBanner"
                  :disabled="scanLoading"
                  class="btn btn-sm btn-outline"
                >
                  Run security scan
                </button>
                <button
                  data-test="quarantine-approve-all"
                  @click="approveAllTools"
                  :disabled="approvalLoading"
                  class="btn btn-sm btn-outline"
                >
                  <span v-if="approvalLoading" class="loading loading-spinner loading-xs"></span>
                  Review all tools
                </button>
                <!-- MCP-2199: reject every quarantined tool (reversible). -->
                <button
                  data-test="quarantine-block-all"
                  @click="blockAllTools"
                  :disabled="approvalLoading"
                  class="btn btn-sm btn-outline btn-error"
                >
                  <span v-if="approvalLoading" class="loading loading-spinner loading-xs"></span>
                  Block All
                </button>
              </div>
            </div>

            <!-- Quarantined Tools List -->
            <div v-if="quarantinedTools.length > 0" data-test="tool-quarantine-list" class="space-y-3 mb-6">
              <div
                v-for="tool in quarantinedTools"
                :key="'q-' + tool.tool_name"
                class="card bg-base-200 border-l-4"
                :class="tool.status === 'changed' ? 'border-error' : 'border-warning'"
              >
                <div class="card-body py-3 px-4">
                  <div class="flex items-center justify-between">
                    <div class="flex-1">
                      <div class="flex items-center gap-2">
                        <h4 class="font-semibold">{{ tool.tool_name }}</h4>
                        <span
                          class="badge badge-sm"
                          :class="tool.status === 'changed' ? 'badge-error' : 'badge-warning'"
                        >
                          {{ tool.status }}
                        </span>
                      </div>
                      <!-- Spec 088 US2: WHY this change is held — reason, verdict
                           and matched signature ids (TPA ids first, never
                           collapsed). Sits directly above the description /
                           before-after diff so the evidence reads alongside the
                           change itself (FR-008/FR-010). Renders nothing at all
                           for records that carry no evidence (FR-012). -->
                      <HoldEvidenceBadge
                        :evidence="toolHoldEvidence(tool.tool_name)"
                        :report-path="latestScanReportPath"
                        :data-tool="tool.tool_name"
                        class="mt-1.5"
                      />
                      <p
                        v-if="tool.status !== 'changed' || computeToolDiffSections(tool).length === 0"
                        class="text-sm text-base-content/70 mt-1"
                      >{{ tool.description }}</p>
                      <!-- Per-field before/after diff for changed tools: a tool is
                           flagged "changed" when its description, input schema, OR
                           output schema differs from the approved version (MCP-2096).
                           Render one section per field that actually changed so a
                           schema-only change isn't an invisible phantom diff. -->
                      <div
                        v-if="tool.status === 'changed' && computeToolDiffSections(tool).length > 0"
                        class="mt-2 space-y-3 text-xs"
                        data-test="tool-diff"
                      >
                        <div
                          v-for="section in computeToolDiffSections(tool)"
                          :key="section.key"
                          :data-test="'tool-diff-' + section.key"
                        >
                          <div class="text-xs font-semibold text-base-content/80 mb-0.5">{{ section.label }}</div>
                          <div v-if="section.hint" class="text-xs text-base-content/50 mb-1">{{ section.hint }}</div>
                          <div class="space-y-2">
                            <div>
                              <div class="text-xs font-semibold uppercase tracking-wide text-base-content/60 mb-1">Before (approved)</div>
                              <div class="bg-error/5 border border-error/20 px-2 py-1.5 rounded font-mono leading-relaxed whitespace-pre-wrap">
                                <template v-for="(part, i) in computeWordDiff(section.before, section.after)" :key="'b'+i">
                                  <span v-if="part.type === 'removed'" class="bg-error/20 text-error font-semibold px-0.5 rounded">{{ part.text }}</span>
                                  <span v-else-if="part.type === 'same'">{{ part.text }}</span>
                                </template>
                              </div>
                            </div>
                            <div>
                              <div class="text-xs font-semibold uppercase tracking-wide text-base-content/60 mb-1">After (current)</div>
                              <div class="bg-success/5 border border-success/20 px-2 py-1.5 rounded font-mono leading-relaxed whitespace-pre-wrap">
                                <template v-for="(part, i) in computeWordDiff(section.before, section.after)" :key="'a'+i">
                                  <span v-if="part.type === 'added'" class="bg-success/20 text-success font-semibold px-0.5 rounded">{{ part.text }}</span>
                                  <span v-else-if="part.type === 'same'">{{ part.text }}</span>
                                </template>
                              </div>
                            </div>
                          </div>
                        </div>
                      </div>
                    </div>
                    <template v-if="isToolConfigDenied(tool.tool_name)">
                      <span
                        class="badge badge-neutral badge-sm ml-4 self-center"
                        title="Tool is denied by mcp_config.json; approval has no effect while the config lock is active"
                      ><UiIcon name="lock" class="w-3 h-3 inline" /> locked by config</span>
                    </template>
                    <div v-else class="flex items-center gap-2 ml-4 self-center">
                      <button
                        :data-test="'quarantine-approve-' + tool.tool_name"
                        @click="approveTool(tool.tool_name)"
                        :disabled="approvalLoading"
                        class="btn btn-sm btn-outline"
                      >
                        Review
                      </button>
                      <!-- MCP-2199: reject this quarantined tool (reversible). -->
                      <button
                        :data-test="'quarantine-block-' + tool.tool_name"
                        @click="blockTool(tool.tool_name)"
                        :disabled="approvalLoading"
                        class="btn btn-sm btn-outline btn-error"
                      >
                        Block
                      </button>
                    </div>
                  </div>
                </div>
              </div>
            </div>

            <div class="flex flex-col lg:flex-row lg:justify-between lg:items-center gap-3">
              <div>
                <h3 class="text-lg font-semibold">Available Tools</h3>
                <p class="text-base-content/70">Tools provided by {{ server.name }}</p>
              </div>
              <div class="flex items-center gap-2 flex-wrap">
                <!--
                  Bulk Enable/Disable. Both buttons surface only when there's
                  something for them to do — "Enable All" appears when at
                  least one tool is currently disabled, "Disable All" when at
                  least one is currently enabled. That way the action label
                  always matches a real, observable outcome.
                -->
                <button
                  v-if="hasDisabledTool"
                  class="btn btn-sm btn-success"
                  :disabled="bulkToolToggleLoading"
                  @click="bulkToggleAllTools(true)"
                  data-test="tools-enable-all"
                >
                  <span v-if="bulkToolToggleLoading" class="loading loading-spinner loading-xs"></span>
                  Enable All
                </button>
                <button
                  v-if="hasEnabledTool"
                  class="btn btn-sm btn-outline"
                  :disabled="bulkToolToggleLoading"
                  @click="bulkToggleAllTools(false)"
                  data-test="tools-disable-all"
                >
                  <span v-if="bulkToolToggleLoading" class="loading loading-spinner loading-xs"></span>
                  Disable All
                </button>
                <div class="form-control">
                  <input
                    v-model="toolSearch"
                    type="text"
                    placeholder="Search tools..."
                    class="input input-bordered input-sm w-64"
                  />
                </div>
              </div>
            </div>

            <div class="grid grid-cols-1 lg:grid-cols-2 gap-4">
              <div
                v-for="tool in filteredTools"
                :id="toolCardId(tool.name)"
                :key="tool.name"
                tabindex="-1"
                class="card shadow-md transition-colors scroll-mt-4"
                :class="[
                  isToolEnabled(tool.name) ? 'bg-base-100' : 'bg-base-200/70 border border-base-300',
                  focusedToolName === tool.name ? 'ring-2 ring-primary ring-offset-2 ring-offset-base-100' : '',
                ]"
              >
                <div class="card-body">
                  <!--
                    Header row: title + status badges on the left, the
                    per-tool toggle pinned to the top-right corner so it's
                    the first thing the eye lands on. The toggle itself
                    stays in the bright base-content layer (no opacity)
                    even when the tool is disabled — only the description /
                    annotations / View Schema button below dim so the user
                    can tell at a glance the tool is off but the control to
                    bring it back is still a "live affordance".
                    Using `toggle-primary` gives the on-state a saturated
                    color so the off-state can't be confused with a
                    visually-disabled widget.

                    Hidden for pending/changed tools because the right
                    next action there is Approve, not Disable. For
                    approved or never-quarantined tools the daemon
                    synthesizes the approval record on demand, so the
                    toggle works regardless of quarantine state.
                  -->
                  <div class="flex justify-between items-start gap-3">
                    <div
                      class="flex items-center gap-2 flex-wrap min-w-0 transition-opacity"
                      :class="isToolEnabled(tool.name) ? '' : 'opacity-60'"
                    >
                      <h4 class="card-title text-lg break-all">{{ tool.name }}</h4>
                      <span
                        v-if="getToolApprovalStatus(tool.name) === 'pending'"
                        class="badge badge-info badge-sm"
                      >new</span>
                      <span
                        v-else-if="getToolApprovalStatus(tool.name) === 'changed'"
                        class="badge badge-warning badge-sm"
                      >changed</span>
                      <span
                        v-if="isToolConfigDenied(tool.name)"
                        class="badge badge-neutral badge-sm"
                        title="Disabled by mcp_config.json (enabled_tools / disabled_tools)"
                      ><UiIcon name="lock" class="w-3 h-3 inline" /> locked by config</span>
                      <!-- Scan status. Absent (renders nothing) for every tool
                           the scan did not flag — never a "safe" badge. -->
                      <FindingChip
                        v-if="findingGroupForTool(tool.name)"
                        :state="findingGroupForTool(tool.name)!.level"
                        :count="findingGroupForTool(tool.name)!.findings.length"
                        expandable
                        :expanded="isFindingDetailsOpen(tool.name)"
                        :controls="findingDetailsId(tool.name)"
                        @toggle="toggleFindingDetails(tool.name)"
                      />
                    </div>
                    <label
                      v-if="isToolToggleAvailable(tool.name)"
                      class="flex items-center gap-2 cursor-pointer shrink-0"
                    >
                      <span class="text-xs text-base-content/70">
                        <span v-if="isToolToggleLoading(tool.name)" class="loading loading-spinner loading-xs mr-1"></span>
                        {{ isToolEnabled(tool.name) ? 'Enabled' : 'Disabled' }}
                      </span>
                      <input
                        type="checkbox"
                        class="toggle toggle-sm toggle-primary"
                        :checked="isToolEnabled(tool.name)"
                        :disabled="isToolToggleLoading(tool.name) || bulkToolToggleLoading"
                        @change="toggleToolEnabled(tool.name, ($event.target as HTMLInputElement).checked)"
                      />
                    </label>
                    <span
                      v-else-if="isToolConfigDenied(tool.name)"
                      class="text-xs text-base-content/40 shrink-0 italic"
                      title="Remove from disabled_tools or add to enabled_tools in mcp_config.json to unlock"
                    ><UiIcon name="lock" class="w-3 h-3 inline" /> locked by config</span>
                  </div>
                  <div
                    class="transition-opacity"
                    :class="isToolEnabled(tool.name) ? '' : 'opacity-60'"
                  >
                    <!-- Renders exactly the plain paragraph it replaced unless
                         the scan produced spans that still verify against this
                         description; then the flagged words are marked in place. -->
                    <ToolDescription
                      :description="tool.description"
                      :findings="findingGroupForTool(tool.name)?.findings"
                    />
                    <!-- #2197: what the scan found on this tool — rule,
                         severity, message, the field the match is in (with
                         the match marked) and a link to the report. -->
                    <ToolFindingDetails
                      v-if="findingGroupForTool(tool.name) && isFindingDetailsOpen(tool.name)"
                      :id="findingDetailsId(tool.name)"
                      :findings="findingGroupForTool(tool.name)!.findings"
                      :input-schema="tool.input_schema ?? tool.schema"
                      :job-id="scanReport?.job_id"
                    />
                    <AnnotationBadges
                      v-if="tool.annotations"
                      :annotations="tool.annotations"
                      class="mt-2"
                    />
                    <div v-if="tool.input_schema" class="card-actions justify-end mt-4">
                      <button
                        class="btn btn-sm btn-outline"
                        @click="viewToolSchema(tool)"
                      >
                        View Schema
                      </button>
                    </div>
                  </div>
                </div>
              </div>
            </div>
          </div>
        </div>
        <!-- Rendered only once the check says the tab is offered: until then a
             ?tab=skills link waits, and a tab that is not offered falls back to Tools. -->
        <div v-if="activeTab === 'skills' && !isTenant && skillsTabVisible">
          <SkillsPanel
            :server-name="server.name"
            :needs-review="route.query.state === 'needs-review'"
            :server-reviewable="server.enabled && !server.quarantined"
            @filter="setSkillsFilter"
          />
        </div>
        <div v-else-if="activeTab === 'skills' && !skillsTabChecked" class="text-center py-8" data-test="skills-tab-checking">
          <span class="loading loading-spinner"></span>
        </div>

        <div v-if="activeTab === 'instructions' && !isTenant">
          <InstructionsPanel :server-name="server.name" />
        </div>

        <!-- Logs Tab -->
        <div v-if="activeTab === 'logs'">
          <div class="flex justify-between items-center mb-4">
            <div>
              <h3 class="text-lg font-semibold">Server Logs</h3>
              <p class="text-base-content/70">Recent log entries for {{ server.name }}</p>
            </div>
            <div class="flex items-center space-x-2">
              <select v-model="logTail" class="select select-bordered select-sm" aria-label="Number of log lines to load">
                <option :value="50">Last 50 lines</option>
                <option :value="100">Last 100 lines</option>
                <option :value="200">Last 200 lines</option>
                <option :value="500">Last 500 lines</option>
              </select>
              <button @click="loadLogs" class="btn btn-sm btn-outline" :disabled="logsLoading">
                <span v-if="logsLoading" class="loading loading-spinner loading-xs"></span>
                Refresh
              </button>
            </div>
          </div>

          <div v-if="logsLoading" class="text-center py-8">
            <span class="loading loading-spinner loading-lg"></span>
            <p class="mt-2">Loading logs...</p>
          </div>

          <div v-else-if="logsError" class="alert alert-error">
            <svg class="w-6 h-6" fill="none" stroke="currentColor" viewBox="0 0 24 24">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 8v4m0 4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
            </svg>
            <span>{{ logsError }}</span>
            <button @click="loadLogs" class="btn btn-sm">Retry</button>
          </div>

          <div v-else-if="serverLogs.length === 0" class="text-center py-8">
            <svg class="w-16 h-16 mx-auto mb-4 opacity-50" fill="none" stroke="currentColor" viewBox="0 0 24 24">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M9 12h6m-6 4h6m2 5H7a2 2 0 01-2-2V5a2 2 0 012-2h5.586a1 1 0 01.707.293l5.414 5.414a1 1 0 01.293.707V19a2 2 0 01-2 2z" />
            </svg>
            <h3 class="text-xl font-semibold mb-2">No logs available</h3>
            <!-- UX audit F12: an absent per-server log file used to arrive here
                 as a red error claiming the server "may not have run yet",
                 seconds after a verified successful tool call. It is now a
                 plain empty state, and the sentence says what this file
                 actually holds so the emptiness is not read as a fault. -->
            <p class="text-base-content/70">
              No log entries yet. This file holds only what mcpproxy and the server itself wrote at
              or above the configured log level — individual tool calls are recorded in Activity.
            </p>
          </div>

          <!--
            UX audit F21: `mockup-code` clipped every entry at the right edge —
            no wrap, no horizontal scrollbar, and its own palette rather than
            the theme's. This is the primary debugging surface, so entries now
            wrap, keep a monospace ramp with real line spacing, separate from
            one another, and sit on a base surface whose foreground is the
            theme's own AA-checked `base-content`.
          -->
          <div
            v-else
            class="max-h-[32rem] overflow-y-auto overflow-x-auto rounded-box border border-base-300 bg-base-200"
            role="log"
            aria-label="Server log entries"
            tabindex="0"
            data-test="server-logs"
          >
            <pre
              v-for="(line, index) in serverLogs"
              :key="index"
              class="font-mono text-xs leading-relaxed text-base-content px-3 py-1.5 whitespace-pre-wrap break-words border-b border-base-300/60 last:border-b-0 odd:bg-base-100/40"
            ><code class="bg-transparent p-0">{{ line }}</code></pre>
          </div>
        </div>

        <!-- Configuration Tab
             Sections mirror the macOS tray (native/macos/MCPProxy/.../ServerDetailView.swift):
             General, Connection/Process, Environment Variables, Docker Isolation
             Overrides, Status, Health. All fields come from /api/v1/servers/{id} —
             no new API surface needed. Read-only here; the existing Edit page is
             the dedicated mutation surface. -->
        <div v-if="activeTab === 'config'">
          <div class="space-y-6">
            <!-- General -->
            <div class="card bg-base-100 shadow-sm">
              <div class="card-body py-4">
                <h3 class="card-title text-base">General</h3>
                <dl class="grid grid-cols-[max-content_1fr] gap-x-6 gap-y-2 mt-2 text-sm">
                  <dt class="text-base-content/60">Name</dt>
                  <dd class="font-medium">{{ server.name }}</dd>
                  <dt class="text-base-content/60">Protocol</dt>
                  <dd><code class="bg-base-200 px-1.5 py-0.5 rounded text-xs">{{ server.protocol }}</code></dd>
                  <dt class="text-base-content/60">Enabled</dt>
                  <dd class="flex items-center gap-2">
                    <input
                      type="checkbox"
                      :checked="server.enabled"
                      @change="toggleEnabled"
                      class="toggle toggle-sm"
                      :disabled="actionLoading"
                    />
                    <span class="text-base-content/70">{{ server.enabled ? 'Yes' : 'No' }}</span>
                  </dd>
                  <dt class="text-base-content/60">Quarantined</dt>
                  <dd>
                    <span :class="server.quarantined ? 'badge badge-warning badge-sm' : 'badge badge-ghost badge-sm'">
                      {{ server.quarantined ? 'Yes' : 'No' }}
                    </span>
                  </dd>
                </dl>
              </div>
            </div>

            <!-- Trust mode (Spec 088 US1 — FR-001..FR-005) replaces the legacy
                 binary "Auto-approve tool changes" toggle (MCP-2932). The three
                 modes govern BOTH tool-change approval (rug-pull protection) and
                 new-server admission; the rug-pull warning now lives in the
                 selector's own confirmation step for the least-safe mode. Saving
                 writes `trust_mode` ONLY — never the legacy flags. -->
            <div class="card bg-base-100 shadow-sm" data-test="trust-mode-card">
              <div class="card-body py-4">
                <h3 class="card-title text-base">Trust mode</h3>
                <p class="text-sm text-base-content/60">
                  How much autonomy the proxy has when this server's tools change.
                </p>
                <TrustModeSelector
                  class="mt-2"
                  :model-value="server.trust_mode"
                  @update:model-value="saveTrustMode"
                />
                <!-- FR-004: the PATCH response tells us whether the new mode is
                     fully active yet — surface it instead of implying it is. -->
                <div
                  v-if="trustModeRestartRequired"
                  data-test="trust-mode-restart-notice"
                  role="status"
                  class="alert alert-info mt-3 py-2 text-sm"
                >
                  <svg class="w-5 h-5 shrink-0" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                    <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M13 16h-1v-4h-1m1-4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
                  </svg>
                  <span>
                    Trust mode saved. Restart the server (or mcpproxy) for the new mode to take
                    full effect.
                  </span>
                </div>
              </div>
            </div>

            <!-- Per-server idle-sleep policy. Sits with the other
                 behavioural controls (right after Trust mode), not with the
                 process/docker editors. Only an admin can read/write the
                 configuration document that holds these keys. -->
            <div v-if="!isTenant" class="card bg-base-100 shadow-sm" data-test="server-idle-sleep-card">
              <div class="card-body py-4">
                <div class="flex items-center justify-between gap-2">
                  <h3 class="card-title text-base">Idle sleep</h3>
                  <button
                    v-if="!editingIdleSleep"
                    type="button"
                    class="btn btn-ghost btn-xs"
                    data-test="server-idle-sleep-edit"
                    :disabled="!idleConfigLoaded"
                    @click="startEditIdleSleep"
                  >Edit</button>
                </div>
                <p class="text-sm text-base-content/60 mt-1">
                  A sleeping server stays enabled with its tools listed; the first tool or prompt call wakes it.
                  Reconnect on use must be on for a server to be eligible for sleep.
                </p>

                <dl v-if="!editingIdleSleep" class="grid grid-cols-[max-content_1fr] gap-x-6 gap-y-2 mt-2 text-sm">
                  <dt class="text-base-content/60">Reconnect on use</dt>
                  <dd>{{ idleSleepSummary.reconnect }}</dd>
                  <dt class="text-base-content/60">Idle timeout</dt>
                  <dd>{{ idleSleepSummary.timeout }}</dd>
                  <dt class="text-base-content/60">Wake timeout</dt>
                  <dd>{{ idleSleepSummary.wakeTimeout }}</dd>
                  <dt class="text-base-content/60">Maximum lifetime</dt>
                  <dd>{{ idleSleepSummary.lifetime }}</dd>
                  <dt class="text-base-content/60">Timing mode</dt>
                  <dd>{{ idleSleepSummary.mode }}</dd>
                  <dt class="text-base-content/60">Adaptive bounds</dt>
                  <dd>{{ idleSleepSummary.bounds }}</dd>
                </dl>

                <form
                  v-else
                  class="mt-3 space-y-3 text-sm"
                  data-test="server-idle-sleep-form"
                  @submit.prevent="saveIdleSleep"
                  @keyup.escape="cancelEditIdleSleep"
                >
                  <label class="form-control w-full max-w-xl">
                    <span class="label-text font-semibold mb-1">Reconnect on use (required for sleep)</span>
                    <select
                      v-model="idleDraft.reconnectOnUse"
                      class="select select-bordered select-sm w-full"
                      data-test="server-idle-sleep-reconnect"
                    >
                      <option value="">Use current default</option>
                      <option value="on">On — allow wake on first call</option>
                      <option value="off">Off — this server will never sleep</option>
                    </select>
                    <span class="label-text-alt mt-1 text-base-content/60">
                      A sleeping server can only wake when a call reconnects it. Keep this on to allow sleep.
                    </span>
                  </label>

                  <div class="grid gap-3 sm:grid-cols-2 max-w-3xl">
                    <label class="form-control">
                      <span class="label-text text-base-content/60 mb-1">Timing mode</span>
                      <select
                        v-model="idleDraft.mode"
                        class="select select-bordered select-sm w-full"
                        data-test="server-idle-sleep-mode"
                      >
                        <option value="">Use current default</option>
                        <option value="fixed">Fixed — configured timeout</option>
                        <option value="adaptive">Adaptive — bounded counters (no ML)</option>
                      </select>
                    </label>
                    <label class="form-control">
                      <span class="label-text text-base-content/60 mb-1">Idle timeout</span>
                      <input
                        v-model="idleDraft.timeout"
                        type="text"
                        class="input input-bordered input-sm font-mono w-full"
                        placeholder="15m"
                        autocomplete="off"
                        spellcheck="false"
                        data-test="server-idle-sleep-timeout"
                      />
                    </label>
                    <label class="form-control">
                      <span class="label-text text-base-content/60 mb-1">Wake timeout</span>
                      <input
                        v-model="idleDraft.wakeTimeout"
                        type="text"
                        class="input input-bordered input-sm font-mono w-full"
                        placeholder="60s"
                        autocomplete="off"
                        spellcheck="false"
                        data-test="server-idle-sleep-wake-timeout"
                      />
                      <span class="label-text-alt mt-1 text-base-content/60">
                        Default 60s; the first call waits while the sleeping server starts. Blank or 0 uses the default.
                      </span>
                    </label>
                    <label class="form-control">
                      <span class="label-text text-base-content/60 mb-1">Maximum lifetime</span>
                      <input
                        v-model="idleDraft.maxLifetime"
                        type="text"
                        class="input input-bordered input-sm font-mono w-full"
                        placeholder="2h"
                        autocomplete="off"
                        spellcheck="false"
                        data-test="server-idle-sleep-lifetime"
                      />
                    </label>
                    <label class="form-control">
                      <span class="label-text text-base-content/60 mb-1">Adaptive minimum</span>
                      <input
                        v-model="idleDraft.min"
                        type="text"
                        class="input input-bordered input-sm font-mono w-full"
                        placeholder="1m"
                        autocomplete="off"
                        spellcheck="false"
                        data-test="server-idle-sleep-min"
                      />
                    </label>
                    <label class="form-control">
                      <span class="label-text text-base-content/60 mb-1">Adaptive maximum</span>
                      <input
                        v-model="idleDraft.max"
                        type="text"
                        class="input input-bordered input-sm font-mono w-full"
                        placeholder="24h"
                        autocomplete="off"
                        spellcheck="false"
                        data-test="server-idle-sleep-max"
                      />
                    </label>
                  </div>

                  <p v-if="idleDraftError" class="text-error text-xs" role="alert" data-test="server-idle-sleep-error">{{ idleDraftError }}</p>
                  <p v-else class="text-base-content/60 text-xs" data-test="server-idle-sleep-hint">
                    Blank = use the current default. 0 or 0s = never for a sleep timer, but wake timeout then uses its
                    60s default. An explicit idle timeout forces fixed behaviour; adaptive mode uses deterministic
                    counters with min/max bounds, never a learned model.
                  </p>
                  <div class="flex gap-2">
                    <button
                      type="submit"
                      class="btn btn-primary btn-sm"
                      :disabled="idleSleepSaving"
                      data-test="server-idle-sleep-save"
                    >Save</button>
                    <button
                      type="button"
                      class="btn btn-ghost btn-sm"
                      :disabled="idleSleepSaving"
                      data-test="server-idle-sleep-cancel"
                      @click="cancelEditIdleSleep"
                    >Cancel</button>
                  </div>
                </form>
              </div>
            </div>

            <!-- Connection (HTTP/SSE). Audit F11: the endpoint is editable here
                 so the "Edit URL" remedy offered on an unresolvable host lands on
                 the control that fixes it, not on a read-only echo of it. -->
            <div
              v-if="server.url"
              class="card bg-base-100 shadow-sm"
              :class="endpointHighlighted ? 'ring-2 ring-primary/50' : ''"
              data-test="server-connection-card"
            >
              <div class="card-body py-4">
                <h3 class="card-title text-base">Connection</h3>
                <dl class="grid grid-cols-[max-content_1fr] gap-x-6 gap-y-2 mt-2 text-sm">
                  <dt class="text-base-content/60">URL</dt>
                  <dd>
                    <div v-if="!editingUrl" class="flex items-center gap-2 flex-wrap">
                      <code class="bg-base-200 px-1.5 py-0.5 rounded text-xs break-all">{{ server.url }}</code>
                      <button
                        type="button"
                        class="btn btn-ghost btn-xs"
                        data-test="server-url-edit"
                        @click="startEditUrl"
                      >Edit</button>
                    </div>
                    <div v-else class="flex items-start gap-2 flex-wrap">
                      <input
                        ref="urlInputRef"
                        v-model="urlDraft"
                        type="url"
                        class="input input-bordered input-sm font-mono w-full max-w-xl"
                        :class="urlDraftError ? 'input-error' : ''"
                        aria-label="Server URL"
                        data-test="server-url-input"
                        @keyup.enter="saveUrl"
                        @keyup.escape="cancelEditUrl"
                      />
                      <div class="flex gap-2">
                        <button
                          type="button"
                          class="btn btn-primary btn-sm"
                          :disabled="actionLoading || !urlDraft.trim()"
                          data-test="server-url-save"
                          @click="saveUrl"
                        >Save</button>
                        <button
                          type="button"
                          class="btn btn-ghost btn-sm"
                          :disabled="actionLoading"
                          data-test="server-url-cancel"
                          @click="cancelEditUrl"
                        >Cancel</button>
                      </div>
                      <p v-if="urlDraftError" class="text-error text-xs w-full" data-test="server-url-error">{{ urlDraftError }}</p>
                      <p v-else class="text-base-content/60 text-xs w-full">
                        Saving reconnects the server with the new endpoint.
                      </p>
                    </div>
                  </dd>
                </dl>
              </div>
            </div>

            <!-- Upstream OAuth settings (HTTP/SSE): shown masked, edited in place. -->
            <ServerOAuthCard
              v-if="server.url"
              :key="server.name"
              :server="server"
              @saved="onOAuthSaved"
              @convert-secret="openConvertModal('oauth', 'client_secret', '')"
            />

            <!-- Process (stdio). Issue #2008: the command and its arguments are
                 editable here; before, changing them meant a REST call or a
                 hand-edited config file. -->
            <div v-if="server.command" class="card bg-base-100 shadow-sm" data-test="server-process-card">
              <div class="card-body py-4">
                <div class="flex items-center justify-between gap-2">
                  <h3 class="card-title text-base">Process</h3>
                  <button
                    v-if="!editingProcess"
                    type="button"
                    class="btn btn-ghost btn-xs"
                    data-test="server-process-edit"
                    @click="startEditProcess"
                  >Edit</button>
                </div>
                <form
                  v-if="editingProcess"
                  class="mt-2 space-y-3 text-sm"
                  data-test="server-process-form"
                  @submit.prevent="saveProcess"
                  @keyup.escape="cancelEditProcess"
                >
                  <label class="form-control w-full max-w-xl">
                    <span class="label-text text-base-content/60 mb-1">Command</span>
                    <input
                      ref="commandInputRef"
                      v-model="commandDraft"
                      type="text"
                      class="input input-bordered input-sm font-mono w-full"
                      :disabled="processSaving"
                      autocomplete="off"
                      autocapitalize="off"
                      spellcheck="false"
                      data-test="server-command-input"
                    />
                  </label>
                  <label class="form-control w-full max-w-xl">
                    <span class="label-text text-base-content/60 mb-1">Arguments, one per line</span>
                    <textarea
                      v-model="argsDraft"
                      class="textarea textarea-bordered textarea-sm font-mono w-full leading-snug"
                      :rows="Math.min(Math.max(argsDraft.split('\n').length, 3), 12)"
                      :disabled="argsNotLineEditable || processSaving"
                      autocomplete="off"
                      autocapitalize="off"
                      spellcheck="false"
                      data-test="server-args-input"
                    ></textarea>
                  </label>
                  <p v-if="argsNotLineEditable" class="text-base-content/60 text-xs" data-test="server-args-multiline-note">
                    An argument of this server is empty, contains a line break, or starts or ends with a space,
                    so the arguments cannot be edited one per line. Use <code>mcpproxy upstream patch</code> to change them.
                  </p>
                  <p v-if="processDraftError" class="text-error text-xs" role="alert" data-test="server-process-error">{{ processDraftError }}</p>
                  <p v-else class="text-base-content/60 text-xs" data-test="server-process-hint">
                    Blank lines and spaces around a line are ignored; for an empty argument or one that starts or
                    ends with a space, use <code>mcpproxy upstream patch</code>. Saving restarts the server with
                    the new command line. A value shown masked is a hidden credential: if you change the
                    arguments, type its real value again.
                  </p>
                  <div class="flex gap-2">
                    <button
                      type="submit"
                      class="btn btn-primary btn-sm"
                      :disabled="processSaving || !commandDraft.trim()"
                      data-test="server-process-save"
                    >Save</button>
                    <button
                      type="button"
                      class="btn btn-ghost btn-sm"
                      :disabled="processSaving"
                      data-test="server-process-cancel"
                      @click="cancelEditProcess"
                    >Cancel</button>
                  </div>
                </form>
                <dl v-else class="grid grid-cols-[max-content_1fr] gap-x-6 gap-y-2 mt-2 text-sm">
                  <dt class="text-base-content/60">Command</dt>
                  <dd><code class="bg-base-200 px-1.5 py-0.5 rounded text-xs">{{ server.command }}</code></dd>
                  <template v-if="server.args && server.args.length">
                    <dt class="text-base-content/60">Args</dt>
                    <dd><code class="bg-base-200 px-1.5 py-0.5 rounded text-xs break-all">{{ server.args.join(' ') }}</code></dd>
                  </template>
                  <template v-if="server.working_dir">
                    <dt class="text-base-content/60">Working Dir</dt>
                    <dd><code class="bg-base-200 px-1.5 py-0.5 rounded text-xs break-all">{{ server.working_dir }}</code></dd>
                  </template>
                </dl>
              </div>
            </div>

            <!-- Headers (HTTP servers): redacted by default per backend
                 redaction policy. Click the eye icon on a row to reveal the
                 raw value, which only works if the loaded config has
                 `reveal_secret_headers: true` — otherwise the API returns
                 `***REDACTED***` and there is nothing to reveal. -->
            <div v-if="(server.url || hasHeaders) && server.protocol !== 'stdio'" class="card bg-base-100 shadow-sm">
              <div class="card-body py-4">
                <div class="flex items-center justify-between">
                  <h3 class="card-title text-base">Headers</h3>
                  <button
                    v-if="!addingHeader"
                    class="btn btn-xs btn-ghost"
                    @click="startAddingHeader"
                    :disabled="kvPatchInFlight"
                  >+ Add header</button>
                </div>
                <p class="text-xs text-base-content/50 mt-1">
                  Sent with every request to this server. Storing the value as a secret keeps the literal token out of the config file.
                </p>
                <table v-if="hasHeaders || addingHeader" class="table table-sm mt-2">
                  <tbody>
                    <tr v-for="k in headerKeys" :key="`hdr-${k}`">
                      <td class="font-mono text-xs w-1/3 align-top">{{ k }}</td>
                      <td>
                        <KVValueCell
                          scope="header"
                          :k="k"
                          :raw-value="serverHeaders[k]"
                          :is-editing="editingKey === `hdr::${k}`"
                          :busy="kvPatchInFlight"
                          @start-edit="startEdit('hdr', k)"
                          @cancel-edit="cancelEdit"
                          @save="(val) => saveEdit('header', k, val)"
                          @delete="deleteKv('header', k)"
                          @convert="openConvertModal('header', k, serverHeaders[k])"
                        />
                      </td>
                    </tr>
                    <tr v-if="addingHeader">
                      <td>
                        <input
                          v-model="newHeaderKey"
                          class="input input-bordered input-xs w-full font-mono"
                          placeholder="Header-Name"
                          @keyup.enter="commitNewHeader"
                          ref="newHeaderKeyInput"
                        />
                      </td>
                      <td>
                        <div class="flex gap-2 items-center">
                          <input
                            v-model="newHeaderValue"
                            type="text"
                            class="input input-bordered input-xs flex-1 font-mono"
                            placeholder="value (literal or ${keyring:name})"
                            @keyup.enter="commitNewHeader"
                          />
                          <button class="btn btn-xs btn-primary" @click="commitNewHeader" :disabled="!newHeaderKey || !newHeaderValue || kvPatchInFlight">Add</button>
                          <button class="btn btn-xs btn-ghost" @click="addingHeader = false" :disabled="kvPatchInFlight">Cancel</button>
                        </div>
                      </td>
                    </tr>
                  </tbody>
                </table>
                <div v-else class="text-xs text-base-content/50 mt-2">No headers configured.</div>
              </div>
            </div>

            <!-- Environment Variables: same affordances as Headers — redact /
                 reveal / inline edit / delete / convert literal values into
                 ${keyring:name} references. Visible for any server that has
                 env vars or for stdio servers (which is where most env lives). -->
            <div v-if="hasEnv || server.protocol === 'stdio'" class="card bg-base-100 shadow-sm">
              <div class="card-body py-4">
                <div class="flex items-center justify-between">
                  <h3 class="card-title text-base">Environment Variables</h3>
                  <button
                    v-if="!addingEnv"
                    class="btn btn-xs btn-ghost"
                    @click="startAddingEnv"
                    :disabled="kvPatchInFlight"
                  >+ Add variable</button>
                </div>
                <table v-if="hasEnv || addingEnv" class="table table-sm mt-2">
                  <tbody>
                    <tr v-for="k in envKeys" :key="`env-${k}`">
                      <td class="font-mono text-xs w-1/3 align-top">{{ k }}</td>
                      <td>
                        <KVValueCell
                          scope="env"
                          :k="k"
                          :raw-value="serverEnv[k]"
                          :is-editing="editingKey === `env::${k}`"
                          :busy="kvPatchInFlight"
                          @start-edit="startEdit('env', k)"
                          @cancel-edit="cancelEdit"
                          @save="(val) => saveEdit('env', k, val)"
                          @delete="deleteKv('env', k)"
                          @convert="openConvertModal('env', k, serverEnv[k])"
                        />
                      </td>
                    </tr>
                    <tr v-if="addingEnv">
                      <td>
                        <input
                          v-model="newEnvKey"
                          class="input input-bordered input-xs w-full font-mono"
                          placeholder="VAR_NAME"
                          @keyup.enter="commitNewEnv"
                          ref="newEnvKeyInput"
                        />
                      </td>
                      <td>
                        <div class="flex gap-2 items-center">
                          <input
                            v-model="newEnvValue"
                            type="text"
                            class="input input-bordered input-xs flex-1 font-mono"
                            placeholder="value (literal or ${keyring:name})"
                            @keyup.enter="commitNewEnv"
                          />
                          <button class="btn btn-xs btn-primary" @click="commitNewEnv" :disabled="!newEnvKey || !newEnvValue || kvPatchInFlight">Add</button>
                          <button class="btn btn-xs btn-ghost" @click="addingEnv = false" :disabled="kvPatchInFlight">Cancel</button>
                        </div>
                      </td>
                    </tr>
                  </tbody>
                </table>
                <div v-else class="text-xs text-base-content/50 mt-2">No environment variables configured.</div>
              </div>
            </div>

            <!-- Services (config "services") this server waits for: depends_on. -->
            <div v-if="!isTenant && dependsOnChoices.length" class="card bg-base-100 shadow-sm" data-test="server-depends-on">
              <div class="card-body py-4">
                <h3 class="card-title text-base">Services</h3>
                <p class="text-xs text-base-content/60">
                  Helper processes this server needs. It connects only once they are ready and disconnects when one stops.
                  Manage the services themselves on the <router-link to="/services" class="link">Services</router-link> page.
                </p>
                <div class="flex flex-wrap gap-x-4 gap-y-1 mt-1">
                  <label v-for="dep in dependsOnChoices" :key="dep.name" class="label cursor-pointer gap-2 justify-start">
                    <input type="checkbox" class="checkbox checkbox-sm" :checked="dep.checked" :disabled="kvPatchInFlight" :data-test="`server-depends-on-${dep.name}`" @change="toggleDependsOn(dep.name)" />
                    <span class="font-mono text-sm">{{ dep.name }}</span>
                    <span v-if="servicesStore.loaded && !dep.exists" class="text-xs text-error">no such service</span>
                  </label>
                </div>
              </div>
            </div>

            <!-- Docker Isolation Overrides: show the per-server override when
                 set, otherwise show the resolved default ('placeholder') so
                 the user can see what's actually in effect. Mirrors the
                 macOS tray's placeholder behavior. -->
            <div v-if="hasIsolationData" class="card bg-base-100 shadow-sm">
              <div class="card-body py-4">
                <h3 class="card-title text-base">Docker Isolation Overrides</h3>
                <dl class="grid grid-cols-[max-content_1fr] gap-x-6 gap-y-2 mt-2 text-sm">
                  <!-- Effective state first: "isolation.enabled" alone cannot
                       say whether a server inherits the global setting or was
                       explicitly opted out (GH #1142). -->
                  <template v-if="isolationState">
                    <dt class="text-base-content/60">Isolation</dt>
                    <dd>
                      <span :class="['badge badge-sm', isolationState.isolated ? 'badge-success' : 'badge-ghost']">{{ isolationState.label }}</span>
                      <span class="text-base-content/60 text-xs ml-2">{{ isolationState.detail }}</span>
                    </dd>
                  </template>
                  <dt class="text-base-content/60">Image</dt>
                  <dd>
                    <code v-if="server.isolation?.image" class="bg-base-200 px-1.5 py-0.5 rounded text-xs break-all">{{ server.isolation.image }}</code>
                    <span v-else-if="server.isolation_defaults?.image" class="text-base-content/40 text-xs italic">default: {{ server.isolation_defaults.image }}</span>
                    <span v-else class="text-base-content/40 text-xs">—</span>
                  </dd>
                  <dt class="text-base-content/60">Network Mode</dt>
                  <dd>
                    <span v-if="server.isolation?.network_mode" class="badge badge-outline badge-sm">{{ server.isolation.network_mode }}</span>
                    <span v-else-if="server.isolation_defaults?.network_mode" class="text-base-content/40 text-xs italic">default: {{ server.isolation_defaults.network_mode }}</span>
                    <span v-else class="text-base-content/40 text-xs">—</span>
                  </dd>
                  <dt class="text-base-content/60">Extra Args</dt>
                  <dd>
                    <code v-if="server.isolation?.extra_args && server.isolation.extra_args.length" class="bg-base-200 px-1.5 py-0.5 rounded text-xs break-all">{{ server.isolation.extra_args.join(' ') }}</code>
                    <span v-else-if="server.isolation_defaults?.extra_args && server.isolation_defaults.extra_args.length" class="text-base-content/40 text-xs italic">default: {{ server.isolation_defaults.extra_args.join(' ') }}</span>
                    <span v-else class="text-base-content/40 text-xs">—</span>
                  </dd>
                  <dt class="text-base-content/60">Container Working Dir</dt>
                  <dd>
                    <code v-if="server.isolation?.working_dir" class="bg-base-200 px-1.5 py-0.5 rounded text-xs">{{ server.isolation.working_dir }}</code>
                    <span v-else-if="server.isolation_defaults?.working_dir" class="text-base-content/40 text-xs italic">default: {{ server.isolation_defaults.working_dir }}</span>
                    <span v-else class="text-base-content/40 text-xs">—</span>
                  </dd>
                  <template v-if="server.isolation?.memory_limit">
                    <dt class="text-base-content/60">Memory Limit</dt>
                    <dd>{{ server.isolation.memory_limit }}</dd>
                  </template>
                  <template v-if="server.isolation?.cpu_limit">
                    <dt class="text-base-content/60">CPU Limit</dt>
                    <dd>{{ server.isolation.cpu_limit }}</dd>
                  </template>
                  <template v-if="server.isolation_defaults?.runtime_type">
                    <dt class="text-base-content/60">Runtime</dt>
                    <dd><span class="badge badge-ghost badge-sm">{{ server.isolation_defaults.runtime_type }}</span></dd>
                  </template>
                </dl>
              </div>
            </div>

            <!-- Status (live runtime state) -->
            <div class="card bg-base-100 shadow-sm">
              <div class="card-body py-4">
                <h3 class="card-title text-base">Status</h3>
                <dl class="grid grid-cols-[max-content_1fr] gap-x-6 gap-y-2 mt-2 text-sm">
                  <dt class="text-base-content/60">Connected</dt>
                  <dd>
                    <span :class="server.connected ? 'badge badge-success badge-sm' : 'badge badge-ghost badge-sm'">
                      {{ server.connected ? 'Yes' : 'No' }}
                    </span>
                  </dd>
                  <template v-if="server.connected_at">
                    <dt class="text-base-content/60">Connected At</dt>
                    <dd>{{ formatConfigTime(server.connected_at) }}</dd>
                  </template>
                  <template v-if="(server.reconnect_count ?? 0) > 0">
                    <dt class="text-base-content/60">Reconnect Count</dt>
                    <dd>{{ server.reconnect_count }}</dd>
                  </template>
                  <dt class="text-base-content/60">Tool Count</dt>
                  <dd>{{ server.tool_count ?? 0 }}</dd>
                  <template v-if="server.tool_list_token_size">
                    <dt class="text-base-content/60">Tool List Tokens</dt>
                    <dd>{{ server.tool_list_token_size }}</dd>
                  </template>
                  <template v-if="server.last_error">
                    <dt class="text-base-content/60">Last Error</dt>
                    <dd class="text-error/80 break-words whitespace-pre-wrap">{{ server.last_error }}</dd>
                  </template>
                </dl>
              </div>
            </div>

            <!-- Health (calculated by backend; same shape consumed by macOS tray).
                 Spec 109 FR-011: this row renders `status` through the one label
                 table (healthStatusLabel) — never `level` as text. `level` still
                 drives the badge COLOR only (a severity signal, not the text). -->
            <div v-if="server.health" class="card bg-base-100 shadow-sm">
              <div class="card-body py-4">
                <h3 class="card-title text-base">Health</h3>
                <dl class="grid grid-cols-[max-content_1fr] gap-x-6 gap-y-2 mt-2 text-sm">
                  <dt class="text-base-content/60">Status</dt>
                  <dd data-test="server-config-health-status">
                    <span :class="healthStatusBadgeClass(server.health)">{{ configHealthStatusLabel(server.health) }}</span>
                  </dd>
                  <dt class="text-base-content/60">Admin State</dt>
                  <dd><span class="badge badge-ghost badge-sm">{{ server.health.admin_state }}</span></dd>
                  <dt class="text-base-content/60">Summary</dt>
                  <dd>{{ server.health.summary }}</dd>
                  <template v-if="server.health.detail">
                    <dt class="text-base-content/60">Detail</dt>
                    <dd class="text-base-content/70 break-words whitespace-pre-wrap">{{ server.health.detail }}</dd>
                  </template>
                  <template v-if="configHealthActions(server.health).length">
                    <dt class="text-base-content/60">Suggested Action</dt>
                    <dd class="flex flex-wrap gap-1" data-test="server-config-health-actions">
                      <span
                        v-for="a in configHealthActions(server.health)"
                        :key="a"
                        class="badge badge-info badge-outline badge-sm"
                      >{{ healthActionLabel(a) }}</span>
                    </dd>
                  </template>
                </dl>
              </div>
            </div>
          </div>
        </div>

        <!-- Security Tab (Spec 039) -->
        <div v-if="reviewScansActive" class="space-y-10" data-test="review-and-scans">
          <nav class="part-nav" aria-label="Review and scans sections" data-test="review-scans-nav">
            <button type="button" class="part-nav__link" :aria-current="activeTab === 'review' ? 'true' : undefined" data-test="review-part-link" @click="jumpToPart('review')">Review</button>
            <button type="button" class="part-nav__link" :aria-current="activeTab === 'security' ? 'true' : undefined" data-test="scans-part-link" @click="jumpToPart('security')">Scans</button>
          </nav>
          <section id="review-part" ref="reviewPart" tabindex="-1" class="focus:outline-none" aria-label="Review" data-test="review-part">
            <ReviewScreen ref="reviewScreen" :server-name="server.name" @approved="refreshData" />
          </section>
          <section id="scans-part" ref="scansPart" tabindex="-1" class="focus:outline-none" aria-labelledby="scans-heading" data-test="scans-part">
          <h2 id="scans-heading" class="text-xl font-semibold mb-4">Scans for {{ displayName }}</h2>
          <div class="space-y-6">
            <!-- Header: Scan button + Risk Score -->
            <div class="flex flex-col sm:flex-row sm:justify-between sm:items-center gap-4">
              <!-- Spec 088 FR-016: Scan Now runs the always-on offline baseline
                   scan in-process, so neither Docker nor an enabled deep scanner
                   gates it any more. Docker absence only means the optional deep
                   scanners are skipped — the tooltip says so. -->
              <div class="tooltip tooltip-bottom" :data-tip="scanButtonTooltip">
                <button
                  @click="startSecurityScan"
                  :disabled="scanLoading"
                  class="btn btn-primary"
                  data-test="scan-button"
                >
                  <span v-if="scanLoading" class="loading loading-spinner loading-xs"></span>
                  <svg v-else class="w-5 h-5" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                    <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M9 12l2 2 4-4m5.618-4.016A11.955 11.955 0 0112 2.944a11.955 11.955 0 01-8.618 3.04A12.02 12.02 0 003 9c0 5.591 3.824 10.29 9 11.622 5.176-1.332 9-6.03 9-11.622 0-1.042-.133-2.052-.382-3.016z" />
                  </svg>
                  {{ scanLoading ? 'Scanning...' : 'Scan Now' }}
                </button>
              </div>
              <button
                v-if="scanLoading"
                @click="cancelSecurityScan"
                class="btn btn-error btn-outline btn-sm"
              >
                <svg class="w-4 h-4" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                  <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M6 18L18 6M6 6l12 12" />
                </svg>
                Cancel
              </button>

              <!-- Audit F34: this is now the ONLY Risk Score on the tab, and
                   the gauge is labelled — it used to render as a bare coloured
                   ring with an unexplained number beside it. -->
              <div
                v-if="showHeaderRiskScore"
                class="flex items-center gap-3"
                data-test="security-risk-score"
              >
                <div class="text-right">
                  <div class="text-sm text-base-content/70">Risk Score</div>
                  <div class="text-2xl font-bold" :class="riskScoreClass">
                    {{ currentRiskScore }}<span class="text-sm font-normal text-base-content/50">/100</span>
                  </div>
                  <div class="text-xs text-base-content/50">lower is safer</div>
                </div>
                <div
                  class="radial-progress text-sm"
                  :class="riskScoreClass"
                  :style="`--value:${currentRiskScore}; --size:3.5rem; --thickness:4px;`"
                  role="progressbar"
                  :aria-valuenow="currentRiskScore"
                  aria-valuemin="0"
                  aria-valuemax="100"
                  :aria-label="`Risk score ${currentRiskScore} out of 100 — lower is safer`"
                  :title="`Risk score ${currentRiskScore} out of 100 — lower is safer`"
                >
                  {{ currentRiskScore }}
                </div>
              </div>
              <div v-else-if="scanReport?.scan_complete === false && !scanLoading" class="flex items-center gap-2">
                <svg class="w-5 h-5 text-error" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                  <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 8v4m0 4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
                </svg>
                <span v-if="scanReport?.empty_scan" class="text-sm text-warning font-medium">No Files Scanned</span>
                <span v-else class="text-sm text-error font-medium">Scan Failed</span>
              </div>
            </div>

            <!-- Scan Progress (visible during active scan) -->
            <div v-if="scanLoading" class="space-y-3" data-test="scan-progress">
              <template v-if="scanProgress && scanProgress.total > 0">
                <div class="flex items-center justify-between text-sm">
                  <span class="font-medium">Scanning with {{ scanProgress.total }} scanner{{ scanProgress.total !== 1 ? 's' : '' }}...</span>
                  <span class="text-base-content/60">{{ scanProgress.completed }}/{{ scanProgress.total }} complete</span>
                </div>
                <progress
                  class="progress progress-primary w-full"
                  :value="scanProgress.completed"
                  :max="scanProgress.total"
                ></progress>
                <div class="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-3 gap-2">
                  <div
                    v-for="ss in scanProgress.scanners"
                    :key="ss.scanner_id"
                    class="flex items-center gap-2 px-3 py-2 rounded-lg bg-base-200"
                  >
                    <span v-if="ss.status === 'running'" class="loading loading-spinner loading-xs text-primary"></span>
                    <span v-else-if="ss.status === 'completed'" class="text-success">&#10003;</span>
                    <span v-else-if="ss.status === 'failed'" class="text-error">&#10007;</span>
                    <span v-else class="text-base-content/30">&#9679;</span>
                    <span class="text-sm truncate flex-1">{{ scannerDisplayName(ss.scanner_id) }}</span>
                    <span v-if="ss.findings_count > 0" class="badge badge-xs badge-error">{{ ss.findings_count }}</span>
                  </div>
                </div>
              </template>
              <template v-else>
                <div class="flex items-center gap-3 text-sm">
                  <span class="loading loading-spinner loading-sm text-primary"></span>
                  <span class="font-medium">Initializing security scan...</span>
                </div>
                <progress class="progress progress-primary w-full"></progress>
              </template>
            </div>

            <!-- Scan Context Banner -->
            <div v-if="scanContext" class="mt-2">
              <!-- No Docker Isolation (local process) -->
              <div v-if="!scanContext.docker_isolation && !isUrlSourceMethod && scanContext.source_method !== 'none' && scanContext.source_method !== 'tool_definitions_only'" class="flex items-start gap-3 p-4 rounded-lg bg-base-200/60 border border-base-300">
                <svg class="w-5 h-5 shrink-0 mt-0.5 text-base-content/60" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                  <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M9 19v-6a2 2 0 00-2-2H5a2 2 0 00-2 2v6a2 2 0 002 2h2a2 2 0 002-2zm0 0V9a2 2 0 012-2h2a2 2 0 012 2v10m-6 0a2 2 0 002 2h2a2 2 0 002-2m0 0V5a2 2 0 012-2h2a2 2 0 012 2v14a2 2 0 01-2 2h-2a2 2 0 01-2-2z" />
                </svg>
                <div class="min-w-0 flex-1">
                  <h3 class="font-semibold text-sm">Local Process</h3>
                  <p class="text-sm text-base-content/70">Running directly on the host, without Docker isolation.</p>
                  <p class="text-sm text-base-content/70">
                    Source: <code class="bg-base-300 px-1 rounded text-xs">{{ scanContext.source_path }}</code>
                    <span v-if="scanContext.total_files"> ({{ scanContext.total_files }} files, {{ formatFileSize(scanContext.total_size_bytes) }})</span>
                  </p>
                  <p class="text-sm text-base-content/60">
                    Protocol: {{ scanContext.server_protocol }}
                    <span v-if="scanContext.server_command"> &bull; Command: {{ scanContext.server_command }}</span>
                  </p>
                </div>
              </div>

              <!-- Docker Isolated -->
              <div v-else-if="scanContext.docker_isolation" class="flex items-start gap-3 p-4 rounded-lg bg-base-200/60 border border-base-300">
                <svg class="w-5 h-5 shrink-0 mt-0.5 text-base-content/60" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                  <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M5 12h14M5 12a2 2 0 01-2-2V6a2 2 0 012-2h14a2 2 0 012 2v4a2 2 0 01-2 2M5 12a2 2 0 00-2 2v4a2 2 0 002 2h14a2 2 0 002-2v-4a2 2 0 00-2-2" />
                </svg>
                <div class="min-w-0 flex-1">
                  <h3 class="font-semibold text-sm">Docker Isolated</h3>
                  <p class="text-sm text-base-content/70">
                    Source extracted from container<span v-if="scanContext.container_id">: <code class="bg-base-300 px-1 rounded text-xs">{{ scanContext.container_id.substring(0, 12) }}...</code></span>
                  </p>
                  <p class="text-sm text-base-content/70">
                    Source: <code class="bg-base-300 px-1 rounded text-xs">{{ scanContext.source_path }}</code>
                    <span v-if="scanContext.total_files"> ({{ scanContext.total_files }} files, {{ formatFileSize(scanContext.total_size_bytes) }})</span>
                  </p>
                  <p class="text-sm text-base-content/60">
                    Protocol: {{ scanContext.server_protocol }}
                    <span v-if="scanContext.server_command"> &bull; Command: {{ scanContext.server_command }}</span>
                  </p>
                </div>
              </div>

              <!-- HTTP Server (url, url_full, or tool_definitions_only for http protocol) -->
              <div v-else-if="isUrlSourceMethod || scanContext.source_method === 'tool_definitions_only'" class="flex items-start gap-3 p-4 rounded-lg bg-base-200/60 border border-base-300">
                <svg class="w-5 h-5 shrink-0 mt-0.5 text-base-content/60" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                  <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M21 12a9 9 0 01-9 9m9-9a9 9 0 00-9-9m9 9H3m9 9a9 9 0 01-9-9m9 9c1.657 0 3-4.03 3-9s-1.343-9-3-9m0 18c-1.657 0-3-4.03-3-9s1.343-9 3-9m-9 9a9 9 0 019-9" />
                </svg>
                <div class="min-w-0 flex-1">
                  <h3 class="font-semibold text-sm">{{ isUrlSourceMethod ? 'HTTP Server' : 'Tool Definitions Only' }}</h3>
                  <p class="text-sm text-base-content/70">{{ isUrlSourceMethod ? 'Tool description scanning only (no filesystem to scan)' : 'Scanning tool descriptions for poisoning and injection attacks' }}</p>
                  <p v-if="isUrlSourceMethod && scanContext.source_path" class="text-sm text-base-content/70">
                    URL: <code class="bg-base-300 px-1 rounded text-xs">{{ scanContext.source_path }}</code>
                  </p>
                  <p v-if="scanContext.tools_exported" class="text-sm text-base-content/60">
                    {{ scanContext.tools_exported }} tool definitions exported for analysis
                  </p>
                </div>
              </div>

              <!-- No Source Available -->
              <div v-else-if="scanContext.source_method === 'none'" class="alert alert-error">
                <svg class="w-6 h-6 shrink-0" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                  <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M10 14l2-2m0 0l2-2m-2 2l-2-2m2 2l2 2m7-2a9 9 0 11-18 0 9 9 0 0118 0z" />
                </svg>
                <div>
                  <h3 class="font-bold">No Source Available</h3>
                  <p class="text-sm">Could not resolve source files for scanning.</p>
                  <p class="text-sm text-base-content/70">Server may be disconnected or not running in Docker.</p>
                </div>
              </div>
            </div>

            <!-- Skipped optional deep scanners (Spec 088 FR-017). Deep scan is
                 an opt-in layer on top of the always-on offline baseline: a
                 scanner that was skipped because deep scan is off (or Docker is
                 unavailable) is NOT a failure and must never read as one. -->
            <div
              v-if="skippedDeepScanners.length > 0"
              data-test="deep-scan-skipped"
              class="alert alert-info text-sm"
            >
              <svg class="w-5 h-5 shrink-0" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M13 16h-1v-4h-1m1-4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
              </svg>
              <span>
                {{ skippedDeepScanners.length }} optional deep scanner{{ skippedDeepScanners.length === 1 ? '' : 's' }}
                skipped ({{ skippedDeepScanners.join(', ') }}) — deep scan is off. The offline baseline scan below is complete;
                enable deep scan in Settings to include them.
              </span>
            </div>

            <!-- Scan error -->
            <div v-if="scanError" class="alert alert-error">
              <svg class="w-5 h-5 shrink-0" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 8v4m0 4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
              </svg>
              <span>{{ scanError }}</span>
              <button @click="scanError = null; startSecurityScan()" class="btn btn-sm btn-ghost">Retry</button>
            </div>

            <!-- Loading state for report -->
            <div v-if="scanReportLoading && !scanLoading" class="text-center py-8">
              <span class="loading loading-spinner loading-lg"></span>
              <p class="mt-2">Loading scan report...</p>
            </div>

            <!-- Not scanned yet -->
            <div v-else-if="!scanReport && !scanLoading && securityScanStatus === 'not_scanned'" class="text-center py-12">
              <svg class="w-16 h-16 mx-auto mb-4 opacity-40" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M9 12l2 2 4-4m5.618-4.016A11.955 11.955 0 0112 2.944a11.955 11.955 0 01-8.618 3.04A12.02 12.02 0 003 9c0 5.591 3.824 10.29 9 11.622 5.176-1.332 9-6.03 9-11.622 0-1.042-.133-2.052-.382-3.016z" />
              </svg>
              <h3 class="text-xl font-semibold mb-2">No Security Scan</h3>
              <p class="text-base-content/70 mb-4">
                This server has not been scanned yet. Click "Scan Now" to check for security issues.
              </p>
            </div>

            <!-- Scan results summary (hidden during active scan) -->
            <template v-else-if="scanReport && !scanLoading">
              <!-- Findings summary. Audit F34: the Risk Score lives in the tab
                   header only — it used to be printed twice on one screen. It
                   still appears here when the header cannot show it (a failed or
                   empty scan, where "N/A" is the honest reading). -->
              <div class="flex items-center gap-6 mb-4">
                <div v-if="!showHeaderRiskScore" class="text-center" data-test="security-risk-score-fallback">
                  <div class="text-3xl font-bold" :class="scanReport.risk_score >= 70 ? 'text-error' : scanReport.risk_score >= 40 ? 'text-warning' : 'text-success'">
                    {{ scanReport.empty_scan ? 'N/A' : scanReport.risk_score + '/100' }}
                  </div>
                  <div class="text-xs text-base-content/50">Risk Score</div>
                </div>
                <div class="flex gap-4 text-sm">
                  <span v-if="scanThreatCounts.dangerous" class="text-error font-semibold">{{ scanThreatCounts.dangerous }} dangerous</span>
                  <span v-if="scanThreatCounts.warnings" class="text-warning font-semibold">{{ scanThreatCounts.warnings }} warnings</span>
                  <span v-if="scanThreatCounts.info" class="text-info">{{ scanThreatCounts.info }} info</span>
                  <span v-if="scanThreatCounts.total === 0" class="text-success font-semibold">No findings</span>
                </div>
              </div>

              <!-- The tab whose entire job is security used to stop at the
                   counts and never name WHICH of the server's tools was the
                   problem. Same panel as the Tools tab, same in-memory report —
                   "Show in description" hands the operator straight to the
                   marked words. -->
              <FlaggedToolsPanel
                :groups="flaggedToolGroups"
                :present-tools="presentToolNames"
                @show-in-description="showToolInDescription"
              />

              <!-- Scan metadata -->
              <div class="text-sm text-base-content/60 mb-4">
                <!-- Audit F34: a truncated id you cannot copy is unusable in a
                     bug report. Full id on hover, one click to copy. -->
                <span v-if="scanReport.job_id" class="inline-flex items-center gap-1">
                  Scan ID:
                  <code class="bg-base-200 px-1 rounded text-xs" :title="scanReport.job_id">{{ scanReport.job_id.substring(0, 8) }}…</code>
                  <button
                    type="button"
                    class="btn btn-ghost btn-xs px-1"
                    :title="`Copy full scan ID (${scanReport.job_id})`"
                    :aria-label="`Copy full scan ID ${scanReport.job_id}`"
                    data-test="scan-id-copy"
                    @click="copyScanId(scanReport.job_id)"
                  >
                    <svg class="w-3.5 h-3.5" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                      <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M8 16H6a2 2 0 01-2-2V6a2 2 0 012-2h8a2 2 0 012 2v2m-6 12h8a2 2 0 002-2v-8a2 2 0 00-2-2h-8a2 2 0 00-2 2v8a2 2 0 002 2z" />
                    </svg>
                  </button>
                </span>
                <span v-if="scanReport.scanned_at" class="ml-4">{{ formatDateTime(scanReport.scanned_at) }}</span>
                <span v-if="scanReport.pass2_running" class="ml-4 badge badge-sm badge-info">Pass 2 running...</span>
                <span v-else-if="scanReport.pass2_complete" class="ml-4 badge badge-sm badge-success">Pass 2 complete</span>
              </div>

              <!-- Action buttons -->
              <div class="flex gap-3">
                <router-link v-if="scanReport.job_id" :to="scanReportPath(scanReport.job_id)" class="btn btn-primary btn-sm" data-test="scan-report-link">
                  View Full Report &rarr;
                </router-link>
              </div>
            </template>
          </div>
          </section>
        </div>
      </div>
    </div>

    <!-- Tool Schema Modal -->
    <div v-if="selectedToolSchema" class="modal modal-open">
      <div class="modal-box max-w-4xl">
        <h3 class="font-bold text-lg mb-4">{{ selectedToolSchema.name }} - Input Schema</h3>
        <div class="mockup-code">
          <pre><code>{{ JSON.stringify(selectedToolSchema.input_schema, null, 2) }}</code></pre>
        </div>
        <div class="modal-action">
          <button class="btn" @click="selectedToolSchema = null">Close</button>
        </div>
      </div>
    </div>

    <!-- Convert-to-secret modal: prompts for a keyring secret name, then
         calls POST /api/v1/secrets followed by a PATCH replacing the
         literal value with `${keyring:NAME}`. -->
    <div v-if="convertModal.open" class="modal modal-open">
      <div class="modal-box max-w-md">
        <h3 class="font-bold text-lg">Convert to secret</h3>
        <p class="text-sm text-base-content/70 mt-2">
          Store the value of <code class="font-mono">{{ convertModal.key }}</code> in the OS keyring and
          replace it with a <code class="font-mono">{{ '${keyring:NAME}' }}</code> reference. The
          server config will then no longer contain the literal value.
        </p>
        <div class="form-control mt-4">
          <label class="label py-1"><span class="label-text">Secret name</span></label>
          <input
            v-model="convertModal.secretName"
            class="input input-bordered input-sm font-mono"
            placeholder="my-server-token"
            @keyup.enter="commitConvert"
          />
          <label class="label py-1">
            <span class="label-text-alt text-base-content/50">Will be referenced as <code>{{ '${keyring:' + (convertModal.secretName || 'NAME') + '}' }}</code></span>
          </label>
        </div>
        <div class="modal-action">
          <button class="btn btn-ghost btn-sm" @click="closeConvertModal" :disabled="convertModal.busy">Cancel</button>
          <button class="btn btn-primary btn-sm" @click="commitConvert" :disabled="!convertModal.secretName || convertModal.busy">
            <span v-if="convertModal.busy" class="loading loading-spinner loading-xs"></span>
            Convert
          </button>
        </div>
      </div>
    </div>

    <!-- Kept mounted while open: the rename's servers.changed can drop the
         old name from the list before the POST answers. -->
    <RenameServerDialog
      v-if="server || renameOpen"
      :open="renameOpen"
      :server-name="server?.name ?? props.serverName"
      @close="renameOpen = false"
      @renamed="onServerRenamed"
    />

    <!-- Hints Panel (Bottom of Page) -->
    <CollapsibleHintsPanel :hints="serverDetailHints" />
  </div>
</template>

<script setup lang="ts">
import UiIcon from '@/components/UiIcon.vue'
import { ref, reactive, computed, nextTick, onMounted, onUnmounted, watch, toRaw } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useServersStore } from '@/stores/servers'
import { useServicesStore } from '@/stores/services'
import { useSystemStore } from '@/stores/system'
import CollapsibleHintsPanel from '@/components/CollapsibleHintsPanel.vue'
import AnnotationBadges from '@/components/AnnotationBadges.vue'
import ErrorPanel from '@/components/diagnostics/ErrorPanel.vue'
import { formatDateTime } from '@/utils/datetime'
import SignInPanel from '@/components/diagnostics/SignInPanel.vue'
import KVValueCell from '@/components/KVValueCell.vue'
import TrustModeSelector from '@/components/TrustModeSelector.vue'
import HoldEvidenceBadge from '@/components/HoldEvidenceBadge.vue'
import ToolDescription from '@/components/ToolDescription.vue'
import ToolFindingDetails from '@/components/ToolFindingDetails.vue'
import FindingChip from '@/components/FindingChip.vue'
import FlaggedToolsPanel from '@/components/FlaggedToolsPanel.vue'
import ReviewScreen from '@/components/ReviewScreen.vue'
import StatusPill from '@/components/StatusPill.vue'
import { serverReason } from '@/utils/serverReason'
import ServerFacts from '@/components/ServerFacts.vue'
import RenameServerDialog from '@/components/RenameServerDialog.vue'
import ServerOAuthCard from '@/components/ServerOAuthCard.vue'
import type { AttentionTarget } from '@/utils/serverDetailFacts'
import SkillsPanel from '@/components/skills/SkillsPanel.vue'
import InstructionsPanel from '@/components/server/InstructionsPanel.vue'
import { instructionsChangeIncludesServer, instructionsTabVisible } from '@/utils/instructions'
import { useAuthStore } from '@/stores/auth'
import { skillsChangeIncludesServer, skillsTabVisible as listingOffersSkills } from '@/utils/skills'
import type { Hint } from '@/components/CollapsibleHintsPanel.vue'
import type { Server, Tool, ToolApproval, SecurityScanReport, HealthStatus } from '@/types'
import api from '@/services/api'
import { incarnationArgs } from '@/utils/incarnation'
import { useSecurityScannerStatus } from '@/composables/useSecurityScannerStatus'
import { serverDisplayName, scanReportPath } from '@/utils/serverRoute'
import { refName } from '@/utils/secretRef'
import { isTerminalScanStatus, decideScanReconcile, finalizeToastKind } from '@/utils/scanState'
import { selectQuarantinedTools } from '@/utils/toolQuarantine'
import { oauthSignInState, healthStatusLabel, healthActionLabel, healthStatusText } from '@/utils/health'
import { canStartOAuthLogin } from '@/utils/oauthActions'
import type { HealthStatusValue } from '@/types/contracts'
import { describeIsolation } from '@/utils/isolationState'
import { computeToolDiffSections } from '@/utils/toolDiff'
import { groupFindingsByTool, type FlaggedToolGroup } from '@/utils/toolLocation'
import { holdAtStart } from '@/utils/holdScroll'
import { TRUST_MODES, type TrustMode } from '@/utils/trustMode'
import { parseHoldEvidence } from '@/utils/holdEvidence'
import {
  deriveQuarantineBannerState,
  type QuarantineBannerAction,
} from '@/utils/quarantineBanner'
import { validateDurationInput } from '@/views/settings/fields'

interface Props {
  // MCP-1112: vue-router decodes the percent-encoded ':serverName' param, so
  // this is the plain server name (which may contain '/', e.g.
  // "io.github.owner/repo") and matches the stored config `name` directly.
  serverName: string
}

const props = defineProps<Props>()
const route = useRoute()
const router = useRouter()

// Rename moves the server (and its approvals, sign-in and references) to a new
// name; the page follows it to the new address.
const renameOpen = ref(false)
function openRename() {
  // The Actions dropdown stays open while it holds focus; close it first.
  ;(document.activeElement as HTMLElement | null)?.blur()
  renameOpen.value = true
}
async function onServerRenamed(newName: string) {
  renameOpen.value = false
  await serversStore.fetchServers(true)
  await router.replace(`/servers/${encodeURIComponent(newName)}`)
}

const serversStore = useServersStore()
const systemStore = useSystemStore()

// State
const loading = ref(true)
const error = ref<string | null>(null)
// SYSTEMATIC FIX for the "stale local snapshot" class of bugs:
//
// `server` is a *computed* derived from the Pinia store, not a manually
// reassigned ref. That means every property access (`server.value.enabled`,
// `server.value.quarantine.blocked_count`, …) reads through the store's
// reactive proxy, and every SSE-driven store mutation — whether it lands
// via the spec-047 embedded payload, the spec-048 server-merge, or the
// notify-only fallback that re-fetches /api/v1/servers — automatically
// propagates to every template binding and computed in this view.
//
// The previous shape was a snapshot ref reassigned at ~10 action-handler
// sites. Any new handler that forgot the reassignment introduced a fresh
// staleness bug (latest examples: the "N disabled" pill not clearing on
// re-enable, and the big Tools counter freezing across a server-level
// Disable/Enable cycle). The computed makes the whole class structurally
// impossible.
//
// Mutations: anywhere we previously did `server.value.X = Y` to nudge the
// UI ahead of a network round-trip (the optimistic blocked_count bump),
// we now mutate the store's server object directly via `mutateStoreServer`.
// Pinia is reactive to direct mutation, so the computed observers see
// the change immediately and the subsequent `fetchServers` reconciles
// to authoritative state.
const server = computed<Server | null>(() => {
  return serversStore.servers.find(s => s.name === props.serverName) || null
})

// MCP-1112: prefer the registry-provided human-friendly title over the raw
// reverse-DNS `name` identifier for display. Falls back to the name (or the
// route param before the server loads).
const displayName = computed(() =>
  server.value ? serverDisplayName(server.value) : props.serverName
)

// mutateStoreServer applies fn to the live store object for this view's
// server. Lets optimistic updates land where the rest of the app will
// see them, without forking a parallel local copy.
function mutateStoreServer(fn: (s: Server) => void) {
  const s = serversStore.servers.find(srv => srv.name === props.serverName)
  if (s) fn(s)
}
const activeTab = ref<'tools' | 'logs' | 'config' | 'security' | 'review' | 'skills' | 'instructions'>('tools')
// Spec 146: the Instructions tab. instructions_status reaches administrators
// only; an open ?tab=instructions link (Home attention, Review queue) keeps the
// tab shown while the status loads.
const instructionsTabShown = computed(() => !isTenant.value && (instructionsTabVisible(server.value?.instructions_status) || activeTab.value === 'instructions'))
const instructionsHeld = computed(() => ['pending', 'changed'].includes(server.value?.instructions_status ?? ''))
// The tab dot reads instructions_status from the server list; refresh it when this server's instructions change.
function handleInstructionsChangedEvent(event: Event) {
  if (!isTenant.value && server.value && instructionsChangeIncludesServer(event, server.value.name)) void serversStore.fetchServers(true)
}

// Spec 125: the Skills tab. The skills routes are administrator-only, so a
// tenant principal never sees the tab and never triggers the request (a 403
// would be reported as an auth error). The check is repeated for every server
// and a late answer for the previous one is dropped.
const isTenant = computed(() => useAuthStore().principalKind === 'tenant')
const skillsTabVisible = ref(false)
// False while the check for the server on screen is in flight.
const skillsTabChecked = ref(false)
// Every check takes a sequence number. A first check (reset) supersedes every
// earlier one; a background re-check's answer is applied only when it is newer
// than the last applied answer, so overlapping re-checks that return in reverse
// order never let an older answer replace a newer one.
let skillsCheckSeq = 0
let skillsCheckFloor = 0 // answers with a sequence <= this are dropped
// A Skills tab that is not offered (feature off, server without skills, a
// failed check, a tenant) is never left open: it falls back to Tools, and the
// activeTab watch below writes ?tab=tools like any other tab change.
function skillsTabRefused() {
  return isTenant.value || (skillsTabChecked.value && !skillsTabVisible.value)
}
// Round-4 finding 2: `route` is the router's current route, not this view's.
// A late answer (a visibility check, any async step) may arrive after this view
// was unmounted, or after the URL moved to another server; it must never write
// ?tab= into that URL. Every ?tab= write goes through this check.
let viewMounted = true
function urlIsThisView(): boolean {
  return viewMounted && route.params.serverName === props.serverName
}
function setSkillsFilter(needsReview: boolean) {
  if (!urlIsThisView()) return
  void router.replace({ query: { ...route.query, state: needsReview ? 'needs-review' : undefined } })
}
function writeTabToQuery(tab: typeof activeTab.value) {
  if (!urlIsThisView()) return
  const query = { ...route.query }
  query.tab = tab
  if (tab !== 'skills' && query.state === 'needs-review') delete query.state
  void router.replace({ query })
}
function leaveSkillsTabIfNotOffered() {
  if (!skillsTabRefused()) return
  if (activeTab.value === 'skills') activeTab.value = 'tools'
  // activeTab may already read 'tools' (readTabFromQuery set it in the same
  // tick), in which case the watch does not fire: write the URL here.
  else if (route.query.tab === 'skills') writeTabToQuery('tools')
}
async function checkSkillsTab(reset = true) {
  // A failed background re-check (reset=false, after skills.changed) never
  // drops a first check still in flight and never changes the tab.
  const seq = ++skillsCheckSeq
  const name = props.serverName
  if (reset) {
    skillsCheckFloor = seq - 1
    skillsTabVisible.value = false
    skillsTabChecked.value = false
  }
  if (isTenant.value) {
    if (!reset) return
    skillsTabVisible.value = false
    skillsTabChecked.value = true
    leaveSkillsTabIfNotOffered()
    return
  }
  let visible = false
  let answered = false
  try {
    const res = await api.getServerSkills(name)
    answered = !!res.success
    visible = answered && listingOffersSkills(res.data)
  } catch {
    // The tab is optional; no answer means no tab (on a first check).
  }
  if (seq <= skillsCheckFloor || name !== props.serverName) return
  // A failed background re-check (a 409 server_replaced right after the
  // reviewer's own write, a 500, a network error) leaves the tab as it is: it
  // must not unmount the review that is open.
  if (!reset && !answered) return
  // Applied: every answer to an older request is now out of date.
  skillsCheckFloor = seq
  skillsTabVisible.value = visible
  skillsTabChecked.value = true
  leaveSkillsTabIfNotOffered()
}
// Spec 109 FR-016: every tab change (click, or a programmatic jump such as
// the auto-approve flow landing on Security) is reflected in `?tab=`, keeping
// unrelated query params, so the active tab survives reloads and shared links.
// Leaving Skills clears its queue filter so an ordinary tab click opens All skills.
watch(activeTab, (tab) => {
  if (route.query.tab !== tab) writeTabToQuery(tab)
})
// A link to another tab of the same server (the review's "Open the Instructions tab") changes only the query.
// A move to another server is the serverName watcher's (it re-checks the Skills tab first).
watch(() => [route.params.serverName, route.query.tab] as const, ([name, tab], [prevName]) => {
  if (name !== prevName) return
  if (typeof tab === 'string' && tab !== activeTab.value) readTabFromQuery()
})
// Sets activeTab from `?tab=` (or resets it to the default when absent),
// shared by onMounted and the props.serverName watch below. App.vue's
// <router-view> is keyed on the auth epoch, not the route, so navigating
// from one /servers/:serverName to another reuses this same component
// instance — onMounted never runs again, so a stale tab left over from the
// PREVIOUS server (e.g. Security) would otherwise keep showing for the new
// one even though its URL carries no `?tab=` at all (review round 8,
// finding 3).
function readTabFromQuery() {
  const rawTab = route.query.tab as string
  // "Configuration" is the tab's label; accept it as an alias for `config`
  // so a deep link written from the UI does not silently fall back to Tools.
  const tabParam = rawTab === 'configuration' ? 'config' : rawTab
  activeTab.value =
    tabParam && ['tools', 'logs', 'config', 'security', 'review', 'skills', 'instructions'].includes(tabParam)
      ? (tabParam as typeof activeTab.value)
      : 'tools'
  // A tenant never has the Skills tab; for everyone else the check decides.
  if (activeTab.value === 'skills' && skillsTabRefused()) activeTab.value = 'tools'
  // A tenant never has the Instructions tab (administrator-only doors).
  if (activeTab.value === 'instructions' && isTenant.value) activeTab.value = 'tools'
  leaveSkillsTabIfNotOffered()
}
const actionLoading = ref(false)

// ---- Spec 134 PR 3: Review and scans, primary action, first-screen links ----
// "Review and scans" is one tab with two anchored parts. activeTab keeps its two
// values so ?tab=review lands on the review part and ?tab=security on the scan part.
const reviewScansActive = computed(() => activeTab.value === 'review' || activeTab.value === 'security')
const reviewScreen = ref<InstanceType<typeof ReviewScreen> | null>(null)
const reviewPart = ref<HTMLElement | null>(null)
const scansPart = ref<HTMLElement | null>(null)
const alertsRegion = ref<HTMLElement | null>(null)

// A click on the tab keeps the part already open (a ?tab=security visit stays on the scans). Entering from
// another tab loads the scanner names and the report, as the former Security tab did on click.
function openReviewScans() {
  if (!reviewScansActive.value) {
    activeTab.value = 'review'
    void loadScannerNames()
    void loadScanReport()
  } else void scrollToPart(activeTab.value === 'security' ? 'security' : 'review')
}
// A part that is not on screen yet (the server is still loading, a direct ?tab=security load) is
// scrolled to and focused as soon as it mounts.
let pendingPart: 'review' | 'security' | null = null
async function scrollToPart(part: 'review' | 'security') {
  await nextTick()
  const el = part === 'security' ? scansPart.value : reviewPart.value
  if (!el) { pendingPart = part; return }
  pendingPart = null
  el.scrollIntoView?.({ block: 'start' })
  el.focus?.({ preventScroll: true })
  if (part === 'security') holdScansPart(el)
  else releaseScansPart()
}
// The review part sits above the scan part and loads after the first scroll: as it grows it pushes the
// scan part back below the fold, so a ?tab=security landing ended on the review part. While the landing
// is fresh, every size change of the review part scrolls the scan part back to the top. The hold ends
// the moment the person takes over (wheel, touch, pointer, key), on leaving the scan part, on unmount,
// and by itself after ten seconds.
const HOLD_MS = 10_000
const TAKEOVER_EVENTS = ['wheel', 'touchstart', 'pointerdown', 'keydown'] as const
let releaseScansPart: () => void = () => {}
function holdScansPart(el: HTMLElement) {
  releaseScansPart()
  const above = reviewPart.value
  if (typeof ResizeObserver === 'undefined' || !above) return
  const observer = new ResizeObserver(() => el.scrollIntoView?.({ block: 'start' }))
  observer.observe(above)
  const release = () => {
    observer.disconnect()
    clearTimeout(timer)
    for (const type of TAKEOVER_EVENTS) window.removeEventListener(type, release, true)
    if (releaseScansPart === release) releaseScansPart = () => {}
  }
  const timer = setTimeout(release, HOLD_MS)
  for (const type of TAKEOVER_EVENTS) window.addEventListener(type, release, { capture: true, passive: true })
  releaseScansPart = release
}
watch([scansPart, reviewPart], () => { if (pendingPart) void scrollToPart(pendingPart) })
async function jumpToPart(part: 'review' | 'security') {
  if (activeTab.value !== part) {
    activeTab.value = part
    if (part === 'security') { void loadScannerNames(); void loadScanReport() }
  }
  await scrollToPart(part)
}
watch(activeTab, (tab) => {
  // Landing on the scan part (a ?tab=security link, a banner action) scrolls to it.
  if (tab === 'security') void scrollToPart('security')
  else {
    releaseScansPart()
    // A landing on the scan part that never happened (its part had not mounted) is dropped with the tab.
    if (pendingPart === 'security') pendingPart = null
  }
})

// The primary action: health.actions[0] with its Spec 109 label (FR-021 rules, shared with the card).
const primaryAction = computed<string>(() => {
  const s = server.value
  if (!s) return ''
  const health = s.health
  let action = ''
  if (health) {
    if (health.actions && health.actions.length > 0) action = health.actions[0]
    else if (health.action) action = health.action
  } else if (signInState.value) {
    action = 'login'
  }
  // Stale-login guard: a disable lands before `health` catches up.
  if (action === 'login' && !s.enabled) return 'enable'
  return action
})
const primaryLabel = computed(() => healthActionLabel(primaryAction.value))
const primaryKind = computed(() => {
  switch (primaryAction.value) {
    case 'login': case 'restart': case 'enable': case 'approve':
    case 'set_secret': case 'configure': case 'edit_url': case 'view_logs':
      return primaryAction.value
    default:
      return ''
  }
})
async function runPrimaryAction() {
  const s = server.value
  if (!s) return
  switch (primaryAction.value) {
    case 'login': await startSignIn(); break
    case 'restart': await restartServer(); break
    case 'enable': await toggleEnabled(); break
    case 'approve': handleApproveClick(); break
    case 'set_secret': void router.push('/secrets'); break
    case 'configure': activeTab.value = 'config'; break
    case 'edit_url': {
      // The endpoint editor opens in place (the same action as ?focus=endpoint on a fresh load).
      activeTab.value = 'config'
      await nextTick()
      if (server.value?.url && !editingUrl.value) { endpointHighlighted.value = true; startEditUrl() }
      break
    }
    case 'view_logs': activeTab.value = 'logs'; break
    default: break
  }
}

// One-line reason beside the status pill (FR-030): the health summary, else the diagnostic message,
// else the raw error's first line. Never the full text; the Full diagnostic control has it.
const reasonLine = computed(() => {
  const s = server.value
  if (!s) return ''
  // The same pure function as the Servers table (FR-022): a short plain sentence, never the raw error.
  const label = s.health?.status ? healthStatusLabel(s.health.status) : statusBadgeText.value
  // A quarantined server's connection fault is by design (the page suppresses it): its reason is the core's summary.
  const line = quarantineSuppressesFaultAlerts.value ? (s.health?.summary || label) : serverReason(s)
  return line && line.toLowerCase() !== label.toLowerCase() ? line : ''
})

const alertsRegionHasContent = computed(() => {
  const s = server.value
  if (!s) return false
  return !!signInState.value || showDiagnosticPanel.value || (!!s.last_error && !quarantineSuppressesFaultAlerts.value)
})

// FR-035: a summary line in the first screen reveals and focuses what is below it, even where a filter hid it.
async function goToAttention(target: AttentionTarget) {
  if (target === 'held-tools') {
    if (activeTab.value !== 'review' && activeTab.value !== 'security') activeTab.value = 'review'
    await nextTick()
    await reviewScreen.value?.revealHeld?.()
    return
  }
  if (target === 'scan') {
    await jumpToPart('security')
    return
  }
  await nextTick()
  const el = alertsRegion.value
  el?.scrollIntoView?.({ block: 'start' })
  const focusable = el?.querySelector<HTMLElement>('button, a[href], [tabindex]:not([tabindex="-1"])')
  ;(focusable ?? el)?.focus?.({ preventScroll: true })
}

// Tools
const serverTools = ref<Tool[]>([])
const toolsLoading = ref(false)
const toolsError = ref<string | null>(null)
const toolSearch = ref('')
const selectedToolSchema = ref<Tool | null>(null)

// Audit F08 — the Tools tab's empty state. `serverTools` is read from the live
// state snapshot with the search index as fallback, and BOTH are empty by
// design for a quarantined server, so the tab said "no tools available / server
// must be connected" while the Security tab asked the operator to review that
// server's tool definitions. Say withheld when it is withheld.
//
// Deliberately UNCOUNTED. `quarantine.pending_count` is the count of tools
// awaiting review, which is NOT the count of tools being withheld: quarantining
// a previously trusted server keeps its existing approval records
// (internal/runtime/lifecycle.go QuarantineServer only purges the index), so a
// server with 20 approved tools and 2 newly discovered ones reports
// pending_count 2 while all 22 are withheld. No payload field carries the
// withheld total for a quarantined server, and a sentence naming the wrong
// number is the exact class of bug this fix exists to remove.
const toolsEmptyHeading = computed(() =>
  server.value?.quarantined ? 'Tools withheld for review' : 'No tools available'
)

const toolsEmptyBody = computed(() => {
  if (!server.value?.quarantined) {
    return server.value?.connected
      ? 'This server has no tools available.'
      : 'Server must be connected to view tools.'
  }
  // Integrated-review finding: a quarantined server whose command does not even
  // exist rendered "approve the server to list them" and nothing else, because
  // every fault alert on this page is suppressed while quarantined (#1076).
  // Approving it just produces a second failure, so the observed fault has to
  // be named.
  //
  // Keyed on `last_error`, NOT on `connected`. Round-2 review caught that:
  // `connected: false` is the DESIGNED state of a quarantined server, not
  // evidence of a fault. The supervisor disconnects any quarantined server
  // without an active inspection exemption and refuses to dial it
  // (internal/runtime/supervisor/supervisor.go — ActionDisconnect on
  // `Quarantined && !IsInspectionExempted`, and ActionConnect gated on the
  // same), so keying on `!connected` fired this sentence on EVERY quarantined
  // server and sent healthy ones hunting for a connection error that does not
  // exist — while approval genuinely was their whole remedy.
  //
  // Hedged to "may not be enough" for the same reason the condition moved: a
  // stale error from an earlier dial is not proof that approval will fail.
  // Configuration is the right pointer because it renders `last_error` verbatim
  // and unconditionally, which is exactly where the suppressed fault is legible.
  if (server.value?.last_error) {
    return "This server's tools are withheld while it is quarantined, and it last reported a connection error — so approving it may not be enough on its own. The error is shown above; open the Review tab as well."
  }
  return "This server's tools are withheld while the server is quarantined. Open the Review tab to inspect the pending tools, then approve the server to list them."
})

// Tool quarantine (Spec 032)
const toolApprovals = ref<ToolApproval[]>([])
// Spec 116 FR-017 (review round 1): the incarnation of the server the displayed
// tool list and approval rows were read for (the backend reads it before the
// rows). Per-tool decisions are bound to THESE, not to the live store: a
// same-name replacement arriving over SSE must not make the old rows act on it.
const toolsIncarnation = ref<number | undefined>()
const approvalsIncarnation = ref<number | undefined>()

// displayedIncarnation is the incarnation the rows on screen belong to, or
// null when they are stale: the two lists disagree, or the live server is
// already a different incarnation whose rows have not arrived yet.
function displayedIncarnation(): number | undefined | null {
  const t = toolsIncarnation.value
  const a = approvalsIncarnation.value
  if (t !== undefined && a !== undefined && t !== a) return null
  const shown = a ?? t
  const live = server.value?.incarnation
  if (shown !== undefined && live !== undefined && live !== shown) return null
  return shown
}

// decisionIncarnation is the expected_incarnation argument of a per-tool
// decision. On stale rows it refuses the decision, says why, and reloads the
// rows instead (null).
function decisionIncarnation(): [] | [number] | null {
  const inc = displayedIncarnation()
  if (inc === null) {
    systemStore.addToast({
      type: 'warning',
      title: 'Server replaced',
      message: `${props.serverName} was removed and added again. Its tools are reloading; review them before deciding.`,
    })
    void loadToolApprovals()
    void refreshToolsSilently()
    return null
  }
  return incarnationArgs(inc)
}
const approvalLoading = ref(false)
// MCP-2917: the Tool-Quarantine banner carries a one-line hint about how to
// auto-approve pending tools; let the operator dismiss it for the session.
const quarantineHintDismissed = ref(false)
const toolToggleLoading = ref<Record<string, boolean>>({})
// Single in-flight flag for the bulk Enable All / Disable All buttons so
// they're mutually exclusive with each other and with any per-tool toggle.
const bulkToolToggleLoading = ref(false)

// MCP-2917 (Spec 032): the Tool-Quarantine banner / list surfaces every
// `pending` (awaiting first approval) or `changed` (rug-pull) tool while the
// server itself is NOT quarantined (both are blocked by the backend until the
// operator acts), and is suppressed entirely while the server-level Security
// Quarantine banner is showing. See selectQuarantinedTools for the rationale.
const quarantinedTools = computed(() => {
  return selectQuarantinedTools(toolApprovals.value, server.value?.quarantined ?? false)
})

const blockedToolCount = computed(() => {
  const q = server.value?.quarantine
  if (!q) return 0
  return q.blocked_count ?? 0
})

// Security scan (Spec 039)
const dockerAvailable = ref(true) // optimistic default until overview loads
const { hasEnabledScanners } = useSecurityScannerStatus()
const scanReport = ref<SecurityScanReport | null>(null)
const scanStatus = ref<any>(null)
const scanLoading = ref(false)
const scanReportLoading = ref(false)
const scanError = ref<string | null>(null)
const activeScanJobId = ref<string | null>(null) // Track the active scan job ID
const scannerNameMap = ref<Record<string, string>>({}) // scanner_id → human-readable name
let scanPollTimer: ReturnType<typeof setInterval> | null = null

// Scan context & files
const scanFiles = ref<Array<{ path: string; suspicious: boolean; findings?: string[] }>>([])
const scanFilesLoading = ref(false)
const scanFilesLoaded = ref(false)
const scanFilesPass = ref(1) // 1 = security scan (source), 2 = supply chain (full deps)
const scanFilesMeta = ref<{ total: number; has_more: boolean; suspicious_count: number; offset: number }>({
  total: 0, has_more: false, suspicious_count: 0, offset: 0
})

const scanContext = computed(() => {
  return scanStatus.value?.scan_context || null
})

// Whether the scan source method indicates a URL-based server (HTTP/SSE)
const isUrlSourceMethod = computed(() => {
  const method = scanContext.value?.source_method || ''
  return method === 'url' || method === 'url_full'
})

// Logs
const serverLogs = ref<string[]>([])
const logsLoading = ref(false)
const logsError = ref<string | null>(null)
const logTail = ref(100)

// Computed
const isHttpProtocol = computed(() => {
  return server.value?.protocol === 'http' || server.value?.protocol === 'streamable-http'
})
// A server's own sign-in page (stdio included) is offered too; the menu item
// then takes you to the panel that shows its URL.
const canSignIn = computed(() => !!server.value && (canStartOAuthLogin(server.value) || !!server.value.health?.sign_in_url))

// Suggested action from unified health status
const healthAction = computed(() => {
  return server.value?.health?.action || ''
})

// MCP-1821 — OAuth sign-in state (null when no sign-in is required). Drives the
// calm SignInPanel and the amber "Sign-in required" status badge.
const signInState = computed(() => {
  return server.value ? oauthSignInState(server.value) : null
})

// Audit F11: the badge speaks the same unified vocabulary as the Servers-page
// card — admin_state first, then health level — instead of a private
// Connected/Disconnected reading of `server.connected`. A server that is down
// can no longer read green here while the tiles say something else.
const statusBadgeClass = computed(() => {
  const health = server.value?.health
  // Health-vocabulary contract, "Colors": colour keys on `status`, never on
  // `level`, wherever a status label is rendered. `level` only colours a
  // payload without a known `status` (an older core).
  const tone = healthStatusTone(health)
  if (tone) return TONE_BADGE[tone]
  if (health) {
    switch (health.admin_state) {
      case 'disabled':
        return 'badge-neutral'
      case 'quarantined':
        return signInState.value ? 'badge-warning' : 'badge-secondary'
      default:
        if (signInState.value) return 'badge-warning'
        switch (health.level) {
          case 'healthy':
            return 'badge-success'
          case 'degraded':
            return 'badge-warning'
          case 'unhealthy':
            return 'badge-error'
          default:
            return 'badge-ghost'
        }
    }
  }
  if (signInState.value) return 'badge-warning'
  if (server.value?.connected) return 'badge-success'
  if (server.value?.connecting) return 'badge-warning'
  return 'badge-error'
})

const statusBadgeText = computed(() => {
  const health = server.value?.health
  if (health) {
    if (signInState.value && health.admin_state !== 'disabled') return 'Sign-in required'
    // FR-011: no surface may render `level` as text. Falls back to
    // connected/disconnected (round-4 review finding) when a version-skew
    // payload carries neither summary nor status, matching the teams tables'
    // fallback and this file's own healthLevelLabel below.
    return healthStatusText(health, server.value?.connected ?? false)
  }
  if (signInState.value) return 'Sign-in required'
  if (server.value?.connected) return 'Connected'
  if (server.value?.connecting) return 'Connecting'
  return 'Disconnected'
})

// The two axes the status tiles render (audit F11). admin_state is what the
// user set; level is what we observe. Neither borrows the other's words.
// `sleeping` is an intentional third state from the REST server DTO.
// It belongs with the admin state in Server facts: enabled, but its process is
// resting. The state is read-only here — no new wake control is introduced.
const isSleeping = computed(() => server.value?.sleeping === true)

const adminStateLabel = computed(() => {
  const adminState = server.value?.health?.admin_state
  if (adminState === 'quarantined' || server.value?.quarantined) return 'Quarantined'
  if (adminState === 'disabled' || server.value?.enabled === false) return 'Disabled'
  return isSleeping.value ? 'Enabled · Sleeping' : 'Enabled'
})

const adminStateTone = computed(() => {
  switch (adminStateLabel.value) {
    case 'Quarantined':
      return 'text-warning'
    case 'Disabled':
      return 'text-base-content/60'
    case 'Enabled · Sleeping':
      return 'text-info'
    default:
      return ''
  }
})

// Audit F10: "set by you" is a hard-coded claim that is false for the default
// quarantine-on-add path — nobody chose it, it is the admission policy.
const adminStateDesc = computed(() => {
  if (isSleeping.value) return 'tools stay listed · first call wakes it'
  return adminStateLabel.value === 'Quarantined' ? 'awaiting your review' : 'set by you'
})

const healthLevelLabel = computed(() => {
  // Audit F10: this tile has one word to answer "can my client use it?", and it
  // was answering a different question. The backend deliberately reports a
  // quarantined or disabled server as level `healthy` — being off is intentional,
  // not a fault (internal/health/calculator.go) — so the tile rendered a green
  // "Healthy" on precisely the servers no client can reach, and could pair it
  // with a "Sign-in required" sub-line. A non-enabled admin state therefore wins
  // the tile's word; the observed health keeps its own vocabulary on the
  // sub-line below ("Quarantined for review", "Disabled", "Sign-in required").
  // Contract: a payload with a `status` speaks the one label table in every
  // admin state ("Needs review", "Disabled"), so this tile never gives a second,
  // different reading of the same server as the badges beside it.
  const knownStatus = server.value?.health?.status
  if (knownStatus && HEALTH_STATUS_TONE[knownStatus as HealthStatusValue]) return healthStatusLabel(knownStatus)
  switch (adminStateLabel.value) {
    case 'Quarantined':
      return 'Blocked'
    case 'Disabled':
      return 'Off'
  }
  // Spec 109 FR-011: no surface may render `level` as text — render `status`
  // through the one label table instead. `level` still drives the tile's
  // color only, via healthLevelTone below. Without this, a "connecting"
  // server (level=healthy/status=connecting/usable=false) rendered a green
  // "Healthy" directly above the sub-line's "Connecting..." text.
  const status = server.value?.health?.status
  if (status) return healthStatusLabel(status)
  // Version-skew fallback (old core, no `status` field): mirror
  // statusBadgeText's and ServerCard's own fallback order — sign-in state
  // wins over a raw `connected` reading. Without this, an OAuth-expired but
  // still-connected server (summary="Token expired", action="login",
  // level="unhealthy") rendered "Online" here directly above the sub-line's
  // "Sign-in required" text, one of SC-003's forbidden words for a
  // usable=false server.
  if (signInState.value) return 'Sign-in required'
  return server.value?.connected ? 'Online' : 'Unknown'
})

// Never a success tone on an unhealthy server (audit F11). A disabled server is
// not "green healthy" either — its health level is healthy only because being
// off is intentional, so it reads neutral. Keyed off `level` (the severity
// signal), not the FR-011 status label text above, so an unrecognized/missing
// status still gets a sensible color.
const healthLevelTone = computed(() => {
  const tone = healthStatusTone(server.value?.health)
  if (tone) return TONE_TEXT[tone]
  if (adminStateLabel.value === 'Disabled') return 'text-base-content/50'
  if (adminStateLabel.value === 'Quarantined') return 'text-base-content/50'
  const level = server.value?.health?.level
  switch (level) {
    case 'healthy':
      return 'text-success'
    case 'degraded':
      return 'text-warning'
    case 'unhealthy':
      return 'text-error'
    default:
      return server.value?.connected ? 'text-success' : 'text-base-content/50'
  }
})

// Issue #1076 — quarantine is an intentional admin state, not a fault. mcpproxy
// still attempts a connection to a quarantined server so the scanner can export
// its tool definitions; that attempt fails and leaves an error-severity
// diagnostic (often the unclassified "file a bug report" one) behind, while the
// health calculator short-circuits the server to healthy/quarantined. Both
// facts arrive in one payload. The quarantine banner below already states the
// situation and the action, so every red fault alert is suppressed here — the
// same rule the tray applies via ServerStatus.isBadgeExempt.
//
// Narrowed: suppress the NOISE, not a real fault. The backend now separates the
// two — internal/health/calculator.go leaves an ordinary quarantined server at
// level "healthy" and marks one with an actual transport fault "unhealthy",
// keeping admin_state=quarantined and action=approve in both cases. Blanket
// suppression meant a quarantined stdio server pointed at a command that does
// not exist looked calm and approvable, and approving it produced a second
// failure. Follow the level rather than hiding everything.
const quarantineSuppressesFaultAlerts = computed(
  () => !!server.value?.quarantined && server.value?.health?.level !== 'unhealthy'
)

// Spec 044 — render the structured diagnostic panel whenever a diagnostic is
// attached, at any severity.
//
// This used to exclude severity=info, on the stated grounds that info
// diagnostics belong in "verbose/admin views, per spec". Spec 044 says no such
// thing (FR-002 just requires a severity; FR-011 is about the TRAY), and the
// exclusion did not hide anything — it fell through to the generic red
// "Server Error" box below, which prints the raw last_error with no
// explanation, no fix steps and no docs link. So an info diagnostic was
// rendered LOUDER than a warn one, and lost its content on the way.
//
// MCPX_HTTP_CANCELED (a shutdown, config reload or manual disconnect) is the
// first and so far only info-severity code in the catalog, which is why this
// never bit before. ErrorPanel already styles info calmly — alert-info,
// badge-info, the neutral "Diagnostic" header — so it just works, and the
// generic box is a v-else-if, so the red duplicate goes away.
const showDiagnosticPanel = computed(() => {
  const d = server.value?.diagnostic
  if (!d || !d.code) return false
  if (quarantineSuppressesFaultAlerts.value) return false
  return d.severity === 'info' || d.severity === 'warn' || d.severity === 'error'
})

function handleDiagnosticFixed(_payload: { fixerKey: string; mode: 'dry_run' | 'execute' }) {
  // Trigger a silent refresh so the diagnostic disappears once the server
  // reconnects. The SSE stream will also push an update, but an explicit
  // refresh provides a more responsive UI when the user clicks "Execute".
  void serversStore.fetchServers(true)
}

// Security scan computed properties
const securityScanStatus = computed(() => {
  if (scanLoading.value) return 'scanning'
  return server.value?.security_scan?.status || 'not_scanned'
})

// Resolve scanner ID to human-readable name
function scannerDisplayName(scannerId: string): string {
  return scannerNameMap.value[scannerId] || scannerId
}

// Per-scanner progress during active scan
const scanProgress = computed(() => {
  if (!scanStatus.value?.scanner_statuses) return null
  const statuses = scanStatus.value.scanner_statuses as Array<{
    scanner_id: string; status: string; findings_count: number; error?: string
  }>
  const total = statuses.length
  const completed = statuses.filter(s => s.status === 'completed' || s.status === 'failed').length
  return { total, completed, scanners: statuses }
})

const securityDotClass = computed(() => {
  switch (securityScanStatus.value) {
    case 'clean': return 'bg-success'
    case 'warnings': return 'bg-warning'
    case 'dangerous': return 'bg-error'
    case 'failed': return 'bg-error'
    case 'scanning': return '' // handled by spinner
    default: return 'bg-base-content/30'
  }
})

const securityTabSuffix = computed(() => {
  const scan = server.value?.security_scan
  if (!scan?.last_scan_at) return ''
  return ` (${formatRelativeTime(scan.last_scan_at)})`
})

const currentRiskScore = computed(() => {
  if (scanReport.value) return scanReport.value.risk_score
  return server.value?.security_scan?.risk_score ?? 0
})

const riskScoreClass = computed(() => {
  const score = currentRiskScore.value
  if (score >= 70) return 'text-error'
  if (score >= 30) return 'text-warning'
  return 'text-success'
})

// Audit F34: exactly one Risk Score per screen. The tab header owns it whenever
// it can show a real number; the results block falls back only when it cannot
// (a scan that did not complete, where the header shows the failure instead).
const showHeaderRiskScore = computed(() => {
  if (scanLoading.value) return false
  if (scanReport.value?.scan_complete === false) return false
  if (scanReport.value?.empty_scan) return false
  return !!(scanReport.value || server.value?.security_scan)
})

async function copyScanId(jobID: string) {
  try {
    await navigator.clipboard.writeText(jobID)
    systemStore.addToast({ type: 'success', title: 'Scan ID copied', message: jobID })
  } catch {
    systemStore.addToast({
      type: 'error',
      title: 'Copy failed',
      message: 'Clipboard access was denied — the full ID is in the tooltip.',
    })
  }
}

// Spec 088 (FR-011/FR-014, research D4) — route of the server's MOST RECENT scan
// report, reused by the quarantine banner and by every hold-evidence badge.
// `security_scan` is omitted from the payload until a scan has run, so its
// absence (not a status value) is what says "nothing to link to"; the job id
// itself comes from the report endpoint, loaded on mount whenever a scan exists.
const latestScanReportPath = computed<string | null>(() => {
  if (!server.value?.security_scan) return null
  const jobId = scanReport.value?.job_id
  return jobId ? scanReportPath(jobId) : null
})

// Optional deep scanners the backend reported as SKIPPED (deep scan off /
// Docker unavailable). Informational — never an error (Spec 088 FR-017). The
// freshly loaded report wins; the server summary is the fallback so the note
// shows before (or without) a report fetch.
const skippedDeepScanners = computed<string[]>(() => {
  const fromReport = scanReport.value?.deep_scan?.skipped_scanners
  if (fromReport?.length) return fromReport
  return server.value?.security_scan?.deep_scan?.skipped_scanners ?? []
})

// Scan Now is never gated any more (FR-016) — the tooltip only explains what a
// missing Docker / deep-scan layer costs.
const scanButtonTooltip = computed(() => {
  if (!dockerAvailable.value) {
    return 'Docker is unavailable — optional deep scanners are skipped; the offline baseline scan still runs'
  }
  if (!hasEnabledScanners()) {
    return 'Runs the always-on offline baseline scan (enable deep scan in Settings for Docker-based scanners)'
  }
  return ''
})

// Spec 088 US3 — the quarantine banner's situation, copy and offered actions,
// derived from payload facts only (null when the server is not quarantined).
const quarantineBanner = computed(() => deriveQuarantineBannerState(server.value))

function quarantineBannerHas(action: QuarantineBannerAction): boolean {
  return quarantineBanner.value?.actions.includes(action) ?? false
}

const quarantineBannerAlertClass = computed(() => {
  switch (quarantineBanner.value?.tone) {
    case 'info': return 'tone-busy'
    case 'threat': return 'tone-error'
    // A failed scan is a precaution, not a verdict: review tone, never error.
    case 'precaution':
    case 'warning':
    default: return 'tone-review'
  }
})

// Parsed hold evidence per held tool (Spec 088 US2). Computed once per approval
// refresh so each badge keeps a stable prop identity across unrelated re-renders;
// tools with no evidence are simply absent from the map (no empty chrome).
const holdEvidenceByTool = computed(() => {
  const map = new Map<string, ReturnType<typeof parseHoldEvidence>>()
  for (const tool of quarantinedTools.value) {
    const evidence = parseHoldEvidence(tool)
    if (evidence) map.set(tool.tool_name, evidence)
  }
  return map
})

function toolHoldEvidence(toolName: string) {
  return holdEvidenceByTool.value.get(toolName) ?? null
}

// FR-011 degradation: held tools carry evidence but the server has never been
// scanned, so there is no report to link to — offer running one instead.
const heldEvidenceNeedsScan = computed(() => {
  if (server.value?.security_scan) return false
  return holdEvidenceByTool.value.size > 0
})

function openSecurityTab() {
  activeTab.value = 'security'
  void loadScannerNames()
  void loadScanReport()
}

// Both the banner's Retry/Run-scan actions and the hold-evidence CTA go through
// the existing scan path, with the Security tab opened so progress is visible.
function runScanFromBanner() {
  activeTab.value = 'security'
  void loadScannerNames()
  void startSecurityScan()
}

const filteredTools = computed(() => {
  if (!toolSearch.value) return serverTools.value

  const query = toolSearch.value.toLowerCase()
  return serverTools.value.filter(tool =>
    tool.name.toLowerCase().includes(query) ||
    tool.description?.toLowerCase().includes(query)
  )
})

// Tool approval status lookup for the main tools grid
function getToolApprovalStatus(toolName: string): string | null {
  const approval = toolApprovals.value.find(t => t.tool_name === toolName)
  if (!approval) return null
  return approval.status
}

function getToolApproval(toolName: string): ToolApproval | null {
  return toolApprovals.value.find(t => t.tool_name === toolName) || null
}

function isToolConfigDenied(toolName: string): boolean {
  const tool = serverTools.value.find(t => t.name === toolName)
  return tool?.config_denied === true
}

function isToolEnabled(toolName: string): boolean {
  // GET /api/v1/servers/{id}/tools returns each tool with a top-level
  // `disabled` boolean (see contracts.Tool.Disabled in Go) when an approval
  // record exists. The approvals endpoint also exposes `enabled`/`disabled`.
  // Cross-check both so the toggle reflects reality regardless of which
  // payload the frontend already loaded.
  const tool = serverTools.value.find(t => t.name === toolName)
  if (tool) {
    if (typeof tool.disabled === 'boolean') return !tool.disabled
  }
  const approval = getToolApproval(toolName)
  if (!approval) return true
  if (typeof approval.enabled === 'boolean') return approval.enabled
  if (typeof approval.disabled === 'boolean') return !approval.disabled
  return true
}

function isToolToggleLoading(toolName: string): boolean {
  return !!toolToggleLoading.value[toolName]
}

// The toggle is hidden for pending/changed tools because the right next
// action there is "Approve", not "Disable". For approved or never-quarantined
// tools the daemon synthesizes an approval record on demand, so the toggle
// works in every other case.
function isToolToggleAvailable(toolName: string): boolean {
  if (isToolConfigDenied(toolName)) return false
  const status = getToolApprovalStatus(toolName)
  return status === null || status === 'approved'
}

// Whether the bulk buttons should appear. We only render "Enable All" when
// at least one tool can actually be enabled, and "Disable All" only when at
// least one tool can be disabled — otherwise the label promises a no-op.
const hasEnabledTool = computed(() =>
  serverTools.value.some(t => isToolToggleAvailable(t.name) && isToolEnabled(t.name))
)
const hasDisabledTool = computed(() =>
  serverTools.value.some(t => isToolToggleAvailable(t.name) && !isToolEnabled(t.name))
)

// Vue Router 4 reuses the ServerDetail.vue component instance across
// /servers/foo → /servers/bar (same route, just a different param). The
// `server` computed correctly retargets via the store, but the local
// data refs (serverTools, toolApprovals, serverLogs, scan*) stay populated
// with the previous server's data until something refetches them. Without
// this watch, navigating between server detail pages briefly shows server
// B's name + stats with server A's tool list — looks like a data-corruption
// bug. Reset eagerly, then kick off a fresh load.
//
// Race protection: loadGeneration is bumped by loadServerDetails so an
// in-flight load for the previous server can't overwrite the new server's
// refs when its fetch finally resolves. See loadTools / loadToolApprovals
// / loadLogs for the gen-check pattern.
watch(
  () => props.serverName,
  (next, prev) => {
    if (next === prev) return
    // The hold on the scan part, and a landing still waiting for its part to mount,
    // belonged to the previous server's page.
    releaseScansPart()
    pendingPart = null
    // Issue #2008: a command draft belongs to the server it was opened for.
    resetProcessEditor()
    serverTools.value = []
    toolsIncarnation.value = undefined
    approvalsIncarnation.value = undefined
    toolsLoadedKey = ''
    toolsError.value = null
    selectedToolSchema.value = null
    toolApprovals.value = []
    toolToggleLoading.value = {}
    serverLogs.value = []
    logsError.value = null
    scanReport.value = null
    scanStatus.value = null
    scanError.value = null
    scanReportLoading.value = false
    activeScanJobId.value = null
    scanFiles.value = []
    scanFilesLoaded.value = false
    // Per-server UI state must not leak onto the next server's page.
    trustModeRestartRequired.value = false
    Object.assign(idleDraft, emptyIdleSleepDraft())
    Object.assign(idleSaved, emptyIdleSleepDraft())
    editingIdleSleep.value = false
    idleConfigLoaded.value = false
    idleDraftError.value = ''
    // Re-read (or reset) the tab for the new server's URL — see
    // readTabFromQuery's own comment for why onMounted alone is not enough.
    // The skills check first: it resets the previous server's answer
    // synchronously, so readTabFromQuery never judges ?tab=skills by it.
    void checkSkillsTab()
    readTabFromQuery()
    if (reviewScansActive.value) {
      loadScannerNames()
    }
    // From one server's ?tab=security to another's the tab does not change, so its
    // watcher does not run: land on the new server's scan part here.
    if (activeTab.value === 'security') void scrollToPart('security')
    void loadServerDetails().then(() => {
      // Same reasons as onMounted: banner (US3) + hold-evidence report links
      // (US2) need the latest report's job id on every tab — onMounted does
      // not rerun on a route-param change within the same component.
      void loadScanReport()
    })
  }
)

// Reload tools (and approvals) whenever the server's runtime state
// changes between enabled/disconnected/connected. Without this, toggling
// a server enabled/disabled would leave the local serverTools list
// stuck at its previous value: enabling shows "Connected" but tool
// count stays 0 until manual refresh; disabling shows "Disconnected"
// but the prior count lingers. Both directions snap to the right state
// here by re-fetching once the store-backed server status flips. The
// store itself receives status updates via the SSE handler in
// frontend/src/stores/servers.ts, so this watch piggybacks on that
// path instead of polling.
watch(
  () => [server.value?.connected, server.value?.enabled] as const,
  ([connected, enabled], prev) => {
    if (!server.value) return
    const [prevConnected, prevEnabled] = prev ?? [undefined, undefined]
    if (connected === prevConnected && enabled === prevEnabled) return
    if (!enabled) {
      // A disabled server reports tool_count=0 immediately; reflect
      // that locally so the big "Tools" counter doesn't lag.
      serverTools.value = []
      toolApprovals.value = []
      return
    }
    if (connected) {
      void loadTools()
      void loadToolApprovals()
    }
  }
)

// Word-level diff for changed tool descriptions
interface DiffPart {
  type: 'same' | 'added' | 'removed'
  text: string
}

/// Generic LCS over arrays of strings (works for word tokens or single chars).
function lcsDiff(oldElems: string[], newElems: string[]): DiffPart[] {
  const m = oldElems.length
  const n = newElems.length
  if (m === 0 && n === 0) return []
  if (m === 0) return newElems.map(t => ({ type: 'added', text: t }))
  if (n === 0) return oldElems.map(t => ({ type: 'removed', text: t }))

  const dp: number[][] = Array.from({ length: m + 1 }, () => Array(n + 1).fill(0))
  for (let i = 1; i <= m; i++) {
    for (let j = 1; j <= n; j++) {
      if (oldElems[i - 1] === newElems[j - 1]) {
        dp[i][j] = dp[i - 1][j - 1] + 1
      } else {
        dp[i][j] = Math.max(dp[i - 1][j], dp[i][j - 1])
      }
    }
  }

  const out: DiffPart[] = []
  let i = m, j = n
  while (i > 0 || j > 0) {
    if (i > 0 && j > 0 && oldElems[i - 1] === newElems[j - 1]) {
      out.push({ type: 'same', text: oldElems[i - 1] })
      i--; j--
    } else if (j > 0 && (i === 0 || dp[i][j - 1] >= dp[i - 1][j])) {
      out.push({ type: 'added', text: newElems[j - 1] })
      j--
    } else {
      out.push({ type: 'removed', text: oldElems[i - 1] })
      i--
    }
  }
  return out.reverse()
}

/// Char-level diff for short strings, with a safety cap on input length
/// to keep the O(N×M) dp table bounded.
function characterLevelDiff(oldText: string, newText: string, maxChars = 1500): DiffPart[] {
  if (oldText.length > maxChars || newText.length > maxChars) {
    return [
      { type: 'removed', text: oldText },
      { type: 'added', text: newText },
    ]
  }
  return lcsDiff(Array.from(oldText), Array.from(newText))
}

function mergeSameKind(parts: DiffPart[]): DiffPart[] {
  const out: DiffPart[] = []
  for (const p of parts) {
    const last = out[out.length - 1]
    if (last && last.type === p.type) {
      last.text += p.text
    } else {
      out.push({ ...p })
    }
  }
  return out
}

/// Word-level diff with character-level refinement inside adjacent
/// (removed, added) pairs. Keeps whole-token highlights for large docstring
/// expansions while narrowing substring changes like "1 April" → "8 April"
/// down to just the differing characters.
function computeWordDiff(oldText: string, newText: string): DiffPart[] {
  const oldWords = oldText.split(/(\s+)/).filter(t => t.length > 0)
  const newWords = newText.split(/(\s+)/).filter(t => t.length > 0)
  const wordDiff = mergeSameKind(lcsDiff(oldWords, newWords))

  const refined: DiffPart[] = []
  for (let idx = 0; idx < wordDiff.length; idx++) {
    const current = wordDiff[idx]
    const next = wordDiff[idx + 1]
    if (
      next &&
      ((current.type === 'removed' && next.type === 'added') ||
        (current.type === 'added' && next.type === 'removed'))
    ) {
      const removedText = current.type === 'removed' ? current.text : next.text
      const addedText = current.type === 'added' ? current.text : next.text
      refined.push(...characterLevelDiff(removedText, addedText))
      idx++ // skip the paired part
      continue
    }
    refined.push(current)
  }
  return mergeSameKind(refined)
}

// Methods
// loadGeneration is bumped by every loadServerDetails entry. The three
// per-server fetches (loadTools / loadToolApprovals / loadLogs) capture
// the generation at the start of their call and only commit their result
// if the generation hasn't advanced — which protects against the foo→bar
// navigation race where foo's response arrives AFTER bar's load already
// started. The counter is intentionally not a Vue ref: it's purely
// internal flow control, no UI reactivity needed.
let loadGeneration = 0

async function loadServerDetails() {
  const myGen = ++loadGeneration
  const loadName = props.serverName
  loading.value = true
  error.value = null

  try {
    await serversStore.fetchServers()
    if (myGen !== loadGeneration) return
    // server is a computed from the store — no manual reassignment needed.

    if (!server.value) {
      error.value = `Server "${props.serverName}" not found`
      return
    }

    // Per-server sleep keys live in the config document, not the status DTO.
    // Gen/name guards in loadIdleSleepSettings drop a late answer from the
    // previous server after a route-param change.
    void loadIdleSleepSettings(loadName)

    // Load tools, approvals, and logs in parallel
    await Promise.all([
      _loadToolsWithGen(myGen),
      _loadToolApprovalsWithGen(myGen),
      _loadLogsWithGen(myGen)
    ])
  } catch (err) {
    if (myGen === loadGeneration) {
      error.value = err instanceof Error ? err.message : 'Failed to load server details'
    }
  } finally {
    if (myGen === loadGeneration) loading.value = false
  }
}

// loadTools is the public no-arg wrapper used by template @click handlers
// and ad-hoc reloads (e.g. the connected/enabled watch). Internal gen-gated
// impl lives in _loadToolsWithGen so loadServerDetails can pass an explicit
// generation token for navigation-race protection.
function loadTools() {
  return _loadToolsWithGen(loadGeneration)
}

// Background refetch for live updates (approval, servers.changed): no loading
// spinner, and a failure keeps the list on screen instead of replacing it with
// an error — the next event or a manual Refresh re-converges.
function refreshToolsSilently() {
  return _loadToolsWithGen(loadGeneration, true)
}

// The server fields the tool list depends on. A quarantined stdio server is
// already connected with its tools withheld, so approval changes `quarantined`
// and `tool_count` but neither of the flags the connected/enabled watch keys on.
// The incarnation is part of the key (Spec 116 FR-017): a same-name replacement
// can carry identical state fields, and the old list must not stay on screen.
type ToolsStateFields = Pick<Server, 'quarantined' | 'connected' | 'enabled' | 'tool_count' | 'incarnation'>
function toolsStateKey(s: Partial<ToolsStateFields> | null | undefined): string {
  if (!s) return ''
  return [s.quarantined, s.connected, s.enabled, s.tool_count, s.incarnation ?? ''].join('|')
}
// Key of the server state the displayed tool list was requested under. It only
// advances when a response is committed, so a failed refetch leaves it behind
// and the next servers.changed event for the same state retries.
let toolsLoadedKey = ''
// Overlapping tool fetches for the same server (approval, reconnect events, the
// connected/enabled watch) can resolve out of order; only a response newer than
// the last committed one may replace the list.
let toolsIssueSeq = 0
let toolsAppliedSeq = 0

async function _loadToolsWithGen(gen: number, silent = false) {
  if (!server.value) return

  const mySeq = ++toolsIssueSeq
  const myKey = toolsStateKey(server.value)
  if (!silent) {
    toolsLoading.value = true
    toolsError.value = null
  }

  try {
    const response = await api.getServerTools(server.value.name)
    if (gen !== loadGeneration || mySeq < toolsAppliedSeq) return
    if (response.success && response.data) {
      serverTools.value = response.data.tools || []
      toolsIncarnation.value = response.data.incarnation || undefined
      toolsError.value = null
      toolsAppliedSeq = mySeq
      toolsLoadedKey = myKey
    } else if (!silent) {
      toolsError.value = response.error || 'Failed to load tools'
    }
  } catch (err) {
    if (gen !== loadGeneration || silent || mySeq < toolsAppliedSeq) return
    toolsError.value = err instanceof Error ? err.message : 'Failed to load tools'
  } finally {
    if (gen === loadGeneration && !silent) toolsLoading.value = false
  }
}

// Tool quarantine functions (Spec 032)
function loadToolApprovals() {
  return _loadToolApprovalsWithGen(loadGeneration)
}

async function _loadToolApprovalsWithGen(gen: number) {
  if (!server.value) return
  try {
    const response = await api.getToolApprovals(server.value.name)
    if (gen !== loadGeneration) return
    if (response.success && response.data) {
      const approvals = (response.data.tools || []).map((tool) => {
        const disabled = typeof tool.disabled === 'boolean'
          ? tool.disabled
          : (typeof tool.enabled === 'boolean' ? !tool.enabled : false)
        return {
          ...tool,
          disabled,
          enabled: !disabled,
        }
      })

      // Fetch diffs for changed tools to populate the before/after fields used
      // by computeToolDiffSections: description, input schema, AND output schema
      // (MCP-2096 — output schema added in PR #638). Rendering only one field
      // made schema-only changes look like phantom "changed" false positives.
      const changedTools = approvals.filter(t => t.status === 'changed')
      if (changedTools.length > 0) {
        const diffPromises = changedTools.map(async (tool) => {
          try {
            const diffResp = await api.getToolDiff(server.value!.name, tool.tool_name)
            if (diffResp.success && diffResp.data) {
              tool.previous_description = diffResp.data.previous_description
              tool.current_description = diffResp.data.current_description
              tool.previous_schema = diffResp.data.previous_schema
              tool.current_schema = diffResp.data.current_schema
              tool.previous_output_schema = diffResp.data.previous_output_schema
              tool.current_output_schema = diffResp.data.current_output_schema
              // Spec 088 FR-010: the diff endpoint carries the hold evidence
              // directly, so a changed tool shows why it is held even when the
              // inventory-based enrichment missed it (disconnected server,
              // index gap). Only overwrite with what the payload actually has.
              if (diffResp.data.held_reason) tool.held_reason = diffResp.data.held_reason
              if (diffResp.data.held_verdict) tool.held_verdict = diffResp.data.held_verdict
              if (diffResp.data.held_signals?.length) tool.held_signals = [...diffResp.data.held_signals]
            }
          } catch {
            // Diff fetch failed, continue without it
          }
        })
        await Promise.all(diffPromises)
        if (gen !== loadGeneration) return
      }

      toolApprovals.value = approvals
      approvalsIncarnation.value = response.data.incarnation || undefined
    }
  } catch {
    // Silently fail - tool approvals are supplementary info
  }
}

function approveTool(_toolName: string) {
  activeTab.value = 'review'
}

function approveAllTools() {
  activeTab.value = 'review'
}

// MCP-2199: reject a quarantined tool — it leaves the quarantine list and is
// disabled in the tools list. Reversible (re-enable via the tools toggle), so
// no destructive-confirm modal. Mirrors approveTool, reusing approvalLoading.
async function blockTool(toolName: string) {
  if (!server.value) return
  const bound = decisionIncarnation()
  if (bound === null) return
  approvalLoading.value = true
  try {
    const response = await api.blockTools(server.value.name, [toolName], ...bound)
    if (response.success) {
      systemStore.addToast({
        type: 'success',
        title: 'Tool Blocked',
        message: `${toolName} has been blocked`,
      })
      await loadToolApprovals()
      // Refresh serverTools so the Available Tools row/toggle shows the now-
      // disabled state immediately (MCP-2217) — mirrors the enable/disable path.
      await loadTools()
      // Refresh server data to update quarantine counts
      await serversStore.fetchServers()
    } else {
      systemStore.addToast({
        type: 'error',
        title: 'Block Failed',
        message: response.error || 'Failed to block tool',
      })
    }
  } catch (err) {
    systemStore.addToast({
      type: 'error',
      title: 'Block Failed',
      message: err instanceof Error ? err.message : 'Failed to block tool',
    })
  } finally {
    approvalLoading.value = false
  }
}

async function blockAllTools() {
  if (!server.value) return
  const bound = decisionIncarnation()
  if (bound === null) return
  approvalLoading.value = true
  try {
    const response = await (bound.length > 0
      ? api.blockTools(server.value.name, undefined, ...bound)
      : api.blockTools(server.value.name))
    if (response.success) {
      systemStore.addToast({
        type: 'success',
        title: 'Tools Blocked',
        message: `All quarantined tools for ${server.value.name} have been blocked`,
      })
      await loadToolApprovals()
      // Refresh serverTools so the Available Tools rows/toggles show the now-
      // disabled state immediately (MCP-2217) — mirrors the enable/disable path.
      await loadTools()
      // Refresh server data to update quarantine counts
      await serversStore.fetchServers()
    } else {
      systemStore.addToast({
        type: 'error',
        title: 'Block Failed',
        message: response.error || 'Failed to block tools',
      })
    }
  } catch (err) {
    systemStore.addToast({
      type: 'error',
      title: 'Block Failed',
      message: err instanceof Error ? err.message : 'Failed to block tools',
    })
  } finally {
    approvalLoading.value = false
  }
}

async function toggleToolEnabled(toolName: string, enabled: boolean) {
  if (!server.value) return
  const bound = decisionIncarnation()
  if (bound === null) return
  toolToggleLoading.value = { ...toolToggleLoading.value, [toolName]: true }
  const stillSameReview = captureToggleReview()

  // optimistic local UI update
  const idx = toolApprovals.value.findIndex(t => t.tool_name === toolName)
  const prev = idx >= 0 ? { ...toolApprovals.value[idx] } : null
  let optimistic: ToolApproval | null = null
  if (idx >= 0) {
    optimistic = {
      ...toolApprovals.value[idx],
      enabled,
      disabled: !enabled,
    }
    toolApprovals.value[idx] = optimistic
  }
  // Review round 5 (Sol): roll back only the row this toggle replaced, found
  // by identity, and only while the screen still shows the review the toggle
  // started on. A late failure (409 server_replaced) for a removed server must
  // not write its saved row or quarantine counts into a same-name
  // replacement's view, which would hide the replacement's pending or changed
  // tool and its evidence.
  const rollback = () => {
    if (!stillSameReview()) return
    if (prev && optimistic) {
      const at = toolApprovals.value.findIndex(t => toRaw(t) === optimistic)
      if (at >= 0) toolApprovals.value[at] = prev
    }
    restoreStoreQuarantine(prevQuarantine)
  }
  // Optimistically bump the local quarantine.blocked_count so the
  // "N disabled" stat-desc pill responds the instant the user flips the
  // toggle, even before the round-trip + SSE + merge sequence completes.
  // The subsequent syncAfterToolToggle() snaps it to server truth.
  const prevQuarantine: Server['quarantine'] | undefined = server.value.quarantine
    ? { ...server.value.quarantine }
    : undefined
  bumpStoreBlockedCount(enabled ? -1 : 1)

  try {
    const response = await api.setToolEnabled(server.value.name, toolName, enabled, ...bound)
    if (response.success) {
      systemStore.addToast({
        type: 'success',
        title: enabled ? 'Tool Enabled' : 'Tool Disabled',
        message: `${toolName} has been ${enabled ? 'enabled' : 'disabled'}`
      })
      // Re-fetch so blockedToolCount + serverTools.disabled reflect the new
      // state. The runtime emits servers.changed via SSE, but local server.value
      // is a snapshot of the store and doesn't auto-update — without this an
      // Enable toggle leaves the stat-desc pill stuck on "N disabled".
      await syncAfterToolToggle()
    } else {
      rollback()
      systemStore.addToast({
        type: 'error',
        title: 'Update Failed',
        message: response.error || 'Failed to update tool state',
      })
    }
  } catch (err) {
    rollback()
    systemStore.addToast({
      type: 'error',
      title: 'Update Failed',
      message: err instanceof Error ? err.message : 'Failed to update tool state',
    })
  } finally {
    const next = { ...toolToggleLoading.value }
    delete next[toolName]
    toolToggleLoading.value = next
  }
}

// captureToggleReview records which review an optimistic tool toggle started
// on: this visit's load generation, the server name, the incarnation of the
// rows on screen and of the store entry. The returned predicate is true only
// while all of them are unchanged, so a late failure rolls back nothing once
// the server was removed and re-added (review round 5).
function captureToggleReview(): () => boolean {
  const gen = loadGeneration
  const name = props.serverName
  const rowsInc = approvalsIncarnation.value
  const liveInc = server.value?.incarnation
  return () =>
    gen === loadGeneration &&
    name === props.serverName &&
    rowsInc === approvalsIncarnation.value &&
    liveInc === server.value?.incarnation
}

// bumpStoreBlockedCount adjusts the store server's quarantine.blocked_count
// so the "N disabled" stat-desc pill reflects the user's toggle action
// immediately. Mutates the store directly (Pinia is reactive to direct
// mutation) so every consumer — Server Detail, Server List, tray — sees
// the update without a round-trip. The subsequent syncAfterToolToggle()
// snaps everything back to authoritative server state.
function bumpStoreBlockedCount(delta: number) {
  mutateStoreServer(s => {
    const current = s.quarantine
    const nextBlocked = Math.max(0, (current?.blocked_count ?? 0) + delta)
    const pending = current?.pending_count ?? 0
    const changed = current?.changed_count ?? 0
    if (nextBlocked === 0 && pending === 0 && changed === 0) {
      // Match the backend's "omit when all-zero" rule so mergeServers
      // doesn't leave a stale empty Quarantine block around.
      delete (s as Server & { quarantine?: unknown }).quarantine
    } else {
      s.quarantine = {
        pending_count: pending,
        changed_count: changed,
        blocked_count: nextBlocked,
      }
    }
  })
}

function restoreStoreQuarantine(prev: Server['quarantine']) {
  mutateStoreServer(s => {
    if (prev) {
      s.quarantine = prev
    } else {
      delete (s as Server & { quarantine?: unknown }).quarantine
    }
  })
}

// syncAfterToolToggle keeps the page state consistent after any tool enable/
// disable: it refreshes the store-backed servers list (so blockedToolCount on
// the Server List view loses staleness on navigation) and the per-tool /
// approval caches (so toggle widgets pick up server-truth instead of
// optimistic state). The `server` computed automatically reflects the store
// update — no manual ref reassignment.
async function syncAfterToolToggle() {
  if (!server.value) return
  await Promise.all([
    serversStore.fetchServers(true),
    loadTools(),
    loadToolApprovals(),
  ])
}

// bulkToggleAllTools dispatches one Enable-all / Disable-all request and
// refreshes the local tool/approval state so the UI reflects the new
// disabled-flags immediately (instead of waiting for the SSE event).
async function bulkToggleAllTools(enabled: boolean) {
  if (!server.value || bulkToolToggleLoading.value) return
  const bound = decisionIncarnation()
  if (bound === null) return
  bulkToolToggleLoading.value = true
  const stillSameReview = captureToggleReview()

  // Optimistic store mutation — same idea as the single-tool path, but
  // we drive blocked_count straight to 0 (Enable All) or the count of
  // togglable tools (Disable All) so the "N disabled" pill snaps to the
  // expected value instantly. The subsequent syncAfterToolToggle()
  // reconciles to whatever the backend actually changed.
  const prevQuarantine: Server['quarantine'] | undefined = server.value.quarantine
    ? { ...server.value.quarantine }
    : undefined
  const togglable = serverTools.value.filter(t => isToolToggleAvailable(t.name)).length
  mutateStoreServer(s => {
    const current = s.quarantine
    const pending = current?.pending_count ?? 0
    const changed = current?.changed_count ?? 0
    const nextBlocked = enabled ? 0 : togglable
    if (nextBlocked === 0 && pending === 0 && changed === 0) {
      delete (s as Server & { quarantine?: unknown }).quarantine
    } else {
      s.quarantine = {
        pending_count: pending,
        changed_count: changed,
        blocked_count: nextBlocked,
      }
    }
  })

  try {
    const response = await api.setAllToolsEnabled(server.value.name, enabled, ...bound)
    if (response.success && response.data) {
      const changed = response.data.changed ?? 0
      // "Enable All" intentionally skips tools the server config denies
      // (enabled_tools/disabled_tools) — surface that so the user isn't
      // left wondering why some toggles stayed locked.
      const lockedByConfig = enabled
        ? serverTools.value.filter(t => t.config_denied === true).length
        : 0
      const baseMsg = changed === 0
        ? 'No tools needed changes.'
        : `${changed} tool${changed === 1 ? '' : 's'} ${enabled ? 'enabled' : 'disabled'}.`
      const lockedMsg = lockedByConfig > 0
        ? ` ${lockedByConfig} tool${lockedByConfig === 1 ? '' : 's'} remain locked by config.`
        : ''
      systemStore.addToast({
        type: 'success',
        title: enabled ? 'Tools Enabled' : 'Tools Disabled',
        message: baseMsg + lockedMsg,
      })
      // Refresh server data + tool caches so the per-tool toggle, the
      // "N disabled" pill, and the Server List both lose any staleness.
      await syncAfterToolToggle()
    } else {
      if (stillSameReview()) restoreStoreQuarantine(prevQuarantine)
      systemStore.addToast({
        type: 'error',
        title: 'Bulk Update Failed',
        message: response.error || 'Failed to update tools',
      })
    }
  } catch (err) {
    if (stillSameReview()) restoreStoreQuarantine(prevQuarantine)
    systemStore.addToast({
      type: 'error',
      title: 'Bulk Update Failed',
      message: err instanceof Error ? err.message : 'Failed to update tools',
    })
  } finally {
    bulkToolToggleLoading.value = false
  }
}

function loadLogs() {
  return _loadLogsWithGen(loadGeneration)
}

async function _loadLogsWithGen(gen: number) {
  if (!server.value) return
  // A disabled server has no running process and may have no log file: skip the
  // request rather than surfacing a console error (#1466).
  if (server.value.enabled === false) {
    serverLogs.value = []
    logsError.value = null
    logsLoading.value = false
    return
  }

  logsLoading.value = true
  logsError.value = null

  try {
    const response = await api.getServerLogs(server.value.name, logTail.value)
    if (gen !== loadGeneration) return
    if (response.success && response.data) {
      serverLogs.value = response.data.logs || []
    } else if (/\b404\b|not found/i.test(response.error || '')) {
      // No log file yet: an empty state, not a fault.
      serverLogs.value = []
    } else {
      logsError.value = response.error || 'Failed to load logs'
    }
  } catch (err) {
    if (gen !== loadGeneration) return
    logsError.value = err instanceof Error ? err.message : 'Failed to load logs'
  } finally {
    if (gen === loadGeneration) logsLoading.value = false
  }
}

async function toggleEnabled() {
  if (!server.value) return

  actionLoading.value = true
  try {
    if (server.value.enabled) {
      await serversStore.disableServer(server.value.name)
      systemStore.addToast({
        type: 'success',
        title: 'Server Disabled',
        message: `${server.value.name} has been disabled`,
      })
    } else {
      await serversStore.enableServer(server.value.name)
      systemStore.addToast({
        type: 'success',
        title: 'Server Enabled',
        message: `${server.value.name} has been enabled`,
      })
    }
    // Update local server reference
    await serversStore.fetchServers()
    // server is a computed from the store — no manual reassignment needed.
  } catch (error) {
    systemStore.addToast({
      type: 'error',
      title: 'Operation Failed',
      message: error instanceof Error ? error.message : 'Unknown error',
    })
  } finally {
    actionLoading.value = false
  }
}

async function restartServer() {
  if (!server.value) return

  actionLoading.value = true
  try {
    await serversStore.restartServer(server.value.name)
    systemStore.addToast({
      type: 'success',
      title: 'Server Restarted',
      message: `${server.value.name} is restarting`,
    })
    // Refresh server data after restart
    setTimeout(async () => {
      await serversStore.fetchServers()
      // server is a computed from the store — no manual reassignment needed.
    }, 2000)
  } catch (error) {
    systemStore.addToast({
      type: 'error',
      title: 'Restart Failed',
      message: error instanceof Error ? error.message : 'Unknown error',
    })
  } finally {
    actionLoading.value = false
  }
}

// startSignIn is Log in from anywhere but the sign-in panel. A server's own
// sign-in page opens only from the panel that shows its URL, so for one the
// panel is brought into view with its Log in focused instead.
async function startSignIn() {
  if (!server.value?.health?.sign_in_url) return triggerOAuth()
  await nextTick()
  const btn = alertsRegion.value?.querySelector<HTMLElement>('[data-test="oauth-signin-login-btn"]')
  btn?.scrollIntoView?.({ block: 'center' })
  btn?.focus?.({ preventScroll: true })
}

// triggerOAuth starts the login. signInUrl is the URL the sign-in panel
// showed; nothing else may confirm a server's own sign-in page.
async function triggerOAuth(signInUrl?: string) {
  if (!server.value) return

  actionLoading.value = true
  try {
    const result = await serversStore.triggerOAuthLogin(server.value.name, signInUrl)
    systemStore.addToast({
      type: result.browser_opened ? 'info' : 'warning',
      title: result.browser_opened ? 'Sign-in opened' : 'Open the sign-in page',
      message: result.browser_opened ? `Finish signing in to ${server.value.name} in your browser.` : 'Your browser blocked the new tab. Use the link below to continue.',
      link: result.auth_url ? { url: result.auth_url, label: `Sign in to ${server.value.name}` } : undefined,
      duration: result.browser_opened ? 10000 : 0,
    })
  } catch (error) {
    systemStore.addToast({
      type: 'error',
      title: 'OAuth Failed',
      message: error instanceof Error ? error.message : 'Unknown error',
    })
  } finally {
    actionLoading.value = false
  }
}

async function quarantineServer() {
  if (!server.value) return

  actionLoading.value = true
  try {
    await serversStore.quarantineServer(server.value.name)
    systemStore.addToast({
      type: 'success',
      title: 'Server Quarantined',
      message: `${server.value.name} has been quarantined`,
    })
    // Update local server reference
    await serversStore.fetchServers()
    // server is a computed from the store — no manual reassignment needed.
    await Promise.all([refreshToolsSilently(), loadToolApprovals()])
  } catch (error) {
    systemStore.addToast({
      type: 'error',
      title: 'Quarantine Failed',
      message: error instanceof Error ? error.message : 'Unknown error',
    })
  } finally {
    actionLoading.value = false
  }
}

// Tier-driven counts for the Security-tab summary strip (Spec 077 FR-014):
// buckets findings exactly like the server list's finding_counts — a tierless
// deep-scan/external "dangerous" finding shows as a warning on both surfaces.
// Raw threat-level summary is only a fallback for pre-Spec-077 payloads.
const scanThreatCounts = computed(() => {
  const rep = scanReport.value as any
  const fc = rep?.finding_counts
  if (fc) {
    return { dangerous: fc.dangerous ?? 0, warnings: fc.warning ?? 0, info: fc.info ?? 0, total: fc.total ?? 0 }
  }
  return {
    dangerous: rep?.summary?.dangerous ?? 0,
    warnings: rep?.summary?.warnings ?? 0,
    info: rep?.summary?.info_level ?? 0,
    total: rep?.summary?.total ?? 0,
  }
})

// --- Inline scan findings (TPA phase 1) -------------------------------------
//
// The scan report is already in memory on every tab (loadScanReport runs in
// onMounted regardless of activeTab), so naming the flagged tools next to the
// tool list needs no new request, no new endpoint and no contract change.
//
// The join key is `finding.location` — `server:tool`, split on the LAST colon
// because server names contain '.' and '/'. Findings from other scanners carry
// file paths or "tool:"-prefixed names there and are dropped by the parser
// rather than mis-attributed (see utils/toolLocation.ts).
const flaggedToolGroups = computed<FlaggedToolGroup[]>(() =>
  groupFindingsByTool(scanReport.value?.findings, [
    scanReport.value?.server_name ?? '',
    props.serverName,
  ].filter(Boolean))
)

const flaggedToolIndex = computed(() => {
  const index = new Map<string, FlaggedToolGroup>()
  for (const group of flaggedToolGroups.value) index.set(group.tool, group)
  return index
})

function findingGroupForTool(toolName: string): FlaggedToolGroup | undefined {
  return flaggedToolIndex.value.get(toolName)
}

// #2197: which tool cards have their finding details open. The chip toggles
// one; "Show in description" and the ?tool= deep link open it.
const openFindingDetails = ref<Set<string>>(new Set())

function isFindingDetailsOpen(toolName: string): boolean {
  return openFindingDetails.value.has(toolName)
}

function toggleFindingDetails(toolName: string, open?: boolean) {
  const next = new Set(openFindingDetails.value)
  const shouldOpen = open ?? !next.has(toolName)
  if (shouldOpen) next.add(toolName)
  else next.delete(toolName)
  openFindingDetails.value = next
}

function findingDetailsId(toolName: string): string {
  return `tool-finding-details-${toolName}`
}

/**
 * The tools the server currently exposes, or null while we do not yet know.
 *
 * The panel uses this to decide whether "Show in description" has anywhere to
 * go. Findings outlive the tools they name — nothing rescans a `manual` server
 * after admission — so a report can perfectly well point at a tool the server
 * has since dropped, and scrolling to a card that does not exist is a silent
 * dead button. `null` while the tools request is still in flight, so a slow load
 * never mislabels a present tool as missing; an EMPTY list is a real answer (a
 * disconnected server exposes nothing) and is passed through as such.
 */
const presentToolNames = computed<string[] | null>(() =>
  toolsLoading.value ? null : serverTools.value.map((tool) => tool.name),
)

// Stable DOM id per tool card, used by the panel's "Show in description" action
// and by the ?tool= deep link from the scan report.
function toolCardId(toolName: string): string {
  return `tool-card-${toolName}`
}

const focusedToolName = ref<string | null>(null)

/**
 * Bring one tool card into view and focus it.
 *
 * Clears the tool search first: a filter left over from an earlier interaction
 * would otherwise silently swallow the very card we are pointing the operator
 * at, which reads as a dead button.
 */
async function showToolInDescription(toolName: string) {
  activeTab.value = 'tools'
  if (toolSearch.value && !toolName.toLowerCase().includes(toolSearch.value.toLowerCase())) {
    toolSearch.value = ''
  }
  focusedToolName.value = toolName
  if (findingGroupForTool(toolName)) toggleFindingDetails(toolName, true)
  else pendingFindingDetails.value = toolName
  await nextTick()
  const el = document.getElementById(toolCardId(toolName))
  if (!el) return
  // Issue #2196: the card goes to the top of the page and stays there while the
  // panels above it (flagged descriptions, quarantine notices) finish loading.
  releaseToolCardHold()
  const release = holdAtStart(el, rootEl.value, undefined, () => {
    if (releaseToolCardHold === release) releaseToolCardHold = () => {}
  })
  releaseToolCardHold = release
  el.focus({ preventScroll: true })
}
const rootEl = ref<HTMLElement | null>(null)
let releaseToolCardHold: () => void = () => {}
// Dropping the release function too lets a card the Tools tab no longer shows be collected.
function dropToolCardHold() {
  releaseToolCardHold()
  releaseToolCardHold = () => {}
}
watch(activeTab, (tab) => { if (tab !== 'tools') dropToolCardHold() })
onUnmounted(dropToolCardHold)

// ?tool=<name> deep-links a scan finding to the card whose description carries
// the flagged words. Runs after the tools payload has landed (loadServerDetails
// awaits it), so the element the focus targets actually exists.
// A ?tool= link can land before the scan report does: the tool's finding
// details then open once, when the report arrives (Sol c1 #2).
const pendingFindingDetails = ref<string | null>(null)
watch(scanReport, () => {
  const toolName = pendingFindingDetails.value
  if (!toolName || !scanReport.value) return
  pendingFindingDetails.value = null
  if (findingGroupForTool(toolName)) toggleFindingDetails(toolName, true)
})

function applyToolFocus() {
  const toolParam = route.query.tool
  const toolName = Array.isArray(toolParam) ? toolParam[0] : toolParam
  if (!toolName) return
  void showToolInDescription(String(toolName))
}

function handleApproveClick() {
  activeTab.value = 'review'
}

async function refreshData() {
  await loadServerDetails()
}

async function discoverTools() {
  if (!server.value) return

  actionLoading.value = true
  try {
    const response = await api.discoverServerTools(server.value.name)

    if (!response.success) {
      throw new Error(response.error || 'Failed to discover tools')
    }

    systemStore.addToast({
      type: 'success',
      title: 'Tool Discovery Started',
      message: `Discovering tools for ${server.value.name}...`,
    })

    // Refresh server details after a short delay to show updated tool count
    setTimeout(async () => {
      await loadServerDetails()
      systemStore.addToast({
        type: 'info',
        title: 'Tools Updated',
        message: `Tool cache refreshed for ${server.value?.name}`,
      })
    }, 2000)
  } catch (error) {
    systemStore.addToast({
      type: 'error',
      title: 'Tool Discovery Failed',
      message: error instanceof Error ? error.message : 'Unknown error',
    })
  } finally {
    actionLoading.value = false
  }
}

function viewToolSchema(tool: Tool) {
  selectedToolSchema.value = tool
}

// Security scan functions (Spec 039)
function formatFileSize(bytes: number): string {
  if (!bytes || bytes === 0) return '0 B'
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`
}

async function onScannedFilesToggle(event: Event) {
  const checkbox = event.target as HTMLInputElement
  if (checkbox.checked && !scanFilesLoaded.value && server.value) {
    await loadScanFiles(0)
  }
}

async function loadScanFiles(offset: number) {
  if (!server.value) return
  scanFilesLoading.value = true
  try {
    const response = await api.getScanFiles(server.value.name, 100, offset, scanFilesPass.value)
    if (response.success && response.data) {
      if (offset === 0) {
        scanFiles.value = response.data.files || []
      } else {
        scanFiles.value = [...scanFiles.value, ...(response.data.files || [])]
      }
      scanFilesMeta.value = {
        total: response.data.total_files || 0,
        has_more: response.data.has_more || false,
        suspicious_count: response.data.suspicious_count || 0,
        offset: offset + (response.data.files?.length || 0),
      }
      scanFilesLoaded.value = true
    }
  } catch {
    // Silently fail
  } finally {
    scanFilesLoading.value = false
  }
}

async function loadMoreFiles() {
  await loadScanFiles(scanFilesMeta.value.offset)
}

async function switchFilesPass(pass: number) {
  scanFilesPass.value = pass
  scanFiles.value = []
  scanFilesLoaded.value = false
  await loadScanFiles(0)
}

function formatRelativeTime(isoString: string): string {
  const date = new Date(isoString)
  const now = new Date()
  const diffMs = now.getTime() - date.getTime()
  const diffMin = Math.floor(diffMs / 60000)
  if (diffMin < 1) return 'just now'
  if (diffMin < 60) return `${diffMin}m ago`
  const diffHr = Math.floor(diffMin / 60)
  if (diffHr < 24) return `${diffHr}h ago`
  const diffDay = Math.floor(diffHr / 24)
  return `${diffDay}d ago`
}

// --- Config tab helpers ---
// Mask env var values in the Config tab so a casual viewer can see WHICH
// variables are set without exposing the secret values. Matches the
// "ALL_CAPS_KEY shown, value hidden" pattern from the macOS tray.
function maskEnvValue(value: string): string {
  if (!value) return '(empty)'
  if (value.length <= 4) return '••••'
  return '••••' + value.slice(-2) + ` (${value.length} chars)`
}

// --- Headers / Env display + edit state ---
// Convention: composite key strings prefixed with the scope ("hdr::Name" or
// "env::Name") so a single Set can drive reveal/edit state across both
// cards without collision.

const serverHeaders = computed<Record<string, string>>(() => (server.value?.headers ?? {}) as Record<string, string>)
const serverEnv = computed<Record<string, string>>(() => (server.value?.env ?? {}) as Record<string, string>)
const headerKeys = computed(() => Object.keys(serverHeaders.value).sort())
const envKeys = computed(() => Object.keys(serverEnv.value).sort())
const hasHeaders = computed(() => headerKeys.value.length > 0)
const hasEnv = computed(() => envKeys.value.length > 0)

const editingKey = ref<string | null>(null)
const kvPatchInFlight = ref(false)

const addingHeader = ref(false)
const newHeaderKey = ref('')
const newHeaderValue = ref('')
const newHeaderKeyInput = ref<HTMLInputElement | null>(null)

const addingEnv = ref(false)
const newEnvKey = ref('')
const newEnvValue = ref('')
const newEnvKeyInput = ref<HTMLInputElement | null>(null)

const convertModal = ref<{ open: boolean; scope: 'header' | 'env' | 'oauth'; key: string; rawValue: string; secretName: string; busy: boolean }>({
  open: false,
  scope: 'header',
  key: '',
  rawValue: '',
  secretName: '',
  busy: false,
})

function startEdit(scope: 'hdr' | 'env', k: string) {
  editingKey.value = `${scope}::${k}`
}
function cancelEdit() {
  editingKey.value = null
}

async function startAddingHeader() {
  addingHeader.value = true
  newHeaderKey.value = ''
  newHeaderValue.value = ''
  await new Promise((r) => setTimeout(r, 0))
  newHeaderKeyInput.value?.focus()
}
async function startAddingEnv() {
  addingEnv.value = true
  newEnvKey.value = ''
  newEnvValue.value = ''
  await new Promise((r) => setTimeout(r, 0))
  newEnvKeyInput.value?.focus()
}

// depends_on: every configured service plus any name the server lists that no
// service has. A change saves at once; [] clears the list.
const servicesStore = useServicesStore()
const dependsOnChoices = computed(() => {
  const deps = server.value?.depends_on ?? []
  const names = [...servicesStore.services.map(s => s.name), ...deps.filter(n => !servicesStore.services.some(s => s.name === n))]
  return names.map(name => ({ name, checked: deps.includes(name), exists: servicesStore.services.some(s => s.name === name) }))
})
function toggleDependsOn(name: string): void {
  const deps = server.value?.depends_on ?? []
  const next = deps.includes(name) ? deps.filter(n => n !== name) : [...deps, name]
  void patchServerDiff({ depends_on: next }, 'Updated services')
}

// patchServer with deep-merge semantics: the backend treats keys present
// in `headers` / `env` as upserts, keys absent as preserved, and keys
// listed in `headers_remove` / `env_remove` as deletes. This lets us send
// the minimal diff for each user action — and crucially never round-trips
// `***REDACTED***` values: any header whose redacted form was unchanged
// simply stays out of the patch, so the backend keeps the real string.
async function patchServerDiff(patch: Record<string, unknown>, action: string): Promise<boolean> {
  if (!server.value) return false
  kvPatchInFlight.value = true
  try {
    const resp = await api.patchServer(server.value.name, patch)
    if (!resp.success) {
      systemStore.addToast({ type: 'error', title: `${action} failed`, message: resp.error || 'Unknown error' })
      return false
    }
    await serversStore.fetchServers(true)
    systemStore.addToast({ type: 'success', title: action, message: '' })
    return true
  } catch (e: any) {
    systemStore.addToast({ type: 'error', title: `${action} failed`, message: e?.message || String(e) })
    return false
  } finally {
    kvPatchInFlight.value = false
  }
}

function scopeKey(scope: 'header' | 'env'): 'headers' | 'env' {
  return scope === 'header' ? 'headers' : 'env'
}

// --- Endpoint editing (audit F11) ---------------------------------------
// A DNS or malformed-URL failure now offers "Edit URL", which deep-links here
// with ?focus=endpoint. The remedy has to land on an editable field, so the
// Connection card's URL row is one.
const editingUrl = ref(false)
const urlDraft = ref('')
const urlDraftError = ref('')
const endpointHighlighted = ref(false)
const urlInputRef = ref<HTMLInputElement | null>(null)

function startEditUrl() {
  urlDraft.value = server.value?.url ?? ''
  urlDraftError.value = ''
  editingUrl.value = true
  void nextTick(() => urlInputRef.value?.focus())
}

function cancelEditUrl() {
  editingUrl.value = false
  urlDraftError.value = ''
  endpointHighlighted.value = false
}

async function saveUrl() {
  const next = urlDraft.value.trim()
  if (!next) {
    urlDraftError.value = 'Enter a URL'
    return
  }
  // Reject locally what the backend would reject anyway, so the user sees the
  // problem beside the field instead of as a toast over a closed editor.
  let parsed: URL
  try {
    parsed = new URL(next)
  } catch {
    urlDraftError.value = 'Not a valid URL — include the scheme, e.g. https://example.com/mcp'
    return
  }
  if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
    urlDraftError.value = 'Only http:// and https:// endpoints are supported'
    return
  }
  if (next === server.value?.url) {
    cancelEditUrl()
    return
  }
  urlDraftError.value = ''
  const ok = await patchServerDiff({ url: next }, 'Updated URL')
  if (ok) {
    cancelEditUrl()
    await loadServerDetails()
  }
}

// ?focus=endpoint (set by the Edit URL action) opens the editor and draws
// attention to the card, so the deep link ends on the control, not near it.
function applyEndpointFocus() {
  if (route.query.focus !== 'endpoint') return
  if (activeTab.value !== 'config') return
  if (!server.value?.url) return
  endpointHighlighted.value = true
  if (!editingUrl.value) startEditUrl()
}

// Spec 088 US1 (FR-004/FR-005): the tri-mode trust selector supersedes the
// MCP-2932 binary "Auto-approve tool changes" toggle. Persistence goes through
// the same PATCH /api/v1/servers/{id} path, but the body carries `trust_mode`
// ONLY — `auto_approve_tool_changes` / `skip_quarantine` are legacy compatibility
// fields the UI must never write again (writing both could contradict).
//
// This does not reuse patchServerDiff() because we need the response envelope:
// the backend reports `restart_required`, which FR-004 requires us to surface
// rather than silently imply the new mode is already fully active.
const trustModeSaving = ref(false)
const trustModeRestartRequired = ref(false)

async function saveTrustMode(mode: TrustMode) {
  if (!server.value || trustModeSaving.value) return
  const label = TRUST_MODES.find(m => m.mode === mode)?.label ?? mode
  trustModeSaving.value = true
  // Clear any notice from a previous save so it can never outlive its change.
  trustModeRestartRequired.value = false
  try {
    const resp = await api.patchServer(server.value.name, { trust_mode: mode })
    if (!resp.success) {
      systemStore.addToast({
        type: 'error',
        title: 'Trust mode change failed',
        message: resp.error || 'Unknown error',
      })
      return
    }
    trustModeRestartRequired.value = Boolean(
      (resp.data as { restart_required?: boolean } | undefined)?.restart_required
    )
    systemStore.addToast({
      type: 'success',
      title: `Trust mode set to ${label}`,
      message: trustModeRestartRequired.value
        ? 'Restart the server for the new mode to take full effect.'
        : '',
    })
    // Re-project from the store so the selector binds to the persisted value
    // (including any backend normalization of it), not to an optimistic guess.
    await serversStore.fetchServers(true)
  } catch (e: any) {
    systemStore.addToast({
      type: 'error',
      title: 'Trust mode change failed',
      message: e?.message || String(e),
    })
  } finally {
    trustModeSaving.value = false
  }
}

// --- Per-server idle sleep ------------------------------------
// These keys live on config.ServerConfig but are NOT part of the REST server
// PATCH body (AddServerRequest), so the editor reads and writes them through
// the config document. Arrays are replaced wholesale by PATCH /config, so a
// save always edits a freshly read mcpServers array by NAME — never a stale
// snapshot captured when the editor opened.
type IdleModeChoice = '' | 'fixed' | 'adaptive'
type ReconnectChoice = '' | 'on' | 'off'
interface IdleSleepDraft {
  timeout: string
  wakeTimeout: string
  maxLifetime: string
  mode: IdleModeChoice
  min: string
  max: string
  reconnectOnUse: ReconnectChoice
}

function emptyIdleSleepDraft(): IdleSleepDraft {
  return { timeout: '', wakeTimeout: '', maxLifetime: '', mode: '', min: '', max: '', reconnectOnUse: '' }
}

const idleDraft = reactive<IdleSleepDraft>(emptyIdleSleepDraft())
const idleSaved = reactive<IdleSleepDraft>(emptyIdleSleepDraft())
const editingIdleSleep = ref(false)
const idleConfigLoaded = ref(false)
const idleSleepSaving = ref(false)
const idleDraftError = ref('')

function readIdleSleepDraft(entry: any): IdleSleepDraft {
  if (!entry || typeof entry !== 'object') return emptyIdleSleepDraft()
  const str = (v: unknown) => (v == null ? '' : String(v))
  const mode = str(entry.idle_sleep_mode)
  return {
    timeout: str(entry.idle_sleep_timeout),
    wakeTimeout: str(entry.wake_timeout),
    maxLifetime: str(entry.max_lifetime),
    mode: mode === 'fixed' || mode === 'adaptive' ? mode : '',
    min: str(entry.idle_sleep_min),
    max: str(entry.idle_sleep_max),
    reconnectOnUse: entry.reconnect_on_use === true ? 'on' : entry.reconnect_on_use === false ? 'off' : '',
  }
}

// Blank means "no explicit override" — the current backend default applies.
function idleLabel(value: string): string {
  const s = value.trim()
  if (!s) return 'Use current default'
  if (s === '0' || s === '0s') return 'Never (0)'
  return s
}

// wake_timeout is the one duration where 0 means "use default", not "never".
function wakeLabel(value: string): string {
  const s = value.trim()
  if (!s || s === '0' || s === '0s') return 'Use current default (60s)'
  return s
}

const idleSleepSummary = computed(() => ({
  reconnect:
    idleSaved.reconnectOnUse === 'on'
      ? 'On — wake on first call'
      : idleSaved.reconnectOnUse === 'off'
        ? 'Off — not eligible for sleep'
        : 'Use current default',
  timeout: idleLabel(idleSaved.timeout),
  wakeTimeout: wakeLabel(idleSaved.wakeTimeout),
  lifetime: idleLabel(idleSaved.maxLifetime),
  mode:
    idleSaved.mode === 'fixed'
      ? 'Fixed'
      : idleSaved.mode === 'adaptive'
        ? 'Adaptive (bounded counters, no ML)'
        : 'Use current default',
  bounds: idleSaved.min || idleSaved.max
    ? `${idleLabel(idleSaved.min)} – ${idleLabel(idleSaved.max)}`
    : 'Use current default',
}))

async function loadIdleSleepSettings(expectedName = props.serverName) {
  try {
    const resp = await api.getConfig()
    if (props.serverName !== expectedName) return
    const servers = resp.success && resp.data ? (resp.data as any).config?.mcpServers : undefined
    const entry = Array.isArray(servers)
      ? servers.find((s: any) => s && s.name === expectedName)
      : undefined
    const next = readIdleSleepDraft(entry)
    Object.assign(idleSaved, next)
    if (!editingIdleSleep.value) Object.assign(idleDraft, next)
  } catch {
    // The card stays usable with empty ("use default") values; a later reload
    // or save will surface the real error rather than breaking the page.
  } finally {
    if (props.serverName === expectedName) idleConfigLoaded.value = true
  }
}

function startEditIdleSleep() {
  Object.assign(idleDraft, idleSaved)
  idleDraftError.value = ''
  editingIdleSleep.value = true
}

function cancelEditIdleSleep() {
  Object.assign(idleDraft, idleSaved)
  idleDraftError.value = ''
  editingIdleSleep.value = false
}

function applyIdleSleepDraft(entry: Record<string, any>, d: IdleSleepDraft) {
  const setDuration = (key: string, value: string) => {
    const s = value.trim()
    if (!s) delete entry[key]
    else entry[key] = s === '0' ? '0s' : s
  }
  setDuration('idle_sleep_timeout', d.timeout)
  setDuration('wake_timeout', d.wakeTimeout)
  setDuration('max_lifetime', d.maxLifetime)
  setDuration('idle_sleep_min', d.min)
  setDuration('idle_sleep_max', d.max)
  if (d.mode) entry.idle_sleep_mode = d.mode
  else delete entry.idle_sleep_mode
  if (d.reconnectOnUse === 'on') entry.reconnect_on_use = true
  else if (d.reconnectOnUse === 'off') entry.reconnect_on_use = false
  else delete entry.reconnect_on_use
}

async function saveIdleSleep() {
  if (!server.value || idleSleepSaving.value) return
  for (const [label, value] of [
    ['Idle timeout', idleDraft.timeout],
    ['Wake timeout', idleDraft.wakeTimeout],
    ['Maximum lifetime', idleDraft.maxLifetime],
    ['Adaptive minimum', idleDraft.min],
    ['Adaptive maximum', idleDraft.max],
  ] as const) {
    const problem = validateDurationInput(value, true)
    if (problem) {
      idleDraftError.value = `${label}: ${problem}`
      return
    }
  }
  idleSleepSaving.value = true
  idleDraftError.value = ''
  try {
    const current = await api.getConfig()
    if (!current.success || !current.data) throw new Error(current.error || 'Failed to read configuration')
    const servers: any[] = (current.data as any).config?.mcpServers
    if (!Array.isArray(servers)) throw new Error('Configuration has no server list')
    const index = servers.findIndex((s: any) => s && s.name === props.serverName)
    if (index < 0) throw new Error(`Server "${props.serverName}" is not in the configuration`)
    const updated = servers.slice()
    updated[index] = { ...servers[index] }
    applyIdleSleepDraft(updated[index], idleDraft)
    const result = await api.patchConfig({ mcpServers: updated })
    if (!result.success) {
      const validation = (result.data as any)?.validation_errors
      const detail = Array.isArray(validation) && validation.length
        ? validation.map((e: any) => `${e.field}: ${e.message}`).join('; ')
        : result.error || 'Failed to save idle sleep settings'
      throw new Error(detail)
    }
    Object.assign(idleSaved, { ...idleDraft })
    editingIdleSleep.value = false
    systemStore.addToast({
      type: result.data?.requires_restart ? 'warning' : 'success',
      title: 'Idle sleep settings saved',
      message: result.data?.requires_restart ? 'Restart required for the new settings to take effect.' : '',
    })
    await loadIdleSleepSettings()
    await serversStore.fetchServers(true)
  } catch (e: any) {
    idleDraftError.value = e?.message || String(e)
  } finally {
    idleSleepSaving.value = false
  }
}

async function saveEdit(scope: 'header' | 'env', k: string, val: string) {
  const ok = await patchServerDiff({ [scopeKey(scope)]: { [k]: val } }, `Updated ${k}`)
  if (ok) editingKey.value = null
}

// Deletion uses JSON Merge Patch (RFC 7396): a null value on the key
// signals "delete this key" to the backend. JSON.stringify emits `null`
// as the literal token, so the patch body becomes `{"headers": {"X-Old":
// null}}` on the wire — symmetric with the MCP `upstream_servers patch`
// tool's `{"X-Old": null}` convention. Note the explicit `null` literal:
// passing `undefined` would be stripped by JSON.stringify (no key in the
// output) and the backend would interpret that as "preserve".
async function deleteKv(scope: 'header' | 'env', k: string) {
  if (!confirm(`Delete ${scope === 'header' ? 'header' : 'env variable'} "${k}"?`)) return
  await patchServerDiff({ [scopeKey(scope)]: { [k]: null } }, `Deleted ${k}`)
}

// --- Process editing (issue #2008) ----------------------------------------
// The command and its arguments of a stdio server. The rules that shape a save:
//
//  * Only what the user changed is sent, judged against a snapshot taken when
//    the editor opened — not against the live server object, which SSE keeps
//    refreshing underneath an open editor. The read path masks
//    credential-shaped command and argv tokens, and the backend refuses a mask
//    echoed back at a write (an argv slot has no key to bind the stored secret
//    to). A field left out of the PATCH keeps its stored value, masks included.
//  * `args` replaces the whole vector, so a changed list is sent complete —
//    and a list the user did not touch is never re-parsed and sent.
//  * If the server's configuration changed elsewhere while the editor was
//    open, the save is refused rather than writing over the newer value.
//  * The draft belongs to one server: it is dropped when the view moves to
//    another one.
//
// A backend refusal is shown beside the fields and the editor stays open, so
// the user can fix the value instead of retyping everything.
const editingProcess = ref(false)
const commandDraft = ref('')
const argsDraft = ref('')
const processDraftError = ref('')
const processSaving = ref(false)
const commandInputRef = ref<HTMLInputElement | null>(null)

interface ProcessSnapshot {
  name: string
  command: string
  args: string[]
  argsText: string
  // Committed config generation and incarnation of the server when the editor
  // opened (Spec 116 FR-017); undefined when the core does not report them.
  generation?: number
  incarnation?: number
}
let processSnapshot: ProcessSnapshot | null = null

// One trimmed argument per line cannot represent an argument that contains a
// line break, is empty, or starts or ends with white space. Such a vector is
// left to the CLI rather than silently rewritten.
function argsLineEditable(args: string[]): boolean {
  return args.every((a) => a !== '' && a === a.trim() && !/[\r\n]/.test(a))
}
const argsNotLineEditable = computed(() => !argsLineEditable(server.value?.args ?? []))

// parseArgsDraft returns the arguments and, for each, the 1-based line of the
// text box it came from (blank lines are skipped, so the two differ).
function parseArgsDraft(text: string): { args: string[]; lines: number[] } {
  const args: string[] = []
  const lines: number[] = []
  text.split('\n').forEach((line, i) => {
    const value = line.trim()
    if (value === '') return
    args.push(value)
    lines.push(i + 1)
  })
  return { args, lines }
}

function sameArgs(a: string[], b: string[]): boolean {
  return a.length === b.length && a.every((v, i) => v === b[i])
}

// The backend names a refused masked argument by its zero-based index and in
// REST terms ("omit args"). Here the arguments are lines of a text box, so say
// which line and what to do with it.
function describeProcessSaveError(error: string | undefined, argLines: number[]): string {
  if (!error) return 'The command could not be saved'
  if (error.includes('redaction placeholder')) {
    const match = /\bargs\[(\d+)\]/.exec(error)
    const line = match ? argLines[Number(match[1])] : undefined
    const where = line !== undefined ? `Argument line ${line}` : 'One of the values'
    return `${where} is a masked credential, not its real value. Type the real value there, then save.`
  }
  return error
}

function startEditProcess() {
  if (!server.value) return
  const args = [...(server.value.args ?? [])]
  processSnapshot = {
    name: server.value.name,
    command: server.value.command ?? '',
    args,
    argsText: args.join('\n'),
    generation: server.value.generation,
    incarnation: server.value.incarnation,
  }
  commandDraft.value = processSnapshot.command
  argsDraft.value = processSnapshot.argsText
  processDraftError.value = ''
  editingProcess.value = true
  void nextTick(() => commandInputRef.value?.focus())
}

function resetProcessEditor() {
  editingProcess.value = false
  processDraftError.value = ''
  processSnapshot = null
}

function cancelEditProcess() {
  if (processSaving.value) return
  resetProcessEditor()
}

async function saveProcess() {
  const snapshot = processSnapshot
  if (!server.value || !snapshot || processSaving.value) return
  if (server.value.name !== snapshot.name) {
    resetProcessEditor()
    return
  }
  // The displayed values alone cannot tell that the server changed: two
  // different credentials render as the same mask. The committed generation
  // can, so it decides when the core reports it; the values still cover a core
  // that does not.
  const changedElsewhere =
    server.value.generation !== snapshot.generation ||
    server.value.incarnation !== snapshot.incarnation ||
    (server.value.command ?? '') !== snapshot.command ||
    !sameArgs(server.value.args ?? [], snapshot.args)
  if (changedElsewhere) {
    processDraftError.value =
      'The configuration of this server was changed somewhere else while you were editing. Cancel and open the editor again.'
    return
  }

  const patch: Record<string, unknown> = {}
  let argLines: number[] = []
  if (commandDraft.value !== snapshot.command) {
    const command = commandDraft.value.trim()
    if (!command) {
      processDraftError.value = 'Enter a command'
      return
    }
    if (command !== snapshot.command) patch.command = command
  }
  if (argsLineEditable(snapshot.args) && argsDraft.value !== snapshot.argsText) {
    const parsed = parseArgsDraft(argsDraft.value)
    argLines = parsed.lines
    if (!sameArgs(parsed.args, snapshot.args)) patch.args = parsed.args
  }
  if (Object.keys(patch).length === 0) {
    resetProcessEditor()
    return
  }

  processDraftError.value = ''
  processSaving.value = true
  try {
    const resp = await api.patchServer(snapshot.name, patch)
    // The view may have moved to another server, with its own draft, while
    // the request was in flight. Only the editor this save belongs to is
    // closed or shown the error; elsewhere the outcome becomes a toast.
    const mine = () => processSnapshot === snapshot
    if (!resp.success) {
      const message = describeProcessSaveError(resp.error, argLines)
      if (mine()) processDraftError.value = message
      else systemStore.addToast({ type: 'error', title: `Updating the command of ${snapshot.name} failed`, message })
      return
    }
    await serversStore.fetchServers(true)
    systemStore.addToast({ type: 'success', title: 'Updated command', message: '' })
    if (!mine()) return
    resetProcessEditor()
    await loadServerDetails()
  } catch (e: any) {
    const message = e?.message || String(e)
    if (processSnapshot === snapshot) processDraftError.value = message
    else systemStore.addToast({ type: 'error', title: `Updating the command of ${snapshot.name} failed`, message })
  } finally {
    processSaving.value = false
  }
}

async function onOAuthSaved() {
  await serversStore.fetchServers(true)
  await loadServerDetails()
}

async function commitNewHeader() {
  if (!newHeaderKey.value || !newHeaderValue.value) return
  const ok = await patchServerDiff(
    { headers: { [newHeaderKey.value]: newHeaderValue.value } },
    `Added ${newHeaderKey.value}`
  )
  if (ok) addingHeader.value = false
}

async function commitNewEnv() {
  if (!newEnvKey.value || !newEnvValue.value) return
  const ok = await patchServerDiff(
    { env: { [newEnvKey.value]: newEnvValue.value } },
    `Added ${newEnvKey.value}`
  )
  if (ok) addingEnv.value = false
}

// Suggest a keyring secret name derived from the kv key (FR-065): the shared
// helper (also used by Paste/Manual/Catalog secret toggles) keeps the field
// KIND (env vs header) in the name, so a header and an env var with the same
// key never collide on one keyring entry — the bug this used to have before
// it was switched to refName.
function suggestSecretName(scope: 'header' | 'env' | 'oauth', k: string): string {
  return refName(server.value?.name || 'server', scope, k)
}

function openConvertModal(scope: 'header' | 'env' | 'oauth', k: string, rawValue: string) {
  convertModal.value = {
    open: true,
    scope,
    key: k,
    rawValue,
    secretName: suggestSecretName(scope, k),
    busy: false,
  }
}
function closeConvertModal() {
  convertModal.value.open = false
  convertModal.value.busy = false
}

async function commitConvert() {
  const m = convertModal.value
  if (!m.secretName || !server.value) return
  m.busy = true
  try {
    // Atomic server-side conversion: the backend reads the real value
    // from the loaded config (so we don't need the plaintext on the
    // client — important when the API redacts sensitive headers on the
    // read path), stores it in keyring, and rewrites the config field
    // with the ${keyring:NAME} reference. Single round-trip, single
    // failure surface.
    const resp = await api.convertConfigToSecret(server.value.name, m.scope, m.key, m.secretName)
    if (!resp.success) {
      systemStore.addToast({ type: 'error', title: 'Convert failed', message: resp.error || 'Unknown error' })
      return
    }
    if (m.scope === 'oauth') await onOAuthSaved()
    else await serversStore.fetchServers(true)
    systemStore.addToast({ type: 'success', title: `Converted ${m.key} to secret`, message: '' })
    closeConvertModal()
  } catch (e: any) {
    systemStore.addToast({ type: 'error', title: 'Convert failed', message: e?.message || String(e) })
  } finally {
    convertModal.value.busy = false
  }
}

// hasIsolationData is true when there's anything to show in the Docker
// Isolation Overrides section — either a per-server override or a resolved
// default the user might want to inspect. Stdio servers without docker
// isolation enabled have neither and the section is hidden entirely.
// Resolved isolation state ("Isolated (docker) — inherits the global setting"),
// so the panel explains WHY rather than showing a bare flag (GH #1142).
const isolationState = computed(() => describeIsolation(server.value))

const hasIsolationData = computed(() => {
  if (!server.value) return false
  if (server.value.isolation_effective) return true
  const iso = server.value.isolation
  const def = server.value.isolation_defaults
  if (iso && (iso.image || iso.network_mode || (iso.extra_args && iso.extra_args.length) || iso.working_dir || iso.memory_limit || iso.cpu_limit)) {
    return true
  }
  if (def && (def.image || def.network_mode || (def.extra_args && def.extra_args.length) || def.working_dir || def.runtime_type)) {
    return true
  }
  return false
})

// Absolute timestamp for "Connected At" / similar fields. We use the absolute
// form (not relative-time) because it matches what users see in the macOS tray
// and in `mcpproxy upstream list` — a single authoritative representation — and
// the house `YYYY-MM-DD HH:mm:ss` format the CLI prints (UX audit F35).
function formatConfigTime(isoString: string | null | undefined): string {
  if (!isoString) return ''
  return formatDateTime(isoString, isoString)
}

// Health-vocabulary contract, "Colors": one tone per `status`, shared by the
// header badge, the Health tile and the Configuration -> Health badge.
// Hoisting this into utils/health.ts (and ServerCard.vue) is a follow-up.
type HealthTone = 'success' | 'neutral' | 'warning' | 'error'
const HEALTH_STATUS_TONE: Record<HealthStatusValue, HealthTone> = {
  ready: 'success',
  connecting: 'neutral',
  disabled: 'neutral',
  sign_in_required: 'warning',
  needs_review: 'warning',
  needs_secret: 'warning',
  needs_config: 'warning',
  error: 'error',
}
const TONE_BADGE: Record<HealthTone, string> = {
  success: 'badge-success',
  neutral: 'badge-neutral',
  warning: 'badge-warning',
  error: 'badge-error',
}
const TONE_TEXT: Record<HealthTone, string> = {
  success: 'text-success',
  neutral: 'text-base-content/50',
  warning: 'text-warning',
  error: 'text-error',
}

/** The tone of a known `health.status`, or undefined for a payload without one. */
function healthStatusTone(health: HealthStatus | undefined): HealthTone | undefined {
  return health?.status ? HEALTH_STATUS_TONE[health.status as HealthStatusValue] : undefined
}

// healthStatusBadgeClass colours the Configuration -> Health badge by `status`,
// falling back to the level colours for a payload that has none.
function healthStatusBadgeClass(health: HealthStatus): string {
  const tone = healthStatusTone(health)
  return tone ? `badge ${TONE_BADGE[tone]} badge-sm` : healthLevelBadgeClass(health.level)
}

// healthLevelBadgeClass returns the daisyUI class set for a Health.Level
// badge, mirroring the existing color choices used elsewhere in the app
// (see e.g. server-list dot color logic).
function healthLevelBadgeClass(level: string): string {
  switch (level) {
    case 'healthy':
      return 'badge badge-success badge-sm'
    case 'degraded':
      return 'badge badge-warning badge-sm'
    case 'unhealthy':
      return 'badge badge-error badge-sm'
    default:
      return 'badge badge-ghost badge-sm'
  }
}

// configHealthStatusLabel is the Config tab's Health card Status field
// (Spec 109 FR-011 review finding): `healthStatusLabel(status)` alone renders
// blank when `status` is absent — an old-core payload that only sends the
// legacy singular `action`/`level`/`summary` fields (no `status`). Falling
// back to `summary` mirrors the macOS equivalent (HealthStatus.statusLabel in
// API/Models.swift), which already supports that old-core shape.
function configHealthStatusLabel(health: HealthStatus): string {
  if (health.status) return healthStatusLabel(health.status)
  return health.summary || ''
}

// configHealthActions is the Config tab's "Suggested Action" row (Spec 109
// FR-011 review finding): gating and iterating on `health.actions` alone
// drops the row entirely for an old-core payload that only sends the legacy
// singular `action` field (`actions` absent) — a regression from pre-109-c
// behavior, where the row rendered from `action`.
function configHealthActions(health: HealthStatus): string[] {
  if (health.actions?.length) return health.actions
  return health.action ? [health.action] : []
}

function stopScanPolling() {
  if (scanPollTimer) {
    clearInterval(scanPollTimer)
    scanPollTimer = null
  }
}

// Load scanner name map from the scanners API (for human-readable names)
async function loadScannerNames() {
  if (Object.keys(scannerNameMap.value).length > 0) return // Already loaded
  try {
    const resp = await api.listScanners()
    if (resp.success && resp.data) {
      const map: Record<string, string> = {}
      for (const s of resp.data) {
        if (s.id && s.name) map[s.id] = s.name
      }
      scannerNameMap.value = map
    }
  } catch {
    // Not critical
  }
}

async function loadScanReport(force = false, skipPolling = false) {
  if (!server.value) return
  // Only load if we have a previous scan (skip check when force-loading after scan completion)
  if (!force && !server.value.security_scan?.last_scan_at && !scanReport.value) return

  // Same gen-check as the tools/approvals/log loaders: a route change bumps
  // loadGeneration, so a report still in flight for the previous server must
  // not overwrite the new server's refs when it finally resolves.
  const myGen = loadGeneration
  scanReportLoading.value = true
  scanError.value = null
  try {
    // Check Docker availability for scan button
    api.getSecurityOverview().then(res => {
      if (res.success && res.data) {
        dockerAvailable.value = res.data.docker_available !== false
      }
    })

    const [reportRes, statusRes] = await Promise.all([
      api.getScanReport(server.value.name),
      api.getScanStatus(server.value.name),
    ])
    if (myGen !== loadGeneration) return
    if (reportRes.success && reportRes.data) {
      scanReport.value = reportRes.data as SecurityScanReport
    }
    if (statusRes.success && statusRes.data) {
      scanStatus.value = statusRes.data
      const decision = decideScanReconcile(
        { status: statusRes.data.status, jobId: statusRes.data.id, scanPass: statusRes.data.scan_pass },
        { scanLoading: scanLoading.value, activeScanJobId: activeScanJobId.value },
      )
      if (decision.resumePolling && !skipPolling) {
        // Scan still running (e.g., page reload during scan) — resume polling.
        // skipPolling=true when called post-finalize: a concurrent Pass-2 job must
        // not re-enable scanLoading and hide the just-completed Pass-1 report.
        activeScanJobId.value = statusRes.data.id
        scanLoading.value = true
        startScanPolling()
      } else if (decision.finalize && scanLoading.value) {
        // MCP-2740: authoritative status is terminal but the spinner is still up
        // (stale flag from a sub-2s scan or one that finished while unmounted).
        // Clear it here — no recursive report reload, we already have the freshest
        // report above.
        clearScanRunState()
        if (decision.isError) scanError.value = statusRes.data.error || 'Scan failed'
      }
    }
  } catch (err) {
    // Silently fail - report may not exist yet
  } finally {
    // A stale generation must not clear the CURRENT server's loading state.
    if (myGen === loadGeneration) scanReportLoading.value = false
  }
}

// Clear the live-scan run state (spinner, polling timer, tracked job id). Pure
// state reset — does NOT reload the report (callers that need it call separately),
// which keeps it safe to invoke from inside loadScanReport without recursion.
function clearScanRunState() {
  stopScanPolling()
  scanLoading.value = false
  activeScanJobId.value = null
}

// Finalize the scan UI from an authoritative terminal (or newer Pass-2) status.
// Idempotent: safe to call repeatedly. Only emits the success toast when a scan
// was actually in flight, so reconciling on a fresh tab-open stays silent.
async function finalizeScan(data: any, decision: { isError: boolean; isCancelled: boolean }) {
  const wasLoading = scanLoading.value
  clearScanRunState()
  if (decision.isError) {
    scanError.value = data?.error || 'Scan failed'
    return
  }
  await loadScanReport(true, true)
  await serversStore.fetchServers()
  // server is a computed from the store — no manual reassignment needed.
  // MCP-2755: a cancelled scan is terminal but NOT a success — suppress the "Scan
  // Complete" toast and show a neutral "Scan cancelled" notice instead. Report/score
  // rendering is left exactly as before (pre-existing behavior, out of scope).
  const toast = finalizeToastKind(decision, wasLoading)
  if (toast === 'success') {
    systemStore.addToast({ type: 'success', title: 'Scan Complete', message: `Security scan for ${server.value?.name} finished.` })
  } else if (toast === 'cancelled') {
    systemStore.addToast({ type: 'info', title: 'Scan cancelled', message: `Security scan for ${server.value?.name} was cancelled.` })
  }
}

function startScanPolling() {
  stopScanPolling()
  scanPollTimer = setInterval(async () => {
    if (!server.value) { stopScanPolling(); return }
    try {
      const statusResp = await api.getScanStatus(server.value.name)
      if (statusResp.success && statusResp.data) {
        // Update scan status for live progress display
        scanStatus.value = statusResp.data
        const decision = decideScanReconcile(
          { status: statusResp.data.status, jobId: statusResp.data.id, scanPass: statusResp.data.scan_pass },
          { scanLoading: scanLoading.value, activeScanJobId: activeScanJobId.value },
        )
        // MCP-2740: finalize the instant the backend reports a terminal status (or a
        // newer Pass-2 job), regardless of activeScanJobId / scan_pass — a sub-2s scan
        // can finalize before the polled id ever matches, which previously left the
        // "Scanning…" spinner stuck and the Report button disabled forever.
        if (decision.finalize) {
          await finalizeScan(statusResp.data, decision)
        }
      }
    } catch {
      // Polling error, keep trying
    }
  }, 2000) // Poll every 2s for smoother progress updates
}

async function startSecurityScan() {
  if (!server.value || scanLoading.value) return

  scanLoading.value = true
  scanError.value = null
  scanReport.value = null
  scanStatus.value = null
  scanFiles.value = []
  scanFilesLoaded.value = false

  try {
    const response = await api.startScan(server.value.name)
    if (!response.success) {
      // Check if scan is already in progress
      const errMsg = response.error || ''
      if (errMsg.includes('already in progress')) {
        // Not an error — just start polling the existing scan
        const match = errMsg.match(/\(job ([\w-]+)\)/)
        activeScanJobId.value = match ? match[1] : null
        systemStore.addToast({ type: 'info', title: 'Scan In Progress', message: 'A scan is already running for this server.' })
        startScanPolling()
        return
      }
      throw new Error(errMsg || 'Failed to start scan')
    }

    // Track the new job ID
    if (response.data?.id) {
      activeScanJobId.value = response.data.id
    }

    systemStore.addToast({
      type: 'info',
      title: 'Security Scan Started',
      message: `Scanning ${server.value.name} for security issues...`,
    })

    startScanPolling()
  } catch (err) {
    scanLoading.value = false
    scanError.value = err instanceof Error ? err.message : 'Failed to start scan'
  }
}

async function cancelSecurityScan() {
  if (!server.value) return
  try {
    await api.cancelScan(server.value.name)
    stopScanPolling()
    scanLoading.value = false
    scanError.value = null
    activeScanJobId.value = null
  } catch (err: any) {
    scanError.value = err.response?.data?.error || 'Failed to cancel scan'
  }
}

// Safety net (MCP-2740): the spinner must never outlive a terminal backend status.
// If any path sets scanStatus to a terminal status while scanLoading is still true,
// reconcile here so the UI can't get stuck on "Scanning…" regardless of poll-timer
// lifecycle or job-id bookkeeping.
watch(() => scanStatus.value?.status, (status) => {
  if (scanLoading.value && isTerminalScanStatus(status)) {
    clearScanRunState()
    if (!scanReport.value) loadScanReport(true, true)
  }
})

// ---------------------------------------------------------------------------
// Live updates (Spec 088 US5, FR-019/FR-020 — research D5)
//
// Two window events, re-dispatched by stores/system.ts from the SSE stream,
// keep this page current without a reload:
//
//   `mcpproxy:scan-settled`    one debounced event per server per scan. Its
//                              payload carries only server_name/status — no
//                              verdict, risk score or finding counts — so we
//                              REFETCH the projection instead of trusting it.
//   `mcpproxy:servers-changed` broadcast that accompanies approvals made from
//                              the CLI/MCP, which never emit scan-settled.
//
// These are additive: the manual Refresh button and the scan-status polling
// stay exactly as they were, so losing the event stream regresses nothing
// (FR-020). Each event triggers at most one refetch batch — no chained
// reloads, and scan-settled is already debounced upstream (750ms).
// ---------------------------------------------------------------------------

/**
 * A scan settled for this server: its summary, the quarantine banner and the
 * held-tool evidence can all have changed, and the freshest report backs both
 * the "View report" action and the per-tool evidence links.
 */
async function refreshAfterScanSettled() {
  // Silent fetch: no loading skeleton flash on a background event.
  await serversStore.fetchServers(true)
  if (!server.value) return
  await Promise.all([loadToolApprovals(), loadScanReport(true)])
}

/**
 * Whether a servers.changed event may have changed this server's tool list.
 * The event's `server`/`reason` fields cannot scope it: the core coalesces
 * bursts and keeps only the LAST marker, so a change to this server can arrive
 * tagged with another server's name. The embedded server list is
 * authoritative, so compare this server's entry against the state the current
 * tool list was requested under. A notify-only event (older core, or a
 * ListServers failure) carries no list — refetch defensively.
 */
function serversChangedTouchesTools(detail: unknown): boolean {
  const servers = (detail as { payload?: { servers?: unknown } } | null | undefined)?.payload?.servers
  if (!Array.isArray(servers)) return true
  const entry = servers.find(
    (s): s is Partial<ToolsStateFields> & { name: string } =>
      !!s && typeof s === 'object' && (s as { name?: unknown }).name === props.serverName
  )
  if (!entry) return false
  // `tool_count` on the wire is a sticky, supervisor-re-stuck value: it is
  // only zeroed while quarantined and otherwise survives a disconnect/
  // reconnect cycle unchanged even though the reconnect clears the actual
  // StateView tool list (MCP-2083). So a state transition that empties the
  // real list (e.g. approving a quarantined server) and one that later
  // repopulates it via background discovery can carry the IDENTICAL key,
  // and the second, real change would be wrongly deduped away, leaving the
  // Tools tab stuck on "No tools available" forever (the S3 symptom).
  // Self-heal that case: whenever the server is active and we're currently
  // showing zero tools, don't trust the key — always retry. This costs at
  // most one extra refetch per empty state and closes the permanent-stall
  // window regardless of which event/reason produced it.
  if (serverTools.value.length === 0 && entry.connected && entry.enabled && !entry.quarantined) {
    return true
  }
  return toolsStateKey(entry) !== toolsLoadedKey
}

/**
 * Server state changed (a CLI/MCP tool approval, a server approval, tools
 * released after reconnect). The servers store registers its own listener for
 * this event and refreshes the projection itself — either from the event
 * payload or with a silent refetch — so what is missing here is this server's
 * approval list and, when the event touches it, its tool list.
 */
async function refreshAfterServersChanged(detail: unknown) {
  if (!server.value) return
  const refetchTools = serversChangedTouchesTools(detail)
  await Promise.all([loadToolApprovals(), refetchTools ? refreshToolsSilently() : Promise.resolve()])
}

function handleScanSettledEvent(event: Event) {
  const detail = (event as CustomEvent).detail as { server_name?: unknown } | null | undefined
  const eventServer = typeof detail?.server_name === 'string' ? detail.server_name : ''
  // Scoped to the displayed server. A payload without a server name is treated
  // as "unknown scope" and refreshed defensively — it can only cost one refetch.
  if (eventServer && eventServer !== props.serverName) return
  void refreshAfterScanSettled()
}

function handleServersChangedEvent(event: Event) {
  void refreshAfterServersChanged((event as CustomEvent).detail)
}


// Server detail hints
const serverDetailHints = computed<Hint[]>(() => {
  const hints: Hint[] = [
    {
      icon: 'wrench',
      title: 'Server Management',
      description: 'Control and monitor this MCP server',
      sections: [
        {
          title: 'Enable/Disable server',
          codeBlock: {
            language: 'bash',
            code: `# Disable server\nmcpproxy call tool --tool-name=upstream_servers \\\n  --json_args='{"operation":"update","name":"${props.serverName}","enabled":false}'\n\n# Enable server\nmcpproxy call tool --tool-name=upstream_servers \\\n  --json_args='{"operation":"update","name":"${props.serverName}","enabled":true}'`
          }
        },
        {
          title: 'View server logs',
          codeBlock: {
            language: 'bash',
            code: `# Real-time logs for this server\ntail -f ~/.mcpproxy/logs/server-${props.serverName}.log`
          }
        }
      ]
    },
    {
      icon: 'cog',
      title: 'Working with Tools',
      description: 'Use tools provided by this server',
      sections: [
        {
          title: 'List all tools',
          codeBlock: {
            language: 'bash',
            code: `# List tools from this server\nmcpproxy tools list --server=${props.serverName}`
          }
        },
        {
          title: 'Call a tool',
          text: 'Tools are prefixed with server name:',
          codeBlock: {
            language: 'bash',
            code: `# Call tool from this server\nmcpproxy call tool --tool-name=${props.serverName}:tool-name \\\n  --json_args='{"arg1":"value1"}'`
          }
        }
      ]
    },
    {
      icon: 'lightbulb',
      title: 'Troubleshooting',
      description: 'Common issues and solutions',
      sections: [
        {
          title: 'Connection issues',
          list: [
            'Check if server is enabled in configuration',
            'Review server logs for error messages',
            'Verify network connectivity for remote servers',
            'Check authentication credentials for OAuth servers'
          ]
        },
        {
          title: 'OAuth authentication',
          text: 'If server requires OAuth login:',
          codeBlock: {
            language: 'bash',
            code: `# Trigger OAuth login\nmcpproxy auth login --server=${props.serverName}`
          }
        }
      ]
    }
  ]

  return hints
})

// Watch for log tail changes
watch(logTail, () => {
  loadLogs()
})

// Spec 125: a skills change on this server can turn the tab on or off.
// The store re-dispatches the core's frame whole ({payload: {server, counts}, timestamp}).
function handleSkillsChangedEvent(e: Event) {
  if (skillsChangeIncludesServer(e, props.serverName)) void checkSkillsTab(false)
}

// Load data on mount
onMounted(() => {
  // Read tab from query parameter (e.g., ?tab=security)
  void checkSkillsTab()
  readTabFromQuery()
  loadServerDetails().then(() => {
    // Audit F11: honor ?focus=endpoint once the server payload is in, so the
    // Edit URL action lands on a focused, pre-filled field.
    applyEndpointFocus()
    // ?tool=<name> (set by a scan-report location link) lands on the tool card
    // whose description carries the flagged words.
    applyToolFocus()
    // Pre-load scanner names if opening security tab
    if (reviewScansActive.value) {
      loadScannerNames()
    }
    // Spec 088: the quarantine banner (US3) and every hold-evidence report link
    // (US2) need the latest report's job id on EVERY tab, not just Security.
    // loadScanReport() self-skips when the server has never been scanned, so
    // this costs nothing on unscanned servers.
    loadScanReport()
  })

  // Spec 088 US5: live refresh listeners, scoped to this mounted view.
  window.addEventListener('mcpproxy:scan-settled', handleScanSettledEvent)
  window.addEventListener('mcpproxy:servers-changed', handleServersChangedEvent)
  window.addEventListener('mcpproxy:skills-changed', handleSkillsChangedEvent)
  window.addEventListener('mcpproxy:instructions-changed', handleInstructionsChangedEvent)
})

// Cleanup polling on unmount
onUnmounted(() => {
  viewMounted = false
  releaseScansPart()
  stopScanPolling()
  window.removeEventListener('mcpproxy:scan-settled', handleScanSettledEvent)
  window.removeEventListener('mcpproxy:servers-changed', handleServersChangedEvent)
  window.removeEventListener('mcpproxy:skills-changed', handleSkillsChangedEvent)
  window.removeEventListener('mcpproxy:instructions-changed', handleInstructionsChangedEvent)
})
</script>
