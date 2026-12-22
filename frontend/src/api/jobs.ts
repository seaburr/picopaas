import type { AppJob, AppRun, JobInput, JobLogs } from '../types'
import { apiFetch } from './client'

// Matches app/routers/jobs.py (routes under "/apps/{id}").
const json = (body: unknown) => ({ body: JSON.stringify(body) })
const jobs = (appId: number) => `/apps/${appId}/jobs`
const runs = (appId: number) => `/apps/${appId}/runs`

export const listJobs = (appId: number) => apiFetch<AppJob[]>(jobs(appId))
export const getJob = (appId: number, id: number) => apiFetch<AppJob>(`${jobs(appId)}/${id}`)
export const createJob = (appId: number, b: JobInput) => apiFetch<AppJob>(jobs(appId), { method: 'POST', ...json(b) })
export const updateJob = (appId: number, id: number, b: Partial<Pick<JobInput, 'schedule' | 'command' | 'enabled'>>) =>
  apiFetch<AppJob>(`${jobs(appId)}/${id}`, { method: 'PATCH', ...json(b) })
export const deleteJob = (appId: number, id: number) => apiFetch<void>(`${jobs(appId)}/${id}`, { method: 'DELETE' })
export const jobLogs = (appId: number, id: number, tail = 200) => apiFetch<JobLogs>(`${jobs(appId)}/${id}/logs?tail=${tail}`)

export const listRuns = (appId: number) => apiFetch<AppRun[]>(runs(appId))
export const getRun = (appId: number, id: number) => apiFetch<AppRun>(`${runs(appId)}/${id}`)
export const createRun = (appId: number, b: { command: string[]; timeout_seconds?: number }) =>
  apiFetch<AppRun>(runs(appId), { method: 'POST', ...json(b) })
export const runLogs = (appId: number, id: number, tail = 200) => apiFetch<JobLogs>(`${runs(appId)}/${id}/logs?tail=${tail}`)
