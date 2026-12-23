import { expect, test, type Page } from '@playwright/test'
import { login } from './helpers'

// Performance budget: how many API calls a signed-in FIRST load (full page load, cold stores) makes, and that no
// URL is fetched twice. Seeded for the performance-engineer agent: lower the numbers when you remove calls, never
// raise one without a reason in the ledger. Counted by request interception on the real dev backend; only
// fetch/xhr requests count (static assets are not API calls).
//
// Measured 2026-12-22 as the platform admin (adds the pending-users badge call), before -> after /bootstrap:
//   /apps      5 -> 3   /bootstrap, /apps?project_id=, /admin/users
//   /apps/:id  13 -> 11 /bootstrap, /apps/:id, events, metrics-history, image-history, advice, wiring, backups, logs,
//                       /apps?project_id= (sidebar), /admin/users
// /apps/:id also asserts the critical path: /bootstrap and the app itself are the first two calls (no waterfall).
const BUDGET_APPS = 3
const BUDGET_APP = 11

async function firstLoad(page: Page, path: string, ready: () => Promise<void>) {
  const calls: string[] = []
  // login() leaves the previous page (the admin landing) polling; its requests can still be reported once goto starts,
  // and are not the new page's calls. Skip anything issued by a frame that still shows the old page.
  await page.waitForLoadState('networkidle')
  const before = new URL(page.url()).pathname
  page.on('request', (r) => {
    if (r.resourceType() !== 'fetch' && r.resourceType() !== 'xhr') return
    if (new URL(r.frame().url()).pathname === before) return
    const u = new URL(r.url())
    calls.push(`${r.method()} ${u.pathname}${u.search}`)
  })
  await page.goto(path)
  await ready()
  await page.waitForLoadState('networkidle')
  return calls
}

function dupes(calls: string[]) {
  return calls.filter((c, i) => calls.indexOf(c) !== i)
}

test('first load of /apps stays within the API call budget', async ({ page }) => {
  await login(page)
  const calls = await firstLoad(page, '/apps', async () => {
    await expect(page.getByRole('heading', { name: 'Apps', level: 1 })).toBeVisible()
  })
  console.log(`first load /apps: ${calls.length} calls\n  ${calls.join('\n  ')}`)
  expect(dupes(calls), 'the same URL fetched twice').toEqual([])
  expect(calls.length, calls.join('\n')).toBeLessThanOrEqual(BUDGET_APPS)
})

test('first load of /apps/:id stays within the API call budget', async ({ page }) => {
  await login(page)
  const name = `budget-${Date.now().toString(36)}`
  const r = await page.request.post('/apps', { data: { name, image: 'nginxinc/nginx-unprivileged:1.27', port: 8080 } })
  expect(r.status(), await r.text()).toBeLessThan(300)
  const id = ((await r.json()) as { id: number }).id
  try {
    const calls = await firstLoad(page, `/apps/${id}`, async () => {
      await expect(page.getByRole('heading', { name, level: 1 })).toBeVisible()
    })
    console.log(`first load /apps/:id: ${calls.length} calls\n  ${calls.join('\n  ')}`)
    expect(dupes(calls), 'the same URL fetched twice').toEqual([])
    expect(calls.slice(0, 2).sort(), calls.join('\n')).toEqual([`GET /apps/${id}`, 'GET /bootstrap'])
    expect(calls.length, calls.join('\n')).toBeLessThanOrEqual(BUDGET_APP)
  } finally {
    await page.request.delete(`/apps/${id}`)
  }
})
