import { expect, test, type Page } from '@playwright/test'
import { login } from './helpers'

// Wiring panel on App health. The app is real (dev server, reconciler off); GET /apps/{id}/wiring is answered with a
// full-featured fixture because the dev server has no database, bucket or backups to wire up.
// Set WIRING_SHOTS=<dir> to also write screenshots there.
const shots = process.env.WIRING_SHOTS
async function makeApp(page: Page) {
  const name = `wire-${Date.now().toString(36)}`
  const r = await page.request.post('/apps', { data: { name, image: 'nginxinc/nginx-unprivileged:1.27', port: 8080 } })
  expect(r.status(), await r.text()).toBeLessThan(300)
  const id = ((await r.json()) as { id: number }).id
  return { id, name }
}
const MB = 1048576
function fixture(id: number, name: string, minimal = false) {
  const series = Array.from({ length: 30 }, (_, i) => ({ ts: new Date(Date.now() - (30 - i) * 60000).toISOString(), cpu_m: 40 + ((i * 17) % 60), memory_mb: 120 + i * 2, pods: 1 }))
  const link = (page: string, anchor: string | null, app_id = id) => ({ page, anchor, app_id })
  const nodes: { id: string; kind: string; label: string; status: string; detail: Record<string, unknown>; link: unknown }[] = [{ id: `domain:${name}.picopaas.xyz`, kind: 'domain', label: `${name}.picopaas.xyz`, status: 'ok', detail: { host: `${name}.picopaas.xyz` }, link: link('settings', 'domains') }]
  const edges: unknown[] = [{ from: `domain:${name}.picopaas.xyz`, to: `app:${id}`, kind: 'routes', label: '' }]
  if (!minimal) {
    nodes.push(
      { id: 'domain:blog.example.com', kind: 'domain', label: 'blog.example.com', status: 'pending_verification', detail: { host: 'blog.example.com', error: 'TXT record not found' }, link: link('settings', 'domains') },
      { id: 'db', kind: 'db', label: 'Database', status: 'ok', detail: { engine: 'mysql', used_bytes: 12 * MB, cap_bytes: 50 * MB, over_quota: false }, link: link('settings', 'database') },
      { id: 'bucket', kind: 'bucket', label: 'Blob storage', status: 'over_quota', detail: { used_bytes: 104 * MB, cap_bytes: 100 * MB, over_quota: true }, link: link('settings', 'storage') },
      { id: 'backups', kind: 'backups', label: 'Backups', status: 'stale', detail: { enabled: true, schedule: 'daily', next_backup_at: new Date(Date.now() + 3600000).toISOString(), last_success_at: new Date(Date.now() - 90000000).toISOString(), kinds: { db: { last_backup_at: new Date(Date.now() - 90000000).toISOString(), last_status: 'succeeded' } }, used_bytes: 20 * MB, cap_bytes: 200 * MB }, link: link('backups', 'backups') },
      { id: 'app:900', kind: 'app', label: 'api-gateway', status: 'ok', detail: { url: 'https://api-gateway.picopaas.xyz' }, link: link('health', null, 900) },
    )
    edges.push(
      { from: `domain:blog.example.com`, to: `app:${id}`, kind: 'routes', label: '' },
      { from: `app:${id}`, to: 'db', kind: 'uses', label: 'mysql' },
      { from: `app:${id}`, to: 'bucket', kind: 'uses', label: 'bucket' },
      { from: 'backups', to: 'db', kind: 'backs_up', label: '' },
      { from: `app:${id}`, to: 'app:900', kind: 'references', label: 'UPSTREAM_URL' },
    )
  }
  return { app: { id, name, status: 'running', health: 'healthy', image: 'nginxinc/nginx-unprivileged:1.27', url: `https://${name}.picopaas.xyz`, replicas: 1, cpu_m_limit: 250, memory_mb_limit: 384, last_deploy_at: new Date(Date.now() - 7200000).toISOString(), latest_cpu_m: 61, latest_memory_mb: 188, series, restarts: 2 }, nodes, edges }
}
async function open(page: Page, minimal = false) {
  await login(page)
  const a = await makeApp(page)
  await page.route(new RegExp(`/apps/${a.id}/wiring$`), (r) => r.fulfill({ json: fixture(a.id, a.name, minimal) }))
  await page.goto(`/apps/${a.id}`)
  return a
}

test('wiring panel: nodes, hover tooltip, Escape, keyboard focus, click navigates', async ({ page }) => {
  const a = await open(page)
  const nodes = page.getByTestId('wiring-node')
  await expect(nodes).toHaveCount(7)
  if (shots) await page.screenshot({ path: `${shots}/desktop.png`, fullPage: true })
  await nodes.filter({ hasText: 'Database' }).hover()
  const tip = page.getByTestId('wiring-tip')
  await expect(tip).toContainText('12.0 MB')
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
  await expect(page.getByTestId('wiring-node')).toHaveCount(2)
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
