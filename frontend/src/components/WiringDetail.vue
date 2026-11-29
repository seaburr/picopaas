<script setup lang="ts">
import { computed } from 'vue'
import { formatBytes, stamp } from '../utils/format'
import { relTime, fullTime, dbEngineLabel } from '../composables/appUi'
import WiringMeter from './WiringMeter.vue'
import type { WiringApp, WiringNode } from '../types'

// Telemetry for one wiring node (node = null: the app itself). Used by the hover popover, the details panel and the list.
const props = defineProps<{ app: WiringApp; node: WiringNode | null; via?: string; now: number }>()

const d = computed(() => (props.node?.detail ?? {}) as Record<string, unknown>)
const num = (k: string) => (typeof d.value[k] === 'number' ? (d.value[k] as number) : null)
const str = (k: string) => (typeof d.value[k] === 'string' && d.value[k] ? (d.value[k] as string) : null)
const when = (iso: string | null | undefined) => (iso ? relTime(iso, props.now) : 'never')

const cpuPct = computed(() => (props.app.latest_cpu_m != null && props.app.cpu_m_limit ? (props.app.latest_cpu_m / props.app.cpu_m_limit) * 100 : 0))
const memPct = computed(() => (props.app.latest_memory_mb != null && props.app.memory_mb_limit ? (props.app.latest_memory_mb / props.app.memory_mb_limit) * 100 : 0))

function line(vals: number[], max: number): string {
  if (vals.length < 2) return ''
  const w = 120
  const h = 24
  const top = Math.max(max, ...vals, 1)
  return vals.map((v, i) => `${((i / (vals.length - 1)) * w).toFixed(1)},${(h - 1 - (Math.min(v, top) / top) * (h - 2)).toFixed(1)}`).join(' ')
}
const cpuLine = computed(() => line(props.app.series.map((p) => p.cpu_m), props.app.cpu_m_limit))
const memLine = computed(() => line(props.app.series.map((p) => p.memory_mb), props.app.memory_mb_limit))
const kinds = computed(() => Object.entries((d.value.kinds ?? {}) as Record<string, { last_backup_at?: string | null; last_status?: string | null }>))
const KIND = (k: string) => (k === 'db' ? 'Database' : k === 'bucket' ? 'Blob storage' : k === 'volume' ? 'Volume' : k)
const pctText = (u: number | null, c: number | null) => (u != null && c ? ` · ${Math.round((u / c) * 100)}%` : '')
</script>

<template>
  <div class="min-w-0 space-y-1.5 text-sm">
    <template v-if="!node">
      <p class="font-medium text-white">{{ app.name }} <span class="meta">health {{ app.health }}</span></p>
      <dl class="grid grid-cols-[auto_1fr] gap-x-3 gap-y-0.5 text-xs">
        <dt class="text-zinc-400">Image</dt><dd class="mono break-all">{{ app.image }}</dd>
        <dt class="text-zinc-400">Replicas</dt><dd class="mono">{{ app.replicas }}</dd>
        <dt class="text-zinc-400">Restarts</dt><dd class="mono">{{ app.restarts }}</dd>
        <dt class="text-zinc-400">Last deploy</dt><dd :title="app.last_deploy_at ? fullTime(app.last_deploy_at) : undefined">{{ when(app.last_deploy_at) }}</dd>
      </dl>
      <div>
        <div class="flex justify-between gap-2 text-xs"><span class="text-zinc-400">CPU</span><span class="mono">{{ app.latest_cpu_m ?? '–' }} / {{ app.cpu_m_limit }} m</span></div>
        <WiringMeter :used="app.latest_cpu_m" :cap="app.cpu_m_limit" />
        <svg v-if="cpuLine" viewBox="0 0 120 24" class="mt-1 h-6 w-full" preserveAspectRatio="none" role="img" :aria-label="`CPU, last ${app.series.length} samples`"><polyline :points="cpuLine" fill="none" stroke="var(--fg)" stroke-width="1.2" vector-effect="non-scaling-stroke" /></svg>
        <span class="sr-only">{{ Math.round(cpuPct) }}% of the CPU limit</span>
      </div>
      <div>
        <div class="flex justify-between gap-2 text-xs"><span class="text-zinc-400">Memory</span><span class="mono">{{ app.latest_memory_mb ?? '–' }} / {{ app.memory_mb_limit }} MB</span></div>
        <WiringMeter :used="app.latest_memory_mb" :cap="app.memory_mb_limit" />
        <svg v-if="memLine" viewBox="0 0 120 24" class="mt-1 h-6 w-full" preserveAspectRatio="none" role="img" :aria-label="`Memory, last ${app.series.length} samples`"><polyline :points="memLine" fill="none" stroke="var(--fg)" stroke-width="1.2" vector-effect="non-scaling-stroke" /></svg>
        <span class="sr-only">{{ Math.round(memPct) }}% of the memory limit</span>
      </div>
      <p class="meta">Per pod limits. <template v-if="!app.series.length">No samples yet.</template></p>
    </template>

    <template v-else-if="node.kind === 'db'">
      <p class="font-medium text-white">{{ node.label }} <span class="meta">{{ dbEngineLabel(str('engine')) }} · {{ node.status }}</span></p>
      <div class="mono text-xs">{{ formatBytes(num('used_bytes') ?? 0) }} / {{ formatBytes(num('cap_bytes') ?? 0) }}{{ pctText(num('used_bytes'), num('cap_bytes')) }}</div>
      <WiringMeter :used="num('used_bytes')" :cap="num('cap_bytes')" :over="d.over_quota === true" />
      <p v-if="d.over_quota === true" class="text-xs" style="color: var(--err)">Over quota.</p>
    </template>

    <template v-else-if="node.kind === 'bucket'">
      <p class="font-medium text-white">{{ node.label }} <span class="meta">{{ node.status }}</span></p>
      <div class="mono text-xs">{{ formatBytes(num('used_bytes') ?? 0) }} / {{ formatBytes(num('cap_bytes') ?? 0) }}{{ pctText(num('used_bytes'), num('cap_bytes')) }}</div>
      <WiringMeter :used="num('used_bytes')" :cap="num('cap_bytes')" :over="d.over_quota === true" />
      <p v-if="d.over_quota === true" class="text-xs" style="color: var(--err)">Over quota.</p>
    </template>

    <template v-else-if="node.kind === 'volume'">
      <p class="font-medium text-white">{{ node.label }} <span class="meta">{{ str('phase') ?? node.status }}</span></p>
      <div class="mono text-xs">{{ formatBytes(num('used_bytes') ?? 0) }} / {{ formatBytes(num('cap_bytes') ?? 0) }}{{ pctText(num('used_bytes'), num('cap_bytes')) }}</div>
      <WiringMeter :used="num('used_bytes')" :cap="num('cap_bytes')" :over="node.status === 'over_quota'" />
      <p class="text-xs"><span class="text-zinc-400">Mount</span> <span class="mono break-all">{{ str('mount_path') ?? '–' }}</span><template v-if="num('size_gi') != null"> · <span class="mono">{{ num('size_gi') }} GiB</span></template></p>
    </template>

    <template v-else-if="node.kind === 'backups'">
      <p class="font-medium text-white">{{ node.label }} <span class="meta">{{ node.status }}</span></p>
      <dl class="grid grid-cols-[auto_1fr] gap-x-3 gap-y-0.5 text-xs">
        <dt class="text-zinc-400">Schedule</dt><dd>{{ d.admin_disabled === true ? 'locked by the administrator' : d.enabled === false ? 'off' : (str('schedule') ?? 'off') }}</dd>
        <dt class="text-zinc-400">Last success</dt><dd :title="str('last_success_at') ? fullTime(str('last_success_at')!) : undefined">{{ when(str('last_success_at')) }}</dd>
        <dt class="text-zinc-400">Next run</dt><dd :title="str('next_backup_at') ? fullTime(str('next_backup_at')!) : undefined">{{ str('next_backup_at') ? relTime(str('next_backup_at')!, now) : '–' }}</dd>
        <template v-for="[k, v] in kinds" :key="k"><dt class="text-zinc-400">{{ KIND(k) }}</dt><dd>{{ v.last_status ?? 'none yet' }}<template v-if="v.last_backup_at"> · {{ stamp(v.last_backup_at) }}</template></dd></template>
      </dl>
      <div class="mono text-xs">{{ formatBytes(num('used_bytes') ?? 0) }} / {{ formatBytes(num('cap_bytes') ?? 0) }}{{ pctText(num('used_bytes'), num('cap_bytes')) }}</div>
      <WiringMeter :used="num('used_bytes')" :cap="num('cap_bytes')" />
    </template>

    <template v-else-if="node.kind === 'domain'">
      <p class="font-medium text-white mono break-all">{{ str('host') ?? node.label }}</p>
      <dl class="grid grid-cols-[auto_1fr] gap-x-3 gap-y-0.5 text-xs">
        <dt class="text-zinc-400">Status</dt><dd>{{ node.status }}</dd>
        <template v-if="d.platform === true"><dt class="text-zinc-400">Type</dt><dd>platform address</dd></template>
        <template v-if="str('verified_at')"><dt class="text-zinc-400">Verified</dt><dd :title="fullTime(str('verified_at')!)">{{ relTime(str('verified_at')!, now) }}</dd></template>
      </dl>
      <p v-if="str('error')" class="wrap-break-word text-xs" style="color: var(--err)">{{ str('error') }}</p>
    </template>

    <template v-else>
      <p class="font-medium text-white">{{ node.label }} <span class="meta">{{ node.status }}</span></p>
      <dl class="grid grid-cols-[auto_1fr] gap-x-3 gap-y-0.5 text-xs">
        <dt v-if="str('url')" class="text-zinc-400">URL</dt><dd v-if="str('url')" class="mono break-all">{{ str('url') }}</dd>
        <dt v-if="via" class="text-zinc-400">Linked by</dt><dd v-if="via" class="mono break-all">{{ via }}</dd>
      </dl>
    </template>
  </div>
</template>
