import type { Project, User } from '../types'
import type { Banner } from './admin'
import { apiFetch } from './client'

// Matches app/routers/auth.py exactly.
export const register = (email: string, password: string, acceptTerms: boolean) =>
  apiFetch<User>('/auth/register', {
    method: 'POST',
    body: JSON.stringify({ email, password, accept_terms: acceptTerms }),
  })

export const login = (email: string, password: string) =>
  apiFetch<User>('/auth/login', {
    method: 'POST',
    body: JSON.stringify({ email, password }),
  })

export const logout = () => apiFetch<void>('/auth/logout', { method: 'POST' })

// One round trip for the app shell's first load: the same three bodies as GET /auth/me, /projects and /api/banner.
// 401 when anonymous (the caller then asks /api/banner itself).
export const getBootstrap = () => apiFetch<{ me: User; projects: Project[]; banner: Banner }>('/bootstrap')

export const getMe = () => apiFetch<User>('/auth/me')

// Backend: POST /auth/change-password (404 on older backends; callers degrade).
export const changePassword = (current_password: string, new_password: string) =>
  apiFetch<void>('/auth/change-password', {
    method: 'POST',
    body: JSON.stringify({ current_password, new_password }),
  })

export const setTheme = (theme: 'dark' | 'light') =>
  apiFetch<User>('/auth/me', { method: 'PATCH', body: JSON.stringify({ theme }) })

// PATCH /auth/me: 422 "Unknown timezone" on bad input. null = browser default.
export const setTimezone = (timezone: string | null) =>
  apiFetch<User>('/auth/me', { method: 'PATCH', body: JSON.stringify({ timezone }) })

// PATCH /auth/me {onboarding_dismissed: true}: stop showing the Getting started dialog.
export const dismissOnboarding = () =>
  apiFetch<User>('/auth/me', { method: 'PATCH', body: JSON.stringify({ onboarding_dismissed: true }) })
