// Deep-scan state helpers for the Security page (pure, unit-tested).
//
// The page's one job is telling the truth about what a scan will actually run:
// a scanner row must never read "enabled" in green while the deep-scan layer
// that would run it is off — that mismatch is exactly what confused operators
// (owner report, 2026-08-04: five enabled scanners, every report tpa-only).

import { i18n } from '@/i18n'

const t = (key: string, params?: Record<string, unknown>): string =>
  params ? i18n.global.t(key, params) : i18n.global.t(key)

/** The shape these helpers need from a scanner-list entry. */
export interface ScannerLike {
  status?: string
  docker_image?: string
}

/** Scanner statuses that mean "the operator has turned this scanner on". */
const enabledStatuses = new Set(['installed', 'configured'])

export function isScannerEnabled(status: string): boolean {
  return enabledStatuses.has(status)
}

/**
 * Deep scan governs only Docker-based scanners. The built-in baseline
 * (`tpa-descriptions`) is in the same list with no docker_image and ALWAYS
 * runs — counting it as "won't run" would be the same lie in the other
 * direction.
 */
export function isDockerScanner(scanner: ScannerLike): boolean {
  return Boolean(scanner.docker_image)
}

/**
 * Whether a row must show the "won't run" truth instead of a green "enabled":
 * a Docker scanner is on, but the deep-scan layer that would run it is off.
 * `null` deep-scan state (config not loaded yet) never accuses — the green
 * badge stays until the truth is known.
 */
export function scannerWontRun(scanner: ScannerLike, deepScanEnabled: boolean | null): boolean {
  return (
    deepScanEnabled === false &&
    isDockerScanner(scanner) &&
    isScannerEnabled(String(scanner.status ?? ''))
  )
}

/** Docker scanners the operator has turned on — the ones deep scan governs. */
export function enabledDockerScanners(scanners: ScannerLike[]): number {
  return scanners.filter(s => isDockerScanner(s) && isScannerEnabled(String(s.status ?? ''))).length
}

/**
 * Tooltip for the page-level "Scan All Servers" action.
 *
 * Docker is NOT a precondition for scanning: the offline baseline scanner is
 * built into mcpproxy and runs in-process for every server. Only the optional
 * deep scanners need Docker. The old copy ("Docker is required to run security
 * scanners") came with a hard `disabled` on the button, which left a default
 * install — no Docker, no installed scanner — with no way to scan at all, the
 * same bug already fixed for the per-server Scan Now button (spec 088 FR-016).
 */
export function scanAllTooltip(dockerAvailable: boolean | null | undefined): string {
  if (dockerAvailable === false) {
    return t('security.deepScan.tooltip.dockerUnavailable')
  }
  return t('security.deepScan.tooltip.baselineOnly')
}

/**
 * The master card's one-line status. Names what a scan will do right now,
 * from the operator's side of the screen.
 */
export function deepScanSummary(enabled: boolean | null, enabledScanners: number): string {
  if (enabled === null) {
    return t('security.deepScan.summary.checking')
  }
  if (enabled) {
    return t('security.deepScan.summary.enabled')
  }
  if (enabledScanners > 0) {
    return t('security.deepScan.summary.offWithScanners', { count: enabledScanners })
  }
  return t('security.deepScan.summary.offNoScanners')
}
