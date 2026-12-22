import { expect, test } from '@playwright/test'
import { login } from './helpers'

// Scheduled jobs and one-off run cards on the app Settings page. The jobs/runs API is mocked (the real one needs a
// cluster); the cards are the unit under test.
test('jobs: add with argv preview, history, disable, delete; one-off run polls to done', async ({ page }) => {
  await login(page)
  const name = `job-${Date.now().toString(36)}`
  const r = await page.request.post('/apps', { data: { name, image: 'nginxinc/nginx-unprivileged:1.27', port: 8080 } })
  expect(r.status(), await r.text()).toBeLessThan(300)
  const id = ((await r.json()) as { id: number }).id
  const now = new Date().toISOString()
  try {
    let jobs: Record<string, unknown>[] = []
    let runPolls = 0
    let runs: Record<string, unknown>[] = []
    await page.route(`**/apps/${id}/jobs**`, async (route) => {
      const req = route.request()
      const path = new URL(req.url()).pathname
      const m = path.match(/jobs\/(\d+)(\/logs)?$/)
      if (m?.[2]) return route.fulfill({ json: { lines: ['cleaned 3 rows'], truncated: false, note: null } })
      if (m && req.method() === 'GET') return route.fulfill({ json: { ...jobs[0], runs: [{ name: 'j-1', status: 'succeeded', reason: null, created_at: now, started_at: now, finished_at: now }] } })
      if (m && req.method() === 'PATCH') {
        jobs = jobs.map((j) => ({ ...j, ...req.postDataJSON(), state: req.postDataJSON().enabled === false ? 'disabled' : 'active' }))
        return route.fulfill({ json: jobs[0] })
      }
      if (m && req.method() === 'DELETE') {
        jobs = []
        return route.fulfill({ status: 204, body: '' })
      }
      if (req.method() === 'POST') {
        const b = req.postDataJSON()
        jobs.push({ id: 1, ...b, effective_schedule: /^0 /.test(String(b.schedule)) ? String(b.schedule).replace(/^0 /, '7 ') : b.schedule, state: 'active', created_at: now, runs: [], last_run: { name: 'j-1', status: 'succeeded', reason: null, created_at: now, started_at: now, finished_at: now } })
        return route.fulfill({ status: 201, json: jobs[0] })
      }
      return route.fulfill({ json: jobs })
    })
    await page.route(`**/apps/${id}/runs**`, async (route) => {
      const req = route.request()
      const path = new URL(req.url()).pathname
      const base = { id: 7, command: ['echo', 'hi there'], timeout_seconds: 600, reason: null, created_at: now, started_at: now, finished_at: null }
      if (path.endsWith('/logs')) return route.fulfill({ json: { lines: ['hi there'], truncated: false, note: null } })
      if (req.method() === 'POST') {
        runs = [{ ...base, status: 'pending' }]
        return route.fulfill({ status: 201, json: runs[0] })
      }
      if (/runs\/7$/.test(path)) {
        runPolls++
        runs = [{ ...base, status: runPolls < 2 ? 'running' : 'succeeded', finished_at: runPolls < 2 ? null : now }]
        return route.fulfill({ json: runs[0] })
      }
      return route.fulfill({ json: runs })
    })
    for (const size of [{ width: 1440, height: 900 }, { width: 390, height: 800 }]) {
      const shots = size.width > 500 ? 'desktop' : 'phone'
      await page.setViewportSize(size)
      jobs = []
      runs = []
      runPolls = 0
      await page.goto(`/apps/${id}/edit`)
      const card = page.getByTestId('jobs-card')
      await expect(card.getByText('No scheduled jobs yet.')).toBeVisible()
      await card.getByRole('button', { name: 'Add scheduled job' }).click()
      const dlg = page.getByRole('dialog', { name: 'Add scheduled job' })
      await dlg.getByLabel('Name').fill('nightly')
      await dlg.getByLabel('Schedule (UTC)').fill('0 3 * * *')
      await expect(dlg.getByText('daily at 03:00 UTC')).toBeVisible()
      await dlg.getByLabel('Command').fill(`sh -c "echo a && echo b"`)
      await expect(dlg.getByTestId('argv-preview')).toContainText('echo a && echo b')
      await dlg.getByLabel('Command').fill(`echo "unclosed`)
      await expect(dlg.getByText('Unclosed double quote.')).toBeVisible()
      await expect(dlg.getByRole('button', { name: 'Add job' })).toBeDisabled()
      await dlg.getByLabel('Command').fill(`sh -c "echo a && echo b"`)
      await dlg.getByRole('button', { name: 'Add job' }).click()
      await expect(card.getByText('nightly').locator('visible=true').first()).toBeVisible()
      await expect(card.getByText('(spread to avoid a crowd at :00)').locator('visible=true').first()).toBeVisible()
      await page.screenshot({ path: `/private/tmp/claude-501/s/478514994183/scratchpad/jobs/jobs-${shots}.png`, fullPage: true })
      await card.getByRole('button', { name: 'Run history for nightly' }).locator('visible=true').click()
      const hist = page.getByRole('dialog', { name: /Run history/ })
      await expect(hist.getByText('cleaned 3 rows')).toBeVisible()
      await hist.getByRole('button', { name: 'Close' }).click()
      await card.getByRole('button', { name: 'More actions for nightly' }).locator('visible=true').click()
      await page.getByRole('menuitem', { name: 'Disable' }).click()
      await expect(card.getByText('disabled').locator('visible=true').first()).toBeVisible()
      await card.getByRole('button', { name: 'More actions for nightly' }).locator('visible=true').click()
      await page.getByRole('menuitem', { name: 'Delete' }).click()
      await page.getByRole('dialog', { name: 'Delete job' }).getByRole('button', { name: 'Delete job' }).click()
      await expect(card.getByText('No scheduled jobs yet.')).toBeVisible()

      const run = page.getByTestId('run-card')
      await expect(run.getByText('No runs yet.')).toBeVisible()
      await run.getByLabel('Command', { exact: true }).fill(`echo "hi there"`)
      await run.getByRole('button', { name: 'Run command' }).click()
      await expect(run.getByTestId('run-status')).toHaveText(/running|pending/)
      await expect(run.getByTestId('run-status')).toHaveText('succeeded', { timeout: 10000 })
      await expect(run.getByTestId('run-log')).toHaveText('hi there')
      await expect(run.getByTestId('run-list')).toBeVisible()
      await page.screenshot({ path: `/private/tmp/claude-501/s/478514994183/scratchpad/jobs/run-${shots}.png`, fullPage: true })
    }
  } finally {
    await page.unroute(`**/apps/${id}/jobs**`)
    await page.unroute(`**/apps/${id}/runs**`)
    await page.request.delete(`/apps/${id}`)
  }
})
