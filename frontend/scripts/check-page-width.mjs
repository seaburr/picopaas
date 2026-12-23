// Fails when a view's <main> sets its own width instead of the shared page classes (src/style.css).
// Signed-in pages use `page-main`: fluid inside the sidebar shell's content column (full width, 20px padding), so every
// page lines up. A prose or form page that wants a narrower text measure puts max-w-* on an INNER element, never on
// <main>. Only the small centered sign-in/status pages listed in NARROW may use `page-narrow`.
// Run: npm run check:layout (also in CI).
import { readdirSync, readFileSync } from 'node:fs'
import { join } from 'node:path'

const VIEWS = new URL('../src/views/', import.meta.url).pathname
const NARROW = new Set(['InviteView.vue', 'NotFoundView.vue', 'LoginView.vue', 'RegisterView.vue', 'AccountStatusView.vue'])

const problems = []
for (const file of readdirSync(VIEWS).filter((f) => f.endsWith('.vue')).sort()) {
  const src = readFileSync(join(VIEWS, file), 'utf8')
  for (const m of src.matchAll(/<main\b[^>]*>/g)) {
    const tag = m[0]
    const line = src.slice(0, m.index).split('\n').length
    const where = `src/views/${file}:${line}`
    if (/:class=/.test(tag)) problems.push(`${where}: <main> must use a static class, not :class`)
    if (/\bmax-w-/.test(tag)) problems.push(`${where}: <main> sets max-w-*; keep page-main fluid and cap an inner element instead`)
    if (!/\bpage-narrow\b/.test(tag) && /\b(mx-auto|container)\b/.test(tag)) problems.push(`${where}: <main> must not center itself (mx-auto/container); page-main is fluid`)
    const main = /\bpage-main\b/.test(tag)
    const narrow = /\bpage-narrow\b/.test(tag)
    if (!main && !narrow) problems.push(`${where}: <main> needs class page-main`)
    if (narrow && !NARROW.has(file)) problems.push(`${where}: page-narrow is only for sign-in/status pages; use page-main`)
  }
}

// e2e specs must not write to a developer's machine: CI has no such path (CI 50962166927 failed on one).
// Screenshots are opt-in through an env var such as SHOTS_DIR.
const E2E = new URL('../e2e/', import.meta.url).pathname
for (const file of readdirSync(E2E).filter((f) => f.endsWith('.ts')).sort()) {
  readFileSync(join(E2E, file), 'utf8').split('\n').forEach((text, i) => {
    if (/['"`](\/private\/tmp\/|\/tmp\/|\/Users\/|\/home\/)/.test(text)) problems.push(`e2e/${file}:${i + 1}: absolute local path; use an env var (e.g. SHOTS_DIR) instead`)
  })
}

if (problems.length) {
  console.error('Page width check failed (see frontend/src/style.css page-main):\n' + problems.map((p) => '  ' + p).join('\n'))
  process.exit(1)
}
console.log('Page width check passed.')
