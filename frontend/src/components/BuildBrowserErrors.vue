<script setup lang="ts">
import { ref } from 'vue'
import { ApiError } from '../api/client'
import { setBuildBrowserErrors } from '../api/kaisen'
import { useToastStore } from '../stores/toast'
import type { KaisenBrowserErrors } from '../types'

// Per-build opt-in for collecting JavaScript errors from the preview. Turning it on needs the project flag (admin).
const props = defineProps<{ buildId: number; state?: KaisenBrowserErrors; canEdit: boolean }>()
const emit = defineEmits<{ changed: [state: KaisenBrowserErrors] }>()
const toast = useToastStore()
const busy = ref(false)
const error = ref('')

async function toggle(e: Event) {
  const el = e.target as HTMLInputElement
  const want = el.checked
  busy.value = true
  error.value = ''
  try {
    const r = await setBuildBrowserErrors(props.buildId, want)
    emit('changed', r)
    toast.success(want ? 'Browser errors on. Takes effect on the next preview deploy.' : 'Browser errors off. Takes effect on the next preview deploy.')
  } catch (err) {
    el.checked = !want
    error.value = err instanceof ApiError ? err.message : "Couldn't change the setting."
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <details v-if="state" class="disc sec py-1.5" aria-labelledby="h-be">
    <summary><h2 id="h-be" class="section-title">Browser errors <span class="mono font-normal text-zinc-400">{{ state.browser_errors ? 'on' : 'off' }}</span></h2></summary>
    <div class="pb-2 pt-1">
    <label :class="['flex items-center gap-2 text-sm text-zinc-200', !state.browser_errors && !state.browser_errors_project_enabled ? 'opacity-60' : '']">
      <input
        type="checkbox" class="check" data-testid="build-browser-errors" :checked="state.browser_errors"
        :disabled="busy || !canEdit || (!state.browser_errors_project_enabled && !state.browser_errors)" aria-describedby="be-help"
        @change="toggle"
      /> Collect browser errors from the preview
    </label>
    <p id="be-help" class="help">Static sites only. Takes effect on the next preview deploy.</p>
    <p v-if="state.browser_errors_disabled_reason" class="help" role="status">{{ state.browser_errors_disabled_reason }}</p>
    <p v-if="error" role="alert" class="alert-error mt-2 text-sm">{{ error }}</p>
    </div>
  </details>
</template>
