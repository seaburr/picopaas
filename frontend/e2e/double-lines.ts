// Finds divider lines with nothing between them, in the page. Runs in the browser (page.evaluate).
export function doubleLines(): string[] {
  type Line = { y: number; x0: number; x1: number; n: string }
  const root = document.querySelector('main') ?? document.body
  const clear = (c: string) => c === 'transparent' || /[,/] 0\)$/.test(c)
  const name = (e: Element) => `${e.tagName.toLowerCase()}${e.id ? `#${e.id}` : ''}.${(e.getAttribute('class') ?? '').trim().split(/\s+/).slice(0, 5).join('.')}`
  const seen = (e: Element) => e.checkVisibility({ opacityProperty: true, visibilityProperty: true })
  let lines: Line[] = []
  const things: [number, number, number, number][] = [] // top, bottom, left, right of text, controls and boxes
  const thing = (r: DOMRect) => { if (r.width > 1 && r.height) things.push([r.top, r.bottom, r.left, r.right]) }
  for (const e of Array.from(root.querySelectorAll('*'))) {
    if (!seen(e)) continue
    const r = e.getBoundingClientRect(), s = getComputedStyle(e)
    if (!r.width || !r.height) continue
    const box = parseFloat(s.borderLeftWidth) > 0 && !clear(s.borderLeftColor) // has sides: a box, not a line
    const mark = e.matches('[role=tab], nav a') // the underline of the current tab lies on the line under the tabs
    if (box || /^(INPUT|SELECT|TEXTAREA|IMG|BUTTON|CANVAS|IFRAME|svg)$/.test(e.tagName)) thing(r)
    if (box || mark || s.position === 'sticky' || e.closest('svg')) continue // the page scrolls under a sticky bar
    if (parseFloat(s.borderTopWidth) > 0 && !clear(s.borderTopColor)) lines.push({ y: r.top, x0: r.left, x1: r.right, n: `${name(e)} top` })
    if (parseFloat(s.borderBottomWidth) > 0 && !clear(s.borderBottomColor)) lines.push({ y: r.bottom - 1, x0: r.left, x1: r.right, n: `${name(e)} bottom` })
  }
  const walk = document.createTreeWalker(root, NodeFilter.SHOW_TEXT)
  while (walk.nextNode()) {
    const t = walk.currentNode
    if (!t.textContent?.trim() || !t.parentElement || !seen(t.parentElement)) continue
    const range = document.createRange()
    range.selectNodeContents(t)
    Array.from(range.getClientRects()).forEach(thing)
  }
  // The cells of a table row draw one line together.
  lines.sort((a, b) => a.y - b.y || a.x0 - b.x0)
  const whole: Line[] = []
  for (const l of lines) {
    const last = whole.find((w) => Math.abs(w.y - l.y) < 0.6 && l.x0 <= w.x1 + 1 && l.x1 >= w.x0 - 1)
    if (last) { last.x0 = Math.min(last.x0, l.x0); last.x1 = Math.max(last.x1, l.x1) } else whole.push({ ...l })
  }
  lines = whole.filter((l) => l.x1 - l.x0 >= 150)
  const found: string[] = []
  lines.forEach((a, i) => {
    for (const b of lines.slice(i + 1)) {
      const x0 = Math.max(a.x0, b.x0), x1 = Math.min(a.x1, b.x1)
      if (b.y - a.y > 90 || b.y - a.y < 0.6 || x1 - x0 < (a.x1 - a.x0) / 3) continue
      const mid = ([t, bo, l, r]: (typeof things)[number]) => (t + bo) / 2 > a.y && (t + bo) / 2 < b.y && r > x0 && l < x1
      if (!things.some(mid)) found.push(`${a.n} | ${b.n} (${Math.round(b.y - a.y)}px at ${Math.round(a.y + scrollY)})`)
      break
    }
  })
  return found
}
