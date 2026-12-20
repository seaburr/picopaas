<script setup lang="ts">
import { ref } from 'vue'
import { onBeforeRouteLeave } from 'vue-router'
import CopyButton from './CopyButton.vue'
import { ApiError } from '../api/client'
import { revealFoundationAdmin } from '../api/kaisen'
import type { KaisenFoundation, KaisenFoundationAdmin } from '../types'

const props = defineProps<{ buildId: number; foundation: KaisenFoundation; hostname: string | null; isCreator: boolean }>()

// The password lives only in this component's state: never in a store or storage, cleared on leaving the page.
const revealed = ref<KaisenFoundationAdmin | null>(null)
const forbidden = ref(false)
const busy = ref(false)
const error = ref('')

async function reveal() {
  error.value = ''
  busy.value = true
  try {
    revealed.value = await revealFoundationAdmin(props.buildId)
  } catch (e) {
    if (e instanceof ApiError && e.status === 403) forbidden.value = true
    else error.value = e instanceof ApiError ? e.message : "Couldn't load the admin password. Try again."
  } finally {
    busy.value = false
  }
}
onBeforeRouteLeave(() => {
  revealed.value = null
})
</script>

<template>
  <details class="disc sec py-1.5" aria-labelledby="h-foundation">
    <summary><h2 id="h-foundation" class="section-title">App foundation</h2></summary>
    <div class="space-y-2 pb-2 pt-1">
      <dl class="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-sm">
        <dt class="meta">Version</dt>
        <dd class="mono">{{ foundation.version ?? 'none' }}</dd>
        <dt class="meta">Sign-up</dt>
        <dd>{{ foundation.signup ?? 'none' }}</dd>
        <dt class="meta">Roles</dt>
        <dd class="mono">{{ foundation.roles.length ? foundation.roles.join(', ') : 'none' }}</dd>
        <template v-if="hostname">
          <dt class="meta">Admin URL</dt>
          <dd class="min-w-0">
            <a :href="`https://${hostname}/admin`" target="_blank" rel="noopener noreferrer" class="link mono break-words">{{ hostname }}<wbr>/admin<span class="sr-only"> (opens in new tab)</span></a>
          </dd>
        </template>
      </dl>

      <p v-if="forbidden || !isCreator" class="help">Only the build's creator can see the admin password.</p>
      <template v-else-if="revealed">
        <dl class="grid grid-cols-[auto_1fr_auto] items-center gap-x-3 gap-y-1 border-t border-pico-border pt-2 text-sm">
          <dt class="meta">Username</dt>
          <dd class="mono break-all">{{ revealed.username }}</dd>
          <CopyButton :text="revealed.username" label="Copy username" />
          <dt class="meta">Password</dt>
          <dd class="mono break-all" data-testid="foundation-password">{{ revealed.password }}</dd>
          <CopyButton :text="revealed.password" label="Copy password" />
        </dl>
        <p class="help">The app asks you to change it at first sign-in.</p>
        <button type="button" class="row-act" @click="revealed = null">Hide</button>
      </template>
      <div v-else class="flex flex-wrap items-center gap-2">
        <button type="button" class="btn-secondary btn-sm" :disabled="!foundation.password_ready || busy" :aria-busy="busy || undefined" @click="reveal">{{ busy ? 'Loading…' : 'Reveal admin password' }}</button>
        <span v-if="!foundation.password_ready" class="help !mt-0">Available after the first preview deploy.</span>
      </div>
      <p v-if="error" class="field-error" role="alert">{{ error }}</p>
    </div>
  </details>
</template>
