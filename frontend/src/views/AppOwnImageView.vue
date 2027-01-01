<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { getApp, updateApp } from '../api/apps'
import { ApiError } from '../api/client'
import { getMovedApp } from '../api/kaisen'
import AppNotFound from '../components/AppNotFound.vue'
import CopyButton from '../components/CopyButton.vue'
import IconButton from '../components/IconButton.vue'
import RegistryLogin from '../components/RegistryLogin.vue'
import SuspendedBanner from '../components/SuspendedBanner.vue'
import { useProjectSuspension } from '../composables/projectSuspension'
import { useToastStore } from '../stores/toast'
import type { App, AppUpdatePayload, KaisenMovedApp, RegistryLoginInput } from '../types'
import { projectApps, projectLabel } from '../utils/paths'

// The steps from Kaisen's last version to an image that the owner builds.
const props = defineProps<{ id: string }>()
const toast = useToastStore()
const app = ref<App | null>(null)
const info = ref<KaisenMovedApp | null>(null)
const notFound = ref(false)
const loadError = ref('')
const image = ref('')
const login = ref<RegistryLoginInput | null>(null)
const busy = ref<'' | 'image' | 'health'>('')
const error = ref({ image: '', health: '' })
const { project, suspended } = useProjectSuspension(() => app.value?.project_id)
const locked = computed(() => suspended.value || app.value?.status === 'suspended')

async function load() {
  loadError.value = ''
  try {
    const [a, m] = await Promise.all([getApp(Number(props.id)), getMovedApp(Number(props.id))])
    app.value = a
    info.value = m
    if (!image.value && m.on_runtime && slug.value) image.value = `${target.value}:latest`
  } catch (e) {
    if (e instanceof ApiError && e.status === 404) notFound.value = true
    else loadError.value = e instanceof ApiError ? e.message : "Couldn't load this app."
  }
}
onMounted(load)

// owner/name of the repository. GHCR wants it in lower case.
const slug = computed(() => info.value?.repo?.replace(/\.git$/, '').match(/([^/:]+\/[^/]+)$/)?.[1] ?? '')
const target = computed(() => `ghcr.io/${(slug.value || 'your-name/your-repo').toLowerCase()}`)
// Kaisen's own branches get merged into another one.
const branch = computed(() => (info.value?.branch && !info.value.branch.startsWith('kaisen/') ? info.value.branch : 'main'))
const FILE = '.github/workflows/picopaas.yml'
const editor = computed(() => (slug.value ? `https://github.com/${slug.value}/new/${branch.value}?filename=${encodeURIComponent(FILE)}` : ''))
const workflow = computed(() => `name: picopaas
on:
  push:
    branches: [${branch.value}]
permissions:
  contents: read
  packages: write
jobs:
  image:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: docker/login-action@v3
        with:
          registry: ghcr.io
          username: \${{ github.actor }}
          password: \${{ secrets.GITHUB_TOKEN }}
      - id: build
        uses: docker/build-push-action@v6
        with:
          context: .
          push: true
          tags: ${target.value}:latest
      - name: Deploy
        env:
          PICOPAAS_DEPLOY_TOKEN: \${{ secrets.PICOPAAS_DEPLOY_TOKEN }}
          DIGEST: \${{ steps.build.outputs.digest }}
        run: |
          if [ -z "$PICOPAAS_DEPLOY_TOKEN" ]; then echo "No deploy hook yet"; exit 0; fi
          curl --fail-with-body -sS -X POST "${window.location.origin}/hooks/deploy" \\
            -H "Authorization: Bearer $PICOPAAS_DEPLOY_TOKEN" \\
            -H 'Content-Type: application/json' \\
            -d "{\\"digest\\": \\"$DIGEST\\"}"
`)

async function change(what: 'image' | 'health', payload: AppUpdatePayload, done: string) {
  busy.value = what
  error.value = { image: '', health: '' }
  try {
    app.value = await updateApp(Number(props.id), payload)
    toast.success(done)
    await load()
  } catch (e) {
    error.value[what] = e instanceof ApiError ? Object.values(e.fieldErrors)[0] || e.message : 'Something went wrong. Try again.'
  } finally {
    busy.value = ''
  }
}
const healthPath = computed(() => info.value?.health_path || '/')
const switchImage = () => change('image', { image: image.value.trim(), ...(login.value ? { registry_login: login.value } : {}) }, 'Switching to your image.')
const turnOn = () => change('health', { health_check_enabled: true, health_check_path: healthPath.value }, 'Health check is on.')
</script>

<template>
  <main id="main" tabindex="-1" class="page-main">
    <AppNotFound v-if="notFound" />
    <div v-else-if="loadError" role="alert" class="alert-error flex flex-wrap items-center justify-between gap-2">
      <span>{{ loadError }}</span>
      <IconButton label="Retry" text="Retry" @click="load" />
    </div>
    <div v-else-if="!app || !info" class="h-32 animate-pulse rounded-sm bg-pico-muted" aria-busy="true" aria-label="Loading app" />

    <template v-else>
      <SuspendedBanner :project="project" />
      <nav class="meta mb-1.5" aria-label="Breadcrumb">
        <template v-if="project"><RouterLink :to="`/projects/${project.id}`" class="link">{{ projectLabel(project) }}</RouterLink><span aria-hidden="true"> / </span></template><RouterLink :to="project ? projectApps(project.id) : '/apps'" class="link">Apps</RouterLink><span aria-hidden="true"> / </span><RouterLink :to="`/apps/${app.id}`" class="link">{{ app.name }}</RouterLink><span aria-hidden="true"> / </span>Your own image
      </nav>
      <header class="mb-4 max-w-3xl">
        <h1 class="page-title text-lg!">Switch to your own image</h1>
        <p class="mt-1 text-sm text-zinc-300">{{ app.name }} keeps its address, database, storage and variables. Until step 4 it runs Kaisen's last version.</p>
      </header>

      <ol class="max-w-3xl">
        <li class="sec sec-pad">
          <h2 class="section-title pt-2">1. Check the Dockerfile</h2>
          <p class="mt-2 text-sm text-zinc-200">
            <template v-if="info.dockerfile === false">Kaisen hasn't written a Dockerfile for this app, so add one to the repository.</template>
            <template v-else>Kaisen's Dockerfile has never been built, because Kaisen runs its apps without it. Build it once on your machine.</template>
            The image must listen on port <span class="mono">{{ app.port }}</span> and must not run as root.
          </p>
          <div class="mt-2 flex items-start gap-2">
            <pre class="mono min-w-0 flex-1 overflow-x-auto whitespace-pre rounded-sm bg-pico-card px-3 py-1.5 text-xs text-zinc-200">docker build -t {{ app.name }} . && docker run --rm -p {{ app.port }}:{{ app.port }} {{ app.name }}</pre>
            <CopyButton :text="`docker build -t ${app.name} . && docker run --rm -p ${app.port}:${app.port} ${app.name}`" label="Copy build command" />
          </div>
        </li>

        <li class="sec sec-pad">
          <h2 class="section-title pt-2">2. Add the workflow</h2>
          <p class="mt-2 text-sm text-zinc-200">
            Save this as <span class="mono">{{ FILE }}</span>. Each push to <span class="mono">{{ branch }}</span> then builds the image, and deploys it once you've done step 5.
            <a v-if="editor" :href="editor" target="_blank" rel="noopener noreferrer" class="link">Create the file on GitHub<span class="sr-only"> (opens in new tab)</span></a>
          </p>
          <p class="help">If your default branch has another name, change it in the file.<template v-if="!slug"> Put in the name of your repository too.</template></p>
          <div class="mt-2 flex items-start gap-2">
            <pre class="mono max-h-80 min-w-0 flex-1 overflow-auto whitespace-pre rounded-sm bg-pico-card px-3 py-1.5 text-xs text-zinc-200" tabindex="0" aria-label="Workflow file" data-testid="workflow">{{ workflow }}</pre>
            <CopyButton :text="workflow" label="Copy workflow file" />
          </div>
        </li>

        <li class="sec sec-pad">
          <h2 class="section-title pt-2">3. Let PicoPaaS pull the image</h2>
          <p class="mt-2 text-sm text-zinc-200">GitHub makes new packages private. You can leave it like that and give PicoPaaS a token for it in step 4.</p>
          <p class="mt-2 text-sm text-zinc-200">Or change the package's visibility to public in its settings on GitHub. Anyone can then download the image and read the code in it, even if your repository is private.</p>
        </li>

        <li class="sec sec-pad">
          <h2 class="section-title pt-2">4. Enter the image</h2>
          <template v-if="info.on_runtime">
            <p class="mt-2 text-sm text-zinc-200">If the new version doesn't start, PicoPaaS goes back to Kaisen's version by itself. After this step the build can't return to Kaisen.</p>
            <form class="mt-2" @submit.prevent="switchImage">
              <label for="own-image" class="label">Image</label>
              <div class="flex flex-wrap items-center gap-2">
                <input id="own-image" v-model="image" class="input mono min-w-0 flex-1" :placeholder="`${target}:latest`" autocomplete="off" spellcheck="false" :aria-invalid="!!error.image" :aria-describedby="error.image ? 'own-image-err' : undefined" />
                <button type="submit" class="btn-primary" :disabled="locked || !image.trim() || busy === 'image'">{{ busy === 'image' ? 'Checking…' : 'Switch image' }}</button>
              </div>
              <p v-if="error.image" id="own-image-err" role="alert" class="field-error">{{ error.image }}</p>
              <RegistryLogin v-model="login" :image="image" :app-id="app.id" :disabled="locked" />
            </form>
          </template>
          <p v-else class="mt-2 text-sm text-zinc-200" data-testid="switched">Done. The app uses <span class="mono break-all">{{ app.image }}</span>. <RouterLink :to="`/apps/${app.id}`" class="link">See how it's doing</RouterLink>.</p>
        </li>

        <li class="sec sec-pad">
          <h2 class="section-title pt-2">5. Afterwards</h2>
          <p class="mt-2 text-sm text-zinc-200">Turn on the health check, so a new version gets visitors only once it answers.</p>
          <p v-if="app.health_check_enabled" class="mt-1 text-sm text-zinc-200">Done. It asks for <span class="mono">{{ app.health_check_path }}</span>.</p>
          <template v-else>
            <button type="button" class="btn-secondary btn-sm mt-2" :disabled="locked || info.on_runtime || busy === 'health'" @click="turnOn">{{ busy === 'health' ? 'Saving…' : `Turn on with ${healthPath}` }}</button>
            <p v-if="info.on_runtime" class="help">Comes after step 4: Kaisen's version installs its packages when it starts, which can take longer than the check allows.</p>
            <p v-if="error.health" role="alert" class="field-error">{{ error.health }}</p>
          </template>
          <p class="mt-3 text-sm text-zinc-200">
            For a deployment after each push, <RouterLink :to="`/apps/${app.id}/edit#deploy-hook`" class="link">create a deploy hook</RouterLink> and save its token as the repository secret <span class="mono">PICOPAAS_DEPLOY_TOKEN</span>.
          </p>
        </li>
      </ol>
    </template>
  </main>
</template>
