<script setup lang="ts">
import { computed, onMounted, reactive, ref, useId } from 'vue'
import ConfirmDialog from './ConfirmDialog.vue'
import IconButton from './IconButton.vue'
import { ApiError } from '../api/client'
import { createNotification, deleteNotification, listNotifications, testNotification, updateNotification } from '../api/notifications'
import { useToastStore } from '../stores/toast'
import type { NotificationChannel, NotifyKind } from '../types'
import { copyText, stamp, stampTitle } from '../utils/format'

// Per-app outbound notification channels (Slack, Discord, signed webhook). The channel URL is write-only: the API
// returns only its host, so Edit shows a blank URL field that means "keep the current one". A webhook's signing secret
// arrives once in the create response and lives only in this component's state.
const props = defineProps<{ appId: number; suspended?: boolean }>()
const toast = useToastStore()
const uid = useId()

const loading = ref(true)
const error = ref('')
const channels = ref<NotificationChannel[]>([])
const events = ref<Record<string, string>>({})
const maxChannels = ref(0)
const atMax = computed(() => maxChannels.value > 0 && channels.value.length >= maxChannels.value)
const eventKeys = computed(() => Object.keys(events.value))

const KINDS: { id: NotifyKind; label: string; help: string; placeholder: string }[] = [
  { id: 'slack', label: 'Slack', help: 'An incoming webhook URL from Slack, starting with https://hooks.slack.com/services/.', placeholder: 'https://hooks.slack.com/services/…' },
  { id: 'discord', label: 'Discord', help: 'A channel webhook URL from Discord, starting with https://discord.com/api/webhooks/.', placeholder: 'https://discord.com/api/webhooks/…' },
  { id: 'webhook', label: 'Webhook', help: 'Any public https URL on port 443. Requests are signed with HMAC-SHA256 using a signing secret shown once after you save.', placeholder: 'https://example.com/hooks/picopaas' },
]
const kindInfo = (k: NotifyKind) => KINDS.find((x) => x.id === k)!

async function load() {
  error.value = ''
  try {
    const r = await listNotifications(props.appId)
    channels.value = r.channels
    events.value = r.events
    maxChannels.value = r.max_channels
  } catch (e) {
    error.value = e instanceof ApiError ? e.message : "Couldn't load notification channels. Reload to try again."
  } finally {
    loading.value = false
  }
}
onMounted(load)

// ---- add / edit dialog ----
const formOpen = ref(false)
const editing = ref<NotificationChannel | null>(null)
const form = reactive({ kind: 'slack' as NotifyKind, name: '', url: '', events: [] as string[], enabled: true })
const formBusy = ref(false)
const formError = ref('')

function openAdd() {
  editing.value = null
  Object.assign(form, { kind: 'slack', name: '', url: '', events: [...eventKeys.value], enabled: true })
  formError.value = ''
  formOpen.value = true
}
function openEdit(c: NotificationChannel) {
  editing.value = c
  Object.assign(form, { kind: c.kind, name: c.name, url: '', events: [...c.events], enabled: c.enabled })
  formError.value = ''
  formOpen.value = true
}
const formValid = computed(() => form.name.trim() !== '' && form.events.length > 0 && (editing.value !== null || form.url.trim() !== ''))

// One-time webhook signing secret.
const secret = ref('')
const secretFor = ref('')
const copied = ref(false)

async function saveForm() {
  formBusy.value = true
  formError.value = ''
  try {
    if (editing.value) {
      const body: { name: string; events: string[]; enabled: boolean; url?: string } = { name: form.name.trim(), events: form.events, enabled: form.enabled }
      if (form.url.trim()) body.url = form.url.trim()
      await updateNotification(props.appId, editing.value.id, body)
      toast.success('Channel saved.')
    } else {
      const c = await createNotification(props.appId, { kind: form.kind, name: form.name.trim(), url: form.url.trim(), events: form.events, enabled: form.enabled })
      if (c.signing_secret) {
        secret.value = c.signing_secret
        secretFor.value = c.name
        copied.value = false
      } else toast.success('Channel added.')
    }
    formOpen.value = false
    await load()
  } catch (e) {
    formError.value = e instanceof ApiError ? e.message : "Couldn't save the channel. Try again."
  } finally {
    formBusy.value = false
  }
}

async function copySecret() {
  if (await copyText(secret.value)) {
    copied.value = true
    toast.success('Copied.', 2000)
  } else toast.error("Couldn't copy. Select the text and copy it manually.")
}
function closeSecret() {
  secret.value = ''
  secretFor.value = ''
}

// ---- row actions ----
const testing = ref<number | null>(null)
async function sendTest(c: NotificationChannel) {
  testing.value = c.id
  try {
    const r = await testNotification(props.appId, c.id)
    if (r.status === 'sent') toast.success(`Test sent to ${c.name}.`)
    else toast.error(`Test to ${c.name} failed${r.error ? `: ${r.error}` : '.'}`)
    await load()
  } catch (e) {
    toast.error(e instanceof ApiError ? (e.status === 429 ? `Too many tests right now. ${e.message}` : e.message) : "Couldn't send the test. Try again.")
  } finally {
    testing.value = null
  }
}
async function toggle(c: NotificationChannel) {
  try {
    await updateNotification(props.appId, c.id, { enabled: !c.enabled })
    await load()
  } catch (e) {
    toast.error(e instanceof ApiError ? e.message : "Couldn't update the channel. Try again.")
  }
}
const pendingDelete = ref<NotificationChannel | null>(null)
const deleting = ref(false)
async function confirmDelete() {
  const c = pendingDelete.value
  if (!c) return
  deleting.value = true
  try {
    await deleteNotification(props.appId, c.id)
    toast.success(`Deleted ${c.name}.`)
    pendingDelete.value = null
    await load()
  } catch (e) {
    toast.error(`Couldn't delete the channel: ${e instanceof ApiError ? e.message : 'try again'}`)
  } finally {
    deleting.value = false
  }
}

function deliveryTone(c: NotificationChannel): 'ok' | 'warn' | 'err' | 'off' {
  return c.last_status === 'sent' ? 'ok' : c.last_status === 'retrying' ? 'warn' : c.last_status === 'failed' ? 'err' : 'off'
}
const when = (c: NotificationChannel) => c.last_attempt_at ?? c.last_success_at
const eventTitle = (k: string) => events.value[k] ?? k
const eventsText = (c: NotificationChannel) => (c.events.length === eventKeys.value.length && c.events.length > 0 ? 'All events' : c.events.map(eventTitle).join(', '))
</script>

<template>
  <section id="notifications" class="sec sec-pad scroll-mt-4 min-w-0" aria-labelledby="h-notify" data-testid="notifications-card">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <h2 id="h-notify" class="section-title">Notifications</h2>
      <IconButton v-if="!loading && !error" text="Add channel" label="Add notification channel" :disabled="suspended || atMax" :title="suspended ? 'This app is suspended.' : undefined" @click="openAdd" />
    </div>
    <p class="help mt-1 max-w-3xl">
      Post to Slack, Discord or a signed webhook when something happens to this app. URLs are stored encrypted and can't be read back.
      <template v-if="atMax"> This app has {{ channels.length }} channels, the most allowed. Delete one to add another.</template>
    </p>

    <div v-if="error" class="alert-error mt-3" role="alert">{{ error }} <button type="button" class="link" @click="load">Retry</button></div>
    <div v-else-if="loading" class="mt-3 space-y-2" aria-busy="true"><div class="skeleton h-5 w-2/3" /><div class="skeleton h-5 w-1/2" /></div>
    <p v-else-if="channels.length === 0" class="mt-3 text-sm text-zinc-300">No notification channels yet.</p>

    <template v-else>
      <table class="tbl mt-2 max-[759px]:hidden">
        <colgroup><col class="w-40" /><col class="w-24" /><col /><col class="w-20" /><col class="w-64" /><col class="w-56" /></colgroup>
        <thead>
          <tr>
            <th scope="col">Name</th><th scope="col">Kind</th><th scope="col">Events</th><th scope="col">Enabled</th><th scope="col">Last delivery</th>
            <th scope="col" class="text-right"><span class="sr-only">Actions</span></th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="c in channels" :key="c.id">
            <td class="truncate font-medium text-white" :title="c.name">{{ c.name }}<div class="mono truncate text-xs font-normal text-zinc-400" :title="c.url_masked">{{ c.url_masked }}</div></td>
            <td class="text-zinc-300">{{ kindInfo(c.kind).label }}</td>
            <td class="truncate text-zinc-300" :title="eventsText(c)">{{ eventsText(c) }}</td>
            <td class="text-zinc-300">{{ c.enabled ? 'On' : 'Off' }}</td>
            <td>
              <span v-if="c.last_status" class="st text-xs" :class="`tone-${deliveryTone(c)}`"><span class="dot" :class="`dot-${deliveryTone(c)}`" aria-hidden="true" />{{ c.last_status }}<template v-if="when(c)"> <span class="mono text-zinc-300" :title="stampTitle(when(c)!)">{{ stamp(when(c)!) }}</span></template></span>
              <span v-else class="text-xs text-zinc-400">Never sent</span>
              <div v-if="c.last_error" class="truncate text-xs text-zinc-400" :title="c.last_error">{{ c.last_error }}</div>
            </td>
            <td class="text-right">
              <div class="row-acts">
                <button type="button" class="row-act" :disabled="testing === c.id || suspended" :aria-busy="testing === c.id" :aria-label="`Send test to ${c.name}`" @click="sendTest(c)">{{ testing === c.id ? 'Sending…' : 'Send test' }}</button>
                <button type="button" class="row-act ml-2.5" :disabled="suspended" :aria-label="`${c.enabled ? 'Disable' : 'Enable'} ${c.name}`" @click="toggle(c)">{{ c.enabled ? 'Disable' : 'Enable' }}</button>
                <button type="button" class="row-act ml-2.5" :disabled="suspended" :aria-label="`Edit ${c.name}`" @click="openEdit(c)">Edit</button>
                <button type="button" class="row-act row-act-danger ml-2.5" :disabled="suspended" :aria-label="`Delete ${c.name}`" @click="pendingDelete = c">Delete</button>
              </div>
            </td>
          </tr>
        </tbody>
      </table>
      <ul class="mt-2 divide-y divide-pico-border border-y border-pico-border min-[760px]:hidden">
        <li v-for="c in channels" :key="c.id" class="py-2">
          <div class="flex items-baseline justify-between gap-2">
            <span class="min-w-0 truncate font-medium text-white">{{ c.name }}</span>
            <span class="shrink-0 text-xs text-zinc-300">{{ kindInfo(c.kind).label }} · {{ c.enabled ? 'On' : 'Off' }}</span>
          </div>
          <div class="mono truncate text-xs text-zinc-400">{{ c.url_masked }}</div>
          <div class="meta">{{ eventsText(c) }}</div>
          <div class="text-xs">
            <span v-if="c.last_status" class="st" :class="`tone-${deliveryTone(c)}`"><span class="dot" :class="`dot-${deliveryTone(c)}`" aria-hidden="true" />{{ c.last_status }}<template v-if="when(c)"> <span class="mono">{{ stamp(when(c)!) }}</span></template></span>
            <span v-else class="text-zinc-400">Never sent</span>
            <span v-if="c.last_error" class="wrap-break-word text-zinc-400"> · {{ c.last_error }}</span>
          </div>
          <div class="row-acts !justify-start">
            <button type="button" class="row-act" :disabled="testing === c.id || suspended" :aria-label="`Send test to ${c.name}`" @click="sendTest(c)">{{ testing === c.id ? 'Sending…' : 'Send test' }}</button>
            <button type="button" class="row-act ml-3" :disabled="suspended" :aria-label="`${c.enabled ? 'Disable' : 'Enable'} ${c.name}`" @click="toggle(c)">{{ c.enabled ? 'Disable' : 'Enable' }}</button>
            <button type="button" class="row-act ml-3" :disabled="suspended" :aria-label="`Edit ${c.name}`" @click="openEdit(c)">Edit</button>
            <button type="button" class="row-act row-act-danger ml-3" :disabled="suspended" :aria-label="`Delete ${c.name}`" @click="pendingDelete = c">Delete</button>
          </div>
        </li>
      </ul>
    </template>

    <ConfirmDialog
      :open="formOpen"
      wide
      :title="editing ? `Edit ${editing.name}` : 'Add notification channel'"
      message="Choose where to post and which events to send."
      :confirm-label="editing ? 'Save' : 'Add channel'"
      :confirm-disabled="!formValid"
      :busy="formBusy"
      busy-label="Saving…"
      @confirm="saveForm"
      @cancel="formOpen = false"
    >
      <div class="mt-3 space-y-3">
        <div v-if="!editing">
          <label :for="`${uid}-kind`" class="label">Kind</label>
          <select :id="`${uid}-kind`" v-model="form.kind" class="input">
            <option v-for="k in KINDS" :key="k.id" :value="k.id">{{ k.label }}</option>
          </select>
        </div>
        <div>
          <label :for="`${uid}-name`" class="label">Name</label>
          <input :id="`${uid}-name`" v-model="form.name" maxlength="64" class="input" autocomplete="off" placeholder="e.g. team-alerts" />
        </div>
        <div>
          <label :for="`${uid}-url`" class="label">URL<span v-if="editing" class="font-normal text-zinc-400"> (leave blank to keep the current one)</span></label>
          <input :id="`${uid}-url`" v-model="form.url" class="input mono" autocomplete="off" autocapitalize="none" spellcheck="false" :placeholder="kindInfo(form.kind).placeholder" :aria-describedby="`${uid}-urlh`" />
          <p :id="`${uid}-urlh`" class="help">{{ kindInfo(form.kind).help }}</p>
        </div>
        <fieldset>
          <legend class="label">Events</legend>
          <div class="grid gap-1 sm:grid-cols-2">
            <label v-for="k in eventKeys" :key="k" class="flex items-center gap-2 text-sm text-zinc-200 max-md:min-h-[36px]">
              <input v-model="form.events" type="checkbox" class="check" :value="k" /> {{ events[k] }}
            </label>
          </div>
        </fieldset>
        <label class="flex items-center gap-2 text-sm text-zinc-200">
          <input v-model="form.enabled" type="checkbox" class="check" /> Enabled
        </label>
        <p v-if="formError" role="alert" class="field-error wrap-break-word">{{ formError }}</p>
      </div>
    </ConfirmDialog>

    <ConfirmDialog
      :open="secret !== ''"
      wide
      hide-cancel
      title="Copy your signing secret"
      :message="`Requests to ${secretFor} are signed with this secret (header X-PicoPaaS-Signature). It can't be shown again.`"
      :confirm-label="copied ? 'Done' : 'I\'ve saved it'"
      @confirm="closeSecret"
      @cancel="closeSecret"
    >
      <div class="mt-3 flex items-stretch gap-2">
        <code class="mono min-w-0 flex-1 overflow-x-auto whitespace-nowrap rounded-sm bg-pico-card px-3 py-1.5 text-white" data-testid="signing-secret">{{ secret }}</code>
        <IconButton text="Copy" label="Copy signing secret" @click="copySecret" />
      </div>
    </ConfirmDialog>

    <ConfirmDialog
      :open="pendingDelete !== null"
      title="Delete channel"
      :message="`Delete ${pendingDelete?.name}? Queued deliveries are dropped. This can't be undone.`"
      confirm-label="Delete channel"
      danger
      :busy="deleting"
      busy-label="Deleting…"
      @confirm="confirmDelete"
      @cancel="pendingDelete = null"
    />
  </section>
</template>
