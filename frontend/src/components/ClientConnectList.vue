<template>
  <component
    :is="embedded ? 'section' : 'dialog'"
    ref="dialogEl"
    :class="embedded ? 'space-y-4' : 'modal'"
    data-test="client-connect-list"
  >
    <div :class="embedded ? 'w-full' : 'modal-box max-w-lg'">
      <h3 class="font-bold text-lg mb-2">{{ t('clients.connectList.heading') }}</h3>
      <p class="text-sm opacity-70 mb-4">{{ ' ' }}{{ t('clients.connectList.intro') }}{{ ' ' }}</p>

      <!-- Loading state -->
      <div v-if="loading.initial" class="flex justify-center py-8">
        <span class="loading loading-spinner loading-md"></span>
      </div>

      <!-- Error state -->
      <div v-else-if="error" class="alert alert-error mb-4">
        <svg class="w-5 h-5" fill="none" stroke="currentColor" viewBox="0 0 24 24">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 8v4m0 4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
        </svg>
        <span class="text-sm">{{ error }}</span>
      </div>

      <!-- Client list -->
      <div v-else class="space-y-2">
        <div
          v-for="client in mergedClients"
          :key="client.id"
          :data-test="`client-row-${client.id}`"
          class="rounded-lg border border-base-300 hover:bg-base-200/50 transition-colors overflow-hidden"
          :class="accessState(client) === 'denied' ? 'border-error/40' : ''"
        >
          <div class="flex items-center justify-between p-3">
            <div class="flex items-center gap-3 min-w-0 flex-1">
              <div class="w-8 h-8 flex items-center justify-center text-lg shrink-0" :title="client.name" :data-test="`client-icon-${client.id}`">
                <UiIcon :name="clientIcon(client)" class="w-5 h-5" />
              </div>
              <div class="min-w-0 flex-1">
                <div class="font-medium text-sm truncate">{{ client.name }} <span v-if="client.connected" class="badge badge-success badge-xs align-middle">{{ t('clients.connectList.connectedBadge') }}</span></div>
                <div class="text-xs opacity-50 truncate" :title="client.config_path" :data-test="`client-path-${client.id}`">{{ client.display_path || client.config_path }}</div>
                <!-- Audit F18: "which endpoint am I registered to?" was
                     unanswerable — a config merely holding an entry NAMED
                     mcpproxy read as connected, even pointing at another
                     instance on another port. Say where it points. -->
                <div
                  v-if="client.connected && client.registered_url"
                  class="text-xs mt-0.5 truncate"
                  :class="client.endpoint_match === 'other' ? 'text-warning' : 'opacity-60'"
                  :title="endpointTitle(client)"
                  :data-test="`connect-endpoint-${client.id}`"
                >
                  → {{ client.registered_url }}
                </div>
                <div v-if="client.note" class="text-xs opacity-60 italic mt-0.5" :title="client.note">{{ client.note }}</div>
                <p v-if="showTccNote(client)" :data-test="`client-tcc-note-${client.id}`" class="text-xs text-warning mt-1">{{ ' ' }}{{ t('clients.connectList.tccNote') }}{{ ' ' }}</p>
              </div>
            </div>
            <div class="shrink-0 ml-2 flex flex-col items-end gap-1">
              <span v-if="!client.supported" class="badge badge-ghost badge-sm">{{ client.reason || t('clients.connectList.notSupported') }}</span>
              <!-- Spec 075 US2: macOS blocked reading this client's config. -->
              <span
                v-else-if="accessState(client) === 'denied'"
                data-test="connect-blocked-badge"
                class="badge badge-error badge-sm gap-1"
                :title="t('clients.connectList.macBlockedTitle')"
              >
                <svg class="w-3 h-3" fill="none" stroke="currentColor" viewBox="0 0 24 24"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 15v2m-6 4h12a2 2 0 002-2v-6a2 2 0 00-2-2H6a2 2 0 00-2 2v6a2 2 0 002 2zm10-10V7a4 4 0 00-8 0v4h8z" /></svg>
                {{ t('clients.connectList.blockedBadge') }}
              </span>
              <!-- Spec 075 FR-003: config exists but is unparseable — distinct from a denial. -->
              <span
                v-else-if="accessState(client) === 'malformed'"
                data-test="connect-malformed-badge"
                class="badge badge-warning badge-sm"
                :title="t('clients.connectList.configUnreadableTitle')"
              >{{ t('clients.connectList.unreadableConfig') }}</span>
              <!-- Audit F18: one action pattern for every actionable row — a
                   button in one of three states — instead of a bare red text
                   link on some rows and a primary button on others. -->
              <span
                v-else-if="!client.exists && !client.bridge"
                class="badge badge-ghost badge-sm"
                :title="notFoundTitle(client)"
                :data-test="`connect-not-found-${client.id}`"
              >{{ t('clients.connectList.notInstalled') }}</span>
              <button
                v-else-if="client.connected && client.endpoint_match === 'other'"
                :data-test="`connect-repoint-${client.id}`"
                @click="startConnect(client.id)"
                class="btn btn-warning btn-xs"
                :disabled="loading.clients[client.id] || previewLoading[client.id]"
                :title="t('clients.connectList.repointTitle')"
              >
                <span v-if="loading.clients[client.id] || previewLoading[client.id]" class="loading loading-spinner loading-xs"></span>
                <span v-else>{{ t('clients.connectList.pointHere') }}</span>
              </button>
              <button
                v-else-if="client.connected"
                :data-test="`connect-disconnect-${client.id}`"
                @click="askDisconnect(client)"
                class="btn btn-outline btn-error btn-xs"
                :disabled="loading.clients[client.id]"
              >
                <span v-if="loading.clients[client.id]" class="loading loading-spinner loading-xs"></span>
                <span v-else>{{ t('clients.connectList.disconnect') }}</span>
              </button>
              <button
                v-else
                :data-test="`connect-${client.id}`"
                @click="startConnect(client.id)"
                class="btn btn-primary btn-xs"
                :disabled="loading.clients[client.id] || previewLoading[client.id]"
              >
                <span v-if="loading.clients[client.id] || previewLoading[client.id]" class="loading loading-spinner loading-xs"></span>
                <span v-else>{{ t('clients.connectList.reviewConnect') }}</span>
              </button>
              <span
                v-if="client.connected && client.endpoint_match === 'other'"
                class="text-xs text-warning"
                :data-test="`connect-other-instance-${client.id}`"
              >{{ t('clients.connectList.connectedElsewhere') }}</span>
              <!-- Spec 075 US1: explicit, no-eager-read access check. The stat-only
                   listing leaves installed clients 'unknown'; this is the only
                   action that reads the config (the sole macOS privacy-prompt site). -->
              <!-- Also offered for a row whose `connected` came from the merged
                   onboarding ids rather than a content read: that path knows the
                   entry exists but not which endpoint it names, and the read
                   stays an explicit user action (audit F18 + Spec 075). -->
              <button
                v-if="client.exists && accessState(client) === 'unknown' && !client.endpoint_match"
                data-test="connect-check-access"
                @click="checkAccess(client.id)"
                class="btn btn-ghost btn-2xs h-auto min-h-0 py-0.5 text-xs opacity-60 hover:opacity-100"
                :disabled="checking[client.id]"
                :title="client.connected ? t('clients.connectList.verifyEndpointTitle') : t('clients.connectList.verifyAccessTitle')"
              >
                <span v-if="checking[client.id]" class="loading loading-spinner loading-xs"></span>
                <span v-else>{{ client.connected ? t('clients.connectList.verifyEndpoint') : t('clients.connectList.checkAccess') }}</span>
              </button>
            </div>
          </div>
          <!-- Spec 075 US2: actionable remediation banner for a denial. The
               macOS App-Data one also carries the reset command to copy. -->
          <div
            v-if="accessState(client) === 'denied'"
            data-test="connect-denied-banner"
            class="border-t border-error/30 bg-error/10 px-3 py-2 space-y-2"
          >
            <p class="text-xs whitespace-pre-line leading-relaxed">{{ client.remediation || defaultRemediation(client) }}</p>
            <div class="flex items-center gap-2">
              <button
                v-if="isMacDenial(client)"
                data-test="connect-copy-tccutil"
                @click="copyTccutil(client)"
                class="btn btn-xs btn-outline btn-error"
              >
                {{ copiedClient === client.id ? t('clients.connectList.copiedCheck') : t('clients.connectList.copyResetCommand') }}
              </button>
              <button
                @click="checkAccess(client.id)"
                class="btn btn-xs btn-ghost"
                :disabled="checking[client.id]"
              >
                <span v-if="checking[client.id]" class="loading loading-spinner loading-xs"></span>
                <span v-else>{{ t('clients.connectList.reCheck') }}</span>
              </button>
            </div>
          </div>
          <!-- Spec 078 US1 / FR-001,003,004: preview the exact change before it
               is written. Only this entry is added; nothing else in the file
               changes. Confirm/Cancel gate the actual write. -->
          <div
            v-if="previews[client.id]"
            :data-test="`client-preview-${client.id}`"
            class="border-t border-base-300 bg-base-200/40 px-3 py-3 space-y-2"
          >
            <p class="text-xs opacity-70 leading-relaxed">{{ ' ' }}<i18n-t keypath="clients.connectList.previewIntro" scope="parent">
                <template #path><code class="font-mono text-xs break-all" :title="previews[client.id]!.config_path">{{ previews[client.id]!.config_path }}</code></template>
              </i18n-t>{{ ' ' }}</p>
            <!-- Overwrite warning (FR-003): an entry with this name already exists. -->
            <p
              v-if="previews[client.id]!.entry_exists"
              :data-test="`client-preview-overwrite-${client.id}`"
              class="text-xs text-warning leading-relaxed"
            >{{ ' ' }}{{ t('clients.connectList.overwriteWarning', { name: previews[client.id]!.server_name }) }}{{ ' ' }}</p>
            <!-- Malformed config (Spec 075): the write parses the same bytes and
                 would fail, so connecting is blocked until the file is fixed. -->
            <p
              v-else-if="previews[client.id]!.access_state === 'malformed'"
              :data-test="`client-preview-malformed-${client.id}`"
              class="text-xs text-warning leading-relaxed"
            >{{ ' ' }}{{ t('clients.connectList.malformedPreview', { path: previews[client.id]!.config_path }) }}{{ ' ' }}</p>
            <!-- No prior file (bridge / absent): nothing to back up. -->
            <p
              v-else-if="previews[client.id]!.access_state === 'absent'"
              :data-test="`connect-preview-no-file-${client.id}`"
              class="text-xs opacity-60 leading-relaxed"
            >{{ ' ' }}{{ t('clients.connectList.absentPreview') }}{{ ' ' }}</p>
            <div>
              <div class="text-xs font-semibold uppercase tracking-wider text-success/80 mb-1">{{ t('clients.connectList.willBeAdded') }}</div>
              <pre
                :data-test="`client-preview-entry-${client.id}`"
                class="text-xs font-mono whitespace-pre-wrap break-all rounded bg-base-300/60 border-l-2 border-success px-2 py-1.5 leading-relaxed"
              >{{ previews[client.id]!.entry_text }}</pre>
            </div>
            <!-- Spec 132: how the client signs in. Offered only while browser
                 login is on and this client passed a real-client check; it sits
                 after the diff and backup notice, before the Connect button. -->
            <fieldset v-if="client.browser_login_available" class="space-y-1" :data-test="`connect-auth-choice-${client.id}`">
              <legend class="text-xs font-medium mb-1">{{ t('clients.connectList.signInHow', { name: client.name }) }}</legend>
              <label class="label cursor-pointer justify-start gap-2 py-0">
                <input
                  v-model="formFor(client.id).auth"
                  type="radio"
                  value="key"
                  class="radio radio-xs"
                  :name="`connect-auth-${client.id}`"
                  :data-test="`connect-auth-key-${client.id}`"
                  @change="onAuthChange(client.id)"
                />
                <span class="label-text text-xs">{{ t('clients.connectList.apiKey') }}</span>
              </label>
              <label class="label cursor-pointer justify-start gap-2 py-0">
                <input
                  v-model="formFor(client.id).auth"
                  type="radio"
                  value="oauth"
                  class="radio radio-xs"
                  :name="`connect-auth-${client.id}`"
                  :data-test="`connect-auth-oauth-${client.id}`"
                  @change="onAuthChange(client.id)"
                />
                <span class="label-text text-xs">{{ t('clients.connectList.signInWithBrowser') }}</span>
              </label>
            </fieldset>
            <div v-if="formFor(client.id).auth === 'oauth'" class="space-y-1" :data-test="`connect-auth-oauth-notice-${client.id}`">
              <p class="text-xs leading-relaxed">{{ ' ' }}{{ t('clients.connectList.oauthNotice', { name: client.name }) }}{{ ' ' }}</p>
              <p v-if="previews[client.id]!.auth_note" class="text-xs opacity-70 leading-relaxed" :data-test="`connect-auth-note-${client.id}`">{{ previews[client.id]!.auth_note }}</p>
            </div>
            <!-- Spec 108-i I15 (T042w): every connect mints the client its OWN
                 credential, bound to a profile. The admin API key is never
                 written, so there is no API-key notice any more. -->
            <div v-if="!formFor(client.id).keyless && formFor(client.id).auth !== 'oauth'" class="space-y-2" :data-test="`client-preview-credential-${client.id}`">
              <p class="text-xs leading-relaxed" :data-test="`connect-credential-notice-${client.id}`">{{ ' ' }}{{ t('clients.connectList.credentialNotice', { name: client.name }) }}{{ ' ' }}</p>
              <p class="text-xs font-mono opacity-80" :data-test="`connect-credential-${client.id}`">{{ ' ' }}{{ t('clients.connectList.credentialLine', { credential: previews[client.id]!.credential || 'mcp_cli_••••' }) }}{{ ' ' }}</p>
              <div class="grid grid-cols-1 sm:grid-cols-2 gap-2 items-end">
                <div class="form-control">
                  <label class="label py-0" :for="`connect-profile-${client.id}`"><span class="label-text text-xs font-medium">{{ t('clients.connectList.profileLabel') }}</span></label>
                  <select
                    :id="`connect-profile-${client.id}`"
                    v-model="formFor(client.id).profile"
                    class="select select-bordered select-xs w-full"
                    :data-test="`connect-profile-select-${client.id}`"
                    @change="onProfileChange(client.id)"
                  >
                    <option value="">{{ t('clients.connectList.allServers') }}</option>
                    <option v-for="profile in profilesStore.profiles" :key="profile.name" :value="profile.name">{{ profile.title || profile.name }}{{ profile.title ? ` (${profile.name})` : '' }}</option>
                  </select>
                </div>
                <label class="label cursor-pointer justify-start gap-2 py-0" :title="formFor(client.id).profile ? '' : t('clients.connectList.chooseProfileToLock')">
                  <input
                    type="checkbox"
                    role="switch"
                    class="toggle toggle-xs"
                    v-model="formFor(client.id).locked"
                    :disabled="!formFor(client.id).profile"
                    :aria-label="t('clients.connectList.lockAria', { name: client.name })"
                    :data-test="`connect-lock-switch-${client.id}`"
                    @change="onBindingToggle(client.id)"
                  />
                  <span class="label-text text-xs">{{ t('clients.connectList.locked') }}</span>
                </label>
              </div>
              <p class="text-xs opacity-70" :data-test="`connect-binding-summary-${client.id}`">{{ ' ' }}{{ t('clients.connectList.bindingSummary', { profile: formFor(client.id).profile ? profilesStore.titleFor(formFor(client.id).profile) : t('clients.connectList.allServers'), mode: previews[client.id]!.mode || (formFor(client.id).profile && formFor(client.id).locked ? 'locked' : 'switchable') }) }}</p>
              <p
                v-if="showMgmtNotice(client.id)"
                class="text-xs text-warning leading-relaxed"
                :data-test="`connect-mgmt-notice-${client.id}`"
              >{{ t('clients.connectList.managementNotice') }}</p>
            </div>
            <!-- Keyless (unidentified client): only while authentication is off. -->
            <details v-if="requireMcpAuth === false && formFor(client.id).auth !== 'oauth'" class="text-xs" :data-test="`connect-advanced-${client.id}`">
              <summary class="cursor-pointer opacity-70">{{ t('clients.connectList.advanced') }}</summary>
              <label class="label cursor-pointer justify-start gap-2">
                <input v-model="formFor(client.id).keyless" type="checkbox" class="checkbox checkbox-xs" :data-test="`connect-keyless-${client.id}`" @change="onBindingToggle(client.id)" />
                <span class="label-text text-xs">{{ t('clients.connectList.keyless') }}</span>
              </label>
            </details>
            <GuardRefusal v-if="guardOf(client.id)" :refusal="guardOf(client.id)!" @navigate="close" />
            <div v-else-if="conflictOf(client.id)" role="alert" class="alert alert-error text-xs flex-col items-start" :data-test="`connect-conflict-${client.id}`">
              <span>{{ conflictOf(client.id)!.message }}</span>
              <i18n-t keypath="clients.connectList.conflict" scope="parent">
                <template #token><code>{{ conflictOf(client.id)!.conflicting_token }}</code></template>
              </i18n-t>
            </div>
            <!-- A failed re-fetch leaves the old preview up with Connect disabled;
                 say why. (Mutually exclusive with the no-preview error below.) -->
            <p
              v-if="previewError[client.id]"
              :data-test="`connect-preview-error-${client.id}`"
              class="text-xs text-error"
            >{{ previewError[client.id] }}</p>
            <div class="flex items-center gap-2 pt-1">
              <button
                :data-test="`client-preview-confirm-${client.id}`"
                @click="confirmConnect(client.id)"
                class="btn btn-primary btn-xs"
                :disabled="loading.clients[client.id] || previewLoading[client.id] || previewRefreshing[client.id] || previewStale[client.id] || previews[client.id]!.access_state === 'malformed'"
              >
                <span v-if="loading.clients[client.id]" class="loading loading-spinner loading-xs"></span>
                <span v-else>{{ t('clients.connectList.connect') }}</span>
              </button>
              <button
                :data-test="`client-preview-cancel-${client.id}`"
                @click="cancelPreview(client.id)"
                class="btn btn-ghost btn-xs"
                :disabled="loading.clients[client.id]"
              >{{ ' ' }}{{ t('common.actions.cancel') }}{{ ' ' }}</button>
            </div>
          </div>
          <!-- Spec 078 US1: preview fetch failed (non-denial). Denials fall
               through to the denied banner above via checkAccess. -->
          <div
            v-else-if="previewError[client.id]"
            :data-test="`connect-preview-error-${client.id}`"
            class="border-t border-base-300 px-3 py-2 text-xs text-error"
          >
            {{ previewError[client.id] }}
          </div>
        </div>

        <div v-if="clients.length === 0 && !loading.initial" class="text-center py-6 opacity-60">
          <p class="text-sm">{{ t('clients.connectList.noClients') }}</p>
        </div>
      </div>

      <!-- Result message -->
      <div v-if="resultMessage" class="mt-3">
        <div class="alert alert-sm" :class="resultSuccess ? 'alert-success' : 'alert-error'">
          <span class="text-sm">{{ resultMessage }}</span>
        </div>
        <p v-if="resultSuccess && resultReloadHint" data-test="connect-reload-hint" class="mt-2 text-xs opacity-80">
          {{ resultReloadHint }}
        </p>
        <!-- Spec 078 US2 / FR-006: surface the timestamped backup after a
             successful connect/disconnect; the "no prior file" case is stated
             explicitly rather than showing a blank path. -->
        <div
          v-if="resultBackupPath"
          data-test="connect-backup-path"
          class="mt-2 flex items-start justify-between gap-2 rounded-lg bg-base-200 px-3 py-2"
        >
          <span class="text-xs leading-relaxed min-w-0">{{ ' ' }}<i18n-t keypath="clients.connectList.backupSaved" scope="parent">
              <template #path><code class="font-mono text-xs break-all" :title="resultBackupPath">{{ resultBackupPath }}</code></template>
            </i18n-t>{{ ' ' }}</span>
          <button
            data-test="connect-copy-backup"
            @click="copyBackupPath"
            class="btn btn-ghost btn-xs shrink-0"
            :title="t('clients.connectList.copyBackupPathTitle')"
          >
            {{ copiedBackup ? t('clients.connectList.copiedCheck') : t('clients.connectList.copyPath') }}
          </button>
        </div>
        <div
          v-else-if="resultBackupPath === null && lastConnect"
          data-test="connect-no-backup"
          class="mt-2 rounded-lg bg-base-200 px-3 py-2 text-xs opacity-70"
        >{{ ' ' }}{{ t('clients.connectList.noBackup') }}{{ ' ' }}</div>
        <!-- Spec 078 US3: one-click undo of the connect just performed (session-
             scoped). Clicking Undo first shows the change to be reverted
             (FR-009); the restore only runs on the panel's confirm. -->
        <div
          v-if="resultSuccess && lastConnect && !undoPanelOpen"
          data-test="connect-undo-offer"
          class="mt-2 flex items-center justify-between gap-2 rounded-lg bg-base-200 px-3 py-2"
        >
          <span class="text-xs opacity-70">{{ t('clients.connectList.undoOffer') }}</span>
          <button
            data-test="connect-undo"
            @click="undoPanelOpen = true"
            class="btn btn-ghost btn-xs shrink-0 text-error"
            :disabled="undoBusy"
            :title="t('clients.connectList.undoTitle')"
          >{{ ' ' }}{{ t('clients.connectList.undo') }}{{ ' ' }}</button>
        </div>
        <div
          v-if="resultSuccess && lastConnect && undoPanelOpen"
          data-test="connect-undo-panel"
          class="mt-2 rounded-lg bg-base-200/60 border border-error/40 px-3 py-2 space-y-2"
        >
          <p class="text-xs opacity-70 leading-relaxed">{{ ' ' }}<i18n-t v-if="lastConnect.backupPath" keypath="clients.connectList.undoRestores" scope="parent">
              <template #path><code class="font-mono text-xs break-all">{{ lastConnect.configPath }}</code></template>
            </i18n-t>
            <i18n-t v-else keypath="clients.connectList.undoRemoves" scope="parent">
              <template #path><code class="font-mono text-xs break-all">{{ lastConnect.configPath }}</code></template>
            </i18n-t>{{ ' ' }}</p>
          <div v-if="lastConnect.preview">
            <div class="text-xs font-semibold uppercase tracking-wider text-error/80 mb-1">{{ t('clients.connectList.willBeReverted') }}</div>
            <pre
              data-test="connect-undo-entry"
              class="text-xs font-mono whitespace-pre-wrap break-all rounded bg-base-300/60 border-l-2 border-error px-2 py-1.5 leading-relaxed"
            >{{ lastConnect.preview.entry_text }}</pre>
          </div>
          <div class="flex items-center gap-2 pt-0.5">
            <button
              data-test="connect-undo-confirm"
              @click="confirmUndo"
              class="btn btn-error btn-xs"
              :disabled="undoBusy"
            >
              <span v-if="undoBusy" class="loading loading-spinner loading-xs"></span>
              <span v-else>{{ t('clients.connectList.undoConnect') }}</span>
            </button>
            <button
              data-test="connect-undo-cancel"
              @click="undoPanelOpen = false"
              class="btn btn-ghost btn-xs"
              :disabled="undoBusy"
            >{{ ' ' }}{{ t('clients.connectList.keep') }}{{ ' ' }}</button>
          </div>
        </div>
        <!-- Review round 1 (F3.2, FR-008a): a bulk connect has no per-client
             preview panel, so a guard refusal of one of its writes is listed
             here with its bindings and fix buttons. -->
        <div v-if="bulkRefusals.length > 0" data-test="connect-bulk-refusals" class="mt-2 space-y-2">
          <div v-for="r in bulkRefusals" :key="r.id" :data-test="`connect-bulk-refusal-${r.id}`">
            <p class="text-xs font-medium mb-1">{{ t('clients.connectList.notConnected', { name: r.name }) }}</p>
            <GuardRefusal :refusal="r.refusal" @navigate="close" />
          </div>
        </div>
        <!-- Spec 078 US2 / SC-005: Connect All renders EVERY successful
             client's backup outcome — one line per client, each with its own
             copy affordance — instead of only the last connect's path. -->
        <div v-if="bulkBackups.length > 0" data-test="connect-bulk-backups" class="mt-2 space-y-1">
          <div
            v-for="b in bulkBackups"
            :key="b.id"
            :data-test="`connect-bulk-backup-${b.id}`"
            class="flex items-start justify-between gap-2 rounded-lg bg-base-200 px-3 py-2"
          >
            <span class="text-xs leading-relaxed min-w-0">
              <span class="font-medium">{{ b.name }}:</span>
              <template v-if="b.backupPath">{{ ' ' }}<i18n-t keypath="clients.connectList.bulkBackupSaved" scope="parent">
                  <template #path><code class="font-mono text-xs break-all" :title="b.backupPath">{{ b.backupPath }}</code></template>
                </i18n-t>{{ ' ' }}</template>
              <template v-else>{{ ' ' }}{{ t('clients.connectList.noBackup') }}{{ ' ' }}</template>
              <span v-if="b.reloadHint" :data-test="`connect-reload-hint-${b.id}`" class="mt-1 block opacity-80">
                {{ b.reloadHint }}
              </span>
            </span>
            <button
              v-if="b.backupPath"
              :data-test="`connect-bulk-copy-${b.id}`"
              @click="copyBulkBackupPath(b)"
              class="btn btn-ghost btn-xs shrink-0"
              :title="t('clients.connectList.copyBulkBackupTitle')"
            >
              {{ copiedBulkClient === b.id ? t('clients.connectList.copiedCheck') : t('clients.connectList.copyPath') }}
            </button>
          </div>
        </div>
      </div>

      <!-- Audit F18: the footer's primary said a bare "Connect All" while every
           actionable row already said Disconnect, and went disabled with no
           explanation. It now names the count it would change, and says why it
           is off when it is. -->
      <div class="modal-action items-center">
        <span
          v-if="connectableClients.length === 0 && !loading.initial"
          class="text-xs opacity-60 mr-auto"
          data-test="connect-all-hint"
        >{{ connectAllDisabledReason }}</span>
        <button
          @click="prepareConnectAll"
          class="btn btn-primary btn-sm"
          data-test="connect-all"
          :disabled="connectableClients.length === 0"
          :title="connectableClients.length === 0 ? connectAllDisabledReason : ''"
        >
          {{ connectableClients.length === 0
            ? t('clients.connectList.connectAll')
            : t('clients.connectList.connectCount', { count: connectableClients.length }, connectableClients.length) }}
        </button>
        <button v-if="!embedded" @click="close" class="btn btn-ghost btn-sm">{{ t('common.actions.close') }}</button>
      </div>

      <!-- Audit F18: disconnecting rewrites a user-owned config file. That is
           never a one-click, unconfirmed text link. -->
      <div v-if="disconnectTarget" class="modal modal-open" data-test="connect-disconnect-confirm">
        <div class="modal-box max-w-md">
          <h3 class="font-bold text-lg">{{ t('clients.connectList.disconnectTitle', { name: disconnectTarget.name }) }}</h3>
          <p class="text-sm mt-2">{{ ' ' }}<i18n-t keypath="clients.connectList.disconnectBody" scope="parent">
              <template #server><code class="font-mono">{{ disconnectTarget.server_name || 'mcpproxy' }}</code></template>
              <template #path><code class="font-mono break-all" :title="disconnectTarget.config_path" data-test="connect-disconnect-path">{{ disconnectTarget.display_path || disconnectTarget.config_path }}</code></template>
            </i18n-t>{{ ' ' }}</p>
          <p class="text-sm text-base-content/70 mt-2">{{ ' ' }}{{ t('clients.connectList.disconnectBackupNote') }}{{ ' ' }}</p>
          <p class="text-sm text-base-content/70 mt-2" data-test="connect-disconnect-revokes">{{ ' ' }}{{ t('clients.connectList.disconnectRevokes') }}{{ ' ' }}</p>
          <div class="modal-action">
            <button class="btn btn-ghost btn-sm" data-test="connect-disconnect-cancel" @click="disconnectTarget = null">{{ t('common.actions.cancel') }}</button>
            <button
              class="btn btn-error btn-sm"
              data-test="connect-disconnect-confirm-button"
              :disabled="loading.clients[disconnectTarget.id]"
              @click="confirmDisconnect"
            >
              <span v-if="loading.clients[disconnectTarget.id]" class="loading loading-spinner loading-xs"></span>{{ ' ' }}{{ t('clients.connectList.disconnect') }}{{ ' ' }}</button>
          </div>
        </div>
      </div>
      <div v-if="bulkPreview.length" class="modal modal-open" data-test="connect-bulk-preview">
        <div class="modal-box max-w-xl">
          <h3 class="font-bold text-lg">{{ t('clients.connectList.bulkReviewTitle', { total: bulkPreview.length }) }}</h3>
          <p class="text-sm opacity-70 mt-2">{{ t('clients.connectList.bulkReviewIntro') }}</p>
          <div class="mt-3 flex flex-wrap items-end gap-3" data-test="connect-bulk-binding">
            <div class="form-control">
              <label class="label py-0" for="connect-bulk-profile"><span class="label-text text-xs font-medium">{{ t('clients.connectList.bulkProfileLabel') }}</span></label>
              <select id="connect-bulk-profile" v-model="bulkForm.profile" class="select select-bordered select-xs" data-test="connect-bulk-profile-select" @change="onBulkProfileChange">
                <option value="">{{ t('clients.connectList.allServers') }}</option>
                <option v-for="profile in profilesStore.profiles" :key="profile.name" :value="profile.name">{{ profile.title || profile.name }}</option>
              </select>
            </div>
            <label class="label cursor-pointer justify-start gap-2 py-0">
              <input v-model="bulkForm.locked" type="checkbox" role="switch" class="toggle toggle-xs" :disabled="!bulkForm.profile" :aria-label="t('clients.connectList.bulkLockAria')" data-test="connect-bulk-lock-switch" @change="onBulkLockChange" />
              <span class="label-text text-xs">{{ t('clients.connectList.locked') }}</span>
            </label>
          </div>
          <p v-if="bulkMgmtNotice" class="text-xs text-warning mt-2" data-test="connect-bulk-mgmt-notice">{{ t('clients.connectList.managementNotice') }}</p>
          <div class="mt-3 space-y-2 max-h-64 overflow-y-auto">
            <div v-for="entry in bulkPreview" :key="entry.id" class="rounded border border-base-300 p-2">
              <p class="text-sm font-medium">{{ entry.client.name }} <span v-if="entry.preview.entry_exists" class="text-warning">{{ t('clients.connectList.willReplace') }}</span></p>
              <!-- FR-032: the combined diff names every file it will write. -->
              <p
                class="text-xs font-mono opacity-70 break-all"
                :data-test="`connect-bulk-preview-path-${entry.id}`"
                :title="entry.preview.config_path"
              >{{ entry.preview.display_path || entry.preview.config_path }}</p>
              <code class="block text-xs whitespace-pre-wrap break-all opacity-70">{{ entry.preview.entry_text }}</code>
            </div>
          </div>
          <div class="modal-action">
            <button class="btn btn-ghost btn-sm" data-test="connect-bulk-preview-cancel" :disabled="bulkPreviewLoading" @click="bulkPreview = []">{{ t('common.actions.cancel') }}</button>
            <button class="btn btn-primary btn-sm" data-test="connect-bulk-preview-confirm" :disabled="bulkPreviewLoading" @click="connectAll">
              <span v-if="bulkPreviewLoading" class="loading loading-spinner loading-xs" />
              <span v-else>{{ t('clients.connectList.connectCount', { count: bulkPreview.length }, bulkPreview.length) }}</span>
            </button>
          </div>
        </div>
      </div>
    </div>
    <form v-if="!embedded" method="dialog" class="modal-backdrop" @click.prevent="close"><button>{{ t('clients.connectList.backdropClose') }}</button></form>
  </component>
</template>

<script setup lang="ts">
import UiIcon from '@/components/UiIcon.vue'
import type { UiIconName } from '@/utils/uiIcons'
import { ref, reactive, computed, nextTick, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import api from '@/services/api'
import { useSystemStore } from '@/stores/system'
import { useOnboardingStore } from '@/stores/onboarding'
import { useDialogOpen } from '@/composables/useDialogOpen'
import { useProfilesStore } from '@/stores/profiles'
import { useClientsStore } from '@/stores/clients'
import GuardRefusal from '@/components/GuardRefusal.vue'
import { describeError, isGuardRefusal } from '@/utils/profiles'
import type { ApiError } from '@/services/api'
import type { ClientStatus, AccessState, ConnectPreview, ConnectOptions } from '@/types'

interface Props {
  show: boolean
  embedded?: boolean
  // Spec 108-i I8: a client to focus on open (the Clients row's "Upgrade to
  // client credential" / "Reconnect" call to action): its preview opens at
  // once, so the profile picker is in front of the operator.
  focusClient?: string
  // Spec 134 FR-060: the Manage panel opens the list on one client WITHOUT starting
  // a preview: the row is scrolled into view and nothing is fetched or written.
  revealClient?: string
}

interface Emits {
  (e: 'close'): void
  (e: 'updated'): void
}

const props = defineProps<Props>()
const emit = defineEmits<Emits>()
const { dialogEl } = useDialogOpen(() => !props.embedded && props.show, () => close())
const systemStore = useSystemStore()
const onboarding = useOnboardingStore()
const profilesStore = useProfilesStore()
const clientsStore = useClientsStore()
const { t } = useI18n()

// Known only once GET /config answers; keyless is offered only for `false`.
const requireMcpAuth = ref<boolean | null>(null)
// `touched` is set once the operator changes a binding control. Until then the
// request carries no profile/mode/keyless at all, so a fresh connect is All
// servers and a reconnect keeps the credential's current binding (Spec 108-c2).
// `auth` is Spec 132's choice of how the client signs in; 'key' is today's connect.
interface ConnectForm { profile: string; locked: boolean; keyless: boolean; touched: boolean; auth: 'key' | 'oauth' }
const forms = reactive<Record<string, ConnectForm>>({})
const connectRefusal = ref<Record<string, ApiError>>({})
const bulkForm = reactive({ profile: '', locked: false, touched: false })

const clients = ref<ClientStatus[]>([])
const error = ref<string | null>(null)
const resultMessage = ref('')
const resultSuccess = ref(false)
const resultReloadHint = ref('')
// Spec 078 US2: backup path of the last successful connect/disconnect.
// string = timestamped backup created; null = success but no prior file to
// back up; undefined = no successful operation to report on.
const resultBackupPath = ref<string | null | undefined>(undefined)
const copiedBackup = ref(false)
// Spec 078 US2 / SC-005: per-client backup outcomes for Connect All. Every
// successful connect in the bulk run keeps its own entry (string = backup
// created; null = no prior file), so no client's backup path is overwritten
// by the next one. Empty when the last operation was a single connect.
const bulkBackups = ref<Array<{ id: string; name: string; backupPath: string | null; reloadHint: string }>>([])
const copiedBulkClient = ref<string | null>(null)
const loading = reactive({
  initial: false,
  clients: {} as Record<string, boolean>,
})
// Spec 075: per-client GET status results keyed by id. The stat-only listing
// reports access_state='unknown'; an explicit "Check access" (or a failed
// connect/disconnect) reads one config on demand and resolves it here. Because
// this GET actually read the file, it is authoritative over the listing.
const resolved = ref<Record<string, ClientStatus>>({})
const checking = reactive<Record<string, boolean>>({})
const copiedClient = ref<string | null>(null)
// Spec 078 US1: a fetched preview per client (the exact change a connect would
// make, no write yet). Present => the confirm/cancel panel is shown for that
// client. previewError holds a non-denial fetch failure (a denial resolves to
// the access-state banner instead).
const previews = ref<Record<string, ConnectPreview>>({})
const previewLoading = reactive<Record<string, boolean>>({})
const previewError = ref<Record<string, string>>({})
// Bulk writes use the same preview contract as a row. The complete set is
// fetched before the confirmation dialog appears, so Connect All cannot write
// one client while a later client's diff is still unknown.
const bulkPreview = ref<Array<{ id: string; client: ClientStatus; preview: ConnectPreview }>>([])
const bulkPreviewLoading = ref(false)
// Spec 078 US3: the connect performed last in THIS modal session, so a one-
// click Undo can revert it. preview is the confirmed preview snapshot (what
// was written), shown again in the undo panel before reverting (FR-009).
// null = no undoable connect (none yet, undone, disconnected, or bulk run).
const lastConnect = ref<{
  id: string
  serverName: string
  configPath: string
  backupPath: string | null
  preview?: ConnectPreview
} | null>(null)
const undoPanelOpen = ref(false)
const undoBusy = ref(false)

// MCP-2952: `GET /api/v1/connect` is stat-only (#706/MCP-2829) and reports
// connected=false for every client. Merge the content-resolved
// connected_client_ids (fetched on open via onboarding.fetchState) so already
// connected clients render Disconnect instead of a fresh Connect button.
// Derived (not mutated) so refreshes stay correct.
const mergedClients = computed<ClientStatus[]>(() => {
  const connectedIds = new Set(onboarding.connectedClientIds)
  return clients.value.map(c => {
    // A per-client GET (Check access / post-action resolve) read the config and
    // is authoritative — it supersedes the stat-only listing for this client.
    const override = resolved.value[c.id]
    if (override) {
      return { ...c, ...override }
    }
    return c.connected || !connectedIds.has(c.id) ? c : { ...c, connected: true }
  })
})

// Default to 'unknown' for the content-read-free listing (no eager read).
function accessState(client: ClientStatus): AccessState {
  return client.access_state ?? 'unknown'
}

function showTccNote(client: ClientStatus): boolean {
  return Boolean(client.supported && (client.exists || client.bridge) && !client.connected && !previews.value[client.id] &&
    /\/Library\/Application Support\//.test(client.config_path)
  )
}

const connectableClients = computed(() =>
  // Bridge clients (e.g. Claude Desktop) can be connected even without an
  // existing config file — Connect creates it. A client macOS has blocked
  // ('denied') is excluded: the write would fail with the same privacy error.
  // A row pointing at ANOTHER instance is excluded too: repointing someone
  // else's config is a deliberate per-row decision, not a bulk side effect.
  mergedClients.value.filter(
    c =>
      c.supported &&
      (c.exists || c.bridge) &&
      !c.connected &&
      accessState(c) !== 'denied'
  )
)

// Audit F18: a disabled primary must say what would enable it. The reasons are
// mutually exclusive in practice, so the most specific one wins.
const connectAllDisabledReason = computed(() => {
  const supported = mergedClients.value.filter(c => c.supported)
  if (supported.length === 0) return t('clients.connectList.disabledNoSupported')
  if (supported.every(c => c.connected)) return t('clients.connectList.disabledAllConnected')
  if (supported.some(c => accessState(c) === 'denied')) {
    return t('clients.connectList.disabledDenied')
  }
  return t('clients.connectList.disabledNotReady')
})

function endpointTitle(client: ClientStatus): string {
  if (client.endpoint_match === 'other') {
    return t('clients.connectList.endpointOther', { url: client.registered_url, proxy: client.proxy_url ?? t('clients.connectList.unknown') })
  }
  return t('clients.connectList.endpointRegistered', { url: client.registered_url })
}

function notFoundTitle(client: ClientStatus): string {
  const paths = client.checked_paths?.length ? client.checked_paths : [client.config_path]
  return t('clients.connectList.notFoundTitle', { paths: paths.join('\n') })
}

// --- Disconnect confirmation (audit F18) ---
const disconnectTarget = ref<ClientStatus | null>(null)

function askDisconnect(client: ClientStatus) {
  disconnectTarget.value = client
}

async function confirmDisconnect() {
  const target = disconnectTarget.value
  if (!target) return
  await disconnect(target.id)
  disconnectTarget.value = null
}

function clientIcon(client: ClientStatus): UiIconName {
  // Map client icons based on id/name
  const iconMap: Record<string, UiIconName> = {
    'claude-desktop': 'sparkles',
    'claude-code': 'bot',
    'cursor': 'pencil',
    'vscode': 'puzzle',
    'windsurf': 'signal',
    'opencode': 'bolt',
    'gemini': 'sparkles',
    'codex': 'cog',
    'zed': 'bolt',
    'cline': 'bot',
    'continue': 'arrowRight',
    'zcode': 'plug',
  }
  // client.icon is the id of the glyph to reuse (Copilot reuses VS Code's), never
  // a glyph itself: resolve it through the table rather than printing it.
  return iconMap[client.id] || (client.icon && iconMap[client.icon]) || 'wrench'
}

async function fetchClients() {
  loading.initial = true
  error.value = null

  try {
    const response = await api.getConnectStatus()
    if (response.success && response.data) {
      clients.value = Array.isArray(response.data) ? response.data : []
      // A fresh stat-only listing supersedes any earlier on-demand resolutions.
      resolved.value = {}
    } else {
      error.value = response.error || t('clients.connectList.loadFailed')
    }
  } catch (err) {
    error.value = err instanceof Error ? err.message : t('clients.connectList.apiFailed')
  } finally {
    loading.initial = false
  }
}

// Spec 108-i I15: the binding a connect asks for. A client that already holds a
// client credential starts from its current binding, so reconnecting it never
// silently resets it to All servers; anything else starts at All servers.
function initialForm(clientId: string): ConnectForm {
  const row = clientsStore.clients.find(c => c.id === clientId)
  const bound = row?.credential_state === 'client'
  return { profile: bound ? (row?.profile ?? '') : '', locked: bound ? row?.profile_mode === 'locked' : false, keyless: false, touched: false, auth: 'key' }
}

function formFor(clientId: string): ConnectForm {
  if (!forms[clientId]) forms[clientId] = initialForm(clientId)
  return forms[clientId]
}

type Intent = { profile?: string; mode?: 'locked' | 'switchable'; keyless?: boolean; auth?: 'oauth' }
function intentFor(clientId: string): Intent {
  const form = formFor(clientId)
  // A browser login carries no binding: the access is chosen on the consent page.
  if (form.auth === 'oauth') return { auth: 'oauth' }
  if (!form.touched) return {}
  if (form.keyless) return { keyless: true }
  return { profile: form.profile, mode: form.profile && form.locked ? 'locked' : 'switchable' }
}

// D5: the client gets no management tools unless its profile says so.
function showMgmtNotice(clientId: string): boolean {
  const form = formFor(clientId)
  if (form.keyless) return false
  return !form.profile || profilesStore.byName.get(form.profile)?.management_tools !== true
}
const bulkMgmtNotice = computed(() => !bulkForm.profile || profilesStore.byName.get(bulkForm.profile)?.management_tools !== true)

// Choosing a profile turns the Lock switch on (All servers can only be
// switchable), and the preview is fetched again for the new binding.
async function onProfileChange(clientId: string) {
  const form = formFor(clientId)
  form.touched = true
  form.locked = Boolean(form.profile)
  await refreshPreview(clientId)
}

function guardOf(clientId: string): ApiError | undefined {
  const err = connectRefusal.value[clientId]
  return err && isGuardRefusal(err) ? err : undefined
}
// Guard refusals of clients that have no preview panel open (a bulk connect).
const bulkRefusals = computed(() =>
  Object.keys(connectRefusal.value)
    .filter(id => !previews.value[id] && guardOf(id))
    .map(id => ({ id, name: clients.value.find(c => c.id === id)?.name || id, refusal: guardOf(id)! }))
)
function conflictOf(clientId: string): ApiError | undefined {
  const err = connectRefusal.value[clientId]
  return err?.conflicting_token ? err : undefined
}

function setRefusal(clientId: string, err: ApiError | null) {
  const next = { ...connectRefusal.value }
  if (err) next[clientId] = err
  else delete next[clientId]
  connectRefusal.value = next
}

// The preview is fetched with the intent only when there is one.
function fetchPreview(clientId: string, intent: Intent) {
  return Object.keys(intent).length ? api.getConnectPreview(clientId, intent) : api.getConnectPreview(clientId)
}

// Spec 132: the sign-in choice changes what would be written, so the preview and
// its precondition token are fetched again for it.
async function onAuthChange(clientId: string) {
  await refreshPreview(clientId)
}

// Lock and keyless toggles come through here; they are binding changes.
async function onBindingToggle(clientId: string) {
  formFor(clientId).touched = true
  await refreshPreview(clientId)
}

// One ticket per client: a slow preview for an older intent must not land over
// the newer one. `previewRefreshing` keeps Connect disabled while the intent on
// screen and the precondition token in hand disagree.
const previewTickets: Record<string, number> = {}
const previewRefreshing = ref<Record<string, boolean>>({})
// A re-fetch after a binding change failed: the token in hand belongs to an
// older intent, so Connect stays disabled until a fetch succeeds or Cancel.
const previewStale = ref<Record<string, boolean>>({})
function setStale(clientId: string, on: boolean) {
  previewStale.value = { ...previewStale.value, [clientId]: on }
}
function setRefreshing(clientId: string, on: boolean) {
  previewRefreshing.value = { ...previewRefreshing.value, [clientId]: on }
}

async function refreshPreview(clientId: string) {
  const ticket = (previewTickets[clientId] = (previewTickets[clientId] ?? 0) + 1)
  setRefusal(clientId, null)
  setRefreshing(clientId, true)
  try {
    const response = await fetchPreview(clientId, intentFor(clientId))
    if (ticket !== previewTickets[clientId]) return
    if (response.success && response.data) {
      previews.value = { ...previews.value, [clientId]: response.data }
      setStale(clientId, false)
      previewError.value = { ...previewError.value, [clientId]: '' }
    } else {
      setStale(clientId, true)
      previewError.value = { ...previewError.value, [clientId]: response.error || t('clients.connectList.refreshPreviewFailed') }
    }
  } catch (err) {
    if (ticket !== previewTickets[clientId]) return
    setStale(clientId, true)
    setRefusal(clientId, err as ApiError)
    previewError.value = { ...previewError.value, [clientId]: describeError(err, t('clients.connectList.refreshPreviewFailed')) }
  } finally {
    if (ticket === previewTickets[clientId]) setRefreshing(clientId, false)
  }
}

// Spec 078 US1: clicking the row's Connect fetches the preview first and shows
// the confirm/cancel panel — no file is written until the user confirms. A
// denied read (403) is surfaced as the access-state banner via checkAccess.
async function startConnect(clientId: string) {
  previewLoading[clientId] = true
  previewError.value = { ...previewError.value, [clientId]: '' }
  setRefusal(clientId, null)
  const ticket = (previewTickets[clientId] = (previewTickets[clientId] ?? 0) + 1)
  setRefreshing(clientId, false)
  setStale(clientId, false)
  // Restarting a row sends the form back to its defaults. A preview shown for
  // another sign-in choice (the browser) is dropped at once, because its token
  // binds that choice and the form no longer says so; a key preview stays up,
  // disabled, until the new one arrives (confirmConnect also refuses it).
  if (forms[clientId]?.auth === 'oauth') {
    const nextPreviews = { ...previews.value }
    delete nextPreviews[clientId]
    previews.value = nextPreviews
  }
  delete forms[clientId]
  // The row's current binding lives in the clients store; make sure it is there.
  if (!clientsStore.clients.some(c => c.id === clientId)) await clientsStore.refreshPresence()
  try {
    const response = await fetchPreview(clientId, intentFor(clientId))
    if (ticket !== previewTickets[clientId]) return
    if (response.success && response.data) {
      previews.value = { ...previews.value, [clientId]: response.data }
    } else {
      // The preview read may have been blocked by macOS App-Data — resolve the
      // access state so a denial renders the existing remediation banner.
      if (previews.value[clientId]) setStale(clientId, true)
      previewError.value = { ...previewError.value, [clientId]: response.error || t('clients.connectList.loadPreviewFailed') }
      void checkAccess(clientId)
    }
  } catch (err) {
    if (ticket !== previewTickets[clientId]) return
    if (previews.value[clientId]) setStale(clientId, true)
    previewError.value = { ...previewError.value, [clientId]: describeError(err, t('clients.connectList.loadPreviewFailed')) }
    void checkAccess(clientId)
  } finally {
    previewLoading[clientId] = false
  }
}

// Cancel dismisses the preview WITHOUT writing anything (Spec 078 US1).
function cancelPreview(clientId: string) {
  // Invalidate any preview still in flight and drop its refusal (the bulk path
  // never goes through here).
  previewTickets[clientId] = (previewTickets[clientId] ?? 0) + 1
  setRefreshing(clientId, false)
  setStale(clientId, false)
  setRefusal(clientId, null)
  const next = { ...previews.value }
  delete next[clientId]
  previews.value = next
  // Dismissing also drops a failed re-fetch's message.
  const nextErr = { ...previewError.value }
  delete nextErr[clientId]
  previewError.value = nextErr
}

function clearPreview(clientId: string) {
  cancelPreview(clientId)
}

// Confirm proceeds with the connect. If an entry already exists, confirming
// implies force=true (the user saw the overwrite warning in the preview).
async function confirmConnect(clientId: string) {
  const preview = previews.value[clientId]
  // Only a settled preview for the choice on screen may be written: never one
  // that is being replaced, failed to refresh, or was fetched for another
  // sign-in choice (its token binds that choice).
  if (!preview || previewLoading[clientId] || previewRefreshing.value[clientId] || previewStale.value[clientId]) return
  if ((preview.auth === 'oauth') !== (formFor(clientId).auth === 'oauth')) return
  const force = preview?.entry_exists === true
  bulkBackups.value = []
  copiedBulkClient.value = null
  const outcome = await connect(clientId, force, { intent: { ...intentFor(clientId), precondition_token: preview?.precondition_token } })
  // Spec 078 US3: a successful single connect becomes undoable in this session.
  if (outcome.ok) {
    lastConnect.value = {
      id: clientId,
      serverName: 'mcpproxy',
      configPath: outcome.configPath,
      backupPath: outcome.backupPath,
      preview,
    }
    undoPanelOpen.value = false
  }
  // A refused connect keeps its panel open so the refusal (and its fix buttons)
  // stays next to the profile choice; a success closes it.
  if (outcome.ok) clearPreview(clientId)
}

// After a successful write the stat-only listing still reports connected=false
// (#706), so re-fetch the content-resolved onboarding state — otherwise rows
// keep "Review & connect" and the footer keeps counting connected clients.
// Only the rewritten client's on-demand resolution is stale; other clients'
// files are untouched, so their verified endpoint lines survive the refetch.
async function refreshAfterWrite(clientId: string) {
  const kept = { ...resolved.value }
  delete kept[clientId]
  await fetchClients()
  // fetchClients() only clears `resolved` on success; on failure it leaves the
  // pre-write override in place, which would resurrect the stale entry we
  // just deleted from `kept`. Drop it unconditionally -- a caller that still
  // wants a fresh resolution (e.g. connect()'s verify step) fetches it after
  // this returns.
  const merged = { ...kept, ...resolved.value }
  delete merged[clientId]
  resolved.value = merged
  await onboarding.fetchState()
  emit('updated')
}

// Returns the outcome so connectAll can accumulate per-client backup results
// (ok=true with backupPath string = backup created; null = no prior file).
// verify=false lets connectAll defer the endpoint check until every write is
// done: each connect's fetchClients() clears earlier resolutions.
async function connect(
  clientId: string,
  force = false,
  { verify = true, intent = {} }: { verify?: boolean; intent?: ConnectOptions } = {}
): Promise<{ ok: boolean; backupPath: string | null; configPath: string; reloadHint: string }> {
  loading.clients[clientId] = true
  resultMessage.value = ''
  resultReloadHint.value = ''
  resultBackupPath.value = undefined
  copiedBackup.value = false
  lastConnect.value = null
  undoPanelOpen.value = false

  try {
    // A fourth argument only when the request carries something beyond the default.
    const extra = Object.fromEntries(Object.entries(intent).filter(([, value]) => value !== undefined)) as ConnectOptions
    const response = Object.keys(extra).length
      ? await api.connectClient(clientId, 'mcpproxy', force, extra)
      : await api.connectClient(clientId, 'mcpproxy', force)
    if (response.success && response.data) {
      resultMessage.value = response.data.message || t('clients.connectList.connectedTo', { clientId })
      resultSuccess.value = true
      resultReloadHint.value = response.data.reload_hint || ''
      // A stale refusal from an earlier attempt no longer applies.
      setRefusal(clientId, null)
      // Empty/absent backup_path on success means no prior file existed.
      const backupPath = response.data.backup_path || null
      resultBackupPath.value = backupPath
      await refreshAfterWrite(clientId)
      // Confirm which endpoint the client now names. The config was just
      // written as a direct result of this click, so the read stays tied to an
      // explicit user action (Spec 075).
      if (verify) void checkAccess(clientId)
      systemStore.addToast({
        type: 'success',
        title: t('clients.connectList.toastConnectedTitle'),
        message: t('clients.connectList.toastConnectedMessage', { clientId }),
      })
      return { ok: true, backupPath, configPath: response.data.config_path, reloadHint: response.data.reload_hint || '' }
    }
    resultMessage.value = response.error || t('clients.connectList.connectFailed')
    resultSuccess.value = false
    // The write may have failed because macOS blocked the config. Resolve the
    // access state in-band so a denial surfaces as the actionable banner.
    void checkAccess(clientId)
  } catch (err) {
    resultMessage.value = err instanceof Error ? err.message : t('clients.connectList.unknownError')
    resultSuccess.value = false
    // A guard refusal or a token-name conflict is shown under the preview.
    const refused = err as ApiError
    if (refused?.conflicting_token || isGuardRefusal(refused)) setRefusal(clientId, refused)
    void checkAccess(clientId)
  } finally {
    loading.clients[clientId] = false
  }
  return { ok: false, backupPath: null, configPath: '', reloadHint: '' }
}

// Spec 078 US3: revert the last connect performed in this modal session. The
// backend refuses (409) when the config changed since the connect — surfaced
// honestly as the error message; it never clobbers later edits.
async function confirmUndo() {
  const target = lastConnect.value
  if (!target) return
  undoBusy.value = true
  try {
    const response = await api.undoConnectClient(target.id, target.serverName, target.backupPath)
    if (response.success && response.data) {
      resultMessage.value = response.data.message || t('clients.connectList.revertedConnect', { clientId: target.id })
      resultSuccess.value = true
      resultReloadHint.value = ''
      resultBackupPath.value = undefined
      lastConnect.value = null
      undoPanelOpen.value = false
      await refreshAfterWrite(target.id)
      systemStore.addToast({
        type: 'info',
        title: t('clients.connectList.toastUndoneTitle'),
        message: t('clients.connectList.toastUndoneMessage', { clientId: target.id }),
      })
    } else {
      resultMessage.value = response.error || t('clients.connectList.undoFailed')
      resultSuccess.value = false
      undoPanelOpen.value = false
    }
  } catch (err) {
    resultMessage.value = err instanceof Error ? err.message : t('clients.connectList.unknownError')
    resultSuccess.value = false
    undoPanelOpen.value = false
  } finally {
    undoBusy.value = false
  }
}

async function disconnect(clientId: string) {
  loading.clients[clientId] = true
  resultMessage.value = ''
  resultReloadHint.value = ''
  resultBackupPath.value = undefined
  copiedBackup.value = false
  bulkBackups.value = []
  copiedBulkClient.value = null
  // A disconnect supersedes any pending session undo (the entry is gone).
  lastConnect.value = null
  undoPanelOpen.value = false

  try {
    const client = clients.value.find(c => c.id === clientId)
    const response = await api.disconnectClient(clientId, client?.server_name || 'mcpproxy')
    if (response.success && response.data) {
      const revokeError = response.data.credential_revoke_error
      resultMessage.value = response.data.message || t('clients.connectList.disconnectedFrom', { clientId })
      if (revokeError) {
        // The entry is gone but the credential is still live: say so, with the retry.
        resultMessage.value += t('clients.connectList.revokeFailedSuffix', { error: revokeError, clientId })
      }
      resultSuccess.value = !revokeError
      resultBackupPath.value = response.data.backup_path || null
      resultReloadHint.value = response.data.reload_hint || ''
      await refreshAfterWrite(clientId)
      systemStore.addToast(revokeError
        ? {
            type: 'warning',
            title: t('clients.connectList.toastRevokeTitle'),
            message: t('clients.connectList.toastRevokeMessage', { clientId }),
          }
        : {
            type: 'info',
            title: t('clients.connectList.toastDisconnectedTitle'),
            message: t('clients.connectList.toastDisconnectedMessage', { clientId }),
          })
    } else {
      resultMessage.value = response.error || t('clients.connectList.disconnectFailed')
      resultSuccess.value = false
      void checkAccess(clientId)
    }
  } catch (err) {
    resultMessage.value = err instanceof Error ? err.message : t('clients.connectList.unknownError')
    resultSuccess.value = false
    void checkAccess(clientId)
  } finally {
    loading.clients[clientId] = false
  }
}

// Spec 075 US1/US2: read one client's config on demand to resolve its
// access_state (accessible/absent/denied/malformed) and remediation. This is
// the only Connect call that opens a config file, so it is the sole legitimate
// macOS App-Data privacy-prompt site — always tied to an explicit user action.
async function checkAccess(clientId: string) {
  checking[clientId] = true
  try {
    const response = await api.getConnectClientStatus(clientId)
    if (response.success && response.data) {
      resolved.value = { ...resolved.value, [clientId]: response.data }
    }
  } catch {
    // Best-effort: leave the client's state as-is (unknown) on failure.
  } finally {
    checking[clientId] = false
  }
}

// isMacDenial says whether a denied client's fix is the macOS App-Data one. The
// core writes the tccutil reset command into that remediation and nowhere else
// (elsewhere a denial is a locked file or a mode bit, with a generic fix), so
// the text decides. A listing row whose stat was denied carries no text; there
// the browser's host stands in for the core's (#2194).
function isMacDenial(client: ClientStatus): boolean {
  if (client.remediation) return client.remediation.includes('tccutil')
  return typeof navigator !== 'undefined' && /Mac/.test(navigator.platform)
}

// Fallback remediation if the backend omitted the text (defensive; a per-client
// read always populates `remediation` on a denial, the stat-only listing
// cannot). Mirrors connect/access.go for the host platform.
function defaultRemediation(client: ClientStatus): string {
  if (!isMacDenial(client)) {
    return t('clients.connectList.remediationDenied', { name: client.name })
  }
  return t('clients.connectList.remediation', { name: client.name })
}

// Extract the exact `tccutil reset …` command from the remediation text so the
// user can paste it directly into a terminal.
function tccutilCommand(client: ClientStatus): string {
  const text = client.remediation || defaultRemediation(client)
  const line = text.split('\n').find(l => l.includes('tccutil reset'))
  // Strip a leading "or run: " prefix if present.
  return (line ?? 'tccutil reset SystemPolicyAppData com.smartmcpproxy.mcpproxy')
    .replace(/^.*?(tccutil reset)/, '$1')
    .trim()
}

async function copyTccutil(client: ClientStatus) {
  const cmd = tccutilCommand(client)
  try {
    await navigator.clipboard.writeText(cmd)
    copiedClient.value = client.id
    setTimeout(() => {
      if (copiedClient.value === client.id) copiedClient.value = null
    }, 2000)
  } catch {
    // Clipboard unavailable (e.g. insecure context): surface the command so the
    // user can copy it manually.
    resultMessage.value = cmd
    resultSuccess.value = false
  }
}

// Spec 078 US2: one-click copy of the backup path (same clipboard pattern as
// copyTccutil above).
async function copyBackupPath() {
  if (!resultBackupPath.value) return
  try {
    await navigator.clipboard.writeText(resultBackupPath.value)
    copiedBackup.value = true
    setTimeout(() => {
      copiedBackup.value = false
    }, 2000)
  } catch {
    // Clipboard unavailable (e.g. insecure context): the full path is already
    // rendered, so the user can select and copy it manually.
  }
}

// Spec 078 US2 / SC-005: Connect All accumulates every successful client's
// backup outcome instead of letting each connect() overwrite the previous
// client's backup path.
async function prepareConnectAll() {
  const targets = [...connectableClients.value]
  bulkPreviewLoading.value = true
  try {
    const responses = await Promise.all(targets.map(async client => ({
      client,
      response: await fetchPreview(client.id, bulkIntent()),
    })))
    const failed = responses.find(({ response }) => !response.success || !response.data)
    if (failed) {
      resultMessage.value = failed.response.error || t('clients.connectList.previewClientFailed', { name: failed.client.name })
      resultSuccess.value = false
      return
    }
    bulkPreview.value = responses.map(({ client, response }) => ({ id: client.id, client, preview: response.data! }))
  } catch (err) {
    resultMessage.value = err instanceof Error ? err.message : t('clients.connectList.previewChangesFailed')
    resultSuccess.value = false
  } finally {
    bulkPreviewLoading.value = false
  }
}

// The bulk path gives every selected client the same binding.
function bulkIntent(): Intent {
  if (!bulkForm.touched) return {}
  return { profile: bulkForm.profile, mode: bulkForm.profile && bulkForm.locked ? 'locked' : 'switchable' }
}
function onBulkProfileChange() {
  bulkForm.touched = true
  bulkForm.locked = Boolean(bulkForm.profile)
  void refreshBulkPreview()
}
function onBulkLockChange() {
  bulkForm.touched = true
  void refreshBulkPreview()
}
async function refreshBulkPreview() {
  bulkPreviewLoading.value = true
  try {
    const responses = await Promise.all(bulkPreview.value.map(async entry => ({ entry, response: await fetchPreview(entry.id, bulkIntent()) })))
    bulkPreview.value = responses.map(({ entry, response }) => (response.success && response.data ? { ...entry, preview: response.data } : entry))
  } catch (err) {
    resultMessage.value = describeError(err, t('clients.connectList.previewChangesFailed'))
    resultSuccess.value = false
  } finally {
    bulkPreviewLoading.value = false
  }
}

async function connectAll() {
  const planned = [...bulkPreview.value]
  if (!planned.length) return
  bulkPreview.value = []
  bulkBackups.value = []
  copiedBulkClient.value = null
  for (const { client } of planned) setRefusal(client.id, null)
  // Snapshot: connect() refetches the client list mid-loop, which mutates the
  // connectableClients computed while we iterate it.
  const collected: Array<{ id: string; name: string; backupPath: string | null; reloadHint: string }> = []
  for (const { client, preview } of planned) {
    const outcome = await connect(client.id, preview.entry_exists === true, { verify: false, intent: { ...bulkIntent(), precondition_token: preview.precondition_token } })
    if (outcome.ok) {
      collected.push({ id: client.id, name: client.name, backupPath: outcome.backupPath, reloadHint: outcome.reloadHint })
    }
  }
  if (collected.length > 0) {
    bulkBackups.value = collected
    // The bulk rows carry per-client hints; suppress the last connect's
    // single-result hint to avoid showing a misleading duplicate.
    resultReloadHint.value = ''
    // The per-client list is authoritative for a bulk run; suppress the
    // single-result line that would otherwise repeat only the last backup.
    resultBackupPath.value = undefined
  }
  // Endpoint verification is best-effort polish on top of the summary above --
  // don't let a slow or stalled check (these are content reads, no timeout on
  // the API client) delay showing the backup results the user is waiting on.
  await Promise.all(collected.map(c => checkAccess(c.id)))
}

// Per-row copy for the Connect All backup list.
async function copyBulkBackupPath(entry: { id: string; backupPath: string | null }) {
  if (!entry.backupPath) return
  try {
    await navigator.clipboard.writeText(entry.backupPath)
    copiedBulkClient.value = entry.id
    setTimeout(() => {
      if (copiedBulkClient.value === entry.id) copiedBulkClient.value = null
    }, 2000)
  } catch {
    // Clipboard unavailable (e.g. insecure context): the full path is already
    // rendered, so the user can select and copy it manually.
  }
}

function close() {
  resultMessage.value = ''
  resultReloadHint.value = ''
  resultBackupPath.value = undefined
  copiedBackup.value = false
  bulkBackups.value = []
  copiedBulkClient.value = null
  previews.value = {}
  previewError.value = {}
  bulkPreview.value = []
  lastConnect.value = null
  undoPanelOpen.value = false
  // Review round 2, finding 3: this also fires on a native Escape/backdrop
  // dismiss (it's useDialogOpen's onClose), which can happen while the
  // "Disconnect X?" confirm sub-panel is open. Without resetting it, the
  // stale confirm panel reappears for a client the user may no longer
  // intend to touch the next time the modal opens.
  disconnectTarget.value = null
  emit('close')
}

// Fetch client list when modal opens. Also refresh the onboarding state so
// connected_client_ids is current — this is the wizard-scoped, #706-safe path
// that already content-resolves connections (MCP-2952).
async function loadRequireMcpAuth() {
  try {
    const response = await api.getConfig()
    if (response.success && response.data) requireMcpAuth.value = !!(response.data.config ?? {}).require_mcp_auth
  } catch {
    requireMcpAuth.value = null
  }
}

async function openSequence() {
  await fetchClients()
  const reveal = props.revealClient
  if (reveal && !props.focusClient && clients.value.some(c => c.id === reveal)) {
    void nextTick(() => {
      // This list's own row (the header's Connect dialog may hold a hidden copy), with focus on its first control.
      const row = (dialogEl.value as HTMLElement | null)?.querySelector(`[data-test="client-row-${reveal}"]`)
      row?.scrollIntoView?.({ block: 'center' })
      row?.querySelector<HTMLElement>('button:not([disabled])')?.focus()
    })
    return
  }
  const id = props.focusClient
  if (!id || !clients.value.some(c => c.id === id)) return
  await startConnect(id)
  // Bring the row into view once its preview has rendered.
  void nextTick(() => document.querySelector(`[data-test="client-row-${id}"]`)?.scrollIntoView?.({ block: 'center' }))
}

watch(() => props.show, (newVal) => {
  if (newVal) {
    void openSequence()
    void onboarding.fetchState()
    if (!profilesStore.loaded) void profilesStore.fetchProfiles()
    void loadRequireMcpAuth()
    resultMessage.value = ''
    resultReloadHint.value = ''
    resultBackupPath.value = undefined
    copiedBackup.value = false
    bulkBackups.value = []
    copiedBulkClient.value = null
    previews.value = {}
    previewError.value = {}
    connectRefusal.value = {}
    // Invalidate any preview fetch still in flight from the previous open.
    for (const id of Object.keys(previewTickets)) previewTickets[id] += 1
    previewRefreshing.value = {}
    previewStale.value = {}
    for (const id of Object.keys(forms)) delete forms[id]
    Object.assign(bulkForm, { profile: '', locked: false, touched: false })
    lastConnect.value = null
    undoPanelOpen.value = false
  }
}, { immediate: true })
</script>
