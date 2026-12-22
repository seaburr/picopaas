<script setup lang="ts">
import { computed, onMounted, reactive, ref, useId } from 'vue'
import ConfirmDialog from './ConfirmDialog.vue'
import IconButton from './IconButton.vue'
import RowMenu, { type RowMenuItem } from './RowMenu.vue'
import TableSkeleton from './TableSkeleton.vue'
import { ApiError } from '../api/client'
import { createJob, deleteJob, getJob, jobLogs, listJobs, updateJob } from '../api/jobs'
import { useToastStore } from '../stores/toast'
import type { AppJob, FiringStatus, JobFiring, JobLogs } from '../types'
import { stamp, stampTitle } from '../utils/format'
import { describeCron, shellJoin, shellSplit } from '../utils/shellsplit'

// Scheduled jobs: a command run on a cron schedule (UTC) in the app's own environment. The command replaces the image
// entrypoint, so the form takes ONE shell-like line and shows the argv it will send. One line is how people already
// write commands, and the preview exposes the quoting before it runs; one-arg-per-line would make `sh -c "a && b"`
// awkward to type and easy to get wrong. The API doesn't report the per-app job cap, so a 409 on create is shown as is.
const props = defineProps<{ appId: number; suspended?: boolean }>()
const toast = useToastStore()
const uid = useId()

const loading = ref(true)
const error = ref('')
const jobs = ref<AppJob[]>([])

async function load() {
  error.value = ''
  try {
    jobs.value = await listJobs(props.appId)
  } catch (e) {
    error.value = e instanceof ApiError ? e.message : "Couldn't load scheduled jobs. Reload to try again."
  } finally {
    loading.value = false
  }
}
onMounted(load)

const tone = (s: FiringStatus | AppJob['state']): 'ok' | 'warn' | 'err' | 'off' =>
  s === 'succeeded' || s === 'active' ? 'ok' : s === 'failed' ? 'err' : s === 'running' || s === 'pending' || s === 'paused' ? 'warn' : 'off'
const when = (f: JobFiring) => f.finished_at ?? f.started_at ?? f.created_at
const cmdText = (c: string[]) => shellJoin(c)

// ---- add / edit ----
const formOpen = ref(false)
const editing = ref<AppJob | null>(null)
const form = reactive({ name: '', schedule: '', command: '', enabled: true })
const formBusy = ref(false)
const formError = ref('')
const parsed = computed(() => shellSplit(form.command))
const effective = (j: AppJob) => j.effective_schedule || j.schedule
const spread = (j: AppJob) => !!j.effective_schedule && j.effective_schedule !== j.schedule
const hint = computed(() => describeCron(form.schedule))
const formValid = computed(
  () => (editing.value !== null || form.name.trim() !== '') && form.schedule.trim().split(/\s+/).length === 5 && parsed.value.error === '' && parsed.value.argv.length > 0,
)

function openAdd() {
  editing.value = null
  Object.assign(form, { name: '', schedule: '', command: '', enabled: true })
  formError.value = ''
  formOpen.value = true
}
function openEdit(j: AppJob) {
  editing.value = j
  Object.assign(form, { name: j.name, schedule: j.schedule, command: shellJoin(j.command), enabled: j.enabled })
  formError.value = ''
  formOpen.value = true
}
async function saveForm() {
  formBusy.value = true
  formError.value = ''
  try {
    const schedule = form.schedule.trim().split(/\s+/).join(' ')
    if (editing.value) {
      await updateJob(props.appId, editing.value.id, { schedule, command: parsed.value.argv, enabled: form.enabled })
      toast.success('Job saved.')
    } else {
      await createJob(props.appId, { name: form.name.trim(), schedule, command: parsed.value.argv, enabled: form.enabled })
      toast.success('Job added.')
    }
    formOpen.value = false
    await load()
  } catch (e) {
    formError.value = e instanceof ApiError ? e.message : "Couldn't save the job. Try again."
  } finally {
    formBusy.value = false
  }
}

// ---- row actions ----
async function toggle(j: AppJob) {
  try {
    await updateJob(props.appId, j.id, { enabled: !j.enabled })
    await load()
  } catch (e) {
    toast.error(e instanceof ApiError ? e.message : "Couldn't update the job. Try again.")
  }
}
const pendingDelete = ref<AppJob | null>(null)
const deleting = ref(false)
async function confirmDelete() {
  const j = pendingDelete.value
  if (!j) return
  deleting.value = true
  try {
    await deleteJob(props.appId, j.id)
    toast.success(`Deleted ${j.name}.`)
    pendingDelete.value = null
    await load()
  } catch (e) {
    toast.error(`Couldn't delete the job: ${e instanceof ApiError ? e.message : 'try again'}`)
  } finally {
    deleting.value = false
  }
}
const menu = (j: AppJob): RowMenuItem[] => [
  { label: j.enabled ? 'Disable' : 'Enable', disabled: props.suspended, run: () => toggle(j) },
  { label: 'Edit', disabled: props.suspended, run: () => openEdit(j) },
  { label: 'Delete', danger: true, disabled: props.suspended, run: () => (pendingDelete.value = j) },
]

// ---- run history + logs ----
const histJob = ref<AppJob | null>(null)
const histRuns = ref<JobFiring[]>([])
const histLogs = ref<JobLogs | null>(null)
const histError = ref('')
const histLoading = ref(false)
async function openHistory(j: AppJob) {
  histJob.value = j
  histRuns.value = []
  histLogs.value = null
  histError.value = ''
  histLoading.value = true
  try {
    const d = await getJob(props.appId, j.id)
    histRuns.value = d.runs
    try {
      histLogs.value = await jobLogs(props.appId, j.id)
    } catch (e) {
      // No firing yet or it aged out: say so, the run list is still useful.
      histLogs.value = { lines: [], truncated: false, note: e instanceof ApiError ? e.message : 'Logs are not available.' }
    }
  } catch (e) {
    histError.value = e instanceof ApiError ? e.message : "Couldn't load run history. Try again."
  } finally {
    histLoading.value = false
  }
}
</script>

<template>
  <section id="jobs" class="sec sec-pad scroll-mt-4 min-w-0" aria-labelledby="h-jobs" data-testid="jobs-card">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <h2 id="h-jobs" class="section-title">Scheduled jobs</h2>
      <IconButton v-if="!loading && !error" text="Add job" label="Add scheduled job" :disabled="suspended" :title="suspended ? 'This app is suspended.' : undefined" @click="openAdd" />
    </div>
    <p class="help mt-1 max-w-3xl">
      Run a command on a schedule in this app's own environment (same image, env and secrets). Schedules are five fields in UTC, at least 5 minutes apart.
      Jobs pause while the app sleeps. The command replaces the image entrypoint; use <span class="mono">sh -c "…"</span> for a shell.
    </p>

    <div v-if="error" class="alert-error mt-3" role="alert">{{ error }} <button type="button" class="link" @click="load">Retry</button></div>
    <TableSkeleton v-else-if="loading" class="mt-3" label="Loading scheduled jobs" :rows="2" :cols="4" />
    <p v-else-if="jobs.length === 0" class="mt-3 text-sm text-zinc-300">No scheduled jobs yet.</p>

    <template v-else>
      <table class="tbl mt-2 max-[759px]:hidden">
        <colgroup><col class="w-32" /><col class="w-56" /><col /><col class="w-24" /><col class="w-44" /><col class="w-44" /></colgroup>
        <thead>
          <tr>
            <th scope="col">Name</th><th scope="col">Schedule (UTC)</th><th scope="col">Command</th><th scope="col">State</th><th scope="col">Last run</th>
            <th scope="col" class="text-right"><span class="sr-only">Actions</span></th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="j in jobs" :key="j.id">
            <td class="truncate font-medium text-white" :title="j.name">{{ j.name }}</td>
            <td><span class="mono">{{ j.schedule }}</span><div v-if="spread(j)" class="text-xs text-zinc-400">runs at <span class="mono">{{ j.effective_schedule }}</span> (spread to avoid a crowd at :00)</div><div v-if="describeCron(effective(j))" class="truncate text-xs text-zinc-400">{{ describeCron(effective(j)) }}</div></td>
            <td class="mono truncate text-zinc-300" :title="cmdText(j.command)">{{ cmdText(j.command) }}</td>
            <td><span class="st text-xs" :class="`tone-${tone(j.state)}`"><span class="dot" :class="`dot-${tone(j.state)}`" aria-hidden="true" />{{ j.state }}</span></td>
            <td>
              <span v-if="j.last_run" class="st text-xs" :class="`tone-${tone(j.last_run.status)}`"><span class="dot" :class="`dot-${tone(j.last_run.status)}`" aria-hidden="true" />{{ j.last_run.status }}<template v-if="when(j.last_run)"> <span class="mono text-zinc-300" :title="stampTitle(when(j.last_run)!)">{{ stamp(when(j.last_run)!) }}</span></template></span>
              <span v-else class="text-xs text-zinc-400">Never run</span>
            </td>
            <td class="text-right">
              <div class="row-acts">
                <button type="button" class="row-act" :aria-label="`Run history for ${j.name}`" @click="openHistory(j)">Run history</button>
                <RowMenu :label="`More actions for ${j.name}`" :items="menu(j)" />
              </div>
            </td>
          </tr>
        </tbody>
      </table>
      <ul class="mt-2 divide-y divide-pico-border border-y border-pico-border min-[760px]:hidden">
        <li v-for="j in jobs" :key="j.id" class="py-2">
          <div class="flex items-baseline justify-between gap-2">
            <span class="min-w-0 truncate font-medium text-white">{{ j.name }}</span>
            <span class="st shrink-0 text-xs" :class="`tone-${tone(j.state)}`"><span class="dot" :class="`dot-${tone(j.state)}`" aria-hidden="true" />{{ j.state }}</span>
          </div>
          <div class="text-xs"><span class="mono">{{ j.schedule }}</span><span v-if="describeCron(effective(j))" class="text-zinc-400"> · {{ describeCron(effective(j)) }}</span></div>
          <div v-if="spread(j)" class="text-xs text-zinc-400">runs at <span class="mono">{{ j.effective_schedule }}</span> (spread to avoid a crowd at :00)</div>
          <div class="mono truncate text-xs text-zinc-300">{{ cmdText(j.command) }}</div>
          <div class="text-xs">
            <span v-if="j.last_run" class="st" :class="`tone-${tone(j.last_run.status)}`"><span class="dot" :class="`dot-${tone(j.last_run.status)}`" aria-hidden="true" />{{ j.last_run.status }}<template v-if="when(j.last_run)"> <span class="mono">{{ stamp(when(j.last_run)!) }}</span></template></span>
            <span v-else class="text-zinc-400">Never run</span>
          </div>
          <div class="row-acts !justify-start">
            <button type="button" class="row-act" :aria-label="`Run history for ${j.name}`" @click="openHistory(j)">Run history</button>
            <RowMenu :label="`More actions for ${j.name}`" :items="menu(j)" />
          </div>
        </li>
      </ul>
    </template>

    <ConfirmDialog
      :open="formOpen"
      wide
      :title="editing ? `Edit ${editing.name}` : 'Add scheduled job'"
      message="The command runs in this app's environment on the schedule you set."
      :confirm-label="editing ? 'Save' : 'Add job'"
      :confirm-disabled="!formValid"
      :busy="formBusy"
      busy-label="Saving…"
      @confirm="saveForm"
      @cancel="formOpen = false"
    >
      <div class="mt-3 space-y-3">
        <div v-if="!editing">
          <label :for="`${uid}-name`" class="label">Name</label>
          <input :id="`${uid}-name`" v-model="form.name" maxlength="40" class="input mono" autocomplete="off" autocapitalize="none" spellcheck="false" placeholder="nightly-cleanup" />
          <p class="help">Lowercase letters, digits and hyphens.</p>
        </div>
        <div>
          <label :for="`${uid}-sched`" class="label">Schedule (UTC)</label>
          <input :id="`${uid}-sched`" v-model="form.schedule" class="input mono" autocomplete="off" spellcheck="false" placeholder="0 3 * * *" :aria-describedby="`${uid}-schedh`" />
          <p :id="`${uid}-schedh`" class="help">Minute hour day-of-month month day-of-week. <template v-if="hint">Reads as: {{ hint }}.</template></p>
        </div>
        <div>
          <label :for="`${uid}-cmd`" class="label">Command</label>
          <input :id="`${uid}-cmd`" v-model="form.command" class="input mono" autocomplete="off" autocapitalize="none" spellcheck="false" placeholder="python manage.py cleanup --days 30" :aria-describedby="`${uid}-cmdh`" />
          <p :id="`${uid}-cmdh`" class="help">One line. Quotes group words; nothing is expanded unless you run it through <span class="mono">sh -c</span>.</p>
          <p v-if="parsed.error" class="field-error">{{ parsed.error }}</p>
          <div v-else-if="parsed.argv.length" class="mt-1 text-xs text-zinc-400" data-testid="argv-preview">
            Runs as {{ parsed.argv.length }} argument{{ parsed.argv.length === 1 ? '' : 's' }}:
            <span v-for="(a, i) in parsed.argv" :key="i" class="mono mr-1 inline-block rounded-sm bg-pico-card px-1.5 text-zinc-200">{{ a }}</span>
          </div>
        </div>
        <label class="flex items-center gap-2 text-sm text-zinc-200"><input v-model="form.enabled" type="checkbox" class="check" /> Enabled</label>
        <p v-if="formError" role="alert" class="field-error wrap-break-word">{{ formError }}</p>
      </div>
    </ConfirmDialog>

    <ConfirmDialog
      :open="histJob !== null"
      wide
      hide-cancel
      :title="`Run history: ${histJob?.name ?? ''}`"
      message="The last firings, newest first. Kubernetes keeps finished runs for about an hour."
      confirm-label="Close"
      @confirm="histJob = null"
      @cancel="histJob = null"
    >
      <div class="mt-3 min-w-0" data-testid="job-history">
        <div v-if="histLoading" class="skeleton h-5 w-2/3" aria-busy="true" />
        <p v-else-if="histError" role="alert" class="field-error">{{ histError }}</p>
        <template v-else>
          <p v-if="histRuns.length === 0" class="text-sm text-zinc-300">No runs yet.</p>
          <ul v-else class="divide-y divide-pico-border border-y border-pico-border text-xs">
            <li v-for="r in histRuns" :key="r.name" class="flex flex-wrap items-baseline justify-between gap-x-3 py-1.5">
              <span class="st" :class="`tone-${tone(r.status)}`"><span class="dot" :class="`dot-${tone(r.status)}`" aria-hidden="true" />{{ r.status }}</span>
              <span v-if="r.reason" class="min-w-0 truncate text-zinc-400" :title="r.reason">{{ r.reason }}</span>
              <span v-if="when(r)" class="mono text-zinc-300">{{ stamp(when(r)!) }}</span>
            </li>
          </ul>
          <h3 class="label mt-3">Last firing output</h3>
          <pre v-if="histLogs && histLogs.lines.length" class="mono max-h-64 overflow-auto whitespace-pre-wrap break-all rounded-sm bg-pico-card p-2 text-xs text-zinc-200">{{ histLogs.lines.join('\n') }}</pre>
          <p v-else class="text-sm text-zinc-400">{{ histLogs?.note || 'No output.' }}</p>
          <p v-if="histLogs?.truncated" class="help">Older lines were dropped.</p>
        </template>
      </div>
    </ConfirmDialog>

    <ConfirmDialog
      :open="pendingDelete !== null"
      title="Delete job"
      :message="`Delete ${pendingDelete?.name}? It stops firing and its history is dropped. This can't be undone.`"
      confirm-label="Delete job"
      danger
      :busy="deleting"
      busy-label="Deleting…"
      @confirm="confirmDelete"
      @cancel="pendingDelete = null"
    />
  </section>
</template>
