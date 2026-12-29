import { computed, reactive, type ComputedRef } from 'vue'
import { useRoute, useRouter, type RouteLocationRaw } from 'vue-router'
import { i18n } from '@/i18n'

/**
 * Spec 109-k (activity-scope-filters). Single source of truth for the URL
 * filter contract: specs/109-ux-navigation-consistency/contracts/url-filter-contract.md
 * ("Parameters" table, "Behaviour" rules, "Link map"). Every scope-aware page
 * (Activity, Usage, Tools, Servers, Review, Sessions, Clients, Tokens, ...)
 * reads and writes its filters through this composable, so the same
 * parameter name always means the same thing and maps to the same REST query
 * everywhere (parity test in 109-m).
 *
 * This is deliberately a general MECHANISM (registerScopeParam + a small
 * per-param toRest hook) rather than a hand-written switch over every page —
 * the contract table has ~20 rows, several with page-specific REST rules
 * (tool splitting, the session ws- prefix, the Usage `window` mapping), and a
 * mechanism is what lets Spec 108 add `profile`/`client`/`token`-shaped rows
 * later (T151) without touching this file.
 */

// ---------------------------------------------------------------------------
// Types
// ---------------------------------------------------------------------------

/** Every page whose filters flow through the contract (url-filter-contract.md). */
export type PageId =
  | 'home'
  | 'activity'
  | 'usage'
  | 'tools'
  | 'servers'
  | 'review'
  | 'sessions'
  | 'clients'
  | 'tokens'
  | 'catalog'
  | 'add-server'
  | 'settings'
  | 'server-detail'
  | 'profiles'
  | 'profile-editor'

/** Context passed to a ParamDef's custom toRest hook. */
export interface ScopeRestContext {
  page: PageId
  /** The full raw URL state for this page (every registered param, as strings). */
  state: Readonly<Record<string, string | undefined>>
  /** Resolves a relative or absolute time string to an absolute RFC3339 one. */
  resolveTime: (value: string) => string
  /** Rule 8 ("Contradictory parameters"): a hook calls this instead of
   * silently keeping one value and dropping the other when two active
   * parameters can never both be satisfied by one REST request. toRest()
   * then returns null as a whole — no request is issued. */
  signalConflict: () => void
}

export interface ScopeParamDef {
  /** URL parameter name. */
  name: string
  /**
   * REST query parameter name when it differs from `name`. Ignored when a
   * custom `toRest` hook is supplied (the hook owns the REST shape entirely).
   */
  rest?: string
  /** Carried across scope-aware pages by in-app links built with `linkTo`. */
  sticky?: boolean
  /** Pages that read/write this parameter from the URL at all. */
  pages: PageId[]
  /**
   * Pages on which this parameter is actually sent to REST (as opposed to
   * applied client-side only, or not applicable). Defaults to `pages`. An
   * empty array means "never sent to REST anywhere" (e.g. `q` on Tools).
   */
  restPages?: PageId[]
  /**
   * Availability feature name (e.g. "scope_filters"): the parameter is
   * hidden — no control, no chip, never sent to REST, but kept untouched in
   * the URL — until `setAvailableFeatures` lists this name (GET /api/v1/status
   * `features`, rule 7).
   */
  requires?: string
  /**
   * Custom REST mapping for this one parameter (tool splitting, the session
   * ws- prefix rule, the Usage `window` mapping, ...). Returning `undefined`
   * omits the parameter from `toRest()` entirely (e.g. a Usage range that
   * cannot be expressed as `window`). Returning `{}` also omits it.
   */
  toRest?: (value: string, ctx: ScopeRestContext) => Record<string, string> | undefined
  /** Human label for the chip (defaults to `name`). */
  label?: string
}

export interface ScopeChip {
  name: string
  label: string
  value: string
  remove: () => void
  /** Rule 8: this chip's value contradicts another active chip (today, only
   * `server` vs. `tool`'s server prefix) — the page shows the conflict empty
   * state instead of a request, and both chips are marked so either one's
   * removal is understood to resolve it. */
  conflicting?: boolean
}

// ---------------------------------------------------------------------------
// Registry (module-level: one registration set for the whole app)
// ---------------------------------------------------------------------------

const registry = new Map<string, ScopeParamDef>()

/** Registers (or replaces) a scope parameter definition. */
export function registerScopeParam(def: ScopeParamDef): void {
  registry.set(def.name, def)
}

/** Test/debug helper: clears every registration. Never call from app code. */
export function _resetScopeParamRegistry(): void {
  registry.clear()
}

function defsForPage(page: PageId): ScopeParamDef[] {
  return Array.from(registry.values()).filter(d => d.pages.includes(page))
}

// ---------------------------------------------------------------------------
// Feature availability (GET /api/v1/status `features`, rule 7)
// ---------------------------------------------------------------------------

const availableFeatures = reactive<Set<string>>(new Set())

/** Called from the status poller/store once `features` is known. */
export function setAvailableFeatures(features: readonly string[] | undefined | null): void {
  availableFeatures.clear()
  for (const f of features ?? []) availableFeatures.add(f)
}

function isAvailable(def: ScopeParamDef): boolean {
  if (!def.requires) return true
  // GET /api/v1/status `features.scope_filters` lists the parameter NAMES the
  // build accepts (["profile","client","token"]), so a parameter is available
  // when its own name is listed. The feature name itself ("scope_filters")
  // still enables every parameter that requires it (older tests and callers).
  return availableFeatures.has(def.requires) || availableFeatures.has(def.name)
}

/** Reports whether a contract parameter is enabled by this server build. */
export function isScopeParamAvailable(name: string): boolean {
  const def = registry.get(name)
  return Boolean(def && isAvailable(def))
}

// ---------------------------------------------------------------------------
// Relative time resolution (from/to; url-filter-contract.md `from`, `to`)
// ---------------------------------------------------------------------------

const RELATIVE_TIME_RE = /^-([0-9]+)(m|h|d)$/

/**
 * Resolves a --from/--to-style value: an absolute RFC3339 timestamp passes
 * through unchanged, a relative shorthand ("-24h", "-7d", "-30m") resolves
 * against now. Anything else passes through unchanged (never throws — a page
 * decides for itself whether an unresolvable value is a disabled chip).
 */
export function resolveScopeTime(value: string, now: Date = new Date()): string {
  if (!value) return value
  const m = RELATIVE_TIME_RE.exec(value)
  if (!m) return value
  const amount = Number(m[1])
  const unit = m[2]
  const ms = unit === 'm' ? amount * 60_000 : unit === 'h' ? amount * 3_600_000 : amount * 86_400_000
  return new Date(now.getTime() - ms).toISOString().replace(/\.\d{3}Z$/, 'Z')
}

/** Maps a `from` (no `to`) value to a Usage `window` value.
 * url-filter-contract.md `from`/`to` row ("Usage: window") and T113: a range
 * that cannot be expressed as one of the three presets (`24h`, `7d`, `all`)
 * still maps to `all` here — GET /activity/usage accepts only
 * `window=24h|7d|all` and defaults to 24h when the parameter is omitted
 * entirely, so returning `undefined` and letting the caller drop the
 * parameter would silently ask the backend for last-24h data under a URL
 * that says `from=-3d`. `all` is the honest answer: it is what actually gets
 * requested. The page still renders the disabled "not applied on Usage"
 * chip for a `from` that reached here (rule 5) by comparing the raw value
 * against the two named presets itself — that decision does not belong in
 * this REST-mapping function. macOS `ScopeFilter.usageWindow(from:to:)`
 * takes the same nil-then-`?? "all"`-at-the-call-site shape. */
export function usageWindowFor(from: string | undefined, to: string | undefined): string {
  if (to) return 'all' // an explicit end time is never one of the three presets
  if (!from) return 'all'
  if (from === '-24h') return '24h'
  if (from === '-7d') return '7d'
  return 'all' // e.g. -3d: not one of the three presets, but never silently omitted either
}

/** Splits a `tool` URL value per the contract's --tool/`tool` rule (rule 8): a
 * "server:tool" value becomes {server, tool}; a bare tool has no server. An
 * explicit `server` that DISAGREES with the tool's server prefix is a
 * contradiction — their intersection is empty and REST has one `server`
 * parameter, so no request can express both — so `conflict: true` is
 * returned instead of silently keeping one value and dropping the other. */
export function splitScopeTool(
  tool: string | undefined,
  explicitServer: string | undefined,
): { server?: string; tool?: string; conflict?: boolean } {
  if (!tool) return { server: explicitServer || undefined }
  const idx = tool.indexOf(':')
  if (idx === -1) return { server: explicitServer || undefined, tool }
  const toolServer = tool.slice(0, idx)
  const toolName = tool.slice(idx + 1)
  if (explicitServer && explicitServer !== toolServer) {
    return { conflict: true }
  }
  return { server: explicitServer || toolServer, tool: toolName }
}

/** Routes a `session` URL value to the REST filter name per the existing CLI
 * rule (a `ws-` prefix is a work session id, anything else a raw MCP
 * transport session id). */
export function sessionRestParam(session: string): 'work_session_id' | 'session_id' {
  return session.startsWith('ws-') ? 'work_session_id' : 'session_id'
}

/** The Web-only "Other / internal" residual bucket on Activity `status`
 * (url-filter-contract.md `status` row): filtered client-side, never sent to
 * REST. */
export const OTHER_STATUS = 'other'

// ---------------------------------------------------------------------------
// Default parameter table (url-filter-contract.md "Parameters")
// ---------------------------------------------------------------------------

function registerDefaultScopeParams(): void {
  registerScopeParam({
    name: 'server',
    pages: ['tools', 'activity', 'usage', 'review'],
    restPages: ['activity', 'usage'], // client-side on Tools and Review
  })
  registerScopeParam({
    name: 'tool',
    pages: ['activity', 'usage'],
    toRest: (value, ctx) => {
      const { server, tool, conflict } = splitScopeTool(value, ctx.state.server)
      if (conflict) {
        ctx.signalConflict()
        return undefined
      }
      const out: Record<string, string> = {}
      if (server) out.server = server
      if (tool) out.tool = tool
      return out
    },
  })
  registerScopeParam({
    name: 'session',
    sticky: false,
    pages: ['activity'],
    toRest: value => ({ [sessionRestParam(value)]: value }),
  })
  registerScopeParam({
    name: 'status',
    pages: ['activity', 'usage', 'tools', 'servers'],
    restPages: ['activity', 'usage'], // client-side on Tools and Servers
    toRest: (value, ctx) => {
      if (ctx.page === 'activity' && value === OTHER_STATUS) return undefined
      return { status: value }
    },
  })
  registerScopeParam({
    name: 'from',
    sticky: true,
    pages: ['activity', 'usage'],
    // On Usage, `from`/`to` map to `window` — computed once from BOTH values
    // together (incl. when both are absent, `window=all`), which the
    // generic per-param loop cannot express (it only runs for a param that
    // has a value). See the dedicated Usage step in toRest() below.
    restPages: ['activity'],
    toRest: (value, ctx) => ({ start_time: ctx.resolveTime(value) }),
  })
  registerScopeParam({
    name: 'to',
    sticky: true,
    pages: ['activity', 'usage'],
    restPages: ['activity'],
    toRest: (value, ctx) => ({ end_time: ctx.resolveTime(value) }),
  })
  registerScopeParam({ name: 'view', pages: ['activity'], restPages: [] })
  registerScopeParam({ name: 'type', pages: ['activity'] })
  // Spec 124 FR-063: the Sessions view. `ws` and `at` are the address of one
  // session's timeline (/activity?view=sessions&ws=<id>&at=<position>);
  // `failed`, `include_blocked` and `sort` are the list's filter and order.
  // They are read by the Sessions view alone and go to the work-session doors,
  // never to GET /activity, and no link carries them to another page.
  registerScopeParam({ name: 'ws', pages: ['activity'], restPages: [], sticky: false })
  registerScopeParam({ name: 'at', pages: ['activity'], restPages: [], sticky: false })
  registerScopeParam({ name: 'failed', pages: ['activity'], restPages: [], sticky: false })
  registerScopeParam({ name: 'include_blocked', pages: ['activity'], restPages: [], sticky: false })
  registerScopeParam({ name: 'sort', pages: ['activity'], restPages: [], sticky: false })
  registerScopeParam({ name: 'tab', pages: ['server-detail', 'settings', 'clients', 'add-server'], restPages: [] })
  registerScopeParam({ name: 'q', pages: ['tools', 'servers', 'catalog'], restPages: ['catalog'] })
  // Spec 134 FR-023: the Servers chip (not-online | all | online | disabled), client-side only.
  registerScopeParam({ name: 'filter', pages: ['servers'], restPages: [] })
  registerScopeParam({ name: 'tier', pages: ['tools'], restPages: [], label: i18n.global.t('misc.useScopeQuery.tier') })
  registerScopeParam({ name: 'risk', pages: ['tools'], restPages: [] }) // alias of tier, resolved by the page
  registerScopeParam({ name: 'approval', pages: ['tools'], restPages: [] })
  registerScopeParam({ name: 'auth_type', pages: ['activity'] })
  registerScopeParam({ name: 'change', pages: ['review'], restPages: [] })
  registerScopeParam({ name: 'source', pages: ['add-server'] })
  registerScopeParam({ name: 'focus', pages: ['settings', 'server-detail', 'clients', 'profile-editor'], restPages: [], sticky: false })

  // Spec 108 rows, registered here under the ownership rule (109-k owns the
  // whole contract, incl. profile/client/token) and hidden until
  // features.scope_filters lists them.
  //
  // `restPages` is exactly the set of endpoints whose backend honours the
  // parameter: activity, usage, sessions, tools and servers (Spec 108-e), plus
  // GET /clients (`profile`, `client`) and GET /tokens (`profile`, `token`)
  // from Spec 108-f. A page lists the parameters it shows chips for in `pages`
  // and sends only the `restPages` ones to REST, so no page can receive a 400
  // for a filter its backend does not honour.
  registerScopeParam({
    name: 'profile',
    sticky: true,
    requires: 'scope_filters',
    pages: ['activity', 'usage', 'tools', 'servers', 'clients', 'tokens'],
    restPages: ['activity', 'usage', 'tools', 'servers', 'clients', 'tokens'],
  })
  registerScopeParam({
    name: 'client',
    sticky: true,
    requires: 'scope_filters',
    pages: ['activity', 'usage', 'tools', 'clients'],
    restPages: ['activity', 'usage', 'tools', 'clients'],
  })
  registerScopeParam({
    name: 'token',
    sticky: true,
    requires: 'scope_filters',
    pages: ['activity', 'usage', 'tokens'],
    restPages: ['activity', 'usage', 'tokens'],
  })
}

registerDefaultScopeParams()

// ---------------------------------------------------------------------------
// Page → route mapping for linkTo
// ---------------------------------------------------------------------------

const pageRouteNames: Partial<Record<PageId, string>> = {
  // 'home' registers no params of its own; UsageSummaryStrip only uses it for
  // linkTo, so sticky scope carries from Home into Activity (Spec 109 FR-058).
  home: 'home',
  activity: 'activity',
  usage: 'usage',
  tools: 'tools',
  servers: 'servers',
  review: 'review',
  sessions: 'sessions',
  tokens: 'tokens',
  clients: 'clients',
  // Spec 108-i I4: the Profiles page and the editor are named routes, so a link
  // to them goes through this map like every other (FR-045). The editor needs a
  // `name` param, which a caller passes by building the route object itself.
  profiles: 'profiles',
  'profile-editor': 'profile-editor',
}

// Routes linkTo can build but that pageIdForRouteName must keep reporting as
// outside the contract (Settings and a server detail host no scope chips).
const linkOnlyRouteNames: Partial<Record<PageId, string>> = {
  settings: 'settings',
  'server-detail': 'server-detail',
}

/** The page a route name belongs to (the inverse of the map above), or
 * undefined for a route outside the contract (Settings, a server detail...).
 * `tab` is the route's `?tab=` value, which splits the Clients route. */
export function pageIdForRouteName(name: unknown, tab?: unknown): PageId | undefined {
  if (typeof name !== 'string') return undefined
  // The Clients route hosts three tabs: the agent-tokens tab is the 'tokens'
  // page, and the endpoint tab is outside the scope contract.
  if (name === pageRouteNames.clients) {
    const value = Array.isArray(tab) ? tab[0] : tab
    if (value === 'tokens') return 'tokens'
    if (value === 'endpoint') return undefined
  }
  for (const [page, routeName] of Object.entries(pageRouteNames)) {
    if (routeName === name) return page as PageId
  }
  return undefined
}

/** Whether a page registers a parameter (and so applies it). The Viewing chip
 * uses this to dim a sticky parameter the current page does not use. */
export function scopeParamAppliesToPage(name: string, page: PageId | undefined): boolean {
  const def = registry.get(name)
  return Boolean(def && page && def.pages.includes(page))
}

// ---------------------------------------------------------------------------
// useScopeQuery
// ---------------------------------------------------------------------------

export interface UseScopeQueryResult {
  state: Record<string, string | undefined>
  set: (patch: Record<string, string | undefined>) => void
  clear: (names?: string[]) => void
  /** Rule 8: null when the active parameters are contradictory (today, an
   * explicit `server` that disagrees with `tool`'s server prefix) — the
   * caller must issue no request and render the conflict empty state instead
   * (chips carry `conflicting: true` for the pair). `ignoreConflict` returns
   * the map the non-conflicting parameters produce anyway, for a caller that
   * reads only parameters independent of the conflicting pair (a page whose own
   * state already resolved it while the URL write-back is still in flight). */
  toRest: (opts?: { ignoreConflict?: boolean }) => Record<string, string> | null
  linkTo: (page: PageId, patch?: Record<string, string>, params?: Record<string, string>) => RouteLocationRaw
  chips: ComputedRef<ScopeChip[]>
}

/** The query a `set()` is navigating to, per router, until that navigation settles. */
const pendingQueries = new WeakMap<object, Record<string, string | string[] | null>>()

export function useScopeQuery(page: PageId): UseScopeQueryResult {
  const route = useRoute()
  const router = useRouter()

  function rawQueryValue(name: string): string | undefined {
    const v = route.query[name]
    if (Array.isArray(v)) return v[0] ?? undefined
    return v ?? undefined
  }

  // Rule 1: read on mount, before first fetch — the caller does this by
  // calling toRest()/state synchronously during setup, not in an onMounted
  // hook that races the initial fetch. `state` itself is always in sync with
  // route.query (Vue's reactivity + vue-router's reactive query object).
  const state = reactive<Record<string, string | undefined>>({})
  for (const def of defsForPage(page)) {
    Object.defineProperty(state, def.name, {
      enumerable: true,
      get: () => rawQueryValue(def.name),
    })
  }

  function set(patch: Record<string, string | undefined>): void {
    // zcode round 1 (F3): a valueless query param ("?foo", parsed by
    // vue-router as null) was dropped by every set()/clear() call, however
    // unrelated — unknown parameters must be "preserved untouched" (rule 6).
    //
    // Two writes in one tick (a "Clear filters" handler, then the page's own
    // write-back watcher) both start from `route.query`, which does not change
    // until the first navigation has finished. The second would then be built
    // from the old address and put back what the first removed. So a write
    // builds on the address the write before it is still navigating to.
    const base = pendingQueries.get(router) ?? route.query
    const query: Record<string, string | string[] | null> = {}
    for (const [k, v] of Object.entries(base)) {
      if (v === undefined) continue
      query[k] = v as string | string[] | null
    }
    for (const [k, v] of Object.entries(patch)) {
      if (v === undefined || v === '') delete query[k]
      else query[k] = v
    }
    pendingQueries.set(router, query)
    const settled = (): void => {
      if (pendingQueries.get(router) === query) pendingQueries.delete(router)
    }
    Promise.resolve(router.replace({ query })).then(settled, settled)
  }

  function clear(names?: string[]): void {
    // zcode round 1 (F3): clearing "every contract parameter the page
    // supports" must still leave a hidden (unavailable) parameter untouched
    // in the URL (rule 7) — profile/client/token before features.scope_filters
    // lists them, e.g.
    const target = names ?? defsForPage(page).filter(isAvailable).map(d => d.name)
    const patch: Record<string, string | undefined> = {}
    for (const n of target) patch[n] = undefined
    set(patch)
  }

  function toRest(opts?: { ignoreConflict?: boolean }): Record<string, string> | null {
    const out: Record<string, string> = {}
    const snapshot: Record<string, string | undefined> = {}
    for (const def of defsForPage(page)) snapshot[def.name] = state[def.name]

    let conflicted = false
    const ctx: ScopeRestContext = {
      page,
      state: snapshot,
      resolveTime: v => resolveScopeTime(v),
      signalConflict: () => {
        conflicted = true
      },
    }

    for (const def of defsForPage(page)) {
      const value = snapshot[def.name]
      if (value === undefined || value === '') continue
      if (!isAvailable(def)) continue // hidden: never sent to REST (rule 7)

      const restPages = def.restPages ?? def.pages
      if (!restPages.includes(page)) continue // client-side only / not applicable here

      if (def.toRest) {
        const mapped = def.toRest(value, ctx)
        if (mapped) Object.assign(out, mapped)
        continue
      }
      out[def.rest ?? def.name] = value
    }

    // Rule 8 ("Contradictory parameters"): no REST query could express both
    // active values, so no request is issued at all — never a partial one
    // built from whichever fields didn't conflict.
    if (conflicted && !opts?.ignoreConflict) return null

    // Usage `window` (url-filter-contract.md `from`/`to` row): computed from
    // BOTH values together, including when neither is present (window=all) —
    // a case the generic per-param loop above cannot express, since it only
    // runs for a parameter that has a value.
    if (page === 'usage') {
      const w = usageWindowFor(snapshot.from, snapshot.to)
      if (w) out.window = w
    }

    return out
  }

  // `params` are the path params of a parameterised route (`profile-editor`'s
  // `name`, `server-detail`'s `serverName`); they never reach the query.
  function linkTo(target: PageId, patch: Record<string, string> = {}, params?: Record<string, string>): RouteLocationRaw {
    const query: Record<string, string> = {}
    // Rule 3: sticky params carry (profile/client/token only once available).
    for (const def of registry.values()) {
      if (!def.sticky) continue
      if (!def.pages.includes(target)) continue
      if (!isAvailable(def)) continue
      const v = rawQueryValue(def.name)
      if (v) query[def.name] = v
    }
    Object.assign(query, patch)
    // An empty patch value clears a sticky param (the caller names the subject
    // for the target page and must not inherit a competing one: F5.1).
    for (const key of Object.keys(query)) if (query[key] === '') delete query[key]
    const name = pageRouteNames[target] ?? linkOnlyRouteNames[target]
    if (name && params) return { name, params, query }
    return name ? { name, query } : { path: `/${target}`, query }
  }

  const chips = computed<ScopeChip[]>(() => {
    const out: ScopeChip[] = []
    // Rule 8: mark the `server`/`tool` pair as conflicting so a caller can
    // highlight both chips in the conflict empty state — removing either one
    // resolves it.
    const toolValue = state.tool
    const hasConflict = !!toolValue && splitScopeTool(toolValue, state.server).conflict === true

    for (const def of defsForPage(page)) {
      if (!isAvailable(def)) continue
      const value = state[def.name]
      if (value === undefined || value === '') continue
      out.push({
        name: def.name,
        label: def.label ?? def.name,
        value,
        remove: () => clear([def.name]),
        conflicting: hasConflict && (def.name === 'server' || def.name === 'tool') ? true : undefined,
      })
    }
    return out
  })

  return { state, set, clear, toRest, linkTo, chips }
}
