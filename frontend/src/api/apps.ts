import type { App, AppEvent, MetricsHistory, ImageVersion, AppCreatePayload, AppUpdatePayload, AppWithCreated, AdviceFinding, RegistryLoginInput, SavedRegistryLogin } from '../types'
import { apiFetch, apiGetSwr, downloadFile } from './client'

// Matches app/routers/apps.py exactly (prefix "/apps").
export const listApps = (projectId?: number | null) => apiFetch<App[]>(projectId ? `/apps?project_id=${projectId}` : '/apps')

export const getApp = (id: number) => apiFetch<App>(`/apps/${id}`)
// Page-load variant: a recent copy is returned at once and `onFresh` gets the refreshed one (see apiGetSwr). Not for polls.
export const getAppSwr = (id: number, onFresh?: (a: App) => void) => apiGetSwr<App>(`/apps/${id}`, onFresh)

export const createApp = (payload: AppCreatePayload) =>
  apiFetch<App>('/apps', {
    method: 'POST',
    body: JSON.stringify(payload),
  })

export const updateApp = (id: number, payload: AppUpdatePayload) =>
  apiFetch<App>(`/apps/${id}`, {
    method: 'PATCH',
    body: JSON.stringify(payload),
  })

export const deleteApp = (id: number) => apiFetch<void>(`/apps/${id}`, { method: 'DELETE' })

export const listRegistryLogins = (id: number) => apiFetch<SavedRegistryLogin[]>(`/apps/${id}/registry-logins`)

export const removeRegistryLogin = (id: number, host: string) =>
  apiFetch<void>(`/apps/${id}/registry-logins/${encodeURIComponent(host)}`, { method: 'DELETE' })

export const applySpec = (spec: string, secrets: Record<string, string>, login: RegistryLoginInput | null = null) =>
  apiFetch<AppWithCreated>('/apps/spec', {
    method: 'POST',
    body: JSON.stringify({ spec, secrets, ...(login ? { registry_login: login } : {}) }),
  })

export const rotateCredentials = (id: number, target: 'db' | 'storage') =>
  apiFetch<App>(`/apps/${id}/rotate-credentials`, {
    method: 'POST',
    body: JSON.stringify({ target }),
  })

export interface PodInfo {
  name: string
  created_at: string | null
  phase: string | null
  ready: boolean
  current: boolean
}

export interface AppLogs {
  lines: string[]
  pod: string | null
  note: string | null
  pods?: string[]
  pod_info?: PodInfo[]
  sections?: { pod: string; lines: string[]; note: string | null; restarts: number }[]
}

// Backend contract (docs/UX plan): GET /apps/{id}/logs?tail=N and POST /apps/{id}/restart. 404 = older backend.
export const getAppLogs = (id: number, tail = 200, pod?: string) =>
  apiFetch<AppLogs>(`/apps/${id}/logs?tail=${tail}${pod ? `&pod=${encodeURIComponent(pod)}` : ''}`)

export const getMetricsHistory = (id: number, onFresh?: (m: MetricsHistory) => void) => (onFresh ? apiGetSwr<MetricsHistory>(`/apps/${id}/metrics-history`, onFresh) : apiFetch<MetricsHistory>(`/apps/${id}/metrics-history`))

export const getAppEvents = (id: number, onFresh?: (e: AppEvent[]) => void) => (onFresh ? apiGetSwr<AppEvent[]>(`/apps/${id}/events`, onFresh) : apiFetch<AppEvent[]>(`/apps/${id}/events`))

export const checkImage = (id: number) => apiFetch<App>(`/apps/${id}/check-image`, { method: 'POST' })

export const restartApp = (id: number) => apiFetch<App>(`/apps/${id}/restart`, { method: 'POST' })

export interface StorageDeleteResult {
  deleted: number
  size_bytes: number
  truncated: boolean
  over_quota: boolean
}

// Deletes with the platform's credentials (an over-cap app only holds a read-only key).
export const deleteStorageObjects = (id: number, body: { prefix: string } | { all: true }) =>
  apiFetch<StorageDeleteResult>(`/apps/${id}/storage/delete`, { method: 'POST', body: JSON.stringify(body) })

export const getImageHistory = (id: number, onFresh?: (v: ImageVersion[]) => void) => (onFresh ? apiGetSwr<ImageVersion[]>(`/apps/${id}/image-history`, onFresh) : apiFetch<ImageVersion[]>(`/apps/${id}/image-history`))

export const rollbackApp = (id: number, digest: string) =>
  apiFetch<App>(`/apps/${id}/rollback`, { method: 'POST', body: JSON.stringify({ digest }) })

export const setCustomDomain = (id: number, host: string) =>
  apiFetch<App>(`/apps/${id}/domain`, { method: 'PUT', body: JSON.stringify({ host }) })

export const verifyCustomDomain = (id: number) =>
  apiFetch<App>(`/apps/${id}/domain/verify`, { method: 'POST' })

export const clearCustomDomain = (id: number) =>
  apiFetch<App>(`/apps/${id}/domain`, { method: 'DELETE' })

export const downloadPodEvents = (id: number, pod: string) =>
  downloadFile(`/apps/${id}/pods/${encodeURIComponent(pod)}/events`, `${pod}-events.txt`)

// Dismiss an alert on the app health page. Shape is provisional until the backend endpoint lands (see ledger).
export const dismissAlert = (id: number, kind: string) => apiFetch<App>(`/apps/${id}/alerts/${encodeURIComponent(kind)}/dismiss`, { method: 'POST' })

// Health advisor findings for one app (secondary data: callers ignore failures).
export const getAppAdvice = (id: number) => apiFetch<{ findings: AdviceFinding[] }>(`/apps/${id}/advice`)

// Live aggregate for the wiring diagram on the App health page (members and admins; 404 otherwise).
export const getWiring = (id: number) => apiFetch<import('../types').Wiring>(`/apps/${id}/wiring`)

export const sleepApp = (id: number) => apiFetch<App>(`/apps/${id}/sleep`, { method: 'POST' })
export const wakeApp = (id: number) => apiFetch<App>(`/apps/${id}/wake`, { method: 'POST' })
