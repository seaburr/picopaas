import { expect, test, type Page } from '@playwright/test'
import { login, spillers } from './helpers'

// Logins for private images in the app form, the YAML tab and the settings of an app. API stubbed.
const SHOTS = process.env.SHOTS_DIR
const sizes = [[1440, 900], [390, 844]]
const TOKEN = 'not-the-password'
type Json = Record<string, unknown>

const app = (extra: Json = {}): Json => ({
  id: 41, name: 'tea', hostname: 'tea.example.com', url: 'https://tea.example.com', image: 'ghcr.io/me/tea:1', port: 8080, status: 'running', status_detail: null, env: [], want_db: false, want_storage: false,
  project_id: 1, auto_update: true, health_check_enabled: false, health_check_path: '/', health_check_timeout_seconds: null, allow_sensitive_paths: false, volume: null, created_at: '2026-11-05T09:00:00Z', ...extra,
})

async function look(page: Page, name: string) {
  for (const [width, height] of sizes) {
    await page.setViewportSize({ width, height })
    expect(await spillers(page)).toEqual([])
    if (SHOTS) {
      await page.getByTestId('registry-login').scrollIntoViewIfNeeded()
      await page.screenshot({ path: `${SHOTS}/private-${name}-${width}.png` })
    }
  }
  await page.setViewportSize({ width: 1440, height: 900 })
}

test('a new app gets a login with its private image, in the form and as YAML', async ({ page }) => {
  await login(page)
  const sent: Json[] = []
  await page.route(/\/apps(\/spec)?$/, (route) => {
    if (route.request().method() !== 'POST') return route.continue()
    sent.push(route.request().postDataJSON() as Json)
    return route.fulfill({ status: 422, json: { detail: "Couldn't read that image with the login for ghcr.io." } })
  })
  await page.goto('/apps/new?from=image')
  const box = page.getByTestId('registry-login')
  await page.getByLabel('Name', { exact: true }).fill('tea')
  await page.getByLabel('Image', { exact: true }).fill('ghcr.io/me/tea:1')
  await expect(box.getByRole('textbox', { name: 'Access token' })).toHaveCount(0)
  await box.getByLabel('This image is private').check()
  await expect(box.getByRole('link', { name: /Create token/ })).toHaveAttribute('href', /scopes=read:packages/)
  await box.getByLabel('User name for ghcr.io').fill(' me ')
  await box.getByRole('textbox', { name: 'Access token' }).fill(TOKEN)
  await look(page, 'new')
  await page.getByRole('button', { name: /^(Create|Deploy)/ }).click()
  await expect(page.getByText("Couldn't read that image with the login for ghcr.io.")).toBeVisible()
  expect(sent[0].registry_login).toEqual({ username: 'me', token: TOKEN })

  await page.getByLabel('Image', { exact: true }).fill('reg.example.com:5000/tea:1') // the login isn't for this one
  await expect(box.getByLabel('User name for reg.example.com:5000')).toHaveValue('')
  await expect(box.getByRole('textbox', { name: 'Access token' })).toHaveValue('')

  await page.getByRole('tab', { name: /YAML/ }).or(page.getByRole('button', { name: /YAML/ })).first().click()
  await page.locator('#spec-text').fill('apiVersion: picopaas/v1\nname: tea\nimage: "docker.io/me/tea:1"\nport: 8080\n')
  await box.getByLabel('This image is private').check()
  await box.getByLabel('User name for docker.io').fill('me')
  await box.getByRole('textbox', { name: 'Access token' }).fill(TOKEN)
  await page.getByRole('button', { name: 'Apply spec' }).click()
  await expect(page.getByRole('alert')).toBeVisible()
  expect(sent[1].registry_login).toEqual({ username: 'me', token: TOKEN })
})

test('saved logins are shown, replaced and removed', async ({ page }) => {
  await login(page)
  let logins = [{ host: 'ghcr.io', username: 'me', saved_at: '2026-12-01T09:00:00Z', in_use: true }, { host: 'reg.example.com', username: 'old', saved_at: '2026-11-01T09:00:00Z', in_use: false }]
  const sent: Json[] = []
  await page.route(/\/apps\/41(\/registry-logins.*)?$/, (route) => {
    const req = route.request()
    if (req.resourceType() !== 'fetch' && req.resourceType() !== 'xhr') return route.continue()
    const path = decodeURIComponent(new URL(req.url()).pathname)
    if (req.method() === 'DELETE') {
      if (path.endsWith('ghcr.io')) return route.fulfill({ status: 409, json: { detail: "This app's image can't be pulled without this login." } })
      logins = logins.filter((l) => !path.endsWith(l.host))
      return route.fulfill({ status: 204 })
    }
    if (req.method() === 'PATCH') {
      sent.push(req.postDataJSON() as Json)
      return route.fulfill({ status: 422, json: { detail: 'No.' } })
    }
    return route.fulfill({ json: path.endsWith('logins') ? logins : app() })
  })
  await page.goto('/apps/41/edit')
  const box = page.getByTestId('registry-login')
  await expect(box).toContainText('Pulled from ghcr.io as me')
  await look(page, 'saved')
  await box.getByRole('button', { name: 'Remove login', exact: true }).click()
  await expect(box.getByRole('alert')).toContainText("can't be pulled without this login")
  await box.getByRole('button', { name: 'Remove login for reg.example.com' }).click()
  await expect(box).not.toContainText('reg.example.com')

  const save = page.getByRole('button', { name: /^Save/ }).first()
  await save.click()
  await expect.poll(() => sent.length).toBe(1)
  expect(sent[0].registry_login).toBeUndefined() // the saved one stays
  await box.getByRole('button', { name: 'Replace login' }).click()
  await box.getByLabel('User name for ghcr.io').fill('me')
  await box.getByRole('textbox', { name: 'Access token' }).fill(TOKEN)
  await save.click()
  await expect.poll(() => sent.length).toBe(2)
  expect(sent[1].registry_login).toEqual({ username: 'me', token: TOKEN })
  await box.getByRole('button', { name: 'Keep the saved login' }).click()
  await expect(box.getByRole('textbox', { name: 'Access token' })).toHaveCount(0)
})
