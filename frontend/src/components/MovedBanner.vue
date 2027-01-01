<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { ApiError } from '../api/client'
import { getMovedApp, returnBuild } from '../api/kaisen'
import { useAuthStore } from '../stores/auth'
import type { App, KaisenMovedApp } from '../types'
import ReturnDialog from './ReturnDialog.vue'

// On the page of an app that Kaisen made and doesn't update any more, until it runs an image of its own.
const props = defineProps<{ app: App; disabled: boolean }>()
const router = useRouter()
const auth = useAuthStore()
const info = ref<KaisenMovedApp | null>(null)
const error = ref('')
const asking = ref(false)
const busy = ref(false)

// Only such an app has this variable, so no other page asks.
const maybe = computed(() => !props.app.kaisen_build_id && !!props.app.env?.some((e) => e.key === 'KAISEN_BUNDLE_URL'))
watch([maybe, () => props.app.id, () => props.app.image], async () => {
  info.value = null
  if (!maybe.value) return
  const id = props.app.id
  try {
    const got = await getMovedApp(id)
    if (id === props.app.id && maybe.value) info.value = got
  } catch {
    // no banner; the app works without it
  }
}, { immediate: true })

async function goBack() {
  const id = info.value?.build_id
  if (!id) return
  busy.value = true
  error.value = ''
  try {
    await returnBuild(id)
    router.push(`/kaisen/${id}`)
  } catch (e) {
    error.value = e instanceof ApiError ? e.message : 'Something went wrong. Try again.'
  } finally {
    busy.value = false
    asking.value = false
  }
}
</script>

<template>
  <section v-if="info?.on_runtime" class="alert-info mb-3" aria-labelledby="h-moved" data-testid="moved">
    <h2 id="h-moved" class="font-medium">{{ info.build_id || !info.build_name ? 'This app has moved out of Kaisen' : 'The Kaisen build of this app was deleted' }}</h2>
    <p class="mt-1">
      <template v-if="info.reason === 'edited'">Its code was changed on GitHub<template v-if="info.url"> (<a :href="info.url" target="_blank" rel="noopener noreferrer" class="link">view the change<span class="sr-only">, opens in new tab</span></a>)</template>, so Kaisen no longer updates it. </template>
      It still runs Kaisen's last version, with the same database and storage. To run your own version, switch to an image you build.
    </p>
    <p v-if="error" role="alert" class="mt-1">{{ error }}</p>
    <div class="mt-2 flex flex-wrap items-center gap-2">
      <RouterLink :to="`/apps/${app.id}/own-image`" class="btn-secondary btn-sm">Switch to your own image</RouterLink>
      <button v-if="info.reason && !info.stuck && auth.user?.features?.kaisen" type="button" class="btn-secondary btn-sm" :disabled="disabled || busy" @click="asking = true">Return to Kaisen</button>
    </div>
    <ReturnDialog :open="asking" :busy="busy" @confirm="goBack" @cancel="asking = false" />
  </section>
</template>
