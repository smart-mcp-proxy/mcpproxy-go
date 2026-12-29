/**
 * Presentation helper for the security overview's `signature_bundle`
 * descriptor (spec 086 FR-019, GH #938 finding 2).
 *
 * Before this existed, no supported surface could answer "which signatures is
 * my proxy actually running, and how old are they?" — the offline TPA corpus
 * was embed-only, its single load report went to an unconfigured logger, and
 * neither the REST API nor the UI carried a version, count, or freshness
 * signal. A years-stale corpus was indistinguishable from a fresh export.
 */

import { i18n } from '@/i18n'

export interface SignatureBundle {
  source?: string
  path?: string
  bundle_version?: string
  schema_version?: string
  signature_count?: number
  runnable_rules?: number
  skipped_rules?: number
  declared_skipped?: number
  generated_at?: string
  fingerprint?: string
  loaded_at?: string
  load_error?: string
  // --- Spec 101 FR-020 (contracts/bundle-status-surface.md) ---
  full_digest?: string
  sequence?: string
  authority?: string
  trust_epoch?: number
  signature_verified?: boolean
  staleness_days?: number
  coverage_degraded?: boolean
  degraded_reason?: string
  pinned?: boolean
  rollback?: boolean
  last_rejection?: BundleRejection | null
  // --- Spec 087 / Spec 101 US3 freshness fields (tasks B15) ---
  last_checked_at?: string
  last_activated_at?: string
  stale?: boolean
  stale_after_days?: number
  refresh?: BundleRefresh | null
  reprotect?: BundleReprotect | null
}

/** Refresh-cycle status. Carries the fetch HOST only, never the URL. */
export interface BundleRefresh {
  fetch_enabled?: boolean
  fetch_host?: string
  interval_seconds?: number
  last_trigger?: string
  last_outcome?: string
  last_reason?: string
  /** The fetch leg's own last answer, apart from the merged cycle outcome. */
  fetch_state?: string
  fetch_reason?: string
  last_attempt_at?: string
  consecutive_failures?: number
  next_check_at?: string
}

/** Post-activation re-protection sweep status (Spec 101 FR-019). */
export interface BundleReprotect {
  state?: string
  reason?: string
  last_completed_at?: string
  servers_scanned?: number
  servers_with_hits?: number
}

export interface BundleRejection {
  reason: string
  detail?: string
  at?: string
}

export interface IdentityRow {
  label: string
  value: string
}

export interface DegradedCoverage {
  reason: string
  /** Plain-language why, ending with what happens to scan-mode auto-approval. */
  explanation: string
}

export interface LastRejectionSummary {
  reason: string
  label: string
  detail: string
  at: string
}

/** B16-style conditions: states of the refresh itself that need attention. */
export type RefreshProblemKind = 'stale' | 'stuck' | 'fetch_inactive'

export interface RefreshProblem {
  kind: RefreshProblemKind
  /** Plain-language why, carrying no digest, path, URL or host. */
  explanation: string
}

export interface SignatureBundleSummary {
  /** Stat title. */
  title: string
  /** Big number: how many rules are LIVE in the offline tier. */
  value: string
  /** One-line provenance under the number. */
  detail: string
  /** Hover text carrying freshness + identity + any load failure. */
  tooltip: string
  /** Tailwind/DaisyUI tone class; empty means default. */
  tone: string
  /** 12-hex human label ('' when unknown). */
  shortFingerprint: string
  /** Complete SHA-256 ('' when the daemon does not report it) — shown on demand. */
  fullDigest: string
  /** Sequence / authority / epoch / signature / age rows, only those reported. */
  identity: IdentityRow[]
  /** Non-null ONLY when coverage is degraded: the one state that needs action. */
  degraded: DegradedCoverage | null
  /** Most recent refused candidate; last-known-good is still serving. */
  lastRejection: LastRejectionSummary | null
  /**
   * The first B16-style refresh condition (stale corpus, stuck on
   * last-known-good, fetch configured but inactive), or null. Separate from
   * `degraded`, which stays coverage-only.
   */
  refreshProblem: RefreshProblem | null
  /** Every refresh condition that holds, in priority order. */
  refreshProblems: RefreshProblem[]
  pinned: boolean
  rollback: boolean
}

const degradedText = (reason: string): string | undefined => {
  const t = i18n.global.t
  switch (reason) {
    case 'unsigned_external_active': return t('misc.signatureBundle.degradedUnsignedExternalActive')
    case 'embedded_below_watermark': return t('misc.signatureBundle.degradedEmbeddedBelowWatermark')
    case 'operator_bundle_missing': return t('misc.signatureBundle.degradedOperatorBundleMissing')
    case 'operator_authority_unbaselined': return t('misc.signatureBundle.degradedOperatorAuthorityUnbaselined')
    default: return undefined
  }
}

/** Plain-language explanation for a degraded_reason; unknown codes stay visible. */
export function describeDegradedReason(reason: string | undefined): string {
  const t = i18n.global.t
  const known = reason ? degradedText(reason) : undefined
  const why = known ?? (reason
    ? t('misc.signatureBundle.coverageDegradedReason', { reason })
    : t('misc.signatureBundle.coverageDegraded'))
  return `${why} ${t('misc.signatureBundle.suspended')}`
}

function rejectionLabel(reason: string): string {
  const t = i18n.global.t
  switch (reason) {
    case 'tamper': return t('misc.signatureBundle.rejectionTamper')
    case 'downgrade': return t('misc.signatureBundle.rejectionDowngrade')
    case 'stale_epoch_replay': return t('misc.signatureBundle.rejectionStaleEpochReplay')
    case 'epoch_ahead': return t('misc.signatureBundle.rejectionEpochAhead')
    case 'unsigned_refused_by_ratchet': return t('misc.signatureBundle.rejectionUnsignedRefusedByRatchet')
    case 'signature_required': return t('misc.signatureBundle.rejectionSignatureRequired')
    case 'authority_not_active': return t('misc.signatureBundle.rejectionAuthorityNotActive')
    case 'rollback_target_mismatch': return t('misc.signatureBundle.rejectionRollbackTargetMismatch')
    case 'deny_listed': return t('misc.signatureBundle.rejectionDenyListed')
    case 'gate_failure': return t('misc.signatureBundle.rejectionGateFailure')
    case 'ceiling_exceeded': return t('misc.signatureBundle.rejectionCeilingExceeded')
    case 'not_regular_file': return t('misc.signatureBundle.rejectionNotRegularFile')
    case 'read_timeout': return t('misc.signatureBundle.rejectionReadTimeout')
    case 'read_error': return t('misc.signatureBundle.rejectionReadError')
    case 'sidecar_invalid': return t('misc.signatureBundle.rejectionSidecarInvalid')
    case 'key_not_trusted': return t('misc.signatureBundle.rejectionKeyNotTrusted')
    case 'invalid_bundle': return t('misc.signatureBundle.rejectionInvalidBundle')
    case 'state_commit_failed': return t('misc.signatureBundle.rejectionStateCommitFailed')
    default: return reason.replace(/_/g, ' ')
  }
}

function days(n: number): string {
  return i18n.global.t('misc.signatureBundle.days', { count: n })
}

const outcomeLabel = (outcome: string): string => {
  const t = i18n.global.t
  switch (outcome) {
    case 'activated': return t('misc.signatureBundle.outcomeActivated')
    // Neutral on purpose: `unchanged` also covers a candidate the pipeline already
    // refused, and `not_modified` only says the remote resource did not change.
    // Neither establishes that the serving corpus is current.
    case 'unchanged': return t('misc.signatureBundle.outcomeUnchanged')
    case 'not_modified': return t('misc.signatureBundle.outcomeNotModified')
    case 'rejected': return t('misc.signatureBundle.outcomeRejected')
    case 'fetch_unavailable': return t('misc.signatureBundle.outcomeFetchUnavailable')
    case 'channel_invalid': return t('misc.signatureBundle.outcomeChannelInvalid')
    case 'superseded': return t('misc.signatureBundle.outcomeSuperseded')
    case 'disabled': return t('misc.signatureBundle.outcomeDisabled')
    default: return words(outcome)
  }
}

const fetchReasonLabel = (reason: string): string => {
  const t = i18n.global.t
  switch (reason) {
    case 'network_error': return t('misc.signatureBundle.fetchReasonNetworkError')
    case 'timeout': return t('misc.signatureBundle.fetchReasonTimeout')
    case 'http_status': return t('misc.signatureBundle.fetchReasonHttpStatus')
    case 'rate_limited': return t('misc.signatureBundle.fetchReasonRateLimited')
    case 'fetch_off': return t('misc.signatureBundle.fetchReasonFetchOff')
    case 'no_url': return t('misc.signatureBundle.fetchReasonNoUrl')
    case 'invalid_url': return t('misc.signatureBundle.fetchReasonInvalidUrl')
    case 'no_trusted_signer': return t('misc.signatureBundle.fetchReasonNoTrustedSigner')
    case 'state_unavailable': return t('misc.signatureBundle.fetchReasonStateUnavailable')
    default: return words(reason)
  }
}

const reprotectReasonLabel = (reason: string): string => {
  return reason === 'auto_baseline_scan_off'
    ? i18n.global.t('misc.signatureBundle.reprotectAutoBaselineScanOff')
    : words(reason)
}

function words(code: string): string {
  return code.replace(/_/g, ' ')
}

/** `2026-10-21T06:00:00Z` -> `2026-10-21 06:00 UTC`; anything unparsable stays as sent. */
function formatWhen(iso: string): string {
  const t = Date.parse(iso)
  if (Number.isNaN(t)) return iso
  return `${new Date(t).toISOString().slice(0, 16).replace('T', ' ')} UTC`
}

function refreshRowValue(r: BundleRefresh): string {
  const t = i18n.global.t
  const outcome = r.last_outcome
  let text = outcome ? outcomeLabel(outcome) : t('misc.signatureBundle.noCycle')
  if (outcome && r.last_reason) {
    text += ` (${fetchReasonLabel(r.last_reason)})`
  }
  if (r.next_check_at) text += t('misc.signatureBundle.nextCheck', { when: formatWhen(r.next_check_at) })
  return text
}

function reprotectRowValue(r: BundleReprotect): string {
  let text = r.state ?? ''
  if (r.reason) text += ` (${reprotectReasonLabel(r.reason)})`
  if (typeof r.servers_scanned === 'number' && r.servers_scanned > 0) {
    text += `, ${i18n.global.t('misc.signatureBundle.serversMatched', { hits: r.servers_with_hits ?? 0, count: r.servers_scanned })}`
  }
  if (r.last_completed_at) text += i18n.global.t('misc.signatureBundle.lastCompleted', { when: formatWhen(r.last_completed_at) })
  return text
}

/** Reasons that mean "the pipeline correctly refused a replay"; never a problem. */
const QUIET_REJECTIONS = new Set(['downgrade', 'deny_listed'])
const FETCH_CONFIG_REASONS = new Set(['no_url', 'invalid_url', 'no_trusted_signer'])
const FAILURE_WARN_AT = 3

/**
 * The three B16 conditions, mirroring scanner.BundleDoctorWarnings so the Web UI
 * and `mcpproxy doctor` never disagree: a stale corpus on an install that can
 * refresh, a refresh stuck on last-known-good, and fetch configured but inactive.
 */
function refreshProblemsOf(b: SignatureBundle): RefreshProblem[] {
  const t = i18n.global.t
  const out: RefreshProblem[] = []
  const refresh = b.refresh ?? null
  const fetchOn = refresh?.fetch_enabled === true

  if (b.stale === true && (b.source === 'file' || b.source === 'fetch' || fetchOn)) {
    const age = typeof b.staleness_days === 'number'
      ? t('misc.signatureBundle.ageDays', { count: b.staleness_days })
      : t('misc.signatureBundle.pastThreshold')
    const threshold = typeof b.stale_after_days === 'number'
      ? t('misc.signatureBundle.threshold', { age: days(b.stale_after_days) })
      : ''
    out.push({
      kind: 'stale',
      explanation: t('misc.signatureBundle.corpusStale', { age, threshold }),
    })
  }

  const rej = b.last_rejection
  let stuck = ''
  if (rej && rej.reason && !QUIET_REJECTIONS.has(rej.reason)) {
    const since = Date.parse(b.last_activated_at ?? b.loaded_at ?? '')
    const at = Date.parse(rej.at ?? '')
    if (!Number.isNaN(at) && (Number.isNaN(since) || at > since)) {
      stuck = t('misc.signatureBundle.candidateRefused', { reason: rejectionLabel(rej.reason) })
    }
  }
  if (!stuck && (refresh?.consecutive_failures ?? 0) >= FAILURE_WARN_AT) {
    stuck = t('misc.signatureBundle.failedAttempts', { count: refresh!.consecutive_failures })
  }
  if (stuck) out.push({ kind: 'stuck', explanation: stuck })

  if (
    fetchOn &&
    refresh?.fetch_state === 'disabled' &&
    refresh.fetch_reason &&
    FETCH_CONFIG_REASONS.has(refresh.fetch_reason)
  ) {
    out.push({
      kind: 'fetch_inactive',
      explanation: t('misc.signatureBundle.fetchInactive', { reason: fetchReasonLabel(refresh.fetch_reason) }),
    })
  }
  return out
}

/**
 * Formats a bundle descriptor for the Security tab. Returns null when the
 * daemon reports nothing (an older backend), so the UI renders no empty
 * chrome rather than a misleading zero.
 */
export function formatSignatureBundle(
  bundle: SignatureBundle | null | undefined
): SignatureBundleSummary | null {
  if (!bundle || Object.keys(bundle).length === 0) return null

  const t = i18n.global.t
  const runnable = bundle.runnable_rules ?? 0
  const source = bundle.source || t('misc.signatureBundle.unknownSource')
  const version = bundle.bundle_version ? ` v${bundle.bundle_version}` : ''

  let detail = source === 'file' && bundle.path
    ? `${bundle.path}${version}`
    : `${source}${version}`

  const tooltipParts: string[] = []
  if (bundle.generated_at) tooltipParts.push(t('misc.signatureBundle.generated', { when: bundle.generated_at }))
  if (bundle.fingerprint) tooltipParts.push(t('misc.signatureBundle.fingerprint', { fingerprint: bundle.fingerprint }))
  if (typeof bundle.skipped_rules === 'number' || typeof bundle.declared_skipped === 'number') {
    tooltipParts.push(
      t('misc.signatureBundle.skippedCounts', { notRunnable: bundle.skipped_rules ?? 0, declared: bundle.declared_skipped ?? 0 })
    )
  }

  let tone = ''
  if (bundle.load_error) {
    // The configured bundle could not be loaded; the previously active corpus
    // is still live. Say so — the counts alone would imply all is well.
    tone = 'text-warning'
    detail = t('misc.signatureBundle.loadFailed', { detail })
    tooltipParts.push(bundle.load_error)
  }
  // Degraded coverage needs action, so it gets the warning tone (the banner
  // carries the why). Zero runnable rules below still outranks it.
  const isDegraded = bundle.coverage_degraded === true
  if (isDegraded && tone === '') tone = 'text-warning'
  if (runnable === 0) {
    // Zero runnable rules means offline TPA coverage is OFF: nothing is being
    // matched, so a scan verdict carries no signal at all. This outranks the
    // load-error warning — a plain "0" in the default tone read as healthy.
    tone = 'text-error'
    detail = t('misc.signatureBundle.noSignaturesRunning', { detail })
  }

  const fullDigest = bundle.full_digest || ''
  const shortFingerprint = bundle.fingerprint || fullDigest.slice(0, 12)

  const identity: IdentityRow[] = []
  if (bundle.sequence) identity.push({ label: t('misc.signatureBundle.labelSequence'), value: bundle.sequence })
  if (bundle.authority) identity.push({ label: t('misc.signatureBundle.labelAuthority'), value: bundle.authority })
  if (typeof bundle.trust_epoch === 'number') {
    identity.push({ label: t('misc.signatureBundle.labelTrustEpoch'), value: String(bundle.trust_epoch) })
  }
  identity.push({
    label: t('misc.signatureBundle.labelSignature'),
    value: bundle.signature_verified ? t('misc.signatureBundle.verified') : t('misc.signatureBundle.notVerified'),
  })
  if (typeof bundle.staleness_days === 'number') {
    identity.push({ label: t('misc.signatureBundle.labelAge'), value: days(bundle.staleness_days) })
  }
  // Spec 087 FR-017: when the corpus was last checked and activated, how the
  // last refresh cycle went, and the re-protection sweep. Each row appears only
  // when the daemon reports it, so an older backend renders exactly as before.
  if (bundle.last_checked_at) {
    identity.push({ label: t('misc.signatureBundle.labelLastChecked'), value: formatWhen(bundle.last_checked_at) })
  }
  if (bundle.last_activated_at) {
    identity.push({ label: t('misc.signatureBundle.labelLastActivated'), value: formatWhen(bundle.last_activated_at) })
  }
  const refresh = bundle.refresh ?? null
  if (refresh && (refresh.last_outcome || refresh.next_check_at)) {
    identity.push({ label: t('misc.signatureBundle.labelRefresh'), value: refreshRowValue(refresh) })
  }
  if (refresh?.fetch_enabled && refresh.fetch_host) {
    identity.push({ label: t('misc.signatureBundle.labelFetchHost'), value: refresh.fetch_host })
  }
  if (bundle.reprotect?.state) {
    identity.push({ label: t('misc.signatureBundle.labelReprotection'), value: reprotectRowValue(bundle.reprotect) })
  }

  const rej = bundle.last_rejection
  const lastRejection: LastRejectionSummary | null = rej && rej.reason
    ? { reason: rej.reason, label: rejectionLabel(rej.reason), detail: rej.detail ?? '', at: rej.at ?? '' }
    : null

  const refreshProblems = refreshProblemsOf(bundle)

  return {
    title: t('misc.signatureBundle.title'),
    value: String(runnable),
    detail,
    tooltip: tooltipParts.join(' · '),
    tone,
    shortFingerprint,
    fullDigest,
    identity,
    degraded: isDegraded
      ? { reason: bundle.degraded_reason ?? '', explanation: describeDegradedReason(bundle.degraded_reason) }
      : null,
    lastRejection,
    refreshProblem: refreshProblems[0] ?? null,
    refreshProblems,
    pinned: bundle.pinned === true,
    rollback: bundle.rollback === true,
  }
}
