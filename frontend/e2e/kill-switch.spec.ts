import { expect, test } from '@playwright/test'
import { login } from './helpers'

// Kill switch UI against the real dev-mode app, with its own throwaway user (registered, approved, given one key).
const doomed: number[] = []
test.afterEach(async ({ page }) => {
  for (const id of doomed.splice(0)) await page.request.delete(`/admin/users/${id}`)
})

test('suspend everything previews first; a key can be disabled then enabled; the owner sees why', async ({ page, playwright }) => {
  const email = `e2e-kill-${Date.now().toString(36)}@example.com`
  const password = 'not-the-password-e2e-3'
  const base = test.info().project.use.baseURL
  const anon = await playwright.request.newContext({ baseURL: base })
  expect((await anon.post('/auth/register', { data: { email, password, accept_terms: true } })).status()).toBeLessThan(300)
  await login(page)
  const users = (await (await page.request.get('/admin/users')).json()) as Array<{ id: number; email: string }>
  const uid = users.find((u) => u.email === email)!.id
  doomed.push(uid)
  expect((await page.request.post(`/admin/users/${uid}/approve`)).status()).toBeLessThan(300)
  expect((await anon.post('/auth/login', { data: { email, password } })).status()).toBeLessThan(300)
  const made = await anon.post('/api/keys', { data: { name: 'kill-e2e' } })
  expect(made.status(), await made.text()).toBeLessThan(300)

  await page.goto('/admin')
  await page.getByPlaceholder('Search users').fill(email)
  const row = page.locator('tr', { hasText: email })
  await row.getByRole('button', { name: `Suspend everything ${email} owns` }).click()
  const dlg = page.getByRole('dialog')
  await dlg.getByLabel('Reason (required)').fill('e2e check')
  await dlg.getByRole('button', { name: 'Preview' }).click()
  const preview = dlg.getByTestId('suspend-all-result')
  await expect(preview).toContainText('Projects (1)')
  await expect(preview).toContainText('personal')
  await expect(preview).toContainText('API keys (1)')
  await expect(preview).toContainText('kill-e2e')
  await dlg.getByRole('button', { name: 'Cancel' }).click()
  // Dry run changed nothing.
  await expect(row.getByRole('button', { name: `Suspend ${email}`, exact: true })).toBeVisible()

  await row.getByRole('button', { name: `API keys of ${email}` }).click()
  const keys = page.getByRole('dialog').filter({ hasText: `API keys: ${email}` })
  await keys.getByRole('button', { name: /^Disable / }).click()
  const why = page.getByRole('dialog').filter({ hasText: 'Requests with this key get 401' })
  await why.getByLabel('Reason (required)').fill('leaked in a gist')
  await why.getByRole('button', { name: 'Disable key' }).click()
  await expect(keys).toContainText('Disabled')
  await expect(keys).toContainText('leaked in a gist')
  const mine = (await (await anon.get('/api/keys')).json()) as Array<{ disabled_at: string | null; disabled_reason: string | null }>
  expect(mine[0].disabled_reason).toBe('leaked in a gist')

  await keys.getByRole('button', { name: /^Enable / }).click()
  await expect(keys).not.toContainText('leaked in a gist')
  await expect(keys.getByRole('button', { name: /^Disable / })).toBeVisible()
  await anon.dispose()
})
