import { expect, test } from '@playwright/test'
import { login } from './helpers'

// Notifications card on the app Settings page. The real backend validates URLs and resolves hosts, so the
// notifications API is mocked here; the card itself is the unit under test.
test('notifications: add webhook shows the secret once, test, edit, delete', async ({ page }) => {
  await login(page)
  const name = `ntf-${Date.now().toString(36)}`
  const r = await page.request.post('/apps', { data: { name, image: 'nginxinc/nginx-unprivileged:1.27', port: 8080 } })
  expect(r.status(), await r.text()).toBeLessThan(300)
  const id = ((await r.json()) as { id: number }).id
  try {
    const events = { deploy_succeeded: 'Deploy succeeded', deploy_failed: 'Deploy failed', crash: 'Crash' }
    let channels: Record<string, unknown>[] = []
    const base = `**/apps/${id}/notifications**`
    await page.route(base, async (route) => {
      const req = route.request()
      const path = new URL(req.url()).pathname
      const m = path.match(/notifications\/(\d+)(\/test)?$/)
      if (req.method() === 'GET') return route.fulfill({ json: { channels, events, max_channels: 2 } })
      if (req.method() === 'POST' && !m) {
        const b = req.postDataJSON()
        const c = { id: channels.length + 1, kind: b.kind, name: b.name, url_masked: 'https://example.com/…', events: b.events, enabled: b.enabled, last_status: null, last_error: null, last_attempt_at: null, last_success_at: null, created_at: new Date().toISOString() }
        channels.push(c)
        return route.fulfill({ status: 201, json: { ...c, signing_secret: 'whsec-not-a-real-secret' } })
      }
      if (m?.[2]) {
        channels = channels.map((c) => ({ ...c, last_status: 'failed', last_error: 'HTTP 500', last_attempt_at: new Date().toISOString() }))
        return route.fulfill({ json: { status: 'failed', error: 'HTTP 500' } })
      }
      if (req.method() === 'PATCH') {
        channels = channels.map((c) => ({ ...c, ...req.postDataJSON() }))
        return route.fulfill({ json: channels[0] })
      }
      channels = []
      return route.fulfill({ status: 204, body: '' })
    })
    for (const size of [{ width: 1440, height: 900 }, { width: 390, height: 800 }]) {
      await page.setViewportSize(size)
      channels = []
      await page.goto(`/apps/${id}/edit`)
      const card = page.getByTestId('notifications-card')
      await expect(card.getByText('No notification channels yet.')).toBeVisible()
      await card.getByRole('button', { name: 'Add notification channel' }).click()
      const dlg = page.getByRole('dialog', { name: 'Add notification channel' })
      await dlg.getByLabel('Kind').selectOption('webhook')
      await expect(dlg.getByText(/HMAC-SHA256/)).toBeVisible()
      await dlg.getByLabel('Name').fill('ops hook')
      await dlg.getByLabel('URL').fill('https://example.com/hook')
      await dlg.getByLabel('Crash').uncheck()
      await dlg.getByRole('button', { name: 'Add channel' }).click()
      const sec = page.getByRole('dialog', { name: 'Copy your signing secret' })
      await expect(sec.getByTestId('signing-secret')).toHaveText('whsec-not-a-real-secret')
      await sec.getByRole('button', { name: /saved it/ }).click()
      await expect(page.getByText('whsec-not-a-real-secret')).toHaveCount(0)
      const visibleRow = card.locator('tr:visible, li:visible').filter({ hasText: 'ops hook' }).first()
      await expect(visibleRow).toContainText('Deploy succeeded, Deploy failed')
      await card.getByRole('button', { name: 'Send test to ops hook' }).locator('visible=true').click()
      await expect(card.getByText('HTTP 500').locator('visible=true').first()).toBeVisible()
      await card.getByRole('button', { name: 'Edit ops hook' }).locator('visible=true').click()
      await page.getByRole('dialog', { name: 'Edit ops hook' }).getByRole('button', { name: 'Cancel' }).click()
      // at max (2) the add button disables
      channels.push({ ...channels[0], id: 9, name: 'second' })
      await page.reload()
      await expect(card.getByRole('button', { name: 'Add notification channel' })).toBeDisabled()
      await expect(card.getByText(/the most allowed/)).toBeVisible()
      await card.getByRole('button', { name: 'Delete second' }).locator('visible=true').click()
      await page.getByRole('dialog', { name: 'Delete channel' }).getByRole('button', { name: 'Delete channel' }).click()
      await expect(card.getByRole('button', { name: 'Add notification channel' })).toBeVisible()
    }
  } finally {
    await page.unroute(`**/apps/${id}/notifications**`)
    await page.request.delete(`/apps/${id}`)
  }
})
