import { expect, test, type Page } from '@playwright/test'
import { login, spillers } from './helpers'

// Spend section on the project page. The route is stubbed; window switch, empty state, error, phone width.
const SHOTS = process.env.SHOTS_DIR
const days = Array.from({ length: 30 }, (_, i) => ({ date: `2026-12-${String(i + 1).padStart(2, '0')}`, usd: i % 4 === 0 ? 0.25 + i / 100 : 0 }))
const body = (win: string, extra: Record<string, unknown> = {}) => ({
  project_id: 1, window: win, totals: { '1d': 0.12, '7d': 1.5, '30d': 4.2 },
  builds: win === '1d'
    ? [{ build_id: 5, build_title: 'Only today', build_deleted: false, app_id: null, app_name: null, usd: 0.12, runs: 1, last_run_at: new Date().toISOString() }]
    : [
        { build_id: 7, build_title: 'jamtunez', build_deleted: false, app_id: 41, app_name: 'jamtunez-app', usd: 1.2, runs: 4, last_run_at: new Date(Date.now() - 3600_000).toISOString() },
        { build_id: 8, build_title: 'Old experiment with a very long name that keeps going and going', build_deleted: true, app_id: null, app_name: null, usd: 0.3, runs: 2, last_run_at: null },
      ],
  project_level: { usd: 0.05, calls: 3, last_at: new Date(Date.now() - 7200_000).toISOString() },
  members: [{ user_id: 1, email: 'e2e-admin@example.com', usd: 1.5 }], members_scope: 'all', daily: days, ...extra,
})

async function open(page: Page, handler: (win: string) => { status: number; json: unknown }) {
  await login(page)
  const list = (await (await page.request.get('/projects')).json()) as { id: number; is_personal: boolean }[]
  const id = list.find((p) => p.is_personal)!.id
  await page.route(/\/projects\/\d+\/kaisen\/spend/, (r) => {
    if (r.request().resourceType() !== 'fetch') return r.continue()
    const win = new URL(r.request().url()).searchParams.get('window') ?? '7d'
    const { status, json } = handler(win)
    return r.fulfill({ status, json })
  })
  await page.goto(`/projects/${id}`)
  await expect(page.getByRole('heading', { name: 'Spend', level: 2 })).toBeVisible()
}

for (const [w, h] of [[1440, 900], [390, 844]]) {
  test(`spend section, window switch, ${w}px`, async ({ page }) => {
    await page.setViewportSize({ width: w, height: h })
    await open(page, (win) => ({ status: 200, json: body(win) }))
    await expect(page.getByTestId('spend-total-1d')).toHaveText('$0.12')
    await expect(page.getByTestId('spend-total-7d')).toHaveText('$1.50')
    await expect(page.getByTestId('spend-total-30d')).toHaveText('$4.20')
    await expect(page.getByRole('link', { name: 'jamtunez-app' })).toHaveAttribute('href', '/apps/41')
    await expect(page.getByRole('link', { name: 'jamtunez', exact: true })).toHaveAttribute('href', '/kaisen/7')
    await expect(page.getByText('(deleted)')).toBeVisible()
    await expect(page.getByText('Not tied to a build (Improve brief)')).toBeVisible()
    await expect(page.getByRole('img', { name: /Daily spend/ })).toBeVisible()
    await page.getByLabel('1d', { exact: true }).check({ force: true })
    await expect(page.getByRole('link', { name: 'Only today' })).toBeVisible()
    await expect(page.getByText('jamtunez-app')).toHaveCount(0)
    expect(await spillers(page)).toEqual([])
    if (SHOTS) await page.screenshot({ path: `${SHOTS}/project-spend-${w}.png`, fullPage: true })
    if (SHOTS) {
      await page.evaluate(() => document.documentElement.setAttribute('data-theme', 'light'))
      await page.screenshot({ path: `${SHOTS}/project-spend-${w}-light.png`, fullPage: true })
    }
  })
}

test('members scope note and empty state', async ({ page }) => {
  await open(page, (win) => ({ status: 200, json: body(win, { members_scope: 'self' }) }))
  await expect(page.getByText('Only your own spend')).toBeVisible()
  await page.unrouteAll({ behavior: 'ignoreErrors' })
  await page.route(/\/projects\/\d+\/kaisen\/spend/, (r) =>
    r.request().resourceType() === 'fetch' ? r.fulfill({ json: body('7d', { totals: { '1d': 0, '7d': 0, '30d': 0 }, builds: [], members: [], daily: days.map((d) => ({ ...d, usd: 0 })), project_level: { usd: 0, calls: 0, last_at: null } }) }) : r.continue())
  await page.getByLabel('30d', { exact: true }).check({ force: true })
  await expect(page.getByText('No Kaisen spend in the last 30 days.')).toBeVisible()
  await expect(page.getByTestId('spend-total-30d')).toHaveText('$0.00')
})

test('error shows with Retry', async ({ page }) => {
  let fail = true
  await open(page, (win) => (fail ? { status: 500, json: { detail: 'Spend is unavailable.' } } : { status: 200, json: body(win) }))
  await expect(page.getByRole('alert').filter({ hasText: 'Spend is unavailable.' })).toBeVisible()
  fail = false
  await page.getByRole('button', { name: 'Retry loading spend' }).click()
  await expect(page.getByTestId('spend-total-7d')).toHaveText('$1.50')
})
