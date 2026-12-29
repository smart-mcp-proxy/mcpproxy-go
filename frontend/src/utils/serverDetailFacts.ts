// Spec 134 FR-020 / FR-030 / FR-035: the facts the Servers list no longer
// shows are on the first screen of server detail. Pure functions so the
// wording and the links are testable. Nothing here invents data: every value
// is read from the server payload the page already has.
import type { Server } from '@/types'
import { i18n } from '@/i18n'
import { deriveTrustModeState, TRUST_MODES } from '@/utils/trustMode'

export interface TrustFact { label: string; title: string; invalid: boolean }

/** Effective trust mode, with the tooltip text the card used (fail closed on an unknown value). */
export function trustFact(server: Pick<Server, 'trust_mode'>): TrustFact {
  const state = deriveTrustModeState(server.trust_mode)
  const meta = TRUST_MODES.find(m => m.mode === state.effective) ?? TRUST_MODES[TRUST_MODES.length - 1]
  if (state.isInvalid) {
    return { label: meta.label, invalid: true, title: i18n.global.t('misc.serverDetailFacts.trustModeInvalid', { raw: state.raw, label: meta.label, description: meta.description }) }
  }
  const prefix = state.isDefault
    ? i18n.global.t('misc.serverDetailFacts.trustModeDefault', { label: meta.label })
    : i18n.global.t('misc.serverDetailFacts.trustMode', { label: meta.label })
  return { label: meta.label, invalid: false, title: `${prefix} — ${meta.description}` }
}

export interface HeldCounts { pending: number; changed: number; total: number; text: string }

export function heldCounts(server: Pick<Server, 'quarantine'>): HeldCounts {
  const q = server.quarantine
  const pending = q?.pending_count ?? 0
  const changed = q?.changed_count ?? 0
  const total = pending + changed
  let text = ''
  if (changed > 0 && pending > 0) text = i18n.global.t('misc.serverDetailFacts.pendingChanged', { pending, changed })
  else if (changed > 0) text = i18n.global.t('misc.serverDetailFacts.changedTools', { count: changed })
  else if (pending > 0) text = i18n.global.t('misc.serverDetailFacts.pendingTools', { count: pending })
  return { pending, changed, total, text }
}

export interface ScanFact { text: string; tone: 'ok' | 'review' | 'error' | 'neutral'; warnings: number }

/** The scan verdict. A clean scan is never presented as approval: a quarantined server or held tools demote it. */
export function scanFact(server: Pick<Server, 'security_scan' | 'quarantined' | 'quarantine'>): ScanFact | null {
  const scan = server.security_scan
  if (!scan || !scan.status || scan.status === 'not_scanned') return null
  const held = heldCounts(server).total
  const warnings = scan.finding_counts?.warning ?? 0
  if (server.quarantined) {
    const note = (): Record<string, string> => {
      const t = i18n.global.t
      return {
        scanning: t('misc.serverDetailFacts.scanScanning'),
        failed: t('misc.serverDetailFacts.scanFailedReview'),
        clean: t('misc.serverDetailFacts.scanCleanReview'),
        warnings: t('misc.serverDetailFacts.scanWarningsReview', { count: warnings }),
        dangerous: t('misc.serverDetailFacts.scanDangerousReview'),
      }
    }
    return { text: note()[scan.status] ?? '', tone: scan.status === 'dangerous' || scan.status === 'failed' ? 'error' : 'review', warnings }
  }
  switch (scan.status) {
    case 'clean':
      return held > 0
        ? { text: i18n.global.t('misc.serverDetailFacts.cleanScanHeld', { count: held }, held), tone: 'review', warnings }
        : { text: i18n.global.t('misc.serverDetailFacts.scanClean'), tone: 'ok', warnings }
    case 'warnings': return { text: i18n.global.t('misc.serverDetailFacts.scanWarnings', { count: warnings }), tone: 'review', warnings }
    case 'dangerous': return { text: i18n.global.t('misc.serverDetailFacts.scanDangerous'), tone: 'error', warnings }
    case 'failed': return { text: i18n.global.t('misc.serverDetailFacts.scanFailed'), tone: 'error', warnings }
    case 'scanning': return { text: i18n.global.t('misc.serverDetailFacts.scanning'), tone: 'neutral', warnings }
    default: return null
  }
}

export interface DiagnosticText { label: string; value: string }

/** Everything the first screen's "Full diagnostic" control shows, untruncated and in a stable order. */
export function diagnosticSections(server: Server): DiagnosticText[] {
  const out: DiagnosticText[] = []
  const h = server.health
  if (h?.summary) out.push({ label: i18n.global.t('misc.serverDetailFacts.summary'), value: h.summary })
  if (h?.detail) out.push({ label: i18n.global.t('misc.serverDetailFacts.detail'), value: h.detail })
  if (h?.action) out.push({ label: i18n.global.t('misc.serverDetailFacts.suggestedAction'), value: h.action })
  const d = server.diagnostic
  if (d) {
    out.push({ label: i18n.global.t('misc.serverDetailFacts.diagnosticCode'), value: d.code })
    if (d.cause) out.push({ label: i18n.global.t('misc.serverDetailFacts.cause'), value: d.cause })
    if (d.user_message) out.push({ label: i18n.global.t('misc.serverDetailFacts.message'), value: d.user_message })
    if (d.docs_url) out.push({ label: i18n.global.t('misc.serverDetailFacts.docs'), value: d.docs_url })
  }
  if (server.last_error) out.push({ label: i18n.global.t('misc.serverDetailFacts.rawError'), value: server.last_error })
  return out
}

export type AttentionTarget = 'held-tools' | 'scan' | 'health-action'
export interface AttentionLine { id: AttentionTarget; text: string }

/**
 * FR-035: things to act on that are below the first screen. One summary line
 * each; the page links every line to its target and reveals it.
 */
export function attentionLines(server: Server, opts: { primaryAction?: string; primaryLabel?: string } = {}): AttentionLine[] {
  const lines: AttentionLine[] = []
  const held = heldCounts(server)
  if (held.total > 0) lines.push({ id: 'held-tools', text: i18n.global.t('misc.serverDetailFacts.reviewThem', { text: held.text || i18n.global.t('misc.serverDetailFacts.heldFallback', { count: held.total }) }) })
  const scan = scanFact(server)
  if (server.security_scan && (server.security_scan.status === 'dangerous' || server.security_scan.status === 'failed' || server.security_scan.status === 'warnings')) {
    lines.push({ id: 'scan', text: i18n.global.t('misc.serverDetailFacts.openScanResults', { text: scan?.text ?? i18n.global.t('misc.serverDetailFacts.scanNeedsLook') }) })
  }
  if (opts.primaryAction && opts.primaryLabel) lines.push({ id: 'health-action', text: i18n.global.t('misc.serverDetailFacts.howToFix') })
  return lines
}
