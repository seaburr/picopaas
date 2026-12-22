<script setup lang="ts">
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { useProjectTitle } from '../composables/projectTitle'
import IconButton from '../components/IconButton.vue'
import KaisenMemberLimits from '../components/KaisenMemberLimits.vue'
import KaisenKeyHelp from '../components/KaisenKeyHelp.vue'
import PasswordField from '../components/PasswordField.vue'
import PreviewBadge from '../components/PreviewBadge.vue'
import { ApiError } from '../api/client'
import { getKaisenSettings, getKaisenSpend, saveKaisenSettings, testKaisen } from '../api/kaisen'
import { relTime } from '../composables/appUi'
import { fmtUsd } from '../composables/kaisen'
import { useKaisenStore } from '../stores/kaisen'
import { useProjectsStore } from '../stores/projects'
import { projectKaisen, projectLabel } from '../utils/paths'
import { useToastStore } from '../stores/toast'
import SuspendedBanner from '../components/SuspendedBanner.vue'
import { useProjectSuspension } from '../composables/projectSuspension'
import type { KaisenSettings, KaisenSettingsPayload } from '../types'

const props = defineProps<{ pid: string }>()
const projects = useProjectsStore()
const store = useKaisenStore()
const toast = useToastStore()

const s = ref<KaisenSettings | null>(null)
const monthUsd = ref<number | null>(null)
const loading = ref(true)
const error = ref('')
const saveError = ref('')
const saving = ref(false)
const fieldErr = reactive<Record<string, string>>({})
const testing = ref<'' | 'anthropic'>('')
const testResult = ref<{ ok: boolean; message: string } | null>(null)

const form = reactive({
  anthropic_key: '',
  clear_anthropic_key: false,
  model: '',
  effort: '',
  reviewer: false,
  reviewer_model: '',
  package_steward: true,
  plan_first: false,
  cap_run: 0,
  cap_day: 0,
  cap_build: 0,
  github_token: '',
  clear_github_token: false,
  web_access: false,
  web_domains: '',
  instructions: '',
})

const pid = computed(() => Number(props.pid))
const { project: curProject, suspended: projSuspended } = useProjectSuspension(() => pid.value)
const projName = computed(() => projectLabel(curProject.value))
useProjectTitle('Kaisen settings', projName)
const insMax = computed(() => s.value?.instructions_max ?? 0)
const insBy = computed(() => (s.value?.instructions_updated_at ? `Last edited ${s.value.instructions_updated_by ? `by ${s.value.instructions_updated_by} ` : ''}${relTime(s.value.instructions_updated_at)}.` : ''))
const readOnly = computed(() => (!!s.value && !s.value.can_edit) || projSuspended.value)

function fill(v: KaisenSettings) {
  s.value = v
  Object.assign(form, {
    anthropic_key: '', clear_anthropic_key: false, github_token: '', clear_github_token: false,
    model: v.model, effort: v.effort, reviewer: v.reviewer === 'on', reviewer_model: v.reviewer_model || v.reviewer_default_model || v.model, package_steward: v.package_steward !== 'off', plan_first: v.plan_first === true, cap_run: v.cap_run, cap_day: v.cap_day, cap_build: v.cap_build,
    web_access: v.web_access, web_domains: (v.web_allowed_domains ?? []).join('\n'), instructions: v.instructions ?? '',
  })
}
const snapshot = () => JSON.stringify(form)
const clean = ref('')
const dirty = computed(() => snapshot() !== clean.value)

async function load() {
  loading.value = true
  error.value = ''
  testResult.value = null
  try {
    if (!projects.loaded) await projects.load()
    if (!pid.value) throw new ApiError('No project selected.', 0)
    const v = await getKaisenSettings(pid.value)
    fill(v)
    store.settings = v
    clean.value = snapshot()
    try {
      monthUsd.value = (await getKaisenSpend(pid.value)).last30_usd
    } catch {
      monthUsd.value = null
    }
  } catch (e) {
    error.value = e instanceof ApiError ? e.message : "Couldn't load Kaisen settings."
  } finally {
    loading.value = false
  }
}
onMounted(load)
watch(() => props.pid, () => { if (projects.loaded) load() })

async function save() {
  if (!pid.value || readOnly.value) return
  saveError.value = ''
  for (const k of Object.keys(fieldErr)) delete fieldErr[k]
  const payload: KaisenSettingsPayload = {
    model: form.model, effort: form.effort,
    reviewer: form.reviewer ? 'on' : 'off', reviewer_model: form.reviewer_model,
    package_steward: form.package_steward ? 'on' : 'off',
    plan_first: form.plan_first,
    cap_run: Number(form.cap_run) || 0, cap_day: Number(form.cap_day) || 0, cap_build: Number(form.cap_build) || 0,
    web_access: form.web_access,
    web_allowed_domains: form.web_domains.split('\n').map((d) => d.trim()).filter(Boolean),
  }
  if (s.value?.instructions !== undefined) payload.instructions = form.instructions
  if (form.anthropic_key) payload.anthropic_key = form.anthropic_key
  if (form.clear_anthropic_key) payload.clear_anthropic_key = true
  if (form.github_token) payload.github_token = form.github_token
  if (form.clear_github_token) payload.clear_github_token = true
  saving.value = true
  try {
    const v = await saveKaisenSettings(pid.value, payload)
    fill(v)
    store.settings = v
    clean.value = snapshot()
    testResult.value = null
    toast.success('Kaisen settings saved.')
  } catch (e) {
    if (e instanceof ApiError) {
      Object.assign(fieldErr, e.fieldErrors)
      saveError.value = e.message
    } else saveError.value = "Couldn't save settings."
  } finally {
    saving.value = false
  }
}

async function test(which: 'anthropic') {
  if (!pid.value) return
  testing.value = which
  testResult.value = null
  try {
    testResult.value = await testKaisen(pid.value, which)
  } catch (e) {
    testResult.value = { ok: false, message: e instanceof ApiError ? e.message : 'The test could not run.' }
  } finally {
    testing.value = ''
  }
}
</script>

<template>
  <div>
    <main id="main" tabindex="-1" class="page-main">
      <SuspendedBanner :project="curProject" kaisen />
      <nav class="meta mb-2" aria-label="Breadcrumb">
        <RouterLink :to="`/projects/${props.pid}`" class="link">{{ projName || 'Project' }}</RouterLink><span aria-hidden="true"> / </span><RouterLink :to="projectKaisen(pid)" class="link">Kaisen</RouterLink><span aria-hidden="true"> / </span>Settings
      </nav>
      <div class="mb-3 flex flex-wrap items-baseline gap-x-3 gap-y-1">
        <h1 class="page-title">Kaisen settings<template v-if="projName"> in {{ projName }}</template></h1><PreviewBadge />
      </div>

      <div v-if="error" role="alert" class="alert-error flex flex-wrap items-center justify-between gap-2">
        <span>{{ error }}</span>
        <IconButton label="Retry" @click="load" />
      </div>

      <div v-else-if="loading || !s" class="grid gap-x-8 gap-y-4 lg:grid-cols-2 2xl:grid-cols-3" aria-busy="true" aria-label="Loading settings">
        <div class="sec sec-pad h-32 animate-pulse" />
        <div class="sec sec-pad h-24 animate-pulse" />
      </div>

      <form v-else class="grid gap-x-8 gap-y-4 lg:grid-cols-2 lg:items-start 2xl:grid-cols-3 [&_.input]:max-w-xl [&_.field-wrap]:max-w-xl" novalidate @submit.prevent="save">
        <p class="help col-span-full">Applies to every build in {{ projName }}. You are {{ s.can_edit ? 'an owner' : 'a member' }}. Everyone who can run builds here spends from this key.</p>
        <p v-if="readOnly && !projSuspended" class="alert-info col-span-full" role="status">Only project owners can change these settings. <template v-if="!s.anthropic_key.set">Kaisen isn't set up in {{ projName }} yet: ask an owner to add an Anthropic API key.</template></p>

        <section class="sec sec-pad space-y-3" aria-labelledby="ks-anthropic">
          <h2 id="ks-anthropic" class="section-title">Anthropic</h2>
          <template v-if="readOnly">
            <p class="text-sm text-zinc-200">API key: {{ s.anthropic_key.set ? 'Set' : 'Not set' }}</p>
          </template>
          <template v-else>
            <PasswordField v-model="form.anthropic_key" label="API key" autocomplete="off" :required="false" :invalid="!!fieldErr.anthropic_key" :help="s.anthropic_key.set ? `Saved, ends in ...${s.anthropic_key.last4 ?? ''}. Leave blank to keep the saved key.` : 'Not set'" />
            <p v-if="fieldErr.anthropic_key" class="field-error" role="alert">{{ fieldErr.anthropic_key }}</p>
            <label v-if="s.anthropic_key.set" class="flex items-center gap-2 text-sm text-zinc-200"><input v-model="form.clear_anthropic_key" type="checkbox" class="check" /> Clear stored key</label>
          </template>
          <div class="flex flex-wrap items-center gap-x-3 gap-y-1">
            <button type="button" class="btn-secondary" :disabled="testing !== '' || dirty" @click="test('anthropic')">{{ testing === 'anthropic' ? 'Testing…' : 'Test Anthropic' }}</button>
            <span v-if="dirty" class="help mt-0">Save first, then test.</span>
          </div>
          <div role="status">
            <p v-if="testResult" :class="testResult.ok ? 'alert-success' : 'alert-error'">{{ testResult.message }}</p>
          </div>
          <div class="grid gap-3 sm:grid-cols-2">
            <div>
              <label for="ks-model" class="label">Model</label>
              <select id="ks-model" v-model="form.model" class="input" :disabled="readOnly"><option v-for="m in s.models" :key="m" :value="m">{{ m }}</option></select>
            </div>
            <div>
              <label for="ks-effort" class="label">Effort</label>
              <select id="ks-effort" v-model="form.effort" class="input" :disabled="readOnly"><option v-for="m in s.efforts" :key="m" :value="m">{{ m }}</option></select>
            </div>
          </div>
          <KaisenKeyHelp kind="anthropic" />
        </section>

        <section class="sec sec-pad space-y-3" aria-labelledby="ks-reviewer">
          <h2 id="ks-reviewer" class="section-title">Reviewer</h2>
          <p class="help">Adds a second, cheaper model pass after each run, then at most one automatic fix round. Usually adds a few cents per run.</p>
          <label class="flex items-center gap-2 text-sm text-zinc-200"><input v-model="form.reviewer" type="checkbox" class="check" :disabled="readOnly" /> Review each run<span v-if="readOnly" class="meta">({{ s.reviewer === 'on' ? 'on' : 'off' }})</span></label>
          <div>
            <label for="ks-reviewer-model" class="label">Reviewer model</label>
            <select id="ks-reviewer-model" v-model="form.reviewer_model" class="input" :disabled="readOnly" :aria-invalid="!!fieldErr.reviewer_model"><option v-for="m in s.models" :key="m" :value="m">{{ m }}</option></select>
            <p v-if="fieldErr.reviewer_model" class="field-error" role="alert">{{ fieldErr.reviewer_model }}</p>
          </div>
        </section>

        <section class="sec sec-pad space-y-3" aria-labelledby="ks-steward">
          <h2 id="ks-steward" class="section-title">Package steward</h2>
          <p class="help">Checks that packages are on the latest stable versions at the end of each run and has the builder upgrade them. Uses a small amount of your model budget. Skipped when an app has no packages.</p>
          <label class="flex items-center gap-2 text-sm text-zinc-200"><input v-model="form.package_steward" type="checkbox" class="check" :disabled="readOnly" /> Check packages after each run<span v-if="readOnly" class="meta">({{ s.package_steward === 'off' ? 'off' : 'on' }})</span></label>
        </section>

        <section class="sec sec-pad space-y-3" aria-labelledby="ks-plan">
          <h2 id="ks-plan" class="section-title">Plan first</h2>
          <p class="help">The default for new builds in this project. Kaisen writes a plan and waits for your go before it builds. Adds one model turn. Each build can override it on New build.</p>
          <label class="flex items-center gap-2 text-sm text-zinc-200"><input v-model="form.plan_first" type="checkbox" class="check" :disabled="readOnly" /> Confirm the plan first<span v-if="readOnly" class="meta">({{ s.plan_first ? 'on' : 'off' }})</span></label>
        </section>

        <section class="sec sec-pad" aria-labelledby="ks-caps">
          <h2 id="ks-caps" class="section-title mb-1">Spend limits (USD)</h2>
          <p class="help mb-2">A run stops at the per-run limit. Per day counts all builds in this project and resets at 00:00 UTC. A limit of 0 blocks new runs.</p>
          <div class="grid gap-3 sm:grid-cols-3">
            <div><label for="ks-cap-run" class="label">Per run</label><input id="ks-cap-run" v-model.number="form.cap_run" type="number" step="0.01" min="0" class="input" :disabled="readOnly" /></div>
            <div><label for="ks-cap-day" class="label">Per day</label><input id="ks-cap-day" v-model.number="form.cap_day" type="number" step="0.01" min="0" class="input" :disabled="readOnly" /></div>
            <div><label for="ks-cap-build" class="label">Per build</label><input id="ks-cap-build" v-model.number="form.cap_build" type="number" step="0.01" min="0" class="input" :disabled="readOnly" /></div>
          </div>
          <p v-if="monthUsd !== null" class="meta mt-2">Last 30 days: <span class="mono">{{ fmtUsd(monthUsd) }}</span></p>
        </section>

        <KaisenMemberLimits v-if="pid" :project-id="pid" />

        <section v-if="s.instructions !== undefined" class="sec sec-pad space-y-3" aria-labelledby="ks-instr">
          <h2 id="ks-instr" class="section-title">Project instructions</h2>
          <p class="help">Applied to every build in this project, after the platform rules. They can't override those rules. Never put secrets here.</p>
          <div>
            <label for="ks-instructions" class="label">Instructions</label>
            <textarea id="ks-instructions" v-model="form.instructions" class="input" rows="6" :maxlength="insMax || undefined" :disabled="readOnly" :aria-invalid="!!fieldErr.instructions" aria-describedby="ks-instr-meta" />
            <p v-if="fieldErr.instructions" class="field-error whitespace-pre-wrap" role="alert">{{ fieldErr.instructions }}</p>
            <p id="ks-instr-meta" class="meta mt-1 flex flex-wrap gap-x-3"><span v-if="insMax" class="mono" :class="form.instructions.length >= insMax ? 'text-danger-light' : ''">{{ form.instructions.length }} / {{ insMax }}</span><span v-if="insBy">{{ insBy }}</span></p>
          </div>
        </section>

        <section class="sec sec-pad space-y-3" aria-labelledby="ks-web">
          <h2 id="ks-web" class="section-title">Web access</h2>
          <p class="help">Lets the builder search the web and read pages, for example to check a library's docs. Web content is untrusted: a page can contain text that tries to steer the builder. The allow-list limits which sites it can read.</p>
          <label class="flex items-center gap-2 text-sm text-zinc-200"><input v-model="form.web_access" type="checkbox" class="check" :disabled="readOnly || s.web_project_enabled === false" /> Allow web access<span v-if="readOnly" class="meta">({{ s.web_access ? 'on' : 'off' }})</span></label>
          <div>
            <label for="ks-web-domains" class="label">Allowed sites</label>
            <textarea id="ks-web-domains" v-model="form.web_domains" class="input mono" rows="4" :disabled="readOnly" :aria-invalid="!!fieldErr.web_allowed_domains" placeholder="docs.python.org&#10;github.com/owner" />
            <p class="help">One domain per line, no https://, a path is optional. Leave empty to allow any site. Up to {{ s.web_domains_max }}.</p>
            <p v-if="fieldErr.web_allowed_domains" class="field-error" role="alert">{{ fieldErr.web_allowed_domains }}</p>
          </div>
          <p v-if="s.web_project_enabled === false" class="alert-info" role="status">{{ s.web_disabled_reason || "Web search isn't enabled for this project." }} Ask a platform admin to turn it on.</p>
          <p v-if="s.web_note && s.web_project_enabled !== false" class="text-sm text-zinc-300" role="status">{{ s.web_note }}</p>
          <p class="help">Each web search costs {{ fmtUsd(s.web_search_usd) }} plus tokens.</p>
        </section>

        <section class="sec sec-pad space-y-3" aria-labelledby="ks-output">
          <h2 id="ks-output" class="section-title">GitHub</h2>
          <p class="help">A GitHub token every build in this project can use. Each build picks its own repository; it can use this token or its own. Anyone who can run builds here can push with it to any repository it can write, so use a fine-grained token limited to the repositories you mean.</p>
          <p v-if="readOnly" class="text-sm text-zinc-200">Access token: {{ s.github_token.set ? 'Set' : 'Not set' }}</p>
          <template v-else>
            <PasswordField v-model="form.github_token" label="Access token" autocomplete="off" :required="false" :invalid="!!fieldErr.github_token" :help="s.github_token.set ? `Saved, ends in ...${s.github_token.last4 ?? ''}. Leave blank to keep the saved token.` : 'Not set'" />
            <p v-if="fieldErr.github_token" class="field-error" role="alert">{{ fieldErr.github_token }}</p>
            <label v-if="s.github_token.set" class="flex items-center gap-2 text-sm text-zinc-200"><input v-model="form.clear_github_token" type="checkbox" class="check" /> Clear stored token</label>
            <KaisenKeyHelp kind="github" :open="!s.github_token.set" />
            <p class="help">To check the token, open a build and press Test in its Output section.</p>
          </template>
        </section>

        <div v-if="saveError" role="alert" class="alert-error whitespace-pre-wrap col-span-full">{{ saveError }}</div>
        <div class="flex flex-col gap-2 sm:flex-row sm:items-center sm:justify-between col-span-full">
          <button v-if="!readOnly" type="submit" class="btn-primary" :disabled="saving">{{ saving ? 'Saving…' : 'Save settings' }}</button>
        </div>
      </form>
    </main>
  </div>
</template>
