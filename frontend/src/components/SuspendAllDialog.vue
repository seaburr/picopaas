<script setup lang="ts">
import { computed, ref, useId, watch } from 'vue'
import ConfirmDialog from './ConfirmDialog.vue'
import { suspendAll } from '../api/admin'
import { ApiError } from '../api/client'
import type { AdminUser, SuspendAllResult } from '../types'

// Kill switch: suspend a user and everything they own. Three steps in one dialog: reason, dry-run preview
// (nothing changed yet), then the counts the real call returned. `changed` fires once the real call succeeded.
const props = defineProps<{ user: AdminUser | null }>()
const emit = defineEmits<{ close: []; changed: [] }>()
const id = `${useId()}-reason`
const step = ref<'reason' | 'preview' | 'done'>('reason')
const reason = ref('')
const busy = ref(false)
const error = ref('')
const result = ref<SuspendAllResult | null>(null)

watch(() => props.user, () => {
  step.value = 'reason'
  reason.value = ''
  error.value = ''
  result.value = null
  busy.value = false
})

const title = computed(() => `Suspend everything: ${props.user?.email ?? ''}`)
const message = computed(() => {
  if (step.value === 'reason') return 'Suspends the user, every project they own (team projects too) and disables all their active API keys. Nothing is deleted. Next you see what it will stop.'
  if (step.value === 'preview') return 'Nothing has changed yet. Confirming stops all of this with the reason below.'
  return 'Done. Restore it from the Suspensions tab with Restore everything.'
})
const confirmLabel = computed(() => (step.value === 'reason' ? 'Preview' : step.value === 'preview' ? 'Suspend everything' : 'Close'))
const shared = (p: SuspendAllResult['projects'][number]) => !p.is_personal && p.member_count > 1

async function run(dry: boolean) {
  if (!props.user) return
  busy.value = true
  error.value = ''
  try {
    result.value = await suspendAll(props.user.id, reason.value.trim(), dry)
    step.value = dry ? 'preview' : 'done'
    if (!dry) emit('changed')
  } catch (e) {
    error.value = e instanceof ApiError ? e.message : "Couldn't reach the server, try again."
  } finally {
    busy.value = false
  }
}
function onConfirm() {
  if (step.value === 'reason') run(true)
  else if (step.value === 'preview') run(false)
  else emit('close')
}
</script>

<template>
  <ConfirmDialog
    :open="user !== null"
    :title="title"
    :message="message"
    :confirm-label="confirmLabel"
    :busy-label="step === 'reason' ? 'Checking…' : 'Suspending…'"
    :danger="step === 'preview'"
    :busy="busy"
    :confirm-disabled="step === 'reason' && !reason.trim()"
    cancel-label="Cancel"
    @confirm="onConfirm"
    @cancel="emit('close')"
  >
    <div v-if="step === 'reason'" class="mt-3">
      <label :for="id" class="label">Reason (required)</label>
      <textarea :id="id" v-model="reason" class="input min-h-20" rows="3" required placeholder="Why?" data-autofocus />
      <p class="help">One reason for everything. Saved in the audit log and shown to admins in Suspensions; the owner sees it on disabled keys.</p>
    </div>
    <div v-else-if="result" class="mt-3 text-sm" data-testid="suspend-all-result">
      <template v-if="step === 'preview'">
        <h3 class="label">Projects ({{ result.projects.length }})</h3>
        <p v-if="!result.projects.length" class="meta">None.</p>
        <ul v-else class="divide-y divide-pico-border">
          <li v-for="p in result.projects" :key="p.id" class="py-1">
            <span class="mono break-all">{{ p.name }}</span>
            <span class="meta"> · {{ p.is_personal ? 'personal' : 'team' }} · {{ p.app_count }} {{ p.app_count === 1 ? 'app' : 'apps' }} · {{ p.member_count }} {{ p.member_count === 1 ? 'member' : 'members' }}<template v-if="p.already_suspended"> · already suspended</template></span>
            <div v-if="shared(p)" class="st tone-warn text-xs"><span class="dot dot-warn" aria-hidden="true" />Other members of this project are stopped too.</div>
          </li>
        </ul>
        <h3 class="label mt-3">Apps ({{ result.apps.length }})</h3>
        <p v-if="!result.apps.length" class="meta">None.</p>
        <p v-else class="mono break-all text-zinc-300">{{ result.apps.map((a) => a.name).join(', ') }}</p>
        <h3 class="label mt-3">API keys ({{ result.keys.length }})</h3>
        <p v-if="!result.keys.length" class="meta">No active keys.</p>
        <ul v-else>
          <li v-for="k in result.keys" :key="k.id" class="mono break-all">{{ k.prefix }}… <span class="meta">{{ k.name || '(unnamed)' }} · {{ k.scope }}</span></li>
        </ul>
        <p class="meta mt-3">Reason: {{ reason.trim() }}</p>
      </template>
      <ul v-else class="space-y-1" role="status">
        <li>{{ result.projects_suspended }} {{ result.projects_suspended === 1 ? 'project' : 'projects' }} suspended</li>
        <li>{{ result.apps_stopped }} {{ result.apps_stopped === 1 ? 'app' : 'apps' }} stopped (up to 15 s to take effect)</li>
        <li>{{ result.keys_disabled }} API {{ result.keys_disabled === 1 ? 'key' : 'keys' }} disabled</li>
        <li>{{ result.kaisen_runs_signalled }} Kaisen {{ result.kaisen_runs_signalled === 1 ? 'run' : 'runs' }} signalled to stop</li>
      </ul>
    </div>
    <p v-if="error" role="alert" class="field-error mt-2">{{ error }}</p>
  </ConfirmDialog>
</template>
