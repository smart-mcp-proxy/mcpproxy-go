<template>
  <!-- Spec 109 FR-052/FR-053, Spec 134 FR-011: one header online indicator -
       "● 2 of 4 online". Online means the ONE usable predicate (health.usable),
       so a connected-but-quarantined server does not count; this never reads
       /status upstream_stats.connected_servers. When servers wait for review
       the online part says so ("● 0 online · 4 awaiting review"), and before
       the first server list it reads "Loading servers…". Below 1100px it
       collapses to "● 2/4"; the title carries the full text. The usable-tool
       count and routing mode live on Home (PR 4). Links to Servers. Rendered
       for admin/personal principals only (Spec 107 FR-041). -->
  <router-link
    to="/servers"
    class="flex items-center gap-1.5 sm:gap-2 px-2 sm:px-3 py-2 min-h-11 sm:min-h-0 bg-base-200 rounded text-sm whitespace-nowrap shrink-0 hover:bg-base-300 transition-colors"
    :aria-label="ariaLabel"
    :title="fullText"
    data-test="header-status-pill"
  >
    <span :class="['w-2 h-2 rounded-full shrink-0', dotClass]" data-test="header-status-dot" aria-hidden="true" />
    <span class="font-medium tabular-nums min-[1100px]:hidden" data-test="header-status-compact">{{ compactText }}</span>
    <span class="hidden min-[1100px]:inline" data-test="header-status-full">
      <span v-if="stateKind !== 'ok'" class="font-medium" data-test="header-status-state">{{ fullText }}</span>
      <template v-else>
        <span class="font-medium" data-test="header-status-online">{{ onlineText }}</span>
        <template v-if="awaiting > 0">
          <span class="text-base-content/50"> · </span>
          <span data-test="header-status-awaiting">{{ t('misc.headerStatus.awaitingReview', { count: awaiting }) }}</span>
          <span v-if="offline > 0" class="max-[1279px]:hidden" data-test="header-status-offline-group">
            <span class="text-base-content/50"> · </span>
            <span data-test="header-status-offline">{{ t('misc.headerStatus.offline', { offline }) }}</span>
          </span>
        </template>
      </template>
    </span>
  </router-link>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { useServersStore } from '@/stores/servers'
import { useSystemStore } from '@/stores/system'
import { isOnline } from '@/utils/fleetCounts'
import type { Server } from '@/types'

const { t } = useI18n()
const serversStore = useServersStore()
const systemStore = useSystemStore()

// Awaiting review is the same "waiting for review" the Home attention list
// shows: admin_state quarantined (a disabled+quarantined row is admin_state
// disabled, so it is not counted). An old core falls back to quarantined+enabled.
function isAwaiting(server: Server): boolean {
  return server.health ? server.health.admin_state === 'quarantined' : server.quarantined && server.enabled
}

function isEnabled(server: Server): boolean {
  return server.health ? server.health.admin_state !== 'disabled' : server.enabled
}

const online = computed(() => serversStore.servers.filter(isOnline).length)
const total = computed(() => serversStore.servers.length)
const awaiting = computed(() => serversStore.servers.filter(s => !isOnline(s) && isAwaiting(s)).length)
// Offline: enabled and neither usable nor waiting for review (connecting,
// error, sign-in, secret, config). Disabled rows are in no bucket.
const offline = computed(() => serversStore.servers.filter(s => isEnabled(s) && !isOnline(s) && !isAwaiting(s)).length)

// Before the first server list lands the counts are unknown, not zero: print
// that instead of "0 of 0 online". If that first load failed, say so.
const stateKind = computed<'loading' | 'error' | 'ok'>(() => {
  if (serversStore.loaded) return 'ok'
  return serversStore.loading.error ? 'error' : 'loading'
})

const onlineText = computed(() => (awaiting.value > 0
  ? t('misc.headerStatus.online', { online: online.value })
  : t('misc.headerStatus.onlineOfTotal', { online: online.value, total: total.value })))

const fullText = computed(() => {
  if (stateKind.value === 'loading') return t('misc.headerStatus.loadingServers')
  if (stateKind.value === 'error') return t('misc.headerStatus.serversUnavailable')
  const parts = [onlineText.value]
  if (awaiting.value > 0) {
    parts.push(t('misc.headerStatus.awaitingReview', { count: awaiting.value }))
    if (offline.value > 0) parts.push(t('misc.headerStatus.offline', { offline: offline.value }))
  }
  return parts.join(' · ')
})

const compactText = computed(() => {
  if (stateKind.value === 'loading') return '…'
  if (stateKind.value === 'error') return '!'
  return `${online.value}/${total.value}`
})

const dotClass = computed(() => {
  if (!systemStore.isRunning) return 'bg-error'
  if (stateKind.value === 'error') return 'bg-error'
  if (stateKind.value === 'loading' || total.value === 0) return 'bg-base-content/30'
  if (online.value === total.value) return 'bg-success'
  // Only reviews pending: informational, not a fault.
  if (awaiting.value > 0 && offline.value === 0) return 'bg-info'
  return 'bg-warning'
})

const ariaLabel = computed(() => {
  if (stateKind.value === 'loading') return t('misc.headerStatus.loadingServerStatus')
  if (stateKind.value === 'error') return t('misc.headerStatus.serversUnavailable')
  const parts = [t('misc.headerStatus.ariaOnline', {
    online: online.value,
    servers: t('misc.headerStatus.serverCount', { count: total.value }),
  })]
  if (awaiting.value > 0) {
    parts.push(t('misc.headerStatus.awaitingReview', { count: awaiting.value }))
    if (offline.value > 0) parts.push(t('misc.headerStatus.offline', { offline: offline.value }))
  }
  return parts.join(', ')
})
</script>
