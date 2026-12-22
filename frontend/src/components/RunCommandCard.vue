<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, useId } from 'vue'
import IconButton from './IconButton.vue'
import TableSkeleton from './TableSkeleton.vue'
import { ApiError } from '../api/client'
import { createRun, getRun, listRuns, runLogs } from '../api/jobs'
import type { AppRun, JobLogs, RunStatus } from '../types'
import { stamp, stampTitle } from '../utils/format'
import { shellJoin, shellSplit } from '../utils/shellsplit'

// One-off command in the app's environment. Polls the run every 2s while it is pending or running and stops on
// completion, unmount or leaving the page. Output is shown in a capped, scrollable block (the API also caps lines).
const props = defineProps<{ appId: number; suspended?: boolean }>()
const uid = useId()
const POLL_MS = 2000
const LOG_CHARS = 20000 // display cap; the API already limits the payload

const loading = ref(true)
const error = ref('')
const runs = ref<AppRun[]>([])
const command = ref('')
const timeout = ref('')
const busy = ref(false)
const formError = ref('')
const current = ref<AppRun | null>(null)
const logs = ref<JobLogs | null>(null)
let timer: ReturnType<typeof setTimeout> | null = null
let alive = true

const parsed = computed(() => shellSplit(command.value))
const timeoutNum = computed(() => (timeout.value.trim() === '' ? undefined : Number(timeout.value)))
const timeoutBad = computed(() => timeoutNum.value !== undefined && !Number.isInteger(timeoutNum.value))
const active = (r: AppRun | null) => r !== null && (r.status === 'pending' || r.status === 'running')
const canRun = computed(() => !props.suspended && !busy.value && !active(current.value) && parsed.value.error === '' && parsed.value.argv.length > 0 && !timeoutBad.value)
const tone = (s: RunStatus): 'ok' | 'warn' | 'err' | 'off' => (s === 'succeeded' ? 'ok' : s === 'failed' ? 'err' : s === 'expired' ? 'off' : 'warn')
const logText = computed(() => {
  const t = logs.value?.lines.join('\n') ?? ''
  return t.length > LOG_CHARS ? `…\n${t.slice(-LOG_CHARS)}` : t
})

async function loadList() {
  try {
    runs.value = await listRuns(props.appId)
    error.value = ''
  } catch (e) {
    error.value = e instanceof ApiError ? e.message : "Couldn't load recent runs. Reload to try again."
  } finally {
    loading.value = false
  }
}
async function loadLogs(r: AppRun) {
  try {
    logs.value = await runLogs(props.appId, r.id)
  } catch (e) {
    logs.value = { lines: [], truncated: false, note: e instanceof ApiError ? e.message : 'Output is not available.' }
  }
}
function stop() {
  if (timer) clearTimeout(timer)
  timer = null
}
async function poll() {
  const r = current.value
  if (!r || !alive) return
  try {
    const next = await getRun(props.appId, r.id)
    if (!alive) return
    current.value = next
    await loadLogs(next)
  } catch (e) {
    formError.value = e instanceof ApiError ? e.message : "Couldn't refresh the run status."
  }
  if (!alive) return
  if (active(current.value)) timer = setTimeout(poll, POLL_MS)
  else loadList()
}
async function run() {
  busy.value = true
  formError.value = ''
  stop()
  try {
    const b: { command: string[]; timeout_seconds?: number } = { command: parsed.value.argv }
    if (timeoutNum.value !== undefined) b.timeout_seconds = timeoutNum.value
    current.value = await createRun(props.appId, b)
    logs.value = null
    loadList()
    timer = setTimeout(poll, POLL_MS)
  } catch (e) {
    formError.value = e instanceof ApiError ? (e.status === 429 ? `Daily run limit reached. ${e.message}` : e.message) : "Couldn't start the run. Try again."
  } finally {
    busy.value = false
  }
}
async function show(r: AppRun) {
  stop()
  current.value = r
  logs.value = null
  await loadLogs(r)
  if (active(r)) timer = setTimeout(poll, POLL_MS)
}
onMounted(loadList)
onBeforeUnmount(() => {
  alive = false
  stop()
})
</script>

<template>
  <section id="run-command" class="sec sec-pad scroll-mt-4 min-w-0" aria-labelledby="h-run" data-testid="run-card">
    <h2 id="h-run" class="section-title">Run a command</h2>
    <p class="help mt-1 max-w-3xl">
      Run a command once in this app's environment (same image, env and secrets). The app must be running, one run at a time. The command replaces the image entrypoint.
    </p>
    <form class="mt-3 space-y-2" @submit.prevent="canRun && run()">
      <div class="flex flex-wrap items-end gap-2">
        <div class="min-w-0 flex-1 basis-72">
          <label :for="`${uid}-cmd`" class="label">Command</label>
          <input :id="`${uid}-cmd`" v-model="command" class="input mono" autocomplete="off" autocapitalize="none" spellcheck="false" placeholder="python manage.py migrate" />
        </div>
        <div class="w-36">
          <label :for="`${uid}-to`" class="label">Timeout (s)</label>
          <input :id="`${uid}-to`" v-model="timeout" inputmode="numeric" class="input mono" autocomplete="off" placeholder="default" />
        </div>
        <IconButton :text="busy ? 'Starting…' : 'Run'" label="Run command" type="submit" :disabled="!canRun" :title="suspended ? 'This app is suspended.' : undefined" />
      </div>
      <p v-if="parsed.error" class="field-error">{{ parsed.error }}</p>
      <div v-else-if="parsed.argv.length" class="text-xs text-zinc-400">
        Runs as {{ parsed.argv.length }} argument{{ parsed.argv.length === 1 ? '' : 's' }}:
        <span v-for="(a, i) in parsed.argv" :key="i" class="mono mr-1 inline-block rounded-sm bg-pico-card px-1.5 text-zinc-200">{{ a }}</span>
      </div>
      <p v-if="timeoutBad" class="field-error">Timeout is a whole number of seconds.</p>
      <p v-if="formError" role="alert" class="field-error wrap-break-word">{{ formError }}</p>
    </form>

    <div v-if="current" class="mt-3 min-w-0" data-testid="run-current" aria-live="polite">
      <div class="flex flex-wrap items-baseline gap-x-3 text-sm">
        <span class="st" :class="`tone-${tone(current.status)}`" data-testid="run-status"><span class="dot" :class="`dot-${tone(current.status)}`" aria-hidden="true" />{{ current.status }}</span>
        <span class="mono min-w-0 truncate text-zinc-300" :title="shellJoin(current.command)">{{ shellJoin(current.command) }}</span>
        <span v-if="current.reason" class="text-zinc-400">{{ current.reason }}</span>
      </div>
      <pre v-if="logText" class="mono mt-1 max-h-64 overflow-auto whitespace-pre-wrap break-all rounded-sm bg-pico-card p-2 text-xs text-zinc-200" data-testid="run-log">{{ logText }}</pre>
      <p v-else class="mt-1 text-xs text-zinc-400">{{ logs?.note || (active(current) ? 'Waiting for output…' : 'No output.') }}</p>
      <p v-if="logs?.truncated" class="help">Older lines were dropped.</p>
    </div>

    <h3 class="label mt-4">Recent runs</h3>
    <div v-if="error" class="alert-error" role="alert">{{ error }} <button type="button" class="link" @click="loadList">Retry</button></div>
    <TableSkeleton v-else-if="loading" label="Loading recent runs" :rows="2" :cols="3" />
    <p v-else-if="runs.length === 0" class="text-sm text-zinc-300">No runs yet.</p>
    <ul v-else class="divide-y divide-pico-border border-y border-pico-border text-xs" data-testid="run-list">
      <li v-for="r in runs" :key="r.id" class="flex flex-wrap items-baseline gap-x-3 gap-y-0.5 py-1.5">
        <span class="st w-24 shrink-0" :class="`tone-${tone(r.status)}`"><span class="dot" :class="`dot-${tone(r.status)}`" aria-hidden="true" />{{ r.status }}</span>
        <span class="mono min-w-0 flex-1 basis-48 truncate text-zinc-300" :title="shellJoin(r.command)">{{ shellJoin(r.command) }}</span>
        <span class="mono text-zinc-400" :title="stampTitle(r.created_at)">{{ stamp(r.created_at) }}</span>
        <button type="button" class="row-act" :aria-label="`Show output of run ${r.id}`" @click="show(r)">Output</button>
      </li>
    </ul>
  </section>
</template>
