import { expect, test } from '@playwright/test'
import { doubleLines } from './double-lines'
import { login } from './helpers'

// A section has one line above it and a list or table has none below, so two lines never meet with nothing between them.
test('no page shows two divider lines in a row', async ({ page }) => {
  test.setTimeout(120_000)
  await login(page)
  const made = await page.request.post('/apps', { data: { name: 'lines', image: 'nginxinc/nginx-unprivileged:1.27', port: 8080, want_storage: true } })
  expect(made.status(), await made.text()).toBe(201)
  const { id, project_id: pid } = (await made.json()) as { id: number; project_id: number }
  try {
    const admin = ['users', 'apps', 'projects', 'suspensions', 'advice', 'security', 'abuse', 'servers', 'settings', 'audit'].map((t) => `/admin?tab=${t}`)
    for (const width of [1440, 390]) {
      await page.setViewportSize({ width, height: 900 })
      for (const path of ['/projects', '/projects/new', `/projects/${pid}`, `/projects/${pid}/apps`, `/projects/${pid}/apps/new`, `/apps/${id}`, `/apps/${id}/edit`, '/templates', '/account', '/guide/start', '/admin/health', ...admin]) {
        await page.goto(path)
        await page.waitForLoadState('networkidle')
        expect.soft(await page.evaluate(doubleLines), `${path} at ${width}px`).toEqual([])
      }
    }
  } finally {
    await page.request.delete(`/apps/${id}`)
  }
})
