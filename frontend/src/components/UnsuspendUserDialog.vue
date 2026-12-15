<script setup lang="ts">
import { computed, ref, useId, watch } from 'vue'
import ConfirmDialog from './ConfirmDialog.vue'
import { restoreAll, unsuspendUser } from '../api/admin'
import { ApiError } from '../api/client'

// Unsuspend a user, from the Users tab and the Suspensions tab alike. A user stopped by "suspend everything"
// (suspend_all) can be restored whole or account-only; any other user is a plain confirm.
export interface UnsuspendTarget { id: number; name: string; app_count: number | null; suspend_all: boolean }
const props = defineProps<{ target: UnsuspendTarget | null }>()
const emit = defineEmits<{ close: []; done: [message: string]; failed: [message: string] }>()
const scope = ref<'all' | 'account'>('all')
const busy = ref(false)
const scopeId = useId()
watch(() => props.target, () => {
  scope.value = 'all'
  busy.value = false
})
const whole = computed(() => props.target?.suspend_all === true && scope.value === 'all')
const apps = computed(() => `${props.target?.app_count ?? 0} ${props.target?.app_count === 1 ? 'app' : 'apps'}`)

async function confirm() {
  const t = props.target
  if (!t) return
  busy.value = true
  try {
    if (whole.value) {
      const r = await restoreAll(t.id)
      emit('done', `${t.name} restored: ${r.projects_restored} projects, ${r.apps_restored} apps, ${r.keys_enabled} keys.`)
    } else {
      await unsuspendUser(t.id)
      emit('done', `${t.name} unsuspended.`)
    }
  } catch (e) {
    emit('failed', `Couldn't unsuspend ${t.name}: ${e instanceof ApiError ? e.message : 'try again'}`)
  } finally {
    busy.value = false
    emit('close')
  }
}
</script>

<template>
  <ConfirmDialog
    :open="target !== null"
    :wide="target?.suspend_all === true"
    :title="`Unsuspend ${target?.name ?? ''}`"
    :message="`They can sign in again. Their personal project and its ${apps} start again. Apps suspended on their own stay suspended.`"
    :confirm-label="whole ? 'Restore everything' : 'Unsuspend user'"
    busy-label="Unsuspending…"
    :busy="busy"
    @confirm="confirm"
    @cancel="emit('close')"
  >
    <fieldset v-if="target?.suspend_all" class="mt-3">
      <legend class="label">What to restore</legend>
      <label class="flex items-start gap-2 py-1 text-sm">
        <input v-model="scope" type="radio" :name="`${scopeId}-scope`" value="all" class="mt-1" />
        <span>
          <span class="font-medium text-white">Restore everything this suspension stopped</span>
          <span class="meta block">The account, the projects and API keys that suspending everything stopped, and their apps. Anything an admin suspended separately stays suspended.</span>
        </span>
      </label>
      <label class="flex items-start gap-2 py-1 text-sm">
        <input v-model="scope" type="radio" :name="`${scopeId}-scope`" value="account" class="mt-1" />
        <span>
          <span class="font-medium text-white">Only the account</span>
          <span class="meta block">They can sign in and their personal project starts. Shared projects and disabled keys stay stopped; restore them from their own rows.</span>
        </span>
      </label>
    </fieldset>
  </ConfirmDialog>
</template>
