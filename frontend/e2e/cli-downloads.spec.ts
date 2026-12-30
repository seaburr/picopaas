import { readFileSync } from 'fs'
import { expect, test } from '@playwright/test'
import { login, spillers } from './helpers'

// The app offers the CLI of its own version. A build without PICOPAAS_VERSION, like the one tested here, has VERSION's.
test('API keys link to the CLI of this version', async ({ page }) => {
  const version = process.env.PICOPAAS_VERSION || readFileSync(new URL('../../VERSION', import.meta.url), 'utf8').trim()
  const built = readFileSync(new URL('../../cli-go/release.sh', import.meta.url), 'utf8')
  await login(page)
  await page.goto('/account')
  const row = page.getByTestId('cli-downloads')
  await expect(row).toContainText(`Download the CLI ${version}`)
  const links = await row.locator('a[href*="/releases/download/"]').evaluateAll((all) => all.map((a) => (a as HTMLAnchorElement).href))
  expect(links).toHaveLength(6)
  for (const link of links) {
    const [, tag, file] = link.match(/^https:\/\/github\.com\/seaburr\/picopaas\/releases\/download\/v([^/]+)\/([^/]+)$/) ?? []
    expect(tag).toBe(version)
    if (file !== 'SHA256SUMS') expect(built).toContain(` ${file.replace('picopaas-', '')}\n`) // a file that the release really has
  }
  for (const width of [1280, 390]) {
    await page.setViewportSize({ width, height: 900 })
    expect(await spillers(page)).toEqual([])
  }
  await row.getByRole('link', { name: 'Set it up' }).click()
  await expect(page.getByRole('heading', { name: 'If macOS or Windows blocks it' })).toBeVisible()
})
