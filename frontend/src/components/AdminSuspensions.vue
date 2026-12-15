<script setup lang="ts">
import { computed, nextTick, reactive, ref } from 'vue'
import ConfirmDialog from './ConfirmDialog.vue'
import UnsuspendUserDialog from './UnsuspendUserDialog.vue'
import { enableUserApiKey, unsuspendApp, unsuspendProject } from '../api/admin'
import { ApiError } from '../api/client'
import { useToastStore } from '../stores/toast'
import type { Suspension } from '../types'
import { fullDate, humanDate } from '../utils/format'

// Admin > Suspensions: everything stopped on purpose. Apps stopped because their project or user is suspended
// nest under that cause (collapsed) and have no button of their own.
const props = defineProps<{ items: Suspension[]; loaded: boolean }>()
const emit = defineEmits<{ changed: [] }>()
const toast = useToastStore()

const keyOf = (type: string, id: number) => `${type}:${id}`
// What stopped a row, when it was a bigger action: apps stopped with their project or user, keys disabled by "suspend everything".
interface Cause { type: 'user' | 'project'; id: number }
const causeOf = (r: Suspension): Cause | null => {
  if (r.type === 'app' && (r.via === 'project' || r.via === 'user') && r.cause_type && r.cause_id !== null) return { type: r.cause_type, id: r.cause_id }
  if (r.type === 'api_key' && r.via === 'user' && r.user_id) return { type: 'user', id: r.user_id }
  return null
}
const hasCause = (r: Suspension) => causeOf(r) !== null
const causeKey = (r: Suspension) => keyOf(causeOf(r)!.type, causeOf(r)!.id)
const heads = computed(() => props.items.filter((r) => !hasCause(r)))
const headKeys = computed(() => new Set(heads.value.map((r) => keyOf(r.type, r.id))))
// A child nests only if its cause row is in the list; otherwise it stays a top-level row (with a link, no button).
const isNested = (r: Suspension) => hasCause(r) && headKeys.value.has(causeKey(r))
const rows = computed(() => props.items.filter((r) => !isNested(r)))
const kidsOf = computed(() => {
  const m = new Map<string, Suspension[]>()
  for (const r of props.items) if (isNested(r)) m.set(causeKey(r), [...(m.get(causeKey(r)) ?? []), r])
  return m
})
const kids = (r: Suspension) => kidsOf.value.get(keyOf(r.type, r.id)) ?? []
const kidsLabel = (r: Suspension) => {
  const k = kids(r)
  const apps = k.filter((c) => c.type === 'app').length
  const keys = k.length - apps
  return [apps ? `${apps} ${apps === 1 ? 'app' : 'apps'}` : '', keys ? `${keys} ${keys === 1 ? 'key' : 'keys'}` : ''].filter(Boolean).join(' and ')
}
const open = reactive<Record<string, boolean>>({})
const rowId = (r: Suspension) => `sus-${r.type}-${r.id}`
const typeLabel = { user: 'User', project: 'Project', app: 'App', api_key: 'API key' } as const
const causeWord = (r: Suspension) => (causeOf(r)?.type === 'user' ? 'user' : 'project')
const nameTo = (r: Suspension) => (r.type === 'project' ? `/projects/${r.id}` : r.type === 'app' ? `/apps/${r.id}` : r.type === 'api_key' ? { path: '/admin', query: { q: r.owner_email ?? '' } } : { path: '/admin', query: { q: r.name } })

async function jumpToCause(c: Suspension) {
  await nextTick()
  const el = document.getElementById(`sus-${causeOf(c)!.type}-${causeOf(c)!.id}`)
  el?.scrollIntoView({ block: 'center' })
  el?.querySelector<HTMLElement>('button[data-unsuspend]')?.focus()
}

const target = ref<Suspension | null>(null)
const userTarget = ref<Suspension | null>(null)
const userDlg = computed(() => userTarget.value && { id: userTarget.value.id, name: userTarget.value.name, app_count: userTarget.value.app_count, suspend_all: userTarget.value.suspend_all === true })
function ask(r: Suspension) {
  if (r.type === 'user') userTarget.value = r
  else target.value = r
}
function userDone(message: string) {
  toast.success(message)
  emit('changed')
}
const busy = ref(false)
const err = ref('')
const msgs = computed(() => {
  const t = target.value
  if (!t) return { title: '', message: '', label: '' }
  const n = t.app_count ?? 0
  const apps = `${n} ${n === 1 ? 'app' : 'apps'}`
  if (t.type === 'project')
    return { title: `Unsuspend ${t.name}`, message: `${apps} start again. Apps suspended on their own stay suspended. Kaisen builds that were stopped do not resume; members can start new ones.`, label: 'Unsuspend project' }
  if (t.type === 'api_key')
    return { title: `Enable ${t.name}…`, message: `Requests with this key work again for ${t.owner_email ?? 'its owner'}.`, label: 'Enable key' }
  return { title: `Unsuspend ${t.name}`, message: 'The app starts again and its owner can edit and restart it.', label: 'Unsuspend app' }
})
async function confirmUnsuspend() {
  const t = target.value
  if (!t) return
  busy.value = true
  err.value = ''
  try {
    if (t.type === 'project') await unsuspendProject(t.id)
    else if (t.type === 'api_key') await enableUserApiKey(t.user_id!, t.id)
    else await unsuspendApp(t.id)
    toast.success(t.type === 'api_key' ? `${t.name}… enabled.` : `${t.name} unsuspended.`)
    target.value = null
    emit('changed')
  } catch (e) {
    target.value = null
    err.value = `Couldn't ${t.type === 'api_key' ? 'enable' : 'unsuspend'} ${t.name}: ${e instanceof ApiError ? e.message : 'try again'}`
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <div class="space-y-3">
    <p class="help">Everything that is stopped on purpose. Unsuspending restores only what that suspension stopped.</p>
    <p v-if="err" role="alert" class="alert-error">{{ err }}</p>
    <p v-if="!loaded" class="meta" aria-busy="true">Loading suspensions…</p>
    <p v-else-if="rows.length === 0" class="sec meta py-2">Nothing is suspended. To suspend a project, use the Projects tab; for a user, the Users tab.</p>
    <div v-else class="md:overflow-x-auto">
      <table class="tbl tbl-stack md:min-w-[64rem]">
        <colgroup><col class="w-20" /><col class="w-56" /><col class="w-52" /><col /><col class="w-56" /><col class="w-40" /></colgroup>
        <thead>
          <tr><th scope="col">Type</th><th scope="col">Name</th><th scope="col">Owner / project</th><th scope="col">Reason</th><th scope="col">Suspended</th><th scope="col"><span class="sr-only">Action</span></th></tr>
        </thead>
        <tbody class="text-zinc-200">
          <template v-for="r in rows" :key="rowId(r)">
            <tr :id="rowId(r)" class="align-top">
              <td>{{ typeLabel[r.type] }}</td>
              <td class="wrap-break-word">
                <RouterLink :to="nameTo(r)" class="link mono break-all">{{ r.name }}</RouterLink>
                <div v-if="kids(r).length">
                  <button type="button" class="row-act text-xs" :aria-expanded="!!open[rowId(r)]" @click="open[rowId(r)] = !open[rowId(r)]">
                    {{ open[rowId(r)] ? 'Hide' : 'Show' }} {{ kidsLabel(r) }} stopped
                  </button>
                </div>
              </td>
              <td data-label="Owner" class="meta wrap-break-word">
                <template v-if="r.type === 'project'">owner {{ r.owner_email ?? 'none' }}</template>
                <template v-else-if="r.type === 'user'">personal project included</template>
                <template v-else-if="r.type === 'api_key'">{{ r.owner_email }} · {{ r.key_name || '(unnamed)' }} · <span class="mono">{{ r.key_scope }}</span></template>
                <template v-else>{{ r.project_name ?? 'No project' }}<template v-if="r.owner_email"> · {{ r.owner_email }}</template></template>
              </td>
              <td data-label="Reason" class="wrap-break-word">
                <template v-if="r.reason">{{ r.reason }}</template>
                <span v-else-if="hasCause(r)" class="meta">Via {{ causeWord(r) }}</span>
                <span v-else class="text-zinc-400">No reason recorded <span class="meta">(suspended before reasons existed)</span></span>
              </td>
              <td data-label="Suspended">
                <span v-if="r.suspended_at" :title="fullDate(r.suspended_at)">{{ humanDate(r.suspended_at) }}</span>
                <span v-else class="text-zinc-400">Unknown</span>
                <div v-if="r.suspended_by_email" class="meta break-all">by {{ r.suspended_by_email }}<template v-if="r.type === 'api_key' && r.via === 'user'"> (suspend everything)</template></div>
              </td>
              <td>
                <div class="row-acts">
                  <button v-if="r.type === 'api_key'" type="button" class="row-act" data-unsuspend :aria-label="`Enable key ${r.name}`" @click="ask(r)">Enable</button>
                  <RouterLink v-else-if="hasCause(r)" :to="{ path: '/admin', query: causeOf(r)!.type === 'user' ? {} : { tab: 'projects' } }" class="row-act">Unsuspend the {{ causeWord(r) }}</RouterLink>
                  <button v-else type="button" class="row-act" data-unsuspend :aria-label="`Unsuspend ${r.name}`" @click="ask(r)">Unsuspend{{ r.type === 'user' && r.suspend_all ? '…' : '' }}</button>
                </div>
              </td>
            </tr>
            <tr v-for="c in open[rowId(r)] ? kids(r) : []" :key="rowId(c)" class="align-top">
              <td class="text-zinc-400">{{ typeLabel[c.type] }}</td>
              <td class="wrap-break-word">
                <RouterLink v-if="c.type === 'app'" :to="`/apps/${c.id}`" class="link mono break-all">{{ c.name }}</RouterLink>
                <span v-else class="mono break-all">{{ c.name }}…</span>
              </td>
              <td class="meta break-all">{{ c.type === 'app' ? (c.project_name ?? '') : `${c.key_name || '(unnamed)'} · ${c.key_scope}` }}</td>
              <td class="meta">Via {{ causeWord(c) }}, same reason</td>
              <td class="meta">with the {{ causeWord(c) }}</td>
              <td><div class="row-acts"><button type="button" class="row-act" @click="jumpToCause(c)">Unsuspend the {{ causeWord(c) }}</button></div></td>
            </tr>
          </template>
        </tbody>
      </table>
    </div>

    <ConfirmDialog
      :open="target !== null"
      :title="msgs.title"
      :message="msgs.message"
      :confirm-label="msgs.label"
      :busy-label="target?.type === 'api_key' ? 'Enabling…' : 'Unsuspending…'"
      :busy="busy"
      @confirm="confirmUnsuspend"
      @cancel="target = null"
    />
    <UnsuspendUserDialog
      :target="userDlg"
      @close="userTarget = null"
      @done="userDone"
      @failed="(m: string) => (err = m)"
    />
  </div>
</template>
