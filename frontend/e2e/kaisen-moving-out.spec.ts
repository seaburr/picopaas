import { expect, test, type Page } from '@playwright/test'
import { login, spillers } from './helpers'

// A build that has moved out of Kaisen, its app's page and the steps to an own image. API stubbed.
const ID = 97
const APP = 41
const SHOTS = process.env.SHOTS_DIR
type Json = Record<string, unknown>
const sizes = [[1440, 900], [390, 844]]
const URL_ = 'https://github.com/Me/Tea-App/commit/abc'
const summary = { count: 0, asset_count: 0, reference_count: 0, asset_bytes: 0, ref_bytes: 0, max_files: 20, asset_limit_bytes: 1e6, ref_limit_bytes: 1e6, changed_since_deploy: false, uploads: [], quota: {}, notice: '', uploads_enabled: true, uploads_project_enabled: true, uploads_platform_enabled: true, uploads_disabled_reason: null, uploads_not_enabled_label: '', uploads_notice: '' }
const edited = { reason: 'edited', message: 'The code was changed.', url: URL_, app_id: APP, app_name: 'tea', stuck: null }

const build = (extra: Json = {}): Json => ({
  id: ID, name: 'tea', status: 'done', app_id: APP, app_hostname: null, app_status: null, file_count: 0, cost_usd: 0.1, last_run_at: null, last_error: null,
  open_questions: 0, created_by: { id: 1, email: 'e2e-admin@example.com' }, created_at: '2026-11-05T09:00:00Z', brief: 'Build me a small page.', project_id: 1, slug: 'tea', files: [], inbox: [],
  runs: [{ id: 1, kind: 'build', status: 'done', summary: 'Finished.', error: null, cost_usd: 0.01, started_at: '2026-11-05T10:01:00Z', finished_at: '2026-11-05T10:01:30Z', transcript: [], transcript_trimmed: false }],
  spend: { build_usd: 0.1, cap_build: 5, month_usd: 0.1, last30_usd: 0.1 }, uploads: summary, can_run: true, snapshots_kept: 10, forked_from: null, moved: null, push: null,
  output: { mode: 'github', repo: 'https://github.com/Me/Tea-App', branch: '', push_on_finish: true, open_pr: false, auth: 'project', token: { set: false }, project_token_set: true, can_push: true }, ...extra,
})

async function stubBuild(page: Page, state: { build: Json; afterCheck?: Json }, posts: string[]) {
  await page.route(/\/kaisen\/builds\/\d+(\/|\?|$)/, async (route) => {
    const req = route.request()
    if (req.resourceType() !== 'fetch' && req.resourceType() !== 'xhr') return route.continue()
    const sub = new URL(req.url()).pathname.replace(/^\/kaisen\/builds\/\d+\/?/, '')
    if (req.method() === 'POST') {
      posts.push(sub)
      if (sub === 'check') {
        if (state.afterCheck) state.build = state.afterCheck
        return route.fulfill({ json: { moved: !!state.afterCheck } })
      }
      if (sub === 'move-out') state.build = build({ status: 'moved', app_id: null, moved: { ...edited, reason: 'by_hand', message: null, url: null } })
      if (sub === 'return') state.build = build()
      return route.fulfill({ json: state.build })
    }
    if (sub === '') return route.fulfill({ json: state.build })
    return route.fulfill({ json: sub === 'uploads' ? summary : [] })
  })
  await page.route('**/projects/*/kaisen', (r) => r.fulfill({ status: 404, json: { detail: 'none' } }))
}

test('opening a build that was changed on GitHub shows that it moved out, and it can return', async ({ page }) => {
  const posts: string[] = []
  await login(page)
  await stubBuild(page, { build: build(), afterCheck: build({ status: 'moved', app_id: null, moved: edited }) }, posts)
  await page.goto(`/kaisen/${ID}`)
  const box = page.getByTestId('moved')
  await expect(box).toContainText('This build has moved out of Kaisen')
  await expect(box.getByRole('link', { name: 'view the change' })).toHaveAttribute('href', URL_)
  await expect(box.getByRole('link', { name: 'tea', exact: true })).toHaveAttribute('href', `/apps/${APP}`)
  await expect(page.getByRole('button', { name: 'Fork this build' })).toBeEnabled()
  await page.getByRole('heading', { name: 'Output', exact: true }).click()
  await expect(page.getByRole('button', { name: 'Push now' })).toBeDisabled()
  await expect(page.getByRole('button', { name: 'Move out of Kaisen' })).toHaveCount(0)
  await expect(page.getByRole('heading', { name: 'Live app and preview' })).toHaveCount(0)
  await expect(page.getByText('This build has moved out of Kaisen.', { exact: true }).first()).toBeVisible()
  for (const [width, height] of sizes) {
    await page.setViewportSize({ width, height })
    expect(await spillers(page)).toEqual([])
    if (SHOTS) await page.screenshot({ path: `${SHOTS}/moved-build-${width}.png` })
  }
  await page.setViewportSize({ width: 1440, height: 900 })
  await box.getByRole('button', { name: 'Return to Kaisen' }).click()
  await page.getByRole('dialog', { name: 'Return to Kaisen?' }).getByRole('button', { name: 'Return to Kaisen' }).click()
  await expect(box).toHaveCount(0)
  expect(posts).toEqual(['check', 'return'])
})

test('a build moves out by hand, and one that can not return says why', async ({ page }) => {
  const posts: string[] = []
  const state = { build: build() }
  await login(page)
  await stubBuild(page, state, posts)
  await page.goto(`/kaisen/${ID}`)
  await page.getByRole('button', { name: 'Move out of Kaisen' }).click()
  await page.getByRole('dialog', { name: 'Move out of Kaisen?' }).getByRole('button', { name: 'Move out' }).click()
  await expect(page.getByTestId('moved')).toContainText('is an ordinary app now')
  expect(posts).toEqual(['check', 'move-out'])
  state.build = build({ status: 'moved', app_id: null, moved: { ...edited, stuck: 'The app has its own image now.' } })
  await page.reload()
  await expect(page.getByTestId('moved')).toContainText("It can't return to Kaisen: The app has its own image now.")
  await expect(page.getByRole('button', { name: 'Return to Kaisen' })).toHaveCount(0)
})

test('the app page and the steps to an own image', async ({ page }) => {
  await login(page)
  const made = await page.request.post('/apps', { data: { name: `moved-${Date.now() % 1e6}`, image: 'nginxinc/nginx-unprivileged:1.27', port: 8080, env: [{ key: 'KAISEN_BUNDLE_URL', value: 'https://example.com/b.tar.gz', is_secret: false }] } })
  expect(made.ok(), await made.text()).toBe(true)
  const { id } = await made.json()
  const info = { build_id: ID, build_name: 'tea', on_runtime: true, reason: 'edited', message: 'Changed.', url: URL_, stuck: null, repo: 'https://github.com/Me/Tea-App', branch: 'kaisen/tea', health_path: '/healthz', dockerfile: true }
  await page.route(`**/apps/${id}/moved`, (r) => r.fulfill({ json: info }))
  await page.goto(`/apps/${id}`)
  const box = page.getByTestId('moved')
  await expect(box).toContainText('This app has moved out of Kaisen')
  await expect(box.getByRole('link', { name: 'view the change' })).toHaveAttribute('href', URL_)
  if (SHOTS) await page.screenshot({ path: `${SHOTS}/moved-app.png` })
  await box.getByRole('link', { name: 'Switch to your own image' }).click()
  await expect(page.getByRole('heading', { name: 'Switch to your own image' })).toBeVisible()
  const file = page.getByTestId('workflow')
  await expect(file).toContainText('branches: [main]')
  await expect(file).toContainText('tags: ghcr.io/me/tea-app:latest')
  await expect(file).toContainText('password: ${{ secrets.GITHUB_TOKEN }}')
  await expect(file).toContainText('-d "{\\"digest\\": \\"$DIGEST\\"}"')
  await expect(page.getByLabel('Image', { exact: true })).toHaveValue('ghcr.io/me/tea-app:latest')
  await expect(page.getByRole('button', { name: 'Turn on with /healthz' })).toBeDisabled()
  for (const [width, height] of sizes) {
    await page.setViewportSize({ width, height })
    expect(await spillers(page)).toEqual([])
    if (SHOTS) await page.screenshot({ path: `${SHOTS}/own-image-${width}.png`, fullPage: true })
  }
  const sent: Json[] = []
  await page.route(`**/apps/${id}`, async (r) => {
    if (r.request().method() !== 'PATCH') return r.continue()
    const body = JSON.parse(r.request().postData() ?? '{}')
    sent.push(body)
    info.on_runtime = false
    const now = await (await page.request.get(`/apps/${id}`)).json()
    return r.fulfill({ json: { ...now, ...body } })
  })
  await page.getByRole('button', { name: 'Switch image' }).click()
  await expect(page.getByTestId('switched')).toBeVisible()
  await page.getByRole('button', { name: 'Turn on with /healthz' }).click()
  await expect.poll(() => sent).toEqual([{ image: 'ghcr.io/me/tea-app:latest' }, { health_check_enabled: true, health_check_path: '/healthz' }])
  await page.goto(`/apps/${id}`)
  await expect(page.getByRole('heading', { name: 'Status', exact: true })).toBeVisible()
  await expect(box).toHaveCount(0)
  await page.request.delete(`/apps/${id}`)
})
