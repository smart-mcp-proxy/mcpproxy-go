/**
 * Routing-mode and serialization-mode vocabulary for the header mode switcher.
 *
 * `Mode: Retrieve` sat in the header with nothing to explain it (audit F31) —
 * the single most consequential setting on the page, rendered as a bare word
 * with a `cursor-help` that produced a question mark and no hint.
 *
 * Each entry carries THREE lengths of the same fact, because a dropdown that
 * must not scroll cannot afford one long one:
 *   - `label`   — the chip.
 *   - `summary` — one short line, always visible. What it does, in ~8 words.
 *   - `detail`  — the full explanation and its trade-off, shown on hover
 *                 (`title`) and linked to the docs. Never rendered inline.
 *
 * Two DIFFERENT axes are described here and must not be conflated:
 *
 *  - `routing_mode` picks the tool SURFACE served on /mcp (retrieve / direct /
 *    code execution). It binds to an http.ServeMux pattern at startup, so
 *    changing it requires a core restart.
 *  - `tool_response_mode` (Spec 085) and `direct_tool_response_mode` (Spec 102)
 *    pick how each entry on a surface is SERIALIZED. Both hot-reload.
 */

import { i18n } from '@/i18n'

/** Published docs, not repo paths — these are rendered as links. */
export const ROUTING_MODES_DOC = 'https://docs.mcpproxy.app/features/routing-modes'
/** The retrieve axis (Spec 085) — a different page from the direct one. */
export const TOOL_RESPONSE_DOC = 'https://docs.mcpproxy.app/features/search-discovery'
/** The direct axis (Spec 102). */
export const DIRECT_TOOL_RESPONSE_DOC =
  'https://docs.mcpproxy.app/features/schema-deferred-direct-mode'

export interface RoutingModeMeta {
  /** Config value. */
  mode: string
  /** Compact label rendered in the header badge and the option row. */
  label: string
  /** One short line, always visible. */
  summary: string
  /** Full explanation + trade-off. Hover hint and tooltip only. */
  detail: string
  /** Dedicated endpoint that always serves this mode, restart or not. */
  endpoint: string
  /**
   * Set when the mode needs something else switched on first. Rendered INLINE
   * when unmet — a prerequisite that only appears on hover is one the operator
   * discovers after restarting into a surface that cannot call anything.
   */
  prerequisiteNote?: string
}

const RETRIEVE: RoutingModeMeta = {
  mode: 'retrieve_tools',
  get label() { return i18n.global.t('misc.routingMode.retrieveLabel') },
  get summary() { return i18n.global.t('misc.routingMode.retrieveSummary') },
  get detail() { return i18n.global.t('misc.routingMode.retrieveDetail') },
  endpoint: '/mcp/call',
}

const DIRECT: RoutingModeMeta = {
  mode: 'direct',
  get label() { return i18n.global.t('misc.routingMode.directLabel') },
  get summary() { return i18n.global.t('misc.routingMode.directSummary') },
  get detail() { return i18n.global.t('misc.routingMode.directDetail') },
  endpoint: '/mcp/all',
}

const CODE_EXECUTION: RoutingModeMeta = {
  mode: 'code_execution',
  get label() { return i18n.global.t('misc.routingMode.codeExecLabel') },
  get summary() { return i18n.global.t('misc.routingMode.codeExecSummary') },
  get detail() { return i18n.global.t('misc.routingMode.codeExecDetail') },
  endpoint: '/mcp/code',
  get prerequisiteNote() { return i18n.global.t('misc.routingMode.codeExecPrerequisite') },
}

const ROUTING_MODES: Record<string, RoutingModeMeta> = {
  direct: DIRECT,
  code_execution: CODE_EXECUTION,
  retrieve_tools: RETRIEVE,
}

/** The three modes, in the order the switcher lists them. */
export const ROUTING_MODE_LIST: RoutingModeMeta[] = [RETRIEVE, DIRECT, CODE_EXECUTION]

/** Metadata for a routing mode, falling back to Retrieve — the default. */
export function routingModeMeta(mode: string | undefined | null): RoutingModeMeta {
  if (!mode) return RETRIEVE
  return ROUTING_MODES[mode] ?? RETRIEVE
}

/** One line under the surface list. The reason lives in the hover hint. */
export const ROUTING_RESTART_NOTE = () => i18n.global.t('misc.routingMode.restartNote')

/**
 * Why. /mcp is bound to ONE mcp-go server instance at startup
 * (internal/server/server.go → GetMCPServerForMode) on an http.ServeMux, which
 * cannot re-register a pattern; the dedicated routes are each permanently bound
 * to their own mode by design (Spec 031) and are unaffected.
 */
export const ROUTING_RESTART_HINT = () => i18n.global.t('misc.routingMode.restartHint')

export interface SerializationModeMeta {
  /** Config value. */
  value: string
  /** Label for the option row. */
  label: string
  /** One short line, always visible. */
  summary: string
  /** What the agent actually receives, and what it costs. Hover hint only. */
  detail: string
}

/**
 * `tool_response_mode` (Spec 085) — how each retrieve_tools search RESULT is
 * rendered. Never changes which tools are found.
 */
export const TOOL_RESPONSE_MODES: SerializationModeMeta[] = [
  {
    value: 'full',
    get label() { return i18n.global.t('misc.routingMode.fullSchemas') },
    get summary() { return i18n.global.t('misc.routingMode.fullSummary') },
    get detail() { return i18n.global.t('misc.routingMode.fullDetail') },
  },
  {
    value: 'compact',
    get label() { return i18n.global.t('misc.routingMode.signatures') },
    get summary() { return i18n.global.t('misc.routingMode.signaturesSummary') },
    get detail() { return i18n.global.t('misc.routingMode.signaturesDetail') },
  },
]

/**
 * `direct_tool_response_mode` (Spec 102) — how each entry of a direct-surface
 * tools/list is rendered. Same tools, same names, same annotations either way.
 * The savings quoted are the measured ones from the shipped feature, not the
 * original projection: SC-001 was restated because names and descriptions, not
 * schemas, dominate these corpora.
 */
export const DIRECT_TOOL_RESPONSE_MODES: SerializationModeMeta[] = [
  {
    value: 'full',
    get label() { return i18n.global.t('misc.routingMode.fullSchemas') },
    get summary() { return i18n.global.t('misc.routingMode.directFullSummary') },
    get detail() { return i18n.global.t('misc.routingMode.directFullDetail') },
  },
  {
    value: 'deferred',
    get label() { return i18n.global.t('misc.routingMode.signatures') },
    get summary() { return i18n.global.t('misc.routingMode.directSignaturesSummary') },
    get detail() { return i18n.global.t('misc.routingMode.directSignaturesDetail') },
  },
]

/** Metadata for a serialization value, falling back to full — the default. */
export function serializationModeMeta(
  axis: SerializationModeMeta[],
  value: string | undefined | null
): SerializationModeMeta {
  return axis.find((m) => m.value === value) ?? axis[0]
}

/**
 * Which surface each serialization axis governs right now. Both axes are always
 * in effect SOMEWHERE — the dedicated endpoints never go away — so the switcher
 * names the endpoint rather than greying an axis out as inactive.
 *
 * Code-execution mode is deliberately NOT counted for the retrieve axis: that
 * surface pins itself to full schemas because describe_tool is not exposed on
 * it (Spec 085 FR-011), so a compact setting would point the agent at a tool it
 * cannot call. Claiming /mcp there would be a lie the operator could act on.
 */
export function toolResponseSurface(routingMode: string | undefined | null): string {
  return routingMode === 'retrieve_tools' || !routingMode ? '/mcp · /mcp/call' : '/mcp/call'
}

export function directToolResponseSurface(routingMode: string | undefined | null): string {
  return routingMode === 'direct' ? '/mcp · /mcp/all' : '/mcp/all'
}

/** Why the retrieve axis does not reach /mcp under code execution. */
export const TOOL_RESPONSE_CODE_EXEC_NOTE = () => i18n.global.t('misc.routingMode.codeExecNote')

export const TOOL_RESPONSE_CODE_EXEC_HINT = () => i18n.global.t('misc.routingMode.codeExecHint')
