import { expect, test, type Locator } from '@playwright/test'
import { login } from './helpers'

// Copy buttons in one box end at the same edge.
async function rightEdges(buttons: Locator) {
  const boxes = await Promise.all((await buttons.all()).map((b) => b.boundingBox()))
  return boxes.map((b) => Math.round(b!.x + b!.width))
}

test('copy buttons line up in the new API key and the deploy hook', async ({ page }) => {
  await login(page)
  const token = `pp_dh_${'1'.repeat(64)}`
  const r = await page.request.post('/apps', { data: { name: `copy-${Date.now().toString(36)}`, image: 'nginxinc/nginx-unprivileged:1.27', port: 8080 } })
  const id = ((await r.json()) as { id: number }).id
  const hook = { enabled: true, prefix: token.slice(0, 11), created_at: new Date().toISOString(), last_triggered_at: null }
  await page.route(`**/apps/${id}/deploy-hook`, (route) =>
    route.fulfill({ json: route.request().method() === 'GET' ? hook : { ...hook, token, url: `https://platform.picopaas.xyz/hooks/deploy/${token}` } }),
  )
  try {
    for (const width of [1440, 390]) {
      await page.setViewportSize({ width, height: 900 })
      await page.goto('/account')
      await page.getByRole('button', { name: 'Create key' }).click()
      const key = page.getByRole('region', { name: 'New API key' })
      await expect(key).toBeVisible()
      const keys = await rightEdges(key.getByRole('button', { name: /^Cop/ }))
      expect(keys).toHaveLength(2)
      expect(new Set(keys).size, `${width}: ${keys}`).toBe(1)
      if (process.env.SHOTS) await key.screenshot({ path: `${process.env.SHOTS}/key-${width}.png` })

      await page.goto(`/apps/${id}/edit`)
      const card = page.getByTestId('deploy-hook-card')
      await card.getByRole('button', { name: 'Rotate deploy hook' }).click()
      await page.getByRole('dialog').getByRole('button', { name: 'Rotate', exact: true }).click()
      await expect(card.getByTestId('hook-token')).toBeVisible()
      const hooks = await rightEdges(card.getByRole('button', { name: /^Copy/ }))
      expect(hooks).toHaveLength(4)
      expect(new Set(hooks).size, `${width}: ${hooks}`).toBe(1)
      if (process.env.SHOTS) await card.screenshot({ path: `${process.env.SHOTS}/hook-${width}.png` })
    }
  } finally {
    await page.request.delete(`/apps/${id}`)
  }
})
