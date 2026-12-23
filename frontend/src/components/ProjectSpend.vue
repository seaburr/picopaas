<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import IconButton from './IconButton.vue'
import TableSkeleton from './TableSkeleton.vue'
import { ApiError } from '../api/client'
import { getProjectSpend } from '../api/kaisen'
import { fmtUsd } from '../composables/kaisen'
import { relTime } from '../composables/appUi'
import type { ProjectSpend, SpendWindow } from '../types'

// Kaisen spend on the project page: totals, the chosen window's breakdown by build and app, a 30-day bar chart.
const props = defineProps<{ projectId: number }>()
const WINDOWS: SpendWindow[] = ['1d', '7d', '30d']
const win = ref<SpendWindow>('7d')
const data = ref<ProjectSpend | null>(null)
const loading = ref(true)
const error = ref('')

async function load() {
  loading.value = true
  error.value = ''
  try {
    data.value = await getProjectSpend(props.projectId, win.value)
  } catch (e) {
    error.value = e instanceof ApiError ? e.message : "Couldn't load spend."
  } finally {
    loading.value = false
  }
}
onMounted(load)
watch(() => [props.projectId, win.value], load)

// A spend figure of exactly 0 reads "$0.00"; fmtUsd keeps sub-cent amounts visible.
const empty = computed(() => !!data.value && data.value.totals['30d'] <= 0)
const hasProjectLevel = computed(() => !!data.value && data.value.project_level.usd > 0)

const W = 300
const H = 56
const chart = computed(() => {
  const d = data.value?.daily ?? []
  const max = Math.max(...d.map((x) => x.usd), 0.01)
  const slot = W / Math.max(d.length, 1)
  return d.map((x, i) => {
    const h = x.usd > 0 ? Math.max((x.usd / max) * H, 1) : 0
    return { ...x, x: i * slot + slot * 0.15, w: slot * 0.7, y: H - h, h }
  })
})
const peak = computed(() => Math.max(...(data.value?.daily ?? []).map((x) => x.usd), 0))
const chartLabel = computed(() => {
  const d = data.value?.daily ?? []
  if (!d.length) return 'Daily spend'
  return `Daily spend, ${d[0].date} to ${d[d.length - 1].date}: ${fmtUsd(data.value!.totals['30d'])} in total`
})
</script>

<template>
  <section class="sec pt-4" aria-labelledby="h-spend" data-testid="project-spend">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <h2 id="h-spend" class="section-title">Spend</h2>
      <div role="radiogroup" aria-label="Spend window" class="inline-flex overflow-hidden rounded-md border border-pico-border text-xs">
        <label
          v-for="w in WINDOWS" :key="w"
          :class="['cursor-pointer px-2.5 py-1 focus-within:outline focus-within:outline-2 focus-within:-outline-offset-2 focus-within:outline-zinc-300 max-md:min-h-[36px] max-md:leading-[28px]', win === w ? 'bg-pico-card text-white' : 'text-zinc-400 hover:text-zinc-200']"
        >
          <input v-model="win" type="radio" class="sr-only" name="spend-window" :value="w" />{{ w }}
        </label>
      </div>
    </div>

    <TableSkeleton v-if="loading && !data" label="Loading spend" :rows="3" :cols="4" />
    <div v-else-if="error" role="alert" class="alert-error mt-2 flex flex-wrap items-center justify-between gap-2">
      <span>{{ error }}</span>
      <IconButton text="Retry" label="Retry loading spend" @click="load" />
    </div>
    <template v-else-if="data">
      <dl class="mt-2 flex flex-wrap gap-x-8 gap-y-1">
        <div v-for="w in WINDOWS" :key="w">
          <dt class="meta">Last {{ w }}</dt>
          <dd class="mono text-base text-white" :data-testid="`spend-total-${w}`">{{ fmtUsd(data.totals[w]) }}</dd>
        </div>
      </dl>

      <p v-if="empty" class="meta mt-3">No Kaisen spend in the last 30 days.</p>
      <template v-else>
        <figure class="mt-3 max-w-3xl">
          <svg :viewBox="`0 0 ${W} ${H}`" preserveAspectRatio="none" class="h-14 w-full text-zinc-500" role="img" :aria-label="chartLabel">
            <line x1="0" :x2="W" :y1="H - 0.5" :y2="H - 0.5" stroke="var(--line)" stroke-width="1" vector-effect="non-scaling-stroke" />
            <rect v-for="b in chart" :key="b.date" :x="b.x" :y="b.y" :width="b.w" :height="b.h" fill="currentColor" rx="1">
              <title>{{ b.date }}: {{ fmtUsd(b.usd) }}</title>
            </rect>
          </svg>
          <figcaption class="meta flex justify-between"><span>{{ data.daily[0]?.date }}</span><span>Daily, tallest bar <span class="mono">{{ fmtUsd(peak) }}</span></span><span>{{ data.daily[data.daily.length - 1]?.date }}</span></figcaption>
          <table class="sr-only">
            <caption>Daily spend, last 30 days</caption>
            <thead><tr><th scope="col">Date</th><th scope="col">Spend</th></tr></thead>
            <tbody><tr v-for="d in data.daily" :key="d.date"><td>{{ d.date }}</td><td>{{ fmtUsd(d.usd) }}</td></tr></tbody>
          </table>
        </figure>

        <h3 class="mt-4 text-sm font-medium text-white">By build, last {{ data.window }}</h3>
        <p v-if="data.builds.length === 0 && !hasProjectLevel" class="meta mt-1">No spend in the last {{ data.window }}.</p>
        <div v-else class="overflow-x-auto">
          <table class="tbl mt-1">
            <thead>
              <tr>
                <th scope="col">Build</th>
                <th scope="col">App</th>
                <th scope="col" class="text-right">Runs</th>
                <th scope="col">Last run</th>
                <th scope="col" class="text-right">Spend</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="b in data.builds" :key="b.build_id">
                <td class="max-w-[16rem] break-words">
                  <span v-if="b.build_deleted" class="text-zinc-300">{{ b.build_title }} <span class="meta">(deleted)</span></span>
                  <RouterLink v-else :to="`/kaisen/${b.build_id}`" class="link">{{ b.build_title }}</RouterLink>
                </td>
                <td class="max-w-[12rem] break-words">
                  <RouterLink v-if="b.app_id" :to="`/apps/${b.app_id}`" class="link">{{ b.app_name ?? `App ${b.app_id}` }}</RouterLink>
                  <span v-else class="meta">—</span>
                </td>
                <td class="mono text-right">{{ b.runs }}</td>
                <td class="meta whitespace-nowrap">{{ b.last_run_at ? relTime(b.last_run_at) : '—' }}</td>
                <td class="mono text-right">{{ fmtUsd(b.usd) }}</td>
              </tr>
              <tr v-if="hasProjectLevel">
                <td colspan="2" class="text-zinc-300">Not tied to a build (Improve brief)</td>
                <td class="mono text-right">{{ data.project_level.calls }}</td>
                <td class="meta whitespace-nowrap">{{ data.project_level.last_at ? relTime(data.project_level.last_at) : '—' }}</td>
                <td class="mono text-right">{{ fmtUsd(data.project_level.usd) }}</td>
              </tr>
            </tbody>
          </table>
        </div>

        <h3 class="mt-4 text-sm font-medium text-white">
          By member, last {{ data.window }}<span v-if="data.members_scope === 'self'" class="meta font-normal"> · Only your own spend</span>
        </h3>
        <p v-if="data.members.length === 0" class="meta mt-1">No member spend in the last {{ data.window }}.</p>
        <div v-else class="overflow-x-auto">
          <table class="tbl mt-1">
            <thead>
              <tr><th scope="col">Member</th><th scope="col" class="text-right">Spend</th></tr>
            </thead>
            <tbody>
              <tr v-for="m in data.members" :key="m.user_id">
                <td class="max-w-[20rem] break-all text-white" :title="m.email">{{ m.email }}</td>
                <td class="mono text-right">{{ fmtUsd(m.usd) }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </template>
    </template>
  </section>
</template>
