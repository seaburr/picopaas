import { expect, test, type Page, type Route } from '@playwright/test'
import { login } from './helpers'

// Project instructions, build notes and Discuss mode. Only the API is stubbed; the pages are the real app.
const ID = 98
const SHOTS = process.env.SHOTS_DIR ?? ''
type Json = Record<string, unknown>
const ins = (extra: Json = {}): Json => ({ project: 'Use British spelling.', project_updated_at: '2026-12-20T10:00:00Z', project_updated_by: 'owner@example.com', build: '', build_updated_at: null, build_updated_by: null, max: 8192, ...extra })
const uploadsOk = { uploads: [], quota: {}, notice: '', uploads_enabled: true, uploads_project_enabled: true, uploads_platform_enabled: true, uploads_disabled_reason: null, uploads_not_enabled_label: '', uploads_notice: '' }
const summaryOk = { count: 0, asset_count: 0, reference_count: 0, asset_bytes: 0, ref_bytes: 0, max_files: 20, asset_limit_bytes: 1e6, ref_limit_bytes: 1e6, changed_since_deploy: false, ...uploadsOk }
const run = (n: number, mode: string): Json => ({
  id: n, kind: n === 1 ? 'build' : 'feedback', mode, status: 'done', summary: n === 1 ? 'Built it.' : 'It reads the config in settings.py.', request: n === 1 ? null : 'Where is the config read?',
  error: null, cost_usd: 0.01, started_at: `2026-12-20T10:0${n}:00Z`, finished_at: `2026-12-20T10:0${n}:30Z`, transcript: [{ role: 'assistant', text: 'Done.' }], transcript_trimmed: false,
})

async function stub(page: Page, state: { runs: Json[]; instructions: Json }, calls: { method: string; path: string; body: Json | null }[]) {
  await page.route(new RegExp(`/kaisen/builds/${ID}(/|\\?|$)`), async (route: Route) => {
    const req = route.request()
    if (req.resourceType() !== 'fetch' && req.resourceType() !== 'xhr') return route.continue()
    const path = new URL(req.url()).pathname.replace(`/kaisen/builds/${ID}`, '')
    const body = req.postData() ? (JSON.parse(req.postData() as string) as Json) : null
    calls.push({ method: req.method(), path, body })
    const detail = () => ({
      id: ID, name: 'Notes stub', status: 'done', app_id: null, app_hostname: null, app_status: null, file_count: 0, cost_usd: 0.1, last_run_at: null, last_error: null, open_questions: 0,
      created_by: { id: 1, email: 'e2e-admin@example.com' }, created_at: '2026-12-20T09:00:00Z', brief: 'Build me a small page.', project_id: 1, slug: 'notes-stub', files: [], runs: state.runs, inbox: [],
      spend: { build_usd: 0.1, cap_build: 5, month_usd: 0.1, last30_usd: 0.1 }, instructions: state.instructions, can_run: true, uploads: summaryOk,
      output: { mode: 'download', repo: null, branch: null, push_on_finish: false, open_pr: false, auth: 'project', token: { set: false }, project_token_set: false, can_push: false },
    })
    if (req.method() === 'GET' && path === '') return route.fulfill({ json: detail() })
    if (req.method() === 'GET' && path === '/uploads') return route.fulfill({ json: uploadsOk })
    if (req.method() === 'GET') return route.fulfill({ json: [] })
    if (path === '/instructions') {
      const text = String(body?.text ?? '')
      if (text.includes('sk-')) return route.fulfill({ status: 422, json: { detail: 'That looks like an API key. Remove it.' } })
      state.instructions = ins({ build: text, build_updated_at: '2026-12-21T09:00:00Z', build_updated_by: 'e2e-admin@example.com' })
      return route.fulfill({ json: state.instructions })
    }
    if (path === '/feedback') {
      state.runs = [...state.runs, run(2, String(body?.mode))]
      return route.fulfill({ json: detail() })
    }
    return route.fulfill({ json: detail() })
  })
  await page.route('**/projects/*/kaisen', (r) => r.fulfill({ status: 404, json: { detail: 'none' } }))
}
const W = Number(process.env.SHOT_W ?? 0)
if (W) test.use({ viewport: { width: W, height: 800 } })
const shot = async (page: Page, name: string) => { if (SHOTS) await page.screenshot({ path: `${SHOTS}/${name}${W ? `-${W}` : ''}.png`, fullPage: true }) }

test('build notes save, errors show, and the project instructions are read-only', async ({ page }) => {
  await login(page)
  const calls: { method: string; path: string; body: Json | null }[] = []
  await stub(page, { runs: [run(1, 'build')], instructions: ins() }, calls)
  await page.goto(`/kaisen/${ID}`)
  await expect(page.getByLabel('Tell Kaisen what to change')).toBeVisible()
  const rail = page.getByText('Build details', { exact: true })
  if (await rail.isVisible()) await rail.click() // a phone keeps the rail in a disclosure
  await page.getByRole('heading', { name: /^Instructions/ }).click()
  await expect(page.getByTestId('project-instructions')).toContainText('British spelling')
  const notes = page.getByTestId('build-notes')
  await notes.fill('Use sk-secret')
  await page.getByRole('button', { name: 'Save notes' }).click()
  await expect(page.getByRole('alert').filter({ hasText: 'looks like an API key' })).toBeVisible()
  await notes.fill('Keep it to one file.')
  await expect(page.getByText('20 / 8192')).toBeVisible()
  await page.getByRole('button', { name: 'Save notes' }).click()
  await expect(page.getByText(/Last edited by e2e-admin@example.com/)).toBeVisible()
  expect(calls.filter((c) => c.path === '/instructions').pop()?.body).toEqual({ text: 'Keep it to one file.' })
  await shot(page, 'build-notes')
})

test('Discuss mode sends mode=discuss and labels the run', async ({ page }) => {
  await login(page)
  const calls: { method: string; path: string; body: Json | null }[] = []
  await stub(page, { runs: [run(1, 'build')], instructions: ins() }, calls)
  await page.goto(`/kaisen/${ID}`)
  await page.getByLabel('Tell Kaisen what to change').fill('Where is the config read?')
  await page.getByText('Discuss', { exact: true }).click()
  await expect(page.getByText('no files change, nothing deploys')).toBeVisible()
  await shot(page, 'discuss-composer')
  await page.getByRole('button', { name: 'Ask' }).click()
  await expect(page.getByTestId('run-discuss')).toBeVisible()
  expect(calls.find((c) => c.path === '/feedback')?.body).toMatchObject({ text: 'Where is the config read?', mode: 'discuss' })
  await shot(page, 'discuss-transcript')
})

test('Build is the default mode', async ({ page }) => {
  await login(page)
  const calls: { method: string; path: string; body: Json | null }[] = []
  await stub(page, { runs: [run(1, 'build')], instructions: ins() }, calls)
  await page.goto(`/kaisen/${ID}`)
  await page.getByLabel('Tell Kaisen what to change').fill('Make it blue.')
  await page.getByRole('button', { name: 'Send to Kaisen' }).click()
  await expect.poll(() => calls.find((c) => c.path === '/feedback')?.body).toMatchObject({ mode: 'build' })
})

test('project settings: instructions counter and save', async ({ page }) => {
  await login(page)
  let saved: Json | null = null
  const settings = (): Json => ({
    anthropic_key: { set: true, last4: 'abcd' }, model: 'm1', effort: 'low', models: ['m1'], efforts: ['low'], reviewer: 'off', package_steward: 'on', plan_first: false, cap_run: 1, cap_day: 2, cap_build: 3,
    github_token: { set: false }, web_access: false, web_allowed_domains: [], web_supported: false, web_models: [], web_note: '', web_search_usd: 0.01, web_domains_max: 20, can_edit: true, updated_at: null,
    instructions: String(saved?.instructions ?? 'Be brief.'), instructions_max: 8192, instructions_updated_at: '2026-12-20T10:00:00Z', instructions_updated_by: 'owner@example.com',
  })
  await page.route('**/projects/1/kaisen', async (r) => {
    if (r.request().method() === 'PUT') saved = JSON.parse(r.request().postData() as string) as Json
    return r.fulfill({ json: settings() })
  })
  await page.route('**/projects/1/kaisen/spend*', (r) => r.fulfill({ json: { month_usd: 0, last30_usd: 0 } }))
  await page.goto('/projects/1/kaisen/settings')
  const box = page.getByLabel('Instructions', { exact: true })
  await expect(box).toHaveValue('Be brief.')
  await expect(page.getByText('9 / 8192')).toBeVisible()
  await box.fill('Be brief and kind.')
  await shot(page, 'project-settings')
  await page.getByRole('button', { name: 'Save settings' }).click()
  await expect.poll(() => saved?.instructions).toBe('Be brief and kind.')
})
