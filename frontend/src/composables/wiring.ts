// Shared by the wiring diagram and its detail popover: one status vocabulary, one tone map, one label shortener.
export type WireTone = 'ok' | 'warn' | 'err' | 'off'

// Domain nodes: serving | pending_dns | failed. Other kinds keep the status their own part reports.
const TONE: Record<string, WireTone> = {
  ok: 'ok', healthy: 'ok', running: 'ok', serving: 'ok', active: 'ok', ready: 'ok', bound: 'ok', succeeded: 'ok',
  over_quota: 'err', failing: 'err', unhealthy: 'err', failed: 'err', error: 'err', lost: 'err',
  stale: 'warn', pending: 'warn', pending_dns: 'warn', scaling: 'warn', starting: 'warn', deploying: 'warn',
  disabled: 'off', sleeping: 'off', suspended: 'off', stopped: 'off',
}
export const toneOf = (s: string): WireTone => TONE[s.toLowerCase()] ?? (/fail|error|over/i.test(s) ? 'err' : /pend|stale/i.test(s) ? 'warn' : 'off')

const TEXT: Record<string, string> = { pending_dns: 'pending DNS', over_quota: 'over quota' }
// "pending_dns" -> "pending DNS", "Bound" -> "bound": lower case, no snake_case.
export const statusText = (s: string) => TEXT[s] ?? s.replace(/_/g, ' ').toLowerCase()

// Shorten in the middle so both ends of a host stay readable: "my-long-subdomain.exam…ple.org".
export function midEllipsis(s: string, max: number): string {
  if (s.length <= max || max < 8) return s
  const keep = max - 1
  const tail = Math.ceil(keep * 0.4)
  return `${s.slice(0, keep - tail)}…${s.slice(s.length - tail)}`
}

export const pctOf = (used: number | null | undefined, cap: number | null | undefined) => (used != null && cap ? Math.round((used / cap) * 100) : null)
