<script setup lang="ts">
import { ref, useId, watch } from 'vue'
import { useModal } from '../composables/useModal'
import { disableUserApiKey, enableUserApiKey, listUserApiKeys, revokeUserApiKey } from '../api/admin'
import { ApiError } from '../api/client'
import { useToastStore } from '../stores/toast'
import type { AdminApiKey, AdminUser } from '../types'
import ConfirmDialog from './ConfirmDialog.vue'
import SuspendDialog from './SuspendDialog.vue'
import { stamp, stampTitle } from '../utils/format'

// Admin view of one user's API keys (read, disable/enable, revoke). `changed` fires after a revoke so the caller can refresh counts.
const props = defineProps<{ user: AdminUser | null }>()
const emit = defineEmits<{ close: []; changed: [] }>()
const uid = useId()
const toast = useToastStore()
const dlg = ref<HTMLDialogElement | null>(null)
const m = useModal(dlg, () => !!props.user, () => !pending.value && !disabling.value && emit('close'))
const keys = ref<AdminApiKey[]>([])
const loading = ref(false)
const error = ref('')
const pending = ref<AdminApiKey | null>(null)
const busy = ref(false)
const disabling = ref<AdminApiKey | null>(null)
const disError = ref('')
const keyName = (k: AdminApiKey) => k.name || k.prefix + '…'
function askDisable(k: AdminApiKey) {
  disError.value = ''
  disabling.value = k
}
async function confirmDisable(reason: string) {
  const k = disabling.value
  if (!k || !props.user || busy.value) return
  busy.value = true
  disError.value = ''
  try {
    await disableUserApiKey(props.user.id, k.id, reason)
    toast.success(`Disabled ${keyName(k)}.`)
    disabling.value = null
    await load()
    emit('changed')
  } catch (e) {
    disError.value = e instanceof ApiError ? e.message : "Couldn't disable the key."
  } finally {
    busy.value = false
  }
}
async function enable(k: AdminApiKey) {
  if (!props.user || busy.value) return
  busy.value = true
  try {
    await enableUserApiKey(props.user.id, k.id)
    toast.success(`Enabled ${keyName(k)}.`)
    await load()
    emit('changed')
  } catch (e) {
    error.value = `Couldn't enable the key: ${e instanceof ApiError ? e.message : 'try again'}`
  } finally {
    busy.value = false
  }
}

async function load() {
  if (!props.user) return
  try {
    keys.value = (await listUserApiKeys(props.user.id)) ?? []
  } catch (e) {
    error.value = e instanceof ApiError ? e.message : "Couldn't load API keys."
  } finally {
    loading.value = false
  }
}
watch(() => props.user, (u) => {
  keys.value = []
  error.value = ''
  pending.value = null
  loading.value = !!u
  if (u) load()
}, { immediate: true })

async function confirmRevoke() {
  const k = pending.value
  if (!k || !props.user || busy.value) return
  busy.value = true
  try {
    await revokeUserApiKey(props.user.id, k.id)
    toast.success(`Revoked ${k.name || k.prefix + '…'}.`)
    pending.value = null
    await load()
    emit('changed')
  } catch (e) {
    pending.value = null
    toast.error(`Couldn't revoke the key: ${e instanceof ApiError ? e.message : 'try again'}`)
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <dialog
    ref="dlg"
    :aria-labelledby="`${uid}-title`"
    class="m-auto w-[calc(100%-2rem)] max-w-4xl rounded-md border border-pico-border bg-pico-panel p-0 text-white shadow-xl backdrop:bg-black/70"
    @cancel="m.onNativeCancel"
    @click="m.onBackdrop"
  >
    <div v-if="user" class="p-4">
      <h2 :id="`${uid}-title`" class="section-title">API keys: {{ user.email }}</h2>
      <p v-if="error" role="alert" class="alert-error mt-2">{{ error }}</p>
      <p v-if="loading" class="mt-2 text-sm text-zinc-400" role="status" aria-busy="true">Loading…</p>
      <p v-else-if="!error && keys.length === 0" class="mt-2 text-sm text-zinc-400">This user has no API keys.</p>
      <div v-else-if="keys.length" class="mt-3">
        <table class="tbl tbl-stack">
          <colgroup><col /><col class="w-16" /><col class="w-64" /><col class="w-40" /></colgroup>
          <thead>
            <tr><th scope="col">Key</th><th scope="col">Grant</th><th scope="col">Status</th><th scope="col"><span class="sr-only">Actions</span></th></tr>
          </thead>
          <tbody>
            <tr v-for="k in keys" :key="k.id" class="align-top">
              <td class="wrap-break-word">
                <span :class="k.revoked_at ? 'text-zinc-400' : 'font-medium text-white'">{{ k.name || '(unnamed)' }}</span>
                <div class="meta"><span class="mono whitespace-nowrap">{{ k.prefix }}…</span> · created <span :title="stampTitle(k.created_at)">{{ stamp(k.created_at) }}</span> · last used <span :title="k.last_used_at ? stampTitle(k.last_used_at) : undefined">{{ k.last_used_at ? stamp(k.last_used_at) : 'never' }}</span></div>
              </td>
              <td data-label="Grant" class="mono">{{ k.scope }}</td>
              <td data-label="Status">
                <div>
                  <span v-if="k.revoked_at" class="st tone-off" :title="stampTitle(k.revoked_at)"><span class="dot dot-off" aria-hidden="true" />Revoked {{ stamp(k.revoked_at) }}</span>
                  <span v-else-if="k.disabled_at" class="st tone-warn" :title="stampTitle(k.disabled_at)"><span class="dot dot-warn" aria-hidden="true" />Disabled {{ stamp(k.disabled_at) }}</span>
                  <span v-else class="st tone-ok"><span class="dot dot-ok" aria-hidden="true" />Active</span>
                  <div v-if="k.disabled_at && !k.revoked_at && k.disabled_reason" class="meta wrap-break-word text-zinc-300">Reason: {{ k.disabled_reason }}</div>
                </div>
              </td>
              <td>
                <div class="row-acts">
                  <template v-if="!k.revoked_at">
                    <button v-if="k.disabled_at" type="button" class="row-act" :aria-label="`Enable ${keyName(k)}`" :disabled="busy" @click="enable(k)">Enable</button>
                    <button v-else type="button" class="row-act" :aria-label="`Disable ${keyName(k)}`" @click="askDisable(k)">Disable…</button>
                    <button type="button" class="row-act row-act-danger" :aria-label="`Revoke ${keyName(k)}`" @click="pending = k">Revoke</button>
                  </template>
                </div>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <div class="mt-4 flex justify-end"><button type="button" class="btn-secondary" @click="emit('close')">Close</button></div>
    </div>
  </dialog>
  <SuspendDialog
    :open="disabling !== null"
    :title="`Disable ${disabling ? keyName(disabling) : ''}`"
    :message="`Requests with this key get 401 from now on. ${user?.email ?? 'The owner'} sees it as disabled with your reason. Enable undoes it; Revoke is permanent.`"
    confirm-label="Disable key"
    busy-label="Disabling…"
    hint="Saved in the audit log and shown to the key's owner."
    placeholder="Why?"
    :busy="busy"
    :error="disError"
    @confirm="confirmDisable"
    @cancel="disabling = null"
  />
  <ConfirmDialog
    :open="pending !== null"
    title="Revoke API key"
    :message="`Revoke ${pending?.name || pending?.prefix + '…'} for ${user?.email}? Anything using it stops working immediately. This can't be undone.`"
    confirm-label="Revoke key"
    :busy="busy"
    danger
    @confirm="confirmRevoke"
    @cancel="pending = null"
  />
</template>
