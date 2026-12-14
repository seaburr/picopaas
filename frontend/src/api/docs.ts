import { apiFetch } from './client'

// Signed-in users only (app/routers/docs.py); the guides are not part of the JS bundle.
export const getDoc = (key: string) => apiFetch<{ markdown: string }>(`/docs-content/${encodeURIComponent(key)}`)
