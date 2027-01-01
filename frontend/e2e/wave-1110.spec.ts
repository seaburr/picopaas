import { expect, test, type Page } from '@playwright/test'
import { login } from './helpers'

const SHOTS = process.env.SHOTS_DIR
const shot = async (page: Page, name: string) => { if (SHOTS) await page.screenshot({ path: `${SHOTS}/${name}.png` }) }

test('pages for a missing id show a proper not-found state with no stray hairline', async ({ page }) => {
  await login(page)
  for (const [path, title] of [['/apps/999999', 'App not found'], ['/apps/999999/edit', 'App not found'], ['/projects/999999', 'Project not found'], ['/kaisen/999999', 'Build not found']] as const) {
    await page.goto(path)
    const nf = page.getByTestId('not-found')
    await expect(nf.getByRole('heading', { name: title })).toBeVisible()
    await expect(nf).toContainText("It doesn't exist, or your account can't see it.")
    await expect(nf.getByRole('link', { name: 'Apps' })).toBeVisible()
    await expect(nf.getByRole('link', { name: 'Projects' })).toBeVisible()
    // No section top rule inside <main> above the heading.
    const rules = await page.locator('main .sec').count()
    expect(rules, `${path}: stray .sec`).toBe(0)
    if (path === '/apps/999999') await shot(page, 'not-found-app')
  }
})

test('banner: Markdown from /api/banner, with safe links and no HTML', async ({ page }) => {
  const text = '**Heads up** <b>x</b> <img src=x onerror=alert(1)> see [the status page](https://status.example.com), [the guide](/guide) or [us](mailto:a@example.com)\n\n' +
    '- `one`\n- *two*\n\n[bad](javascript:alert(1)) [worse](java&#115;cript:alert(1)) [other](//evil.example.com) ![a picture](https://example.com/a.png)'
  await page.route('**/api/banner', (r) => r.fulfill({ json: { enabled: true, level: 'info', text } }))
  await page.goto('/login')
  const b = page.getByRole('note')
  await expect(b).toContainText('Heads up <b>x</b> <img src=x onerror=alert(1)> see the status page')
  await expect(b).toHaveClass(/alert-info/)
  await expect(b.locator('strong')).toHaveText('Heads up')
  await expect(b.locator('b, img, script')).toHaveCount(0)
  await expect(b.locator('li')).toHaveText(['one', 'two'])
  await expect(b).toContainText('a picture')
  const links = await b.locator('a').evaluateAll((all) => all.map((a) => [a.getAttribute('href'), a.getAttribute('target'), a.getAttribute('rel')]))
  expect(links).toEqual([['https://status.example.com', '_blank', 'noopener noreferrer'], ['/guide', null, null], ['mailto:a@example.com', '_blank', 'noopener noreferrer']])
  await shot(page, 'banner-info')
})

test('banner: hidden when disabled or on error', async ({ page }) => {
  await page.route('**/api/banner', (r) => r.fulfill({ status: 500, json: { detail: 'boom' } }))
  await page.goto('/login')
  await expect(page.getByRole('button', { name: 'Log in' })).toBeVisible()
  await expect(page.getByRole('note')).toHaveCount(0)
})

test('admin edits the banner with a live preview and saves; PUT detail is shown on 422', async ({ page }) => {
  let saved = { enabled: false, level: 'warning', text: '' }
  await page.route('**/admin/banner', async (r) => {
    if (r.request().method() === 'PUT') {
      const body = r.request().postDataJSON()
      if (body.text === 'bad') return r.fulfill({ status: 422, json: { detail: 'text: not allowed' } })
      saved = body
    }
    return r.fulfill({ json: saved })
  })
  await login(page)
  await page.goto('/admin')
  await page.getByRole('tab', { name: /Settings/ }).click()
  const sec = page.getByTestId('admin-banner')
  await expect(sec.getByRole('heading', { name: 'Announcement Banner' })).toBeVisible()
  await sec.getByLabel('Text').fill('bad')
  await sec.getByRole('button', { name: 'Save banner' }).click()
  await expect(sec.getByRole('alert')).toContainText('text: not allowed')
  await sec.getByLabel('Text').fill('**Planned work** Back at noon 👍')
  await sec.getByLabel('Show the banner').check()
  await sec.getByLabel('Info').check()
  await expect(sec.getByTestId('banner-preview')).toContainText('Planned work Back at noon')
  await expect(sec).toContainText('31 / 500')
  await shot(page, 'admin-banner')
  await sec.getByRole('button', { name: 'Save banner' }).click()
  await expect(page.getByRole('note').first()).toContainText('Planned work')
  expect(saved.level).toBe('info')
})

test('new app: PostgreSQL option explains why it is disabled', async ({ page }) => {
  await login(page)
  const me = await (await page.request.get('/auth/me')).json()
  const features = { ...me.features, databases: true, db_engines: ['mysql'] }
  await page.route('**/auth/me', (r) => r.fulfill({ json: { ...me, features } }))
  await page.route('**/bootstrap', async (r) => { // the first load carries the account here
    if (r.request().resourceType() !== 'fetch') return r.continue()
    const res = await r.fetch()
    const j = (await res.json()) as { me: Record<string, unknown> }
    return r.fulfill({ response: res, json: { ...j, me: { ...j.me, features } } })
  })
  const list = (await (await page.request.get('/projects')).json()) as { id: number; is_personal: boolean }[]
  await page.goto(`/projects/${list.find((p) => p.is_personal)!.id}/apps/new?from=image`)
  await page.getByRole('checkbox', { name: /^Database/ }).check()
  await expect(page.getByTestId('pg-unavailable')).toHaveText('PostgreSQL is not available. Contact your platform administrator.')
  await expect(page.getByRole('radio', { name: 'PostgreSQL' })).toBeDisabled()
})
