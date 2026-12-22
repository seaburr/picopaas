import { expect, test } from '@playwright/test'
import { login, spillers } from './helpers'

// Deploy hook card (Settings) and sleep/wake (App health). The backend endpoints are mocked: the card and the
// page controls are the unit under test.
const SHOTS = '/private/tmp/claude-501/s/478514994183/scratchpad/hook-sleep'
const SIZES = [{ name: 'desktop', width: 1440, height: 900 }, { name: 'mobile', width: 390, height: 800 }]

test('deploy hook: create shows the token once, rotate, revoke', async ({ page }) => {
  await login(page)
  const name = `hook-${Date.now().toString(36)}`
  const r = await page.request.post('/apps', { data: { name, image: 'nginxinc/nginx-unprivileged:1.27', port: 8080 } })
  expect(r.status(), await r.text()).toBeLessThan(300)
  const id = ((await r.json()) as { id: number }).id
  try {
    let hook: Record<string, unknown> = { enabled: false, prefix: null, created_at: null, last_triggered_at: null }
    let n = 0
    await page.route(`**/apps/${id}/deploy-hook`, async (route) => {
      const m = route.request().method()
      if (m === 'GET') return route.fulfill({ json: hook })
      if (m === 'POST') {
        n += 1
        const token = `pp_dh_${String(n).repeat(64)}`
        hook = { enabled: true, prefix: token.slice(0, 11), created_at: new Date().toISOString(), last_triggered_at: null }
        return route.fulfill({ status: 201, json: { ...hook, token, url: `https://platform.picopaas.xyz/hooks/deploy/${token}` } })
      }
      hook = { enabled: false, prefix: null, created_at: null, last_triggered_at: null }
      return route.fulfill({ status: 204, body: '' })
    })
    for (const size of SIZES) {
      await page.setViewportSize(size)
      n = 0
      hook = { enabled: false, prefix: null, created_at: null, last_triggered_at: null }
      await page.goto(`/apps/${id}/edit`)
      const card = page.getByTestId('deploy-hook-card')
      await expect(card.getByText('No deploy hook yet.')).toBeVisible()
      await card.getByRole('button', { name: 'Create deploy hook' }).click()
      await expect(card.getByTestId('hook-token')).toContainText('pp_dh_1111')
      await expect(card.getByTestId('hook-curl')).toContainText('Authorization: Bearer pp_dh_1111')
      await expect(card.getByTestId('hook-prefix')).toBeVisible()
      await card.scrollIntoViewIfNeeded()
      await page.screenshot({ path: `${SHOTS}/hook-created-${size.name}.png`, fullPage: true })
      expect(await spillers(page)).toEqual([])
      await card.getByRole('button', { name: 'Hide the token' }).click()
      await expect(card.getByTestId('hook-token')).toHaveCount(0)
      await expect(card.getByTestId('hook-curl')).toContainText('Bearer <token>')
      await card.getByRole('button', { name: 'Rotate deploy hook' }).click()
      const dlg = page.getByRole('dialog', { name: 'Rotate deploy hook?' })
      await expect(dlg).toContainText('old one stops working')
      await dlg.getByRole('button', { name: 'Rotate', exact: true }).click()
      await expect(card.getByTestId('hook-token')).toContainText('pp_dh_2222')
      await card.getByRole('button', { name: 'Revoke deploy hook' }).click()
      await page.getByRole('dialog', { name: 'Revoke deploy hook?' }).getByRole('button', { name: 'Revoke', exact: true }).click()
      await expect(card.getByText('No deploy hook yet.')).toBeVisible()
    }
  } finally {
    await page.request.delete(`/apps/${id}`)
  }
})

test('sleep and wake from the app health page', async ({ page }) => {
  await login(page)
  const name = `slp-${Date.now().toString(36)}`
  const r = await page.request.post('/apps', { data: { name, image: 'nginxinc/nginx-unprivileged:1.27', port: 8080 } })
  expect(r.status(), await r.text()).toBeLessThan(300)
  const app = (await r.json()) as { id: number } & Record<string, unknown>
  try {
    let state: Record<string, unknown> = { ...app, status: 'running', sleeping: false }
    let wakeError = ''
    await page.route(`**/apps/${app.id}`, (route) => (route.request().method() === 'GET' && route.request().resourceType() !== 'document' ? route.fulfill({ json: state }) : route.fallback()))
    await page.route(`**/apps/${app.id}/sleep`, (route) => {
      state = { ...state, status: 'sleeping', sleeping: true }
      return route.fulfill({ json: state })
    })
    await page.route(`**/apps/${app.id}/wake`, (route) => {
      if (wakeError) return route.fulfill({ status: 409, json: { detail: wakeError } })
      state = { ...state, status: 'running', sleeping: false }
      return route.fulfill({ json: state })
    })
    for (const size of SIZES) {
      await page.setViewportSize(size)
      state = { ...app, status: 'running', sleeping: false }
      wakeError = 'You are at your app limit, so this app can\'t be woken.'
      await page.goto(`/apps/${app.id}`)
      await page.getByRole('button', { name: 'Sleep…' }).click()
      const dlg = page.getByRole('dialog', { name: 'Put this app to sleep?' })
      await expect(dlg).toContainText('still counts toward your app limit')
      await dlg.getByRole('button', { name: 'Sleep', exact: true }).click()
      await expect(page.getByTestId('sleeping-note')).toBeVisible()
      await expect(page.getByTestId('logs-sleeping')).toBeVisible()
      await expect(page.getByRole('button', { name: 'Restart' })).toBeDisabled()
      await expect(page.getByRole('heading', { name: 'Resource usage' })).toHaveCount(0)
      await expect(page.getByText('Sleeping').first()).toBeVisible()
      await page.screenshot({ path: `${SHOTS}/sleeping-${size.name}.png`, fullPage: true })
      expect(await spillers(page)).toEqual([])
      await page.getByRole('button', { name: 'Wake' }).click()
      await expect(page.getByText(/so this app can't be woken/)).toBeVisible()
      await expect(page.getByTestId('sleeping-note')).toBeVisible()
      wakeError = ''
      await page.getByRole('button', { name: 'Wake' }).click()
      await expect(page.getByTestId('sleeping-note')).toHaveCount(0)
      await expect(page.getByRole('button', { name: 'Sleep…' })).toBeVisible()
    }
  } finally {
    await page.request.delete(`/apps/${app.id}`)
  }
})
