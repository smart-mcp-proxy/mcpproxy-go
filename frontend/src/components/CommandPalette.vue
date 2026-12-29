<template>
  <!-- Spec 109 FR-054: the command palette. Cmd/Ctrl+K or "/" opens it, and
       so does the header search button (never focus or Tab, Spec 134 FR-013). One <dialog> driven through
       useDialogOpen (showModal → top layer, FR-055). -->
  <dialog
    ref="dialogEl"
    class="modal items-start"
    data-test="command-palette"
    :aria-label="t('misc.commandPalette.ariaLabel')"
  >
    <div class="modal-box p-0 w-full max-w-xl mt-[10vh] overflow-hidden">
      <div class="flex items-center gap-2 px-4 py-3 border-b border-base-300">
        <svg class="w-5 h-5 shrink-0 text-base-content/50" fill="none" stroke="currentColor" viewBox="0 0 24 24" aria-hidden="true">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M21 21l-6-6m2-5a7 7 0 11-14 0 7 7 0 0114 0z" />
        </svg>
        <input
          ref="inputEl"
          v-model="query"
          type="text"
          role="combobox"
          aria-expanded="true"
          aria-autocomplete="list"
          :aria-label="t('misc.commandPalette.searchAria')"
          :aria-controls="listboxId"
          :aria-activedescendant="activeId"
          autocomplete="off"
          spellcheck="false"
          class="grow min-w-0 bg-transparent outline-none text-base"
          :placeholder="t('misc.commandPalette.searchPlaceholder')"
          data-test="palette-input"
          @keydown="onInputKeydown"
        />
        <kbd class="kbd kbd-sm shrink-0">Esc</kbd>
      </div>
      <ul :id="listboxId" role="listbox" :aria-label="t('misc.commandPalette.results')" class="max-h-[60vh] overflow-y-auto py-1">
        <template v-for="section in sections" :key="section.id">
          <li
            role="presentation"
            class="px-4 pt-3 pb-1 text-xs font-semibold uppercase tracking-[0.12em] text-base-content/40"
            :data-test="`palette-section-${section.id}`"
          >
            {{ section.label }}
          </li>
          <li
            v-for="(row, n) in section.rows"
            :id="rowId(row.index)"
            :key="row.key"
            role="option"
            :aria-selected="row.index === activeIndex ? 'true' : 'false'"
            class="flex items-center justify-between gap-3 px-4 py-2 cursor-pointer text-sm"
            :class="row.index === activeIndex ? 'bg-primary/10' : 'hover:bg-base-200'"
            :data-test="`palette-row-${section.id}-${n}`"
            @mousemove="activeKey = row.key"
            @click="activate(row)"
          >
            <span class="truncate">{{ row.label }}</span>
            <span v-if="row.hint" class="shrink-0 text-xs text-base-content/50 truncate max-w-[45%]">{{ row.hint }}</span>
          </li>
        </template>
        <li v-if="!sections.length" role="presentation" class="px-4 py-6 text-sm text-center text-base-content/60">
          {{ t('misc.commandPalette.noMatches') }}
        </li>
      </ul>
    </div>
    <form method="dialog" class="modal-backdrop"><button :aria-label="t('common.actions.close')" tabindex="-1">{{ t('misc.commandPalette.close') }}</button></form>
  </dialog>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRouter, type RouteLocationRaw } from 'vue-router'
import { useI18n } from 'vue-i18n'
import api from '@/services/api'
import { useAuthStore } from '@/stores/auth'
import { useServersStore } from '@/stores/servers'
import { useProfilesStore } from '@/stores/profiles'
import { useDialogOpen } from '@/composables/useDialogOpen'
import { allCatalogFields, SERVER_EDITION_FIELDS } from '@/views/settings/fields'
import { profileEditorLink } from '@/utils/profileRoute'
import { clientLink, tokenLink } from '@/utils/scopeLinks'
import {
  CONNECT_CLIENT_EVENT,
  PALETTE_ACTIONS,
  SIDEBAR_FOOTER,
  SIDEBAR_GROUPS,
  SIDEBAR_HOME,
  SIDEBAR_SETTINGS,
  TEAMS_ADMIN_MENU,
  TEAMS_USER_MENU,
  type NavItem,
} from '@/navigation/navModel'

type SectionId = 'search' | 'pages' | 'actions' | 'servers' | 'tools' | 'profiles' | 'clients' | 'tokens' | 'settings'

interface Row {
  key: string
  label: string
  hint?: string
  /** Position across all sections; drives arrow keys and aria-activedescendant. */
  index: number
  run: () => void
}
interface Section {
  id: SectionId
  label: string
  rows: Row[]
}
interface ToolRow {
  name: string
  server: string
}
interface ClientRow {
  id: string
  name: string
}

const SEARCH_DEBOUNCE_MS = 150
const RESULT_LIMIT = 8

const open = defineModel<boolean>('open', { default: false })
const { t } = useI18n()
const router = useRouter()
const authStore = useAuthStore()
const serversStore = useServersStore()
const profilesStore = useProfilesStore()

const query = ref('')
// The highlighted row is tracked by its stable key, not its position: tool
// results land asynchronously and insert rows before later sections, which
// would shift a numeric index under the user. null means the first row.
const activeKey = ref<string | null>(null)
const toolRows = ref<ToolRow[]>([])
const clientRows = ref<ClientRow[]>([])
const tokenNames = ref<string[]>([])
const inputEl = ref<HTMLInputElement | null>(null)
const listboxId = `palette-listbox-${Math.random().toString(36).slice(2, 8)}`

const { dialogEl } = useDialogOpen(() => open.value, () => { open.value = false })

// A tenant has no admin doors (Spec 107 FR-041): only their own pages, and
// free text still goes to /tools, which is in the tenant menu.
const isTenant = computed(() => authStore.principalKind === 'tenant')
const text = computed(() => query.value.trim())
const needle = computed(() => text.value.toLowerCase())

function hasRoutePath(path: string | undefined): boolean {
  return !path || router.getRoutes().some((r) => r.path === path)
}

function matches(label: string): boolean {
  return !needle.value || label.toLowerCase().includes(needle.value)
}

function go(to: RouteLocationRaw) {
  void router.push(to)
}

interface RowSpec { key: string; label: string; hint?: string; run: () => void }

const pageSpecs = computed<RowSpec[]>(() => {
  const external = (item: NavItem) => () => window.open(item.path, '_blank', 'noopener,noreferrer')
  let specs: RowSpec[]
  if (isTenant.value) {
    specs = TEAMS_USER_MENU.map((p) => ({ key: `page:${p.path}`, label: p.name, run: () => go(p.path) }))
  } else if (authStore.isTeamsEdition) {
    specs = [...TEAMS_USER_MENU, ...TEAMS_ADMIN_MENU].map((p) => ({ key: `page:${p.path}`, label: p.name, run: () => go(p.path) }))
  } else {
    const items = [SIDEBAR_HOME, ...SIDEBAR_GROUPS.flatMap((g) => g.items), SIDEBAR_SETTINGS, ...SIDEBAR_FOOTER]
    specs = items
      .filter((item) => hasRoutePath(item.requiresRoutePath))
      .map((item) => ({ key: `page:${item.id}`, label: item.label, run: item.external ? external(item) : () => go(item.path) }))
  }
  return specs.filter((s) => matches(s.label))
})

const actionSpecs = computed<RowSpec[]>(() => {
  if (isTenant.value) return []
  return PALETTE_ACTIONS
    // The server edition has no Clients hub: it can only add a personal server.
    .filter((a) => !authStore.isTeamsEdition || a.id === 'add-server')
    .filter((a) => hasRoutePath(a.requiresRoutePath) && matches(a.label))
    .map((a) => ({
      key: `action:${a.id}`,
      label: a.label,
      run: a.opens === 'connect-client'
        ? () => window.dispatchEvent(new CustomEvent(CONNECT_CLIENT_EVENT))
        : () => go(a.to!),
    }))
})

const serverSpecs = computed<RowSpec[]>(() => {
  if (isTenant.value) return []
  return serversStore.servers
    .filter((s) => matches(s.name))
    .slice(0, RESULT_LIMIT)
    .map((s) => ({ key: `server:${s.name}`, label: s.name, hint: t('misc.commandPalette.hintServer'), run: () => go(`/servers/${encodeURIComponent(s.name)}`) }))
})

const serverEditionKeys = new Set(SERVER_EDITION_FIELDS.map((f) => f.key))
const settingSpecs = computed<RowSpec[]>(() => {
  if (isTenant.value || !needle.value) return []
  return allCatalogFields()
    .filter((f) => authStore.isTeamsEdition || !serverEditionKeys.has(f.key))
    .filter((f) => f.label.toLowerCase().includes(needle.value) || f.key.toLowerCase().includes(needle.value))
    .slice(0, RESULT_LIMIT)
    .map((f) => ({ key: `setting:${f.key}`, label: f.label, hint: f.key, run: () => go({ path: '/settings', query: { focus: f.key } }) }))
})

const toolSpecs = computed<RowSpec[]>(() =>
  isTenant.value
    ? []
    : toolRows.value.map((t) => ({
        key: `tool:${t.server}:${t.name}`,
        label: t.name,
        hint: t.server,
        run: () => go({ path: '/tools', query: { server: t.server, q: t.name } }),
      })),
)

// Profiles, clients and agent tokens (needle-only, like settings). A tenant and
// the server edition have no Clients hub, so none of the three exist there.
const hasDirectory = computed(() => !isTenant.value && !authStore.isTeamsEdition)

const profileSpecs = computed<RowSpec[]>(() => {
  if (!hasDirectory.value || !needle.value || !hasRoutePath('/profiles')) return []
  return profilesStore.profiles
    .filter((p) => matches(p.title || p.name) || matches(p.name))
    .slice(0, RESULT_LIMIT)
    .map((p) => ({ key: `profile:${p.name}`, label: p.title || p.name, hint: t('misc.commandPalette.hintProfile', { name: p.name }), run: () => go(profileEditorLink(p.name)) }))
})

const clientSpecs = computed<RowSpec[]>(() => {
  if (!hasDirectory.value || !needle.value || !hasRoutePath('/clients')) return []
  return clientRows.value
    .filter((c) => matches(c.name) || matches(c.id))
    .slice(0, RESULT_LIMIT)
    .map((c) => ({ key: `client:${c.id}`, label: c.name, hint: t('misc.commandPalette.hintClient', { id: c.id }), run: () => go(clientLink(c.id)) }))
})

const tokenSpecs = computed<RowSpec[]>(() => {
  if (!hasDirectory.value || !needle.value || !hasRoutePath('/clients')) return []
  return tokenNames.value
    .filter((name) => matches(name))
    .slice(0, RESULT_LIMIT)
    .map((name) => ({ key: `token:${name}`, label: name, hint: t('misc.commandPalette.hintAgentToken'), run: () => go(tokenLink(name)) }))
})

const sections = computed<Section[]>(() => {
  const defs: Array<[SectionId, string, RowSpec[]]> = [
    ['search', t('misc.commandPalette.sectionSearch'), text.value
      ? [{ key: 'search', label: t('misc.commandPalette.searchTools', { query: text.value }), run: () => go({ path: '/tools', query: { q: text.value } }) }]
      : []],
    ['pages', t('misc.commandPalette.sectionPages'), pageSpecs.value],
    ['actions', t('misc.commandPalette.sectionActions'), actionSpecs.value],
    ['servers', t('misc.commandPalette.sectionServers'), serverSpecs.value],
    ['tools', t('misc.commandPalette.sectionTools'), toolSpecs.value],
    ['profiles', t('misc.commandPalette.sectionProfiles'), profileSpecs.value],
    ['clients', t('misc.commandPalette.sectionClients'), clientSpecs.value],
    ['tokens', t('misc.commandPalette.sectionAgentTokens'), tokenSpecs.value],
    ['settings', t('misc.commandPalette.sectionSettings'), settingSpecs.value],
  ]
  let index = 0
  return defs
    .filter(([, , specs]) => specs.length > 0)
    .map(([id, label, specs]) => ({ id, label, rows: specs.map((spec) => ({ ...spec, index: index++ })) }))
})

const flatRows = computed(() => sections.value.flatMap((s) => s.rows))
const rowId = (index: number) => `${listboxId}-opt-${index}`
const activeIndex = computed(() => {
  if (activeKey.value === null) return 0
  const found = flatRows.value.findIndex((r) => r.key === activeKey.value)
  return found === -1 ? 0 : found
})
const activeId = computed(() => (flatRows.value[activeIndex.value] ? rowId(activeIndex.value) : undefined))

// --- tool search: debounced, sequenced, never on empty text ---------------

let timer: ReturnType<typeof setTimeout> | null = null
let sequence = 0

function cancelSearch() {
  if (timer) clearTimeout(timer)
  timer = null
  sequence++ // drops any response still in flight
}

async function runSearch(value: string) {
  const mine = ++sequence
  try {
    const response = await api.searchTools(value, RESULT_LIMIT)
    if (mine !== sequence) return
    // A 400 or any failure just shows no tool rows; the palette never retries.
    toolRows.value = response.success && response.data
      ? (response.data.results ?? []).map((r) => ({ name: r.tool.name, server: r.tool.server_name }))
      : []
  } catch {
    if (mine === sequence) toolRows.value = []
  }
}

// --- profiles / clients / tokens: one lazy load per open -----------------------

let directoryState: 'idle' | 'loading' | 'done' = 'idle'
let directoryEpoch = 0

// Each source is isolated: a failure (or a missing endpoint) yields an empty
// group and never an error, and never blocks the other two. The clients list is
// fetched directly and unscoped; the `clients` store is page-scoped (`load(scope)`)
// and would answer with whatever filter the previous page left behind.
async function loadDirectory() {
  if (directoryState !== 'idle' || !hasDirectory.value) return
  directoryState = 'loading'
  const epoch = directoryEpoch
  const [, clients, tokens] = await Promise.allSettled([
    Promise.resolve().then(() => (profilesStore.loaded ? undefined : profilesStore.fetchProfiles())),
    Promise.resolve().then(() => api.getClients()),
    Promise.resolve().then(() => api.listAgentTokens()),
  ])
  if (epoch !== directoryEpoch) return // closed meanwhile; the next open starts fresh
  const clientList = clients.status === 'fulfilled' && clients.value?.success ? clients.value.data?.clients ?? [] : []
  clientRows.value = clientList.map((c) => ({ id: c.id, name: c.display_name || c.id }))
  const tokenList = tokens.status === 'fulfilled' && tokens.value?.success ? tokens.value.data?.tokens ?? [] : []
  // Agent tokens only: a client credential is reached as a client, and a
  // revoked token has nothing left to open.
  tokenNames.value = tokenList.filter((t) => t.kind !== 'client' && !t.revoked).map((t) => t.name)
  directoryState = 'done'
}

watch(query, (raw) => {
  activeKey.value = null
  const value = raw.trim()
  cancelSearch()
  // Tool rows belong to the query that produced them: drop them at once so a
  // stale row cannot be clicked during the debounce.
  toolRows.value = []
  if (value) void loadDirectory()
  if (!value || isTenant.value) return
  timer = setTimeout(() => {
    timer = null
    void runSearch(value)
  }, SEARCH_DEBOUNCE_MS)
})

// --- open / close -----------------------------------------------------------

let opener: HTMLElement | null = null

watch(open, async (isOpen) => {
  if (isOpen) {
    await nextTick()
    inputEl.value?.focus()
    return
  }
  cancelSearch()
  query.value = ''
  toolRows.value = []
  clientRows.value = []
  tokenNames.value = []
  directoryState = 'idle'
  directoryEpoch++
  activeKey.value = null
  // Hand focus back to whatever opened the palette; with no opener, just let go
  // of the (now hidden) input so a later "/" is not mistaken for typing.
  if (opener && opener !== document.body && opener.isConnected) opener.focus()
  else inputEl.value?.blur()
  opener = null
})

/** Open the palette, optionally seeded with text the user already typed. */
function show(seed = '') {
  if (!open.value) opener = document.activeElement instanceof HTMLElement ? document.activeElement : null
  query.value = seed
  open.value = true
}

function close() {
  open.value = false
}

function activate(row: Row) {
  close()
  row.run()
}

function onInputKeydown(event: KeyboardEvent) {
  const count = flatRows.value.length
  switch (event.key) {
    case 'ArrowDown':
      event.preventDefault()
      if (count) activeKey.value = flatRows.value[(activeIndex.value + 1) % count].key
      break
    case 'ArrowUp':
      event.preventDefault()
      if (count) activeKey.value = flatRows.value[(activeIndex.value - 1 + count) % count].key
      break
    case 'Home':
    case 'End':
      // With text in the field these keys move the caret, as in any combobox.
      if (query.value) break
      event.preventDefault()
      if (count) activeKey.value = flatRows.value[event.key === 'Home' ? 0 : count - 1].key
      break
    case 'Enter': {
      event.preventDefault()
      const row = flatRows.value[activeIndex.value]
      if (row) activate(row)
      break
    }
    case 'Escape':
      event.preventDefault()
      close()
      break
  }
}

// --- global hotkeys -----------------------------------------------------------

function isEditable(el: Element | EventTarget | null): boolean {
  if (!(el instanceof HTMLElement)) return false
  return el.isContentEditable || ['INPUT', 'TEXTAREA', 'SELECT'].includes(el.tagName)
}

function onWindowKeydown(event: KeyboardEvent) {
  if ((event.metaKey || event.ctrlKey) && !event.altKey && !event.shiftKey && event.key.toLowerCase() === 'k') {
    // preventDefault so the browser's own Ctrl/Cmd+K (focus address bar) stays out of it.
    event.preventDefault()
    if (open.value) close()
    else show()
    return
  }
  if (
    event.key === '/' &&
    !event.metaKey && !event.ctrlKey && !event.altKey &&
    !open.value &&
    !isEditable(document.activeElement) &&
    !isEditable(event.target) &&
    !document.querySelector('dialog[open]')
  ) {
    event.preventDefault()
    show()
  }
}

onMounted(() => window.addEventListener('keydown', onWindowKeydown))
onBeforeUnmount(() => {
  window.removeEventListener('keydown', onWindowKeydown)
  cancelSearch()
})

defineExpose({ show, close })
</script>
