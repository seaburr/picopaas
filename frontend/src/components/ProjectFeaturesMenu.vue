<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import type { AdminProject } from '../types'

const props = defineProps<{ project: AdminProject; busy?: boolean }>()
const emit = defineEmits<{ toggle: [field: 'kaisen_web_search' | 'kaisen_uploads' | 'kaisen_browser_errors', value: boolean] }>()
const open = ref(false)
const root = ref<HTMLElement | null>(null)
const btn = ref<HTMLButtonElement | null>(null)
// Fixed, so the table's own horizontal scroller can't clip it; opens upward when there is no room below.
const pos = ref<Record<string, string>>({})
function place() {
  const r = btn.value?.getBoundingClientRect()
  if (!r) return
  const w = Math.min(288, window.innerWidth - 16)
  const left = Math.max(8, Math.min(r.right - w, window.innerWidth - w - 8))
  const up = window.innerHeight - r.bottom < 230 && r.top > 230
  pos.value = { left: `${left}px`, width: `${w}px`, ...(up ? { bottom: `${window.innerHeight - r.top + 4}px` } : { top: `${r.bottom + 4}px` }) }
}

const web = computed(() => props.project.kaisen_web_search_enabled !== false)
const uploads = computed(() => props.project.kaisen_uploads_enabled === true)
const browserErrors = computed(() => props.project.kaisen_browser_errors_enabled === true)
const onCount = computed(() => Number(web.value) + Number(uploads.value) + Number(browserErrors.value))

function onDoc(e: Event) {
  if (root.value && !root.value.contains(e.target as Node)) open.value = false
}
function onKey(e: KeyboardEvent) {
  if (e.key === 'Escape') {
    open.value = false
    btn.value?.focus()
  }
}
watch(open, (v) => {
  if (v) {
    place()
    window.addEventListener('resize', place)
    window.addEventListener('scroll', place, true)
    document.addEventListener('click', onDoc)
    document.addEventListener('keydown', onKey)
  } else {
    window.removeEventListener('resize', place)
    window.removeEventListener('scroll', place, true)
    document.removeEventListener('click', onDoc)
    document.removeEventListener('keydown', onKey)
  }
})
onBeforeUnmount(() => {
  window.removeEventListener('resize', place)
  window.removeEventListener('scroll', place, true)
  document.removeEventListener('click', onDoc)
  document.removeEventListener('keydown', onKey)
})
</script>

<template>
  <div ref="root" class="relative">
    <button ref="btn" type="button" class="row-act" aria-haspopup="true" :aria-expanded="open" :aria-label="`Features for ${project.name}: ${onCount} on`" @click="open = !open">
      Features ({{ onCount }} on)
    </button>
    <fieldset v-if="open" class="fixed z-20 rounded-md border border-pico-border bg-pico-panel p-2 shadow-lg" :style="pos">
      <legend class="sr-only">Kaisen features for {{ project.name }}</legend>
      <label class="flex items-center gap-2 py-1 text-sm text-zinc-200">
        <input type="checkbox" class="check" :checked="web" :disabled="busy" @change="emit('toggle', 'kaisen_web_search', ($event.target as HTMLInputElement).checked)" /> Web search
      </label>
      <label class="flex items-center gap-2 py-1 text-sm text-zinc-200">
        <input type="checkbox" class="check" :checked="uploads" :disabled="busy" @change="emit('toggle', 'kaisen_uploads', ($event.target as HTMLInputElement).checked)" /> File uploads
      </label>
      <label class="flex items-center gap-2 py-1 text-sm text-zinc-200">
        <input type="checkbox" class="check" :checked="browserErrors" :disabled="busy" aria-describedby="pf-be-help" @change="emit('toggle', 'kaisen_browser_errors', ($event.target as HTMLInputElement).checked)" /> Browser errors (Kaisen)
      </label>
      <p id="pf-be-help" class="help mt-0">Lets builds in this project collect JavaScript errors from their preview and show them to the builder. Off by default. Static sites only.</p>
    </fieldset>
  </div>
</template>
