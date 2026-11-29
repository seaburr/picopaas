import { expect, test, type Page } from '@playwright/test'
import { login } from './helpers'

// Wiring panel on App health. The app is real (dev server, reconciler off); GET /apps/{id}/wiring is answered with a
// full-featured fixture because the dev server has no database, bucket or backups to wire up.
// Set WIRING_SHOTS=<dir> to also write screenshots there.
const shots = process.env.WIRING_SHOTS
async function makeApp(page: Page) {
  // The dev server keeps its data between runs and caps apps per user: drop the ones earlier runs left.
  const mine = (await (await page.request.get('/apps')).json()) as { id: number; name: string }[]
  for (const a of mine.filter((x) => x.name.startsWith('wire-'))) await page.request.delete(`/apps/${a.id}`)
  const name = `wire-${Date.now().toString(36)}`
  const r = await page.request.post('/apps', { data: { name, image: 'nginxinc/nginx-unprivileged:1.27', port: 8080 } })
  expect(r.status(), await r.text()).toBeLessThan(300)
  const id = ((await r.json()) as { id: number }).id
  return { id, name }
}
const MB = 1048576
function fixture(id: number, name: string, minimal = false, replicas = 1, scaling = false) {
  const series = Array.from({ length: 30 }, (_, i) => ({ ts: new Date(Date.now() - (30 - i) * 60000).toISOString(), cpu_m: (40 + ((i * 17) % 60)) * replicas, memory_mb: (120 + i * 2) * replicas, pods: replicas }))
  const link = (page: string, anchor: string | null, app_id = id) => ({ page, anchor, app_id })
  const ago = (ms: number) => new Date(Date.now() - ms).toISOString()
  const host = `${name}.picopaas.xyz`
  const nodes: { id: string; kind: string; label: string; status: string; detail: Record<string, unknown>; link: unknown }[] = [{ id: `domain:${host}`, kind: 'domain', label: host, status: 'serving', detail: { type: 'default', host, url: `https://${host}` }, link: link('settings', 'domains') }]
  const ready = Math.max(1, replicas - (scaling ? 1 : 0))
  nodes.push({ id: 'service', kind: 'service', label: 'Service', status: scaling ? 'scaling' : 'serving', detail: { name: `app-${id}`, namespace: `app-${id}`, dns: `app-${id}.app-${id}.svc.cluster.local`, type: 'ClusterIP', port: 8080, target_port: 8080, balancing: 'round robin across ready pods', desired: replicas, ready, ready_source: 'latest metric sample' }, link: null })
  const edges: unknown[] = [{ from: `domain:${host}`, to: 'service', kind: 'routes', label: '' }, { from: 'service', to: `app:${id}`, kind: 'routes', label: '' }]
  if (!minimal) {
    const custom = 'a-rather-long-subdomain.internal.example-company.org'
    nodes.push(
      { id: `domain:pf-${name}.picopaas.xyz`, kind: 'domain', label: `pf-${name}.picopaas.xyz`, status: 'serving', detail: { type: 'platform', host: `pf-${name}.picopaas.xyz`, url: `https://pf-${name}.picopaas.xyz` }, link: link('settings', 'domains') },
      { id: `domain:${custom}`, kind: 'domain', label: custom, status: 'pending_dns', detail: { type: 'custom', host: custom, url: `https://${custom}`, verified_at: null, error: 'TXT record not found', cname_host: custom, cname_target: 'lb.picopaas.xyz', txt_host: `_picopaas-challenge.${custom}` }, link: link('settings', 'domains') },
      { id: 'db', kind: 'db', label: 'Database', status: 'ok', detail: { engine: 'mysql', db_name: 'app_db', db_user: 'app_u', env_vars: ['DATABASE_URL', 'DB_NAME'], used_bytes: 12 * MB, cap_bytes: 50 * MB, over_quota: false, last_backup_at: ago(90000000), last_backup_status: 'succeeded' }, link: link('settings', 'database') },
      { id: 'bucket', kind: 'bucket', label: 'Blob storage', status: 'over_quota', detail: { bucket: 'pico-wire-bucket', region: 'atl1', endpoint: 'https://atl1.digitaloceanspaces.com', env_vars: [], used_bytes: 104 * MB, cap_bytes: 100 * MB, over_quota: true, last_backup_at: null, last_backup_status: null }, link: link('settings', 'storage') },
      { id: 'volume', kind: 'volume', label: 'Volume', status: 'bound', detail: { size_gi: 1, mount_path: '/data', phase: 'bound', used_bytes: 300 * MB, cap_bytes: 1024 * MB, used_at: ago(600000), last_backup_at: ago(90000000), last_backup_status: 'succeeded' }, link: link('settings', 'volume') },
      { id: 'backups', kind: 'backups', label: 'Backups', status: 'stale', detail: { enabled: true, schedule: 'daily', next_backup_at: new Date(Date.now() + 3600000).toISOString(), last_success_at: ago(90000000), kinds: { db: { last_backup_at: ago(90000000), last_status: 'succeeded' } }, used_bytes: 20 * MB, cap_bytes: 200 * MB }, link: link('backups', 'backups') },
      { id: 'app:900', kind: 'app', label: 'api-gateway', status: 'running', detail: { url: 'https://api-gateway.picopaas.xyz', env_var: 'UPSTREAM_URL' }, link: link('health', null, 900) },
    )
    edges.push(
      { from: `domain:pf-${name}.picopaas.xyz`, to: 'service', kind: 'routes', label: '' },
      { from: `domain:${custom}`, to: 'service', kind: 'routes', label: '' },
      { from: `app:${id}`, to: 'db', kind: 'uses', label: 'mysql' },
      { from: `app:${id}`, to: 'bucket', kind: 'uses', label: '' },
      { from: `app:${id}`, to: 'volume', kind: 'uses', label: '1 GiB' },
      { from: 'db', to: 'backups', kind: 'backed_up_to', label: '' },
      { from: 'volume', to: 'backups', kind: 'backed_up_to', label: '' },
      { from: `app:${id}`, to: 'app:900', kind: 'references', label: 'UPSTREAM_URL' },
    )
  }
  const per = (n: number) => Math.round(n)
  return { app: { id, name, status: 'running', health: 'healthy', image: 'nginxinc/nginx-unprivileged:1.27', url: `https://${name}.picopaas.xyz`, replicas, cpu_m_limit: 250, memory_mb_limit: 384, last_deploy_at: ago(7200000), latest_cpu_m: 61 * replicas, latest_memory_mb: 188 * replicas, latest_pods: ready, latest_cpu_m_per_pod: per(61), latest_memory_mb_per_pod: per(188), series, restarts: 2 }, nodes, edges }
}
async function open(page: Page, minimal = false, replicas = 1, scaling = false) {
  await login(page)
  const a = await makeApp(page)
  await page.route(new RegExp(`/apps/${a.id}/wiring$`), (r) => r.fulfill({ json: fixture(a.id, a.name, minimal, replicas, scaling) }))
  await page.goto(`/apps/${a.id}`)
  return a
}

test('wiring panel: nodes, hover tooltip, Escape, keyboard focus, click navigates', async ({ page }) => {
  const a = await open(page)
  const nodes = page.getByTestId('wiring-node')
  await expect(nodes).toHaveCount(10)
  if (shots) await page.screenshot({ path: `${shots}/desktop.png`, fullPage: true })
  await nodes.filter({ hasText: 'Database' }).hover()
  const tip = page.getByTestId('wiring-tip')
  await expect(tip).toContainText('12.0 MB')
  await expect(tip).toContainText('app_db')
  await expect(tip).toContainText('DATABASE_URL')
  if (shots) {
    await page.screenshot({ path: `${shots}/desktop-tip-db.png` })
    await nodes.first().hover()
    await nodes.filter({ hasText: 'wire-' }).first().hover()
    await page.screenshot({ path: `${shots}/desktop-tip-app.png` })
    await page.evaluate(() => document.documentElement.setAttribute('data-theme', 'light'))
    await page.screenshot({ path: `${shots}/desktop-light-tip-app.png` })
    await page.evaluate(() => document.documentElement.setAttribute('data-theme', 'dark'))
    await nodes.filter({ hasText: 'Database' }).hover()
  }
  await page.keyboard.press('Escape')
  await expect(tip).toHaveCount(0)
  await page.getByTestId('wiring-node').first().focus() // programmatic focus is not :focus-visible; use the keyboard
  await page.keyboard.press('Tab')
  await expect(tip).toBeVisible()
  await page.keyboard.press('Escape')
  await nodes.filter({ hasText: 'Database' }).click()
  await expect(page).toHaveURL(new RegExp(`/apps/${a.id}/edit#database$`))
  await expect(page.locator('#database')).toBeVisible()
})

test('wiring panel: minimal app shows the hint', async ({ page }) => {
  await open(page, true)
  await expect(page.getByTestId('wiring-hint')).toBeVisible()
  await expect(page.getByTestId('wiring-node')).toHaveCount(3)
})

test.describe('narrow', () => {
  test.use({ viewport: { width: 390, height: 800 } })
  test('wiring panel at 390px stacks, tap selects, second tap navigates, no horizontal scroll', async ({ page }) => {
    const a = await open(page)
    await expect(page.getByTestId('wiring-stacked')).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true)
    if (shots) {
      await page.screenshot({ path: `${shots}/mobile.png`, fullPage: true })
      await page.evaluate(() => document.documentElement.setAttribute('data-theme', 'light'))
      await page.screenshot({ path: `${shots}/mobile-light.png`, fullPage: true })
      await page.evaluate(() => document.documentElement.setAttribute('data-theme', 'dark'))
    }
    const db = page.getByTestId('wiring-node').filter({ hasText: 'Database' })
    await db.click()
    await expect(page.getByTestId('wiring-panel')).toContainText('50.0 MB')
    await db.click()
    await expect(page).toHaveURL(new RegExp(`/apps/${a.id}/edit#database$`))
  })
})

test('wiring panel: nothing crowds the canvas border or clips inside a node', async ({ page }) => {
  await open(page)
  await expect(page.getByTestId('wiring-canvas')).toBeVisible()
  const m = await page.evaluate(() => {
    const cv = document.querySelector('[data-testid="wiring-canvas"]')!.getBoundingClientRect()
    return Array.from(document.querySelectorAll<HTMLElement>('[data-testid="wiring-node"]')).map((n) => {
      const r = n.getBoundingClientRect()
      const kids = Array.from(n.children).map((c) => c.getBoundingClientRect())
      return { id: n.dataset.nodeId, left: r.left - cv.left, top: r.top - cv.top, right: cv.right - r.right, bottom: cv.bottom - r.bottom, overflowY: n.scrollHeight - n.clientHeight, lastBottom: Math.max(...kids.map((k) => k.bottom)) - r.bottom }
    })
  })
  for (const n of m) {
    expect(Math.min(n.left, n.top, n.right, n.bottom), `${n.id} too close to the canvas border`).toBeGreaterThanOrEqual(20)
    expect(n.overflowY, `${n.id} content taller than its node`).toBeLessThanOrEqual(0)
    expect(n.lastBottom, `${n.id} content touches the node bottom`).toBeLessThanOrEqual(-6)
  }
  await expect(page.getByTestId('wiring-legend')).toBeVisible()
})

test('wiring panel: domain nodes share one status vocabulary and the popover explains DNS', async ({ page }) => {
  await open(page)
  const nodes = page.getByTestId('wiring-node')
  await expect(nodes.filter({ hasText: 'serving · default' })).toHaveCount(1)
  await expect(nodes.filter({ hasText: 'serving · platform' })).toHaveCount(1)
  const custom = nodes.filter({ hasText: 'pending DNS · custom' })
  await expect(custom).toHaveCount(1)
  await custom.hover()
  const tip = page.getByTestId('wiring-tip')
  await expect(tip).toContainText('a-rather-long-subdomain.internal.example-company.org')
  await expect(tip).toContainText('lb.picopaas.xyz')
  await expect(tip).toContainText('_picopaas-challenge.')
  await expect(tip).toContainText('TXT record not found')
})

test('wiring panel: scaled out app shows replicas on the node and per-pod usage', async ({ page }) => {
  await open(page, false, 3)
  const app = page.getByTestId('wiring-node').first()
  await expect(app).toContainText('3 replicas')
  await app.hover()
  const tip = page.getByTestId('wiring-tip')
  await expect(tip).toContainText('61 / 250 m')
  await expect(tip).toContainText('Average per pod across 3 running pods')
  if (shots) await page.screenshot({ path: `${shots}/desktop-replicas3-tip-app.png` })
})

test('wiring panel: Service node sits between the domains and the app', async ({ page }) => {
  await open(page, false, 3, true)
  const svc = page.getByTestId('wiring-node').filter({ hasText: 'Service' })
  await expect(svc).toContainText('8080 → 8080')
  await expect(svc).toContainText('2 of 3 endpoints ready')
  await svc.hover()
  const tip = page.getByTestId('wiring-tip')
  await expect(tip).toContainText('.svc.cluster.local')
  await expect(tip).toContainText('round robin across ready pods')
  const x = async (id: string) => (await page.locator(`[data-node-id="${id}"]`).boundingBox())!.x
  expect(await x('service')).toBeGreaterThan(await x(`domain:${(await page.locator('[data-node-id^="domain:"]').first().getAttribute('data-node-id'))!.slice(7)}`))
  expect(await x('app')).toBeGreaterThan(await x('service'))
  if (shots) await page.screenshot({ path: `${shots}/desktop-replicas3-scaling-service-tip.png` })
})

// Screenshot matrix for visual review: WIRING_SHOTS=<dir> npx playwright test e2e/wiring.spec.ts -g matrix
test('wiring matrix screenshots', async ({ page }) => {
  test.skip(!shots, 'set WIRING_SHOTS to write screenshots')
  const a = await open(page, false, 1, false)
  for (const replicas of [1, 3]) {
    if (replicas > 1) {
      await page.unrouteAll()
      await page.route(new RegExp(`/apps/${a.id}/wiring$`), (r) => r.fulfill({ json: fixture(a.id, a.name, false, replicas, true) }))
      await page.reload()
    }
    for (const [w, h, tag] of [[1280, 900, 'd1280'], [1024, 800, 'd1024'], [390, 900, 'm390']] as const) {
      await page.setViewportSize({ width: w, height: h })
      for (const theme of ['dark', 'light']) {
        await page.evaluate((t) => document.documentElement.setAttribute('data-theme', t), theme)
        await page.getByTestId('wiring').scrollIntoViewIfNeeded()
        await page.mouse.move(0, 0)
        await page.getByTestId('wiring').screenshot({ path: `${shots}/r${replicas}-${tag}-${theme}.png` })
        if (tag !== 'm390') {
          await page.getByTestId('wiring-node').first().hover()
          await page.screenshot({ path: `${shots}/r${replicas}-${tag}-${theme}-app-tip.png` })
          await page.getByTestId('wiring-node').filter({ hasText: 'pending DNS' }).hover()
          await page.screenshot({ path: `${shots}/r${replicas}-${tag}-${theme}-domain-tip.png` })
        } else {
          await page.getByTestId('wiring-node').first().click()
          await page.getByTestId('wiring').screenshot({ path: `${shots}/r${replicas}-${tag}-${theme}-selected.png` })
          await page.getByTestId('wiring-panel').getByRole('button', { name: 'Close' }).click()
        }
      }
    }
  }
})
