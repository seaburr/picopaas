import type { NotificationChannel, NotificationInput, NotificationList } from '../types'
import { apiFetch } from './client'

// Matches app/routers/notifications.py (prefix "/apps/{id}/notifications").
const base = (appId: number) => `/apps/${appId}/notifications`
const json = (body: unknown) => ({ body: JSON.stringify(body) })

export const listNotifications = (appId: number) => apiFetch<NotificationList>(base(appId))
export const createNotification = (appId: number, b: NotificationInput) =>
  apiFetch<NotificationChannel>(base(appId), { method: 'POST', ...json(b) })
export const updateNotification = (appId: number, id: number, b: Partial<Omit<NotificationInput, 'kind'>>) =>
  apiFetch<NotificationChannel>(`${base(appId)}/${id}`, { method: 'PATCH', ...json(b) })
export const deleteNotification = (appId: number, id: number) =>
  apiFetch<void>(`${base(appId)}/${id}`, { method: 'DELETE' })
export const testNotification = (appId: number, id: number) =>
  apiFetch<{ status: 'sent' | 'failed'; error: string | null }>(`${base(appId)}/${id}/test`, { method: 'POST' })
