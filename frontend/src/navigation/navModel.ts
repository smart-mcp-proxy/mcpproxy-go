/**
 * The one navigation model (Spec 109 FR-050, contracts/navigation-map.md).
 *
 * The sidebar, the header "+ Add" menu and the command palette all read the
 * names, order and targets defined here, so a page cannot be called one thing
 * in the sidebar and another in the palette. Icons are referenced by key; the
 * sidebar owns the actual SVGs.
 *
 * Personal edition only. The server-edition menus (`/my/*`, `/admin/*`) keep
 * their own lists in SidebarNav.
 *
 * Labels are getters over the `nav` catalog (Spec 147): reading `item.label`
 * calls `i18n.global.t` at access time, so a locale switch re-renders every
 * consumer that reads the label during render, and the English output stays
 * byte-identical to the previous literals.
 */
import type { RouteLocationRaw } from 'vue-router'
import { i18n } from '@/i18n'

const t = (key: string): string => i18n.global.t(key)

export type NavIcon =
  | 'home' | 'clients' | 'profiles' | 'servers' | 'services' | 'tools' | 'review'
  | 'secrets' | 'activity' | 'usage' | 'settings' | 'docs' | 'feedback' | 'theme'

export type NavBadge = 'attention' | 'clients' | 'servers' | 'services' | 'tools' | 'review' | 'secrets'

export interface NavItem {
  id: string
  label: string
  /** Router path, or an absolute URL when `external` is set. */
  path: string
  icon: NavIcon
  badge?: NavBadge
  external?: boolean
  /**
   * Item is shown only when the router has a route with exactly this path.
   * Profiles ships hidden until Spec 108 registers `/profiles`.
   */
  requiresRoutePath?: string
}

export interface NavGroup {
  id: 'primary' | 'protect' | 'monitor'
  /** Empty for the unlabeled primary block (Spec 134 FR-010). */
  label: string
  items: NavItem[]
}

export const DOCS_URL = 'https://docs.mcpproxy.app'

/** Solo top row, no group label. */
export const SIDEBAR_HOME: NavItem = {
  id: 'home',
  get label() { return t('nav.home') },
  path: '/',
  icon: 'home',
  badge: 'attention',
}

/**
 * Spec 134 FR-010, personal edition, in this order: Home, Servers, Services, Tools,
 * Clients, Profiles; group "Protect": Review, Secrets; group "Monitor":
 * Activity, Usage; then Settings. Every badge stays on its item.
 */
export const SIDEBAR_GROUPS: NavGroup[] = [
  {
    id: 'primary',
    label: '',
    items: [
      { id: 'servers', get label() { return t('nav.servers') }, path: '/servers', icon: 'servers', badge: 'servers' },
      { id: 'services', get label() { return t('nav.services') }, path: '/services', icon: 'services', badge: 'services' },
      { id: 'tools', get label() { return t('nav.tools') }, path: '/tools', icon: 'tools', badge: 'tools' },
      { id: 'clients', get label() { return t('nav.clients') }, path: '/clients', icon: 'clients', badge: 'clients' },
      { id: 'profiles', get label() { return t('nav.profiles') }, path: '/profiles', icon: 'profiles', requiresRoutePath: '/profiles' },
    ],
  },
  {
    id: 'protect',
    get label() { return t('nav.groups.protect') },
    items: [
      { id: 'review', get label() { return t('nav.review') }, path: '/review', icon: 'review', badge: 'review' },
      { id: 'secrets', get label() { return t('nav.secrets') }, path: '/secrets', icon: 'secrets', badge: 'secrets' },
    ],
  },
  {
    id: 'monitor',
    get label() { return t('nav.groups.monitor') },
    items: [
      { id: 'activity', get label() { return t('nav.activity') }, path: '/activity', icon: 'activity' },
      { id: 'usage', get label() { return t('nav.usage') }, path: '/usage', icon: 'usage' },
    ],
  },
]

/** Last item of the main list, after Monitor (Spec 134 FR-010). */
export const SIDEBAR_SETTINGS: NavItem = {
  id: 'settings',
  get label() { return t('nav.settings') },
  path: '/settings',
  icon: 'settings',
}

/** Footer links. Theme is a dropdown, so it is a label only (no path). */
export const SIDEBAR_FOOTER: NavItem[] = [
  { id: 'docs', get label() { return t('nav.footer.docs') }, path: DOCS_URL, icon: 'docs', external: true },
  { id: 'feedback', get label() { return t('nav.footer.feedback') }, path: '/feedback', icon: 'feedback' },
]

/** Catalog key for the theme dropdown label (the sidebar resolves it with `t`). */
export const THEME_LABEL_KEY = 'nav.footer.theme'

export interface AddMenuEntry {
  id: 'server' | 'client' | 'token' | 'profile'
  label: string
  /** Navigation target. Absent for `client`, which opens the connect dialog. */
  to?: RouteLocationRaw
  requiresRoutePath?: string
}

/** "+ Add" menu, personal edition. */
export const ADD_MENU_ITEMS: AddMenuEntry[] = [
  { id: 'server', get label() { return t('nav.addMenu.server') }, to: '/add-server' },
  { id: 'client', get label() { return t('nav.addMenu.client') } },
  { id: 'token', get label() { return t('nav.addMenu.token') }, to: { path: '/clients', query: { tab: 'tokens', create: '1' } } },
  { id: 'profile', get label() { return t('nav.addMenu.profile') }, to: { path: '/profiles', query: { create: '1' } }, requiresRoutePath: '/profiles' },
]

/** Server-edition admin: "+ Add" has a single entry. */
export const ADD_MENU_SERVER_EDITION: AddMenuEntry[] = [
  { id: 'server', get label() { return t('nav.addMenu.personalServer') }, to: '/add-server' },
]

/**
 * Window event the palette's "Connect client" action dispatches. AddMenu owns
 * the one connect dialog and opens it on this event.
 */
export const CONNECT_CLIENT_EVENT = 'mcpproxy:connect-client'

export interface PaletteAction {
  id: string
  label: string
  to?: RouteLocationRaw
  /** Opens the connect-client dialog instead of navigating. */
  opens?: 'connect-client'
  requiresRoutePath?: string
}

/** Palette "Actions" section. Shares its targets with the Add menu. */
export const PALETTE_ACTIONS: PaletteAction[] = [
  { id: 'add-server', get label() { return t('nav.palette.addServer') }, to: '/add-server' },
  { id: 'connect-client', get label() { return t('nav.palette.connectClient') }, opens: 'connect-client' },
  { id: 'create-token', get label() { return t('nav.palette.createToken') }, to: { path: '/clients', query: { tab: 'tokens', create: '1' } } },
  { id: 'open-review', get label() { return t('nav.palette.openReview') }, to: '/review' },
  { id: 'create-profile', get label() { return t('nav.palette.createProfile') }, to: { path: '/profiles', query: { create: '1' } }, requiresRoutePath: '/profiles' },
]

/** Server-edition tenant menu (`/my/*`). The palette's Pages source for tenants. */
export const TEAMS_USER_MENU: Array<{ name: string; path: string }> = [
  { get name() { return t('nav.teams.myServers') }, path: '/my/servers' },
  { get name() { return t('nav.teams.myActivity') }, path: '/my/activity' },
  { get name() { return t('nav.teams.agentTokens') }, path: '/my/tokens' },
  { get name() { return t('nav.teams.diagnostics') }, path: '/my/diagnostics' },
  // Tools is the canonical search surface since /search folded into it (F20).
  { get name() { return t('nav.tools') }, path: '/tools' },
]

/** Server-edition admin menu (`/admin/*`). */
export const TEAMS_ADMIN_MENU: Array<{ name: string; path: string }> = [
  { get name() { return t('nav.teams.dashboard') }, path: '/admin/dashboard' },
  { get name() { return t('nav.teams.serverManagement') }, path: '/admin/servers' },
  { get name() { return t('nav.teams.activityAll') }, path: '/activity' },
  { get name() { return t('nav.teams.users') }, path: '/admin/users' },
  { get name() { return t('nav.teams.sessions') }, path: '/sessions' },
  { get name() { return t('nav.settings') }, path: '/settings' },
]
