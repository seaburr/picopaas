import { expect, test } from '@playwright/test'
import { login } from './helpers'

const HOST = 'platform.picopaas.xyz' // app/config.py PLATFORM_HOST

// How to report abuse is on the legal page; no other page shows the address.
test('the abuse contact is only on the legal page', async ({ page }) => {
  const contact = 'abuse@example.com'
  await login(page)
  const saved = await page.request.put('/admin/settings', { data: { settings: { abuse_contact_email: contact } } })
  expect(saved.status(), await saved.text()).toBe(200)
  try {
    for (const path of ['/apps', '/account', '/guide']) {
      await page.goto(path)
      await expect(page.getByRole('link', { name: 'Legal' }).first()).toBeAttached()
      await expect(page.getByText('Report abuse')).toHaveCount(0)
      await expect(page.locator(`a[href="mailto:${contact}"]`)).toHaveCount(0)
    }
    // The legal page is served under the platform's own host name, which the test server doesn't run under.
    const legal = await (await page.request.get('/privacy', { headers: { host: HOST } })).text()
    expect(legal).toContain('<h2 id="report-abuse">')
    expect(legal).toContain(`<a href="mailto:${contact}">`)
    const anyone = await page.context().browser()!.newPage()
    for (const path of ['/login', '/register']) {
      await anyone.goto(new URL(path, page.url()).href)
      await expect(anyone.getByRole('link', { name: 'Legal' })).toBeVisible()
      await expect(anyone.getByText('Report abuse')).toHaveCount(0)
    }
    await anyone.close()
  } finally {
    await page.request.put('/admin/settings', { data: { settings: { abuse_contact_email: '' } } })
  }
})
