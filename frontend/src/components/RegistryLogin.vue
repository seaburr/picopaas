<script setup lang="ts">
import { computed, onMounted, ref, useId, watch } from 'vue'
import { ApiError } from '../api/client'
import { listRegistryLogins, removeRegistryLogin } from '../api/apps'
import type { RegistryLoginInput, SavedRegistryLogin } from '../types'
import { humanDate } from '../utils/format'
import { registryHost } from '../utils/registry'
import PreviewBadge from './PreviewBadge.vue'
import PasswordField from './PasswordField.vue'

// The login for an image that isn't public. The token goes one way: the API never returns it. The parent sends what is in the
// model along with the image; it is null while nothing has to be sent.
const props = defineProps<{ image: string; appId?: number; disabled?: boolean }>()
const model = defineModel<RegistryLoginInput | null>({ required: true })
const id = useId()
const saved = ref<SavedRegistryLogin[]>([])
const on = ref(false)
const username = ref('')
const token = ref('')
const error = ref('')
const removing = ref('')

const host = computed(() => registryHost(props.image))
const current = computed(() => saved.value.find((l) => l.host === host.value))
const others = computed(() => saved.value.filter((l) => l.host !== host.value))

async function load() {
  if (!props.appId) return
  try {
    saved.value = await listRegistryLogins(props.appId)
  } catch {
    saved.value = [] // the fields below still work
  }
}
onMounted(load)
watch([on, username, token], () => (model.value = on.value ? { username: username.value.trim(), token: token.value } : null))
watch(host, () => {
  username.value = token.value = '' // they were for another registry
  if (current.value) on.value = false
})

async function remove(l: SavedRegistryLogin) {
  if (!props.appId) return
  error.value = ''
  removing.value = l.host
  try {
    await removeRegistryLogin(props.appId, l.host)
    await load()
  } catch (e) {
    error.value = e instanceof ApiError ? e.message : "Couldn't remove the login."
  } finally {
    removing.value = ''
  }
}
</script>

<template>
  <div class="mt-2 text-sm" data-testid="registry-login">
    <p v-if="current && !on" class="text-zinc-200">
      Pulled from {{ current.host }} as <span class="mono break-all">{{ current.username }}</span>, saved {{ humanDate(current.saved_at) }}.
      <button type="button" class="link" :disabled="disabled" @click="on = true">Replace login</button>
      <button type="button" class="link ml-3" :disabled="disabled || removing === current.host" @click="remove(current)">{{ removing === current.host ? 'Removing…' : 'Remove login' }}</button>
    </p>
    <label v-else-if="!current" class="flex items-start gap-2 text-zinc-200">
      <input v-model="on" type="checkbox" class="check mt-0.5" :disabled="disabled" />
      <span>This image is private <PreviewBadge /></span>
    </label>

    <div v-if="on" class="mt-2 max-w-md space-y-3 border-l border-pico-border pl-4">
      <div>
        <label :for="`${id}-user`" class="label">User name for {{ host || 'the registry' }}</label>
        <input :id="`${id}-user`" v-model="username" type="text" required maxlength="255" autocomplete="off" autocapitalize="off" spellcheck="false" class="input mono" />
      </div>
      <PasswordField v-model="token" label="Access token" autocomplete="new-password" help="Encrypted, and can't be shown again." />
      <p v-if="host === 'ghcr.io'" class="help">
        On GitHub, create a classic personal access token with only <code class="mono">read:packages</code>.
        <a href="https://github.com/settings/tokens/new?scopes=read:packages&description=PicoPaaS" target="_blank" rel="noopener noreferrer" class="link">Create token<span class="sr-only"> (opens in new tab)</span></a>
      </p>
      <p class="help">Everyone who can change this app can run any image that the token can read, so give it read access and nothing more.</p>
      <button v-if="current" type="button" class="link" @click="on = false">Keep the saved login</button>
    </div>

    <p v-for="l in others" :key="l.host" class="help">
      Also saved: {{ l.host }} as <span class="mono break-all">{{ l.username }}</span>, for going back to an earlier image.
      <button type="button" class="link" :disabled="disabled || removing === l.host" @click="remove(l)">{{ removing === l.host ? 'Removing…' : `Remove login for ${l.host}` }}</button>
    </p>
    <p v-if="error" role="alert" class="field-error">{{ error }}</p>
  </div>
</template>
