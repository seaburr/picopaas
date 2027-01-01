<script setup lang="ts">
import { computed, onMounted, ref, useId } from 'vue'
import { getAdminBanner, putAdminBanner, type Banner } from '../api/admin'
import { ApiError } from '../api/client'
import { useBannerStore } from '../stores/banner'
import { useToastStore } from '../stores/toast'
import PlatformBanner from './PlatformBanner.vue'

const TEXT_MAX = 500
const uid = useId()
const toast = useToastStore()
const bannerStore = useBannerStore()
const form = ref<Banner>({ enabled: false, level: 'info', text: '' })
const saved = ref('')
const loaded = ref(false)
const loadError = ref('')
const saveError = ref('')
const saving = ref(false)

const snap = (b: Banner) => JSON.stringify([b.enabled, b.level, b.text])
const dirty = computed(() => snap(form.value) !== saved.value)
const length = computed(() => [...form.value.text].length) // as the server counts: an emoji is one
const valid = computed(() => length.value <= TEXT_MAX)

onMounted(async () => {
  try {
    const b = await getAdminBanner()
    form.value = { ...b }
    saved.value = snap(b)
  } catch (e) {
    loadError.value = e instanceof ApiError ? e.message : "Couldn't load the banner."
  } finally {
    loaded.value = true
  }
})

async function save() {
  saving.value = true
  saveError.value = ''
  try {
    const b = await putAdminBanner({ ...form.value })
    form.value = { ...b }
    saved.value = snap(b)
    bannerStore.set(b)
    toast.success('Banner saved.')
  } catch (e) {
    saveError.value = e instanceof ApiError ? e.message : "Couldn't save the banner. Try again."
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <section :aria-labelledby="`${uid}-h`" data-testid="admin-banner">
    <div class="px-3 pt-2">
      <h2 :id="`${uid}-h`" class="section-title">Announcement Banner</h2>
    </div>
    <div class="space-y-(--field-gap) px-3 py-3">
      <div v-if="loadError" role="alert" class="alert-error">{{ loadError }}</div>
      <p v-else-if="!loaded" class="text-sm text-zinc-400" role="status" aria-busy="true">Loading banner…</p>
      <form v-else class="space-y-(--field-gap)" novalidate @submit.prevent="save">
        <p class="help">Shown above every page, including the sign-in page, to everyone.</p>
        <label class="flex items-center gap-2 text-sm text-zinc-200">
          <input v-model="form.enabled" type="checkbox" class="h-4 w-4 accent-current" />
          <span>Show the banner</span>
        </label>
        <fieldset>
          <legend class="label">Level</legend>
          <div class="flex items-center gap-4 text-sm text-zinc-200">
            <label v-for="o in [{ v: 'info', t: 'Info' }, { v: 'warning', t: 'Warning' }] as const" :key="o.v" class="flex items-center gap-2">
              <input v-model="form.level" type="radio" :name="`${uid}-level`" :value="o.v" class="h-4 w-4 accent-current" />
              <span>{{ o.t }}</span>
            </label>
          </div>
        </fieldset>
        <div>
          <label :for="`${uid}-text`" class="label">Text</label>
          <textarea :id="`${uid}-text`" v-model="form.text" rows="4" class="input" :aria-invalid="length > TEXT_MAX || undefined" :aria-describedby="`${uid}-text-h ${uid}-text-n`" />
          <p :id="`${uid}-text-h`" class="help">Markdown: <code class="mono">**bold**</code>, <code class="mono">*italic*</code>, <code class="mono">[link](https://example.com)</code>, lists with <code class="mono">-</code>.</p>
          <p :id="`${uid}-text-n`" class="meta mt-0.5" :class="length > TEXT_MAX ? 'text-status-error' : ''"><span class="mono">{{ length }} / {{ TEXT_MAX }}</span></p>
        </div>
        <div>
          <p class="label">Preview</p>
          <PlatformBanner v-if="form.text" :banner="form" slim data-testid="banner-preview" />
          <p v-else class="help">Nothing to show yet.</p>
          <p v-if="!form.enabled && form.text" class="help">Not shown to anyone until "Show the banner" is on.</p>
        </div>
        <div v-if="saveError" role="alert" class="alert-error">{{ saveError }}</div>
        <div class="flex flex-wrap items-center gap-3">
          <button type="submit" class="btn-primary" :disabled="saving || !dirty || !valid" :aria-busy="saving">{{ saving ? 'Saving…' : 'Save banner' }}</button>
          <span v-if="dirty" class="meta">Unsaved changes</span>
        </div>
      </form>
    </div>
  </section>
</template>
