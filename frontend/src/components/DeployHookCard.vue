<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import ConfirmDialog from './ConfirmDialog.vue'
import IconButton from './IconButton.vue'
import { ApiError } from '../api/client'
import { getDeployHook, revokeDeployHook, saveDeployHook } from '../api/deployHook'
import { useProjectsStore } from '../stores/projects'
import { useToastStore } from '../stores/toast'
import type { DeployHook, DeployHookCreated } from '../types'
import { copyText, stamp, stampTitle } from '../utils/format'

// A private URL that redeploys the app when CI POSTs to it. The token is shown once, in the create/rotate response,
// and lives only in this component's state. Only project owners can manage it (the API's 403 is the real guard).
const props = defineProps<{ appId: number; projectId?: number | null; suspended?: boolean }>()
const toast = useToastStore()
const projects = useProjectsStore()

const loading = ref(true)
const error = ref('')
const hook = ref<DeployHook | null>(null)
const fresh = ref<DeployHookCreated | null>(null)
const busy = ref(false)
const actionError = ref('')
const confirm = ref<'rotate' | 'revoke' | null>(null)

const project = computed(() => (props.projectId == null ? null : (projects.projects.find((p) => p.id === props.projectId) ?? null)))
const canManage = computed(() => project.value?.role !== 'member')
const publicBase = computed(() => (fresh.value ? fresh.value.url.replace(/\/hooks\/deploy\/.*$/, '') : window.location.origin))

async function load() {
  error.value = ''
  try {
    hook.value = await getDeployHook(props.appId)
  } catch (e) {
    error.value = e instanceof ApiError ? e.message : "Couldn't load the deploy hook. Reload to try again."
  } finally {
    loading.value = false
  }
}
onMounted(() => {
  load()
  projects.load()
})

async function save() {
  busy.value = true
  actionError.value = ''
  try {
    const r = await saveDeployHook(props.appId)
    fresh.value = r
    hook.value = r
    confirm.value = null
  } catch (e) {
    actionError.value = e instanceof ApiError ? e.message : "Couldn't save the deploy hook. Try again."
    confirm.value = null
  } finally {
    busy.value = false
  }
}
async function revoke() {
  busy.value = true
  actionError.value = ''
  try {
    await revokeDeployHook(props.appId)
    fresh.value = null
    toast.success('Deploy hook revoked.')
    confirm.value = null
    await load()
  } catch (e) {
    actionError.value = e instanceof ApiError ? e.message : "Couldn't revoke the deploy hook. Try again."
    confirm.value = null
  } finally {
    busy.value = false
  }
}

async function copy(text: string) {
  if (await copyText(text)) toast.success('Copied.', 2000)
  else toast.error("Couldn't copy. Select the text and copy it manually.")
}

const curl = computed(
  () => `curl --fail-with-body -sS -X POST "${publicBase.value}/hooks/deploy" \\\n  -H "Authorization: Bearer ${fresh.value?.token ?? '<token>'}"`,
)
const actions = `- name: Deploy
  env:
    PICOPAAS_DEPLOY_TOKEN: \${{ secrets.PICOPAAS_DEPLOY_TOKEN }}
  run: |
    curl --fail-with-body -sS -X POST "${'$'}{PICOPAAS_URL:-${window.location.origin}}/hooks/deploy" \\
      -H "Authorization: Bearer $PICOPAAS_DEPLOY_TOKEN"`
</script>

<template>
  <section id="deploy-hook" class="sec sec-pad scroll-mt-4 min-w-0" aria-labelledby="h-hook" data-testid="deploy-hook-card">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <h2 id="h-hook" class="section-title">Deploy hook</h2>
      <div v-if="!loading && !error && canManage" class="flex flex-wrap items-center gap-2">
        <IconButton v-if="!hook?.enabled" text="Create deploy hook" label="Create deploy hook" :disabled="suspended || busy" :title="suspended ? 'This app is suspended.' : undefined" @click="save" />
        <template v-else>
          <IconButton text="Rotate…" label="Rotate deploy hook" :disabled="suspended || busy" @click="confirm = 'rotate'" />
          <IconButton text="Revoke…" label="Revoke deploy hook" :disabled="busy" @click="confirm = 'revoke'" />
        </template>
      </div>
    </div>
    <p class="help mt-1 max-w-3xl">
      Redeploy this app from CI with one request, no login or API key. A call re-checks the current tag, or moves to the tag or digest you send, within the same image repository.
    </p>

    <div v-if="error" class="alert-error mt-3" role="alert">{{ error }} <button type="button" class="link" @click="load">Retry</button></div>
    <div v-else-if="loading" class="mt-3 space-y-2" aria-busy="true"><div class="skeleton h-5 w-2/3" /><div class="skeleton h-5 w-1/2" /></div>
    <template v-else>
      <p v-if="actionError" class="alert-error mt-3 wrap-break-word" role="alert">{{ actionError }}</p>
      <p v-if="!hook?.enabled" class="mt-3 text-sm text-zinc-300">No deploy hook yet.</p>
      <dl v-else class="mt-3 grid grid-cols-[max-content_1fr] gap-x-4 gap-y-1 text-sm">
        <dt class="text-zinc-400">Token</dt>
        <dd class="mono min-w-0 truncate text-zinc-200" data-testid="hook-prefix">{{ hook.prefix }}…</dd>
        <dt class="text-zinc-400">Created</dt>
        <dd class="mono text-zinc-200" :title="hook.created_at ? stampTitle(hook.created_at) : undefined">{{ hook.created_at ? stamp(hook.created_at) : '-' }}</dd>
        <dt class="text-zinc-400">Last triggered</dt>
        <dd v-if="hook.last_triggered_at" class="mono text-zinc-200" :title="stampTitle(hook.last_triggered_at)">{{ stamp(hook.last_triggered_at) }}</dd>
        <dd v-else class="text-zinc-300">Never</dd>
      </dl>
      <p v-if="!canManage" class="help mt-2">Only project owners can manage the deploy hook.</p>

      <div v-if="fresh" class="mt-3 border-t border-pico-border pt-3" data-testid="hook-fresh">
        <p class="text-sm text-zinc-200">Copy this now. The token can't be shown again; rotate to get a new one.</p>
        <div class="mt-2 grid grid-cols-[minmax(0,1fr)] gap-2">
          <div>
            <span class="label">Token</span>
            <div class="flex items-stretch gap-2">
              <code class="mono min-w-0 flex-1 overflow-x-auto whitespace-nowrap rounded-sm bg-pico-card px-3 py-1.5 text-white" data-testid="hook-token">{{ fresh.token }}</code>
              <IconButton text="Copy" label="Copy token" @click="copy(fresh.token)" />
            </div>
          </div>
          <div>
            <span class="label">URL (token in the path)</span>
            <div class="flex items-stretch gap-2">
              <code class="mono min-w-0 flex-1 overflow-x-auto whitespace-nowrap rounded-sm bg-pico-card px-3 py-1.5 text-white" data-testid="hook-url">{{ fresh.url }}</code>
              <IconButton text="Copy" label="Copy URL" @click="copy(fresh.url)" />
            </div>
          </div>
        </div>
        <div class="mt-2"><IconButton text="I've saved it" label="Hide the token" @click="fresh = null" /></div>
      </div>

      <div v-if="hook?.enabled" class="mt-3 space-y-3 border-t border-pico-border pt-3">
        <div>
          <span class="label">Trigger with curl</span>
          <div class="flex items-start gap-2">
            <pre class="mono min-w-0 flex-1 overflow-x-auto whitespace-pre rounded-sm bg-pico-card px-3 py-1.5 text-xs text-zinc-200" data-testid="hook-curl">{{ curl }}</pre>
            <IconButton text="Copy" label="Copy curl command" class="shrink-0" @click="copy(curl)" />
          </div>
          <p class="help">Add <code class="mono">-d '{"tag":"v1.2.3"}'</code> or <code class="mono">{"digest":"sha256:…"}</code> to pick a version.</p>
        </div>
        <div>
          <span class="label">GitHub Actions step</span>
          <div class="flex items-start gap-2">
            <pre class="mono min-w-0 flex-1 overflow-x-auto whitespace-pre rounded-sm bg-pico-card px-3 py-1.5 text-xs text-zinc-200">{{ actions }}</pre>
            <IconButton text="Copy" label="Copy GitHub Actions step" class="shrink-0" @click="copy(actions)" />
          </div>
          <p class="help">Store the token as the repository secret <code class="mono">PICOPAAS_DEPLOY_TOKEN</code>.</p>
        </div>
      </div>
    </template>

    <ConfirmDialog
      :open="confirm === 'rotate'"
      title="Rotate deploy hook?"
      message="This creates a new token and the old one stops working at once. Update your CI secret right after."
      confirm-label="Rotate"
      :busy="busy"
      busy-label="Rotating…"
      @confirm="save"
      @cancel="confirm = null"
    />
    <ConfirmDialog
      :open="confirm === 'revoke'"
      danger
      title="Revoke deploy hook?"
      message="The token stops working at once. CI calls will get 404 until you create a new hook."
      confirm-label="Revoke"
      :busy="busy"
      busy-label="Revoking…"
      @confirm="revoke"
      @cancel="confirm = null"
    />
  </section>
</template>
