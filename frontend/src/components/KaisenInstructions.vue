<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { ApiError } from '../api/client'
import { saveBuildInstructions } from '../api/kaisen'
import { relTime } from '../composables/appUi'
import { useToastStore } from '../stores/toast'
import { projectKaisen } from '../utils/paths'
import type { KaisenInstructions } from '../types'

// Standing instructions on the build page: the project's (read-only here) and this build's own notes (any member).
const props = defineProps<{ buildId: number; projectId: number; instructions: KaisenInstructions; canEdit: boolean; now: number }>()
const emit = defineEmits<{ changed: [v: KaisenInstructions] }>()
const toast = useToastStore()

const notes = ref(props.instructions.build)
const saved = computed(() => props.instructions.build)
const dirty = computed(() => notes.value !== saved.value)
const busy = ref(false)
const error = ref('')
watch(saved, (v) => { if (!busy.value && !dirty.value) notes.value = v })
watch(() => props.buildId, () => { notes.value = props.instructions.build; error.value = '' })

const summary = computed(() => {
  const p = props.instructions.project.trim() ? 'project' : ''
  const b = saved.value.trim() ? 'build notes' : ''
  return [p, b].filter(Boolean).join(' + ') || 'none'
})

async function save() {
  error.value = ''
  busy.value = true
  try {
    const r = await saveBuildInstructions(props.buildId, notes.value)
    emit('changed', r)
    notes.value = r.build
    toast.success('Build notes saved.')
  } catch (e) {
    error.value = e instanceof ApiError ? e.message : "Couldn't save the notes."
  } finally {
    busy.value = false
  }
}
const by = (at: string | null, who: string | null) => (at ? `Last edited ${who ? `by ${who} ` : ''}${relTime(at, props.now)}.` : '')
</script>

<template>
  <details class="disc sec py-1.5" aria-labelledby="h-instr">
    <summary><h2 id="h-instr" class="section-title">Instructions <span class="font-normal text-zinc-400">{{ summary }}</span></h2></summary>
    <div class="space-y-3 pb-2 pt-1">
      <div>
        <div class="flex items-baseline justify-between gap-2">
          <h3 class="text-xs font-medium text-zinc-200">Project instructions</h3>
          <RouterLink :to="projectKaisen(projectId, '/settings')" class="link text-xs">Project settings</RouterLink>
        </div>
        <pre v-if="instructions.project.trim()" class="mt-1 max-h-40 overflow-y-auto whitespace-pre-wrap rounded-md border border-pico-border px-2 py-1.5 font-sans text-xs text-zinc-300 [overflow-wrap:anywhere]" tabindex="0" aria-label="Project instructions" data-testid="project-instructions">{{ instructions.project }}</pre>
        <p v-else class="help">None. Owners set them in project settings.</p>
        <p v-if="instructions.project_updated_at" class="meta mt-1">{{ by(instructions.project_updated_at, instructions.project_updated_by) }}</p>
      </div>
      <form novalidate @submit.prevent="save">
        <label for="bi-notes" class="text-xs font-medium text-zinc-200">Build notes</label>
        <textarea id="bi-notes" v-model="notes" class="input mt-1" rows="4" :maxlength="instructions.max" :disabled="!canEdit || busy" aria-describedby="bi-help" data-testid="build-notes" />
        <p id="bi-help" class="help">Applied to every run of this build, after the project instructions. Never put secrets here.</p>
        <div class="mt-1 flex flex-wrap items-center gap-x-3 gap-y-1">
          <button v-if="canEdit" type="submit" class="btn-secondary btn-sm" :disabled="busy || !dirty">{{ busy ? 'Saving…' : 'Save notes' }}</button>
          <span class="meta mono" :class="notes.length >= instructions.max ? 'text-danger-light' : ''">{{ notes.length }} / {{ instructions.max }}</span>
          <span v-if="instructions.build_updated_at" class="meta">{{ by(instructions.build_updated_at, instructions.build_updated_by) }}</span>
        </div>
        <p v-if="error" role="alert" class="field-error whitespace-pre-wrap">{{ error }}</p>
      </form>
    </div>
  </details>
</template>
