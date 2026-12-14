// Fails when a built asset contains text from the in-app guides. They are served only to signed-in users
// (app/routers/docs.py); bundling them (e.g. a `?raw` import) would publish them in a public JS chunk.
// Run after `npm run build`: npm run check:docs-bundle (also in CI).
import { existsSync, readdirSync, readFileSync, statSync } from 'node:fs'
import { join } from 'node:path'

const OUT = new URL('../../static/', import.meta.url).pathname
const DOCS = new URL('../../docs/', import.meta.url).pathname
const FILES = ['START.md', 'USER_GUIDE.md', 'API.md', 'CLI.md', 'RECIPES.md', 'ADMIN_GUIDE.md']

if (!existsSync(OUT)) { console.error(`no build output at ${OUT}; run npm run build first`); process.exit(2) }
const walk = (d) => readdirSync(d).flatMap((f) => (statSync(join(d, f)).isDirectory() ? walk(join(d, f)) : [join(d, f)]))
const assets = walk(OUT).filter((f) => /\.(js|css|html|map)$/.test(f)).map((f) => [f, readFileSync(f, 'utf8')])

const problems = []
for (const name of FILES) {
  // The longest prose lines of each guide are distinctive; any one of them in an asset means the file is bundled.
  const lines = readFileSync(join(DOCS, name), 'utf8').split('\n').map((l) => l.trim()).filter((l) => l.length >= 60 && !l.startsWith('|'))
  const probes = lines.sort((a, b) => b.length - a.length).slice(0, 5)
  if (!probes.length) { problems.push(`${name}: no probe lines found (script needs updating)`); continue }
  for (const [file, text] of assets) {
    const hit = probes.find((p) => text.includes(p))
    if (hit) problems.push(`${file.replace(OUT, 'static/')} contains ${name}: "${hit.slice(0, 60)}..."`)
  }
}
if (problems.length) { console.error('Docs markdown found in built assets:\n' + problems.join('\n')); process.exit(1) }
console.log(`ok: no guide text in ${assets.length} built assets`)
