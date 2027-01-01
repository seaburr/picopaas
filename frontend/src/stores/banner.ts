import { defineStore } from 'pinia'
import { ref } from 'vue'
import { apiFetch } from '../api/client'
import type { Banner } from '../api/admin'

// Public platform banner, fetched once on app load. Nothing renders until it has loaded, and nothing on error.
export const useBannerStore = defineStore('banner', () => {
  const banner = ref<Banner | null>(null)
  const snow = ref(false) // seasonal snow overlay: server-computed (setting on and inside the date window)
  async function load() {
    try {
      const b = await apiFetch<Banner>('/api/banner')
      banner.value = b?.enabled && b.text ? b : null
      snow.value = b?.snow === true
    } catch {
      banner.value = null
    }
  }
  // After an admin saves, show the new banner without a reload.
  function set(b: Banner) {
    banner.value = b.enabled && b.text ? b : null
    if (b.snow !== undefined) snow.value = b.snow
  }
  return { banner, snow, load, set }
})
