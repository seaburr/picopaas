import type { DeployHook, DeployHookCreated } from '../types'
import { apiFetch } from './client'

// Matches app/routers/hooks.py ("/apps/{id}/deploy-hook"). The token comes back only from POST.
const path = (appId: number) => `/apps/${appId}/deploy-hook`

export const getDeployHook = (appId: number) => apiFetch<DeployHook>(path(appId))
export const saveDeployHook = (appId: number) => apiFetch<DeployHookCreated>(path(appId), { method: 'POST' })
export const revokeDeployHook = (appId: number) => apiFetch<void>(path(appId), { method: 'DELETE' })
