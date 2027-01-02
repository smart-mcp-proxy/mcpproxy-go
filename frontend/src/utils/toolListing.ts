import type { ReviewTool, ToolIconData } from '@/types/api'

// Spec 137: the tool listing fields of an upstream (title, icons, defer_loading,
// task_support) as the Web UI shows them.

export interface ToolNameFields { name: string; title?: string; annotations?: { title?: string } | null }

/** FR-021: the emitted title, else the emitted annotations.title, else the raw name. */
export function toolDisplayName(tool: ToolNameFields): string {
  return tool.title || tool.annotations?.title || tool.name
}

/** The display name when it is not the raw name; '' otherwise. */
export function toolTitle(tool: ToolNameFields): string {
  const shown = toolDisplayName(tool)
  return shown === tool.name ? '' : shown
}

export type ToolIconChoice = { kind: 'data'; src: string } | { kind: 'remote'; src: string; host: string }

/**
 * The icon to show: an embedded image when the tool has one, else an https icon, which the caller must not request before the user asks. Any
 * other address is ignored, whatever the core sent. Among several, the one for the
 * page's theme wins, then the size nearest 32px, then the listed order.
 */
export function toolIconChoice(icons: ToolIconData[] | undefined | null, dark = false): ToolIconChoice | null {
  let remote: ToolIconChoice | null = null
  const wrongTheme = dark ? 'light' : 'dark'
  const rank = (i: ToolIconData) => (i.theme === wrongTheme ? 1e6 : 0) + sizeDistance(i.sizes)
  for (const { src } of [...(icons ?? [])].sort((a, b) => rank(a) - rank(b))) {
    if (/^data:image\//i.test(src)) return { kind: 'data', src }
    if (remote || !/^https:\/\//i.test(src)) continue
    try { remote = { kind: 'remote', src, host: new URL(src).host } } catch { /* not an address */ }
  }
  return remote
}

function sizeDistance(sizes: string[] | undefined): number {
  const widths = (sizes ?? []).map(s => (s === 'any' ? 32 : parseInt(s, 10))).filter(Number.isFinite)
  return widths.length > 0 ? Math.min(...widths.map(w => Math.abs(w - 32))) : 0
}

const TITLE_INVALID: Record<string, string> = {
  too_long: 'it is longer than 256 characters',
  control_char: 'it holds a control character',
  bidi_control: 'it holds a text-direction control character',
}
export function titleInvalidText(reason: string): string {
  return TITLE_INVALID[reason] ?? reason
}

const TITLE_HELD: Record<string, string> = {
  scan_findings: 'The scan of this title found something',
  scan_coverage: 'The scan of this title could not be completed',
  manual: 'This server is set to manual review',
  awaiting_contract: 'The tool itself waits for review',
}
export function titleHeldText(reason: string): string {
  return TITLE_HELD[reason] ?? 'Waiting for review'
}

/** Whether the review on screen can approve this tool's waiting titles now. */
export function titleApprovable(tool: ReviewTool, quarantined: boolean): boolean {
  return (quarantined ? tool.title_approvable_with_server : tool.title_approvable) === true
}

/** What a tick stands for: the titles the reviewer saw. Another value drops the tick. */
export function titleReviewKey(tool: ReviewTool): string {
  return JSON.stringify([tool.current_hash ?? '', tool.pending_title ?? '', tool.pending_annotations_title ?? ''])
}

export function titlesWaitingText(count: number): string {
  return `${count} tool ${count === 1 ? 'title' : 'titles'}`
}
