import { defineStore } from 'pinia'
import { ref, watch, watchEffect } from 'vue'
import { userZone } from '../utils/tz'
import { applyTheme } from '../utils/theme'
import { getBootstrap, getMe, login as apiLogin, logout as apiLogout, register as apiRegister } from '../api/auth'
import { ApiError, clearApiCache } from '../api/client'
import type { User } from '../types'
import { useAppsStore } from './apps'
import { useBannerStore } from './banner'
import { useKaisenStore } from './kaisen'
import { useProjectsStore } from './projects'
import { useSidebarStore } from './sidebar'

export const useAuthStore = defineStore('auth', () => {
  const user = ref<User | null>(null)
  const loaded = ref(false)
  watchEffect(() => (userZone.value = user.value?.timezone ?? null))
  // The server value wins once /auth/me answers. Logged out: keep whatever the cache applied before first paint.
  watchEffect(() => {
    if (user.value) applyTheme(user.value.theme === 'light' ? 'light' : 'dark')
  })

  // Every sign-out path (logout button, status page, 401 handler) ends with user = null: drop the per-user caches here
  // so no other account ever sees the previous one's projects or apps. Independent of any component being mounted.
  watch(
    () => user.value?.id ?? null,
    (id, prev) => {
      if (id === prev) return
      // A different account (or none): nothing fetched for the previous one may be shown. Signing in from nothing
      // keeps the cache: it holds no account's data, only what the router guard started while /bootstrap ran.
      if (prev !== null) clearApiCache()
      if (id !== null) return
      useSidebarStore().reset()
      useAppsStore().reset()
      useProjectsStore().reset()
      useKaisenStore().clear()
    },
    { flush: 'sync' },
  )

  // First load: /bootstrap carries the account, its projects and the banner in one request and seeds all three
  // stores. Anonymous (401) or any failure: signed out, and the public banner is asked for on its own.
  async function load() {
    try {
      const b = await getBootstrap()
      user.value = b.me ?? null
      useProjectsStore().seed(b.projects)
      useBannerStore().set(b.banner)
    } catch {
      user.value = null
      void useBannerStore().load()
    } finally {
      loaded.value = true
    }
  }

  async function login(email: string, password: string) {
    user.value = await apiLogin(email, password)
    loaded.value = true
    await refresh() // /auth/me carries features + limits, which the login response may not
  }

  async function register(email: string, password: string, acceptTerms: boolean) {
    // The response may be the same "request received" for a duplicate email (no session cookie), so don't trust
    // it as proof of a session: ask /auth/me. Returns true when a session exists.
    await apiRegister(email, password, acceptTerms)
    await load()
    return user.value !== null
  }

  // Re-read /auth/me without clearing the user on a transient failure (used by the pending-page poll).
  async function refresh() {
    try {
      user.value = (await getMe()) ?? null
    } catch (e) {
      if (e instanceof ApiError && e.status === 401) user.value = null
    }
  }

  async function logout() {
    try {
      await apiLogout()
    } finally {
      user.value = null
      useProjectsStore().reset()
    }
  }

  return { user, loaded, load, login, register, refresh, logout }
})
