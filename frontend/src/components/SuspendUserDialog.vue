<script setup lang="ts">
import { computed, ref, useId, watch } from 'vue'
import ConfirmDialog from './ConfirmDialog.vue'
import { suspendAll, suspendUser } from '../api/admin'
import { ApiError } from '../api/client'
import type { AdminUser, SuspendAllResult } from '../types'

// One "Suspend…" per user. The admin picks the scope: this account only (login, keys, personal project, their Kaisen
// runs) or the account plus everything they own (kill switch). Picking the second loads the dry-run preview (nothing
// changes until Confirm). `changed` fires once a real call succeeded; the parent refreshes and toasts for the account case.
const props = defineProps<{ user: AdminUser | null }>()
const emit = defineEmits<{ close: []; changed: [message: string] }>()
const uid = useId()
const reasonId = `${uid}-reason`
const scope = ref<'account' | 'all'>('account')
const reason = ref('')
const busy = ref(false)
const loading = ref(false)
const error = ref('')
const preview = ref<SuspendAllResult | null>(null)
const result = ref<SuspendAllResult | null>(null)
let seq = 0

watch(() => props.user, () => {
  seq++
  scope.value = 'account'
  reason.value = ''
  error.value = ''
  preview.value = null
  result.value = null
  busy.value = false
  loading.value = false
})

async function loadPreview() {
  if (!props.user) return
  const mine = ++seq
  loading.value = true
  error.value = ''
  preview.value = null
  try {
    const r = await suspendAll(props.user.id, undefined, true) // the dry run changes nothing, so it needs no reason
    if (mine === seq) preview.value = r
  } catch (e) {
    if (mine === seq) error.value = e instanceof ApiError ? e.message : "Couldn't load the preview, try again."
  } finally {
    if (mine === seq) loading.value = false
  }
}
watch(scope, (s) => {
  error.value = ''
  if (s === 'all') loadPreview()
  else {
    seq++
    loading.value = false
  }
})

const shared = (p: SuspendAllResult['projects'][number]) => !p.is_personal && p.member_count > 1
const sharedCount = computed(() => preview.value?.projects.filter(shared).length ?? 0)
const done = computed(() => result.value !== null)
const title = computed(() => `Suspend ${props.user?.email ?? ''}`)
const message = computed(() => (done.value ? 'Done. Restore it from the Suspensions tab.' : 'Nothing is deleted; Unsuspend brings it back.'))
const canConfirm = computed(() => done.value || (!!reason.value.trim() && (scope.value === 'account' || (!!preview.value && !loading.value))))

async function onConfirm() {
  if (done.value) return emit('close')
  if (!props.user) return
  busy.value = true
  error.value = ''
  try {
    if (scope.value === 'all') {
      result.value = await suspendAll(props.user.id, reason.value.trim(), false)
      emit('changed', '')
    } else {
      await suspendUser(props.user.id, reason.value.trim())
      emit('changed', `${props.user.email} suspended.`)
      emit('close')
    }
  } catch (e) {
    error.value = e instanceof ApiError ? e.message : "Couldn't reach the server, try again."
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <ConfirmDialog
    :open="user !== null"
    wide
    :title="title"
    :message="message"
    :confirm-label="done ? 'Done' : scope === 'all' ? 'Suspend everything' : 'Suspend account'"
    :busy-label="'Suspending…'"
    :danger="!done"
    :busy="busy"
    :confirm-disabled="!canConfirm"
    :hide-cancel="done"
    @confirm="onConfirm"
    @cancel="emit('close')"
  >
    <template v-if="!done">
      <fieldset class="mt-3">
        <legend class="label">What to suspend</legend>
        <label class="flex items-start gap-2 py-1 text-sm">
          <input v-model="scope" type="radio" value="account" class="mt-1" />
          <span>
            <span class="font-medium text-white">This account</span>
            <span class="meta block">Login and API keys stop, their personal project and its apps stop, and their Kaisen runs stop. Team projects keep running for the other members.</span>
          </span>
        </label>
        <label class="flex items-start gap-2 py-1 text-sm">
          <input v-model="scope" type="radio" value="all" class="mt-1" />
          <span>
            <span class="font-medium text-white">This account and everything they own</span>
            <span class="meta block">Also suspends every project they own, team projects included (other members are stopped too), and disables all their API keys. One step restores it.</span>
          </span>
        </label>
      </fieldset>
      <div v-if="scope === 'all'" class="mt-2 text-sm" data-testid="suspend-all-preview" aria-live="polite">
        <p v-if="loading" class="meta" aria-busy="true">Checking what this would stop…</p>
        <template v-else-if="preview">
          <h3 class="label">Projects ({{ preview.projects.length }})</h3>
          <p v-if="!preview.projects.length" class="meta">None.</p>
          <ul v-else class="divide-y divide-pico-border">
            <li v-for="p in preview.projects" :key="p.id" class="py-1">
              <span class="mono break-all">{{ p.name }}</span>
              <span class="meta"> · {{ p.is_personal ? 'personal' : 'team' }} · {{ p.app_count }} {{ p.app_count === 1 ? 'app' : 'apps' }} · {{ p.member_count }} {{ p.member_count === 1 ? 'member' : 'members' }}<template v-if="p.already_suspended"> · already suspended</template></span>
              <div v-if="shared(p)"><span class="st tone-warn text-xs"><span class="dot dot-warn" aria-hidden="true" />Also stops {{ p.member_count - 1 }} other {{ p.member_count - 1 === 1 ? 'member' : 'members' }}.</span></div>
            </li>
          </ul>
          <h3 class="label mt-2">Apps ({{ preview.apps.length }})</h3>
          <p v-if="!preview.apps.length" class="meta">None.</p>
          <p v-else class="mono max-h-20 overflow-y-auto break-all text-zinc-300">{{ preview.apps.map((a) => a.name).join(', ') }}</p>
          <h3 class="label mt-2">API keys ({{ preview.keys.length }})</h3>
          <p v-if="!preview.keys.length" class="meta">No active keys.</p>
          <ul v-else>
            <li v-for="k in preview.keys" :key="k.id" class="mono break-all">{{ k.prefix }}… <span class="meta">{{ k.name || '(unnamed)' }} · {{ k.scope }}</span></li>
          </ul>
          <p v-if="sharedCount" class="meta mt-1">{{ sharedCount }} shared {{ sharedCount === 1 ? 'project' : 'projects' }}: consider suspending only this account instead.</p>
        </template>
      </div>
      <div class="mt-3">
        <label :for="reasonId" class="label">Reason (required)</label>
        <textarea :id="reasonId" v-model="reason" class="input min-h-16" rows="2" required placeholder="Why?" data-autofocus />
        <p class="help">Saved in the audit log and shown to admins in Suspensions<template v-if="scope === 'all'">; the owner sees it on disabled keys</template>.</p>
      </div>
    </template>
    <div v-else-if="result" class="mt-3 text-sm" data-testid="suspend-all-result">
      <ul class="space-y-1" role="status">
        <li>{{ result.projects_suspended }} {{ result.projects_suspended === 1 ? 'project' : 'projects' }} suspended</li>
        <li>{{ result.apps_stopped }} {{ result.apps_stopped === 1 ? 'app' : 'apps' }} stopped (up to 15 s to take effect)</li>
        <li>{{ result.keys_disabled }} API {{ result.keys_disabled === 1 ? 'key' : 'keys' }} disabled</li>
        <li>{{ result.kaisen_runs_signalled }} Kaisen {{ result.kaisen_runs_signalled === 1 ? 'run' : 'runs' }} signalled to stop</li>
      </ul>
    </div>
    <p v-if="error" role="alert" class="field-error mt-2">{{ error }}</p>
  </ConfirmDialog>
</template>
