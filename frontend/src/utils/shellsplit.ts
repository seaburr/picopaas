// Split one shell-like line into argv without running a shell: whitespace separates words, '…' is literal,
// "…" allows \" and \\ escapes, a backslash outside quotes escapes the next character. Returns an error text
// instead of throwing so the form can show it live. No expansion of $VARS, globs or pipes (use sh -c "…" for those).
export function shellSplit(line: string): { argv: string[]; error: string } {
  const argv: string[] = []
  let cur = ''
  let inWord = false
  let q: '' | "'" | '"' = ''
  for (let i = 0; i < line.length; i++) {
    const c = line[i]
    if (q === "'") {
      if (c === "'") q = ''
      else cur += c
    } else if (q === '"') {
      if (c === '"') q = ''
      else if (c === '\\' && (line[i + 1] === '"' || line[i + 1] === '\\')) cur += line[++i]
      else cur += c
    } else if (c === "'" || c === '"') {
      q = c
      inWord = true
    } else if (c === '\\' && i + 1 < line.length) {
      cur += line[++i]
      inWord = true
    } else if (/\s/.test(c)) {
      if (inWord || cur) argv.push(cur)
      cur = ''
      inWord = false
    } else {
      cur += c
      inWord = true
    }
  }
  if (q) return { argv: [], error: `Unclosed ${q === '"' ? 'double' : 'single'} quote.` }
  if (inWord || cur) argv.push(cur)
  return { argv, error: '' }
}

// Quote argv back into one editable line (for the Edit dialog).
export function shellJoin(argv: string[]): string {
  return argv.map((a) => (a !== '' && /^[\w@%+=:,./-]+$/.test(a) ? a : `'${a.replace(/'/g, `'\\''`)}'`)).join(' ')
}

const DAYS = ['Sunday', 'Monday', 'Tuesday', 'Wednesday', 'Thursday', 'Friday', 'Saturday']
const num = (s: string) => /^\d+$/.test(s)
const pad = (s: string) => s.padStart(2, '0')

// Plain-English reading of common five-field UTC schedules; '' when the pattern isn't a common one.
export function describeCron(expr: string): string {
  const f = expr.trim().split(/\s+/)
  if (f.length !== 5) return ''
  const [mi, h, dom, mon, dow] = f
  if (mon !== '*') return ''
  let m = /^\*\/(\d+)$/.exec(mi)
  if (m && h === '*' && dom === '*' && dow === '*') return `every ${m[1]} minutes`
  if (!num(mi) || Number(mi) > 59) return ''
  if (h === '*' && dom === '*' && dow === '*') return `hourly at :${pad(mi)}`
  m = /^\*\/(\d+)$/.exec(h)
  if (m && dom === '*' && dow === '*') return `every ${m[1]} hours at :${pad(mi)}`
  if (!num(h) || Number(h) > 23) return ''
  const at = `${pad(h)}:${pad(mi)} UTC`
  if (dom === '*' && dow === '*') return `daily at ${at}`
  if (dom === '*' && num(dow) && Number(dow) <= 7) return `${DAYS[Number(dow) % 7]}s at ${at}`
  if (dow === '*' && num(dom) && Number(dom) >= 1 && Number(dom) <= 31) return `day ${dom} of each month at ${at}`
  return ''
}
