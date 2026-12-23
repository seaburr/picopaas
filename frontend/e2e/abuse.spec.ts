import { expect, test } from '@playwright/test'
import { login } from './helpers'

// Admin > Abuse against the real dev-mode app; the abuse endpoints are stubbed with page.route.
const ALERT = { id: 7, kind: 'outbound_host_scan', severity: 'high', message: 'An app opened connections to 212 distinct internet hosts.', evidence: { distinct_destinations: 212, new_connections: 400, window_minutes: 10, top_ports: [22, 443] }, first_seen: '2026-12-23T10:00:00', last_seen: '2026-12-23T10:10:00', count: 2, acknowledged_at: null, acknowledged_by: null }
const ROW = { app_id: 5, name: 'scanner', hostname: 'scanner.picopaas.xyz', image: 'ghcr.io/example/scan:1', owner_id: 9, owner_email: 'bad@example.com', owner_status: 'active', project_id: 1, project: 'Personal', status: 'running', open_kinds: [{ kind: 'outbound_host_scan', severity: 'high' }], max_severity: 'high', open_alerts: 1, first_seen: ALERT.first_seen, last_seen: ALERT.last_seen, alerts: [ALERT] }
const SUMMARY = { open: 1, by_kind: { outbound_host_scan: { high: 1, medium: 0, low: 0, total: 1 } }, by_severity: { high: 1, medium: 0, low: 0 }, apps_flagged_24h: 1, apps_flagged_7d: 1 }
const DETAIL = { ...ROW, denylist_match: null, suspended_via: null, suspended_reason: null, owner_is_admin: false, cpu_limit_m: 250, cpu_window_hours: 3, cpu: [{ ts: '2026-12-23T09:00:00', cpu_m: 100, pods: 1, limit_m: 250 }, { ts: '2026-12-23T09:30:00', cpu_m: 240, pods: 1, limit_m: 250 }], traffic_sampling_enabled: false, traffic_window_hours: 24, traffic: [] }

test('abuse tab: list, detail, evidence text, empty state', async ({ page }) => {
  let live = true
  let rows = [ROW]
  try {
    await login(page)
    await page.route('**/admin/abuse/**', (r) => {
      if (!live) return r.abort()
      const p = new URL(r.request().url()).pathname
      if (p.endsWith('/summary')) return r.fulfill({ json: SUMMARY })
      if (p.endsWith('/apps')) return r.fulfill({ json: rows })
      return r.fulfill({ json: DETAIL })
    })
    await page.goto('/admin?tab=abuse')
    const table = page.getByRole('table', { name: 'Flagged apps' })
    await expect(table.locator('tbody tr')).toHaveCount(1)
    await expect(table).toContainText('212 distinct hosts in 10 min')
    await expect(table).toContainText('top ports 22, 443')
    await expect(page.getByRole('tab', { name: /Abuse/ })).toContainText('1')
    await table.getByRole('button', { name: 'Review scanner' }).click()
    await expect(page).toHaveURL(/tab=abuse&app=5/)
    await expect(page.getByRole('button', { name: 'Suspend owner' })).toBeVisible()
    await expect(page.getByText('Traffic sampling is off')).toBeVisible()
    await page.getByRole('button', { name: 'Back to list' }).click()
    rows = []
    await page.getByLabel('Show acknowledged').check()
    await expect(page.getByText('No abuse signals.')).toBeVisible()
  } finally {
    live = false
  }
})
