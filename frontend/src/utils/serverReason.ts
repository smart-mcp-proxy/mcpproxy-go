import { i18n } from '@/i18n'
import type { Server } from '@/types'
import { healthStatusLabel, healthStatusText } from '@/utils/health'
import { effectiveStatus } from '@/utils/serversList'

// Translated on access, never at module load: the locale can change at runtime.
const t = (key: string, params?: Record<string, unknown>, plural?: number): string =>
  plural !== undefined
    ? i18n.global.t(key, params ?? {}, plural)
    : params
      ? i18n.global.t(key, params)
      : i18n.global.t(key)

// Spec 134 FR-022: the one-line reason of a Servers row. Pure; never invents
// text: every word comes from a known pattern table, the structured diagnostic,
// the last error, `health.summary` or the status label.

const REAUTH_CODES = ['MCPX_OAUTH_REAUTH_REQUIRED', 'MCPX_OAUTH_REFRESH_EXPIRED', 'MCPX_OAUTH_REFRESH_403']

interface Pattern {
  codes?: string[]
  /** Applied only when the core attached no classified diagnostic code (a code wins over free text). */
  text?: RegExp
  sentence: (server: Server) => string
}

// Order matters: the first pattern that matches wins.
const PATTERNS: Pattern[] = [
  {
    codes: ['MCPX_STDIO_EXIT_BEFORE_INITIALIZE'],
    text: /process exited before completing|exited before (completing|initializ)/i,
    sentence: () => t('servers.reason.serverExited'),
  },
  {
    codes: ['MCPX_STDIO_SPAWN_ENOENT', 'MCPX_DOCKER_EXEC_NOT_FOUND'],
    text: /executable file not found|command not found|not found in \$?path/i,
    sentence: s => {
      const name = s.command || /exec: "([^"]+)"/.exec(`${s.last_error ?? ''} ${s.diagnostic?.cause ?? ''}`)?.[1]
      return name ? t('servers.reason.commandNotFoundName', { name }) : t('servers.reason.commandNotFound')
    },
  },
  {
    codes: ['MCPX_HTTP_CONN_REFUSED'],
    text: /connection refused|econnrefused/i,
    sentence: () => t('servers.reason.connectionRefused'),
  },
  {
    codes: REAUTH_CODES,
    text: /refresh token.*(expired|revoked)|invalid_grant/i,
    sentence: () => t('servers.reason.signInExpired'),
  },
  {
    codes: ['MCPX_CONFIG_MISSING_SECRET'],
    text: /(secret|keyring|environment variable).{0,40}(not found|missing|unresolved|not set|could not)/i,
    sentence: () => t('servers.reason.missingSecret'),
  },
  {
    codes: ['MCPX_HTTP_TIMEOUT', 'MCPX_STDIO_HANDSHAKE_TIMEOUT'],
    text: /timed? ?out|deadline exceeded/i,
    sentence: () => t('servers.reason.timedOut'),
  },
  {
    codes: ['MCPX_CONFIG_PARSE_ERROR'],
    text: /invalid (config|configuration)|config(uration)? (is )?invalid/i,
    sentence: () => t('servers.reason.invalidConfiguration'),
  },
]

// The core launches a stdio command through the user's shell. When the command
// does not exist the shell starts, prints its own "not found" line and exits,
// so the core classifies the failure as an exit during startup
// (MCPX_STDIO_EXIT_BEFORE_INITIALIZE), not a failed spawn. This reads that line.
//
// It answers yes only for a line that begins with a shell's own prefix and
// names exactly the configured command (same case):
//
//   zsh:1: command not found: NAME          zsh:1: no such file or directory: PATH
//   bash: line 1: NAME: command not found   bash: line 1: PATH: No such file or directory
//   sh: 1: NAME: not found                  /bin/sh: 1: exec: NAME: not found
//   fish: Unknown command: NAME             fish: Unknown command 'NAME'
//   'NAME' is not recognized as an internal or external command,   (cmd.exe; '"NAME"' for a quoted path)
//
// The core embeds the child's stderr one line each, as `  | <line>`, a run of
// equal lines as `  | <line> (repeated N×)`, and appends `: <cause>` to the
// last one (formatRecentStderr, enrichTransportClosedError).
//
// A missing file the server itself reports, or a shell line naming another
// program (npx could not find node), is not the configured command missing.
// A server that started and then ran its own command name through a shell that
// could not find it prints the same line; the reason is true there as well
// (a shell could not find that command), and the full stderr is one click away.
const LINE_START = String.raw`^\s*(?:\|\s)?`
const SHELL_PREFIX = String.raw`${LINE_START}(?:/[\w./-]*/)?(?:zsh|bash|sh|dash|ash|ksh)(?::\s?(?:line\s)?\d+)?:\s`
const SHELL_LINE_END = String.raw`(?=$|: | \(repeated \d+×\))`
const NO_FILE = '[Nn]o such file or directory'
const MAX_SHELL_LINE = 1024

function shellMissedCommand(command: string | undefined, text: string): boolean {
  if (!command || !text || command.length > 512) return false
  // No `i` flag: the command is compared as written.
  const name = command.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
  const nameLast = new RegExp(`${SHELL_PREFIX}(?:${NO_FILE}|command not found): ${name}${SHELL_LINE_END}`)
  const nameFirst = new RegExp(`${SHELL_PREFIX}(?:exec: )?${name}: (?:${NO_FILE}|command not found|not found)${SHELL_LINE_END}`)
  const fish = new RegExp(`${LINE_START}fish: Unknown command(?:: ${name}| '${name}')${SHELL_LINE_END}`)
  // cmd.exe echoes the command as it was passed: a path with spaces arrives in double quotes.
  const cmdExe = new RegExp(`${LINE_START}'(?:${name}|"${name}")' is not recognized as an internal or external command`)
  const forms = [nameLast, nameFirst, fish, cmdExe]
  return text.split(/\r?\n/).some(line => line.length <= MAX_SHELL_LINE && forms.some(form => form.test(line)))
}

function oneLine(text: string): string {
  return text.replace(/\s+/g, ' ').trim()
}

function lastSegment(raw: string): string {
  const parts = raw.split(': ')
  return parts[parts.length - 1] || raw
}

/** Known failure pattern in the diagnostic, the last error or the health detail. */
export function failurePattern(server: Server): string {
  const code = (server.diagnostic?.code ?? server.error_code ?? '').toUpperCase()
  const haystack = [server.diagnostic?.user_message, server.diagnostic?.cause, server.last_error, server.health?.detail]
    .filter((v): v is string => !!v)
    .join('\n')
  // An exit during startup (or an unclassified failure) whose stderr is the
  // shell saying it could not find the configured command is that command missing.
  if ((!code || code === 'MCPX_UNKNOWN_UNCLASSIFIED' || code === 'MCPX_STDIO_EXIT_BEFORE_INITIALIZE') && shellMissedCommand(server.command, haystack)) {
    return t('servers.reason.commandNotFoundName', { name: server.command })
  }
  // A classified code is authoritative: check every pattern's codes first, and
  // fall to free text only when the core attached no code (or an unclassified one).
  for (const p of PATTERNS) {
    if (code && p.codes?.includes(code)) return p.sentence(server)
  }
  if (code && code !== 'MCPX_UNKNOWN_UNCLASSIFIED') return ''
  for (const p of PATTERNS) {
    if (haystack && p.text?.test(haystack)) return p.sentence(server)
  }
  return ''
}

// The core words a healthy connection "Connected (N tools)". A display layer
// translates that known summary shape (the backend stays language-neutral);
// every other summary is shown as the core wrote it.
const CONNECTED_SUMMARY = /^Connected \((\d+) tools?\)$/

function localizedSummary(summary: string): string {
  const connected = CONNECTED_SUMMARY.exec(summary)
  if (connected) {
    const count = Number(connected[1])
    return t('servers.reason.connected', { count }, count)
  }
  return oneLine(summary)
}

export function serverReason(server: Server): string {
  const status = effectiveStatus(server)
  const health = server.health
  // A usable server's old error is not its reason: the summary says what it is.
  if (status !== 'ready') {
    const known = failurePattern(server)
    if (known) return known
  }
  // The structured diagnostic's message, then, while administratively enabled,
  // the core's plain-language summary ("Host not found") over the raw last
  // error. For a disabled or quarantined server that summary describes the
  // admin state, so the last error's root cause comes first.
  const message = server.diagnostic?.user_message
  if (message) return oneLine(message)
  const label = health?.status ? healthStatusLabel(health.status) : ''
  if (health?.summary && health.admin_state === 'enabled' && server.enabled && health.summary !== label) return localizedSummary(health.summary)
  if (server.last_error) return oneLine(lastSegment(server.last_error))
  // Disable updates `enabled` before `health` is refreshed: never show the old summary of a server just switched off.
  if (!server.enabled && health?.status === 'disabled') return label
  if (health?.summary) return localizedSummary(health.summary)
  if (health?.status) return label
  // A payload with a health object but neither status nor summary, or an old
  // core with none: the present legacy words (never "Connected" for a server
  // the core reported unusable).
  if (health) return healthStatusText(health, server.connected)
  if (server.connected) return t('servers.reason.connectedLegacy')
  if (server.connecting) return t('servers.reason.connecting')
  return t('servers.reason.disconnected')
}
