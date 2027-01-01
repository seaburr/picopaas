<script setup lang="ts">
import { computed } from 'vue'
import { formatBytes, stamp } from '../utils/format'
import { relTime, fullTime, dbEngineLabel } from '../composables/appUi'
import { pctOf, statusText, toneOf } from '../composables/wiring'
import WiringMeter from './WiringMeter.vue'
import type { WiringApp, WiringNode } from '../types'

// Telemetry for one wiring node (node = null: the app itself). Used by the hover popover and the selection panel.
// The node in the diagram stays compact; this shows what it cannot: names, paths, last backup, env var names, DNS records.
const props = defineProps<{ app: WiringApp; node: WiringNode | null; via?: string; now: number }>()

const d = computed(() => (props.node?.detail ?? {}) as Record<string, unknown>)
const num = (k: string) => (typeof d.value[k] === 'number' ? (d.value[k] as number) : null)
const str = (k: string) => (typeof d.value[k] === 'string' && d.value[k] ? (d.value[k] as string) : null)
const names = computed(() => (Array.isArray(d.value.env_vars) ? (d.value.env_vars as string[]) : []))
const when = (iso: string | null | undefined) => (iso ? relTime(iso, props.now) : 'never')

const title = computed(() => (props.node ? props.node.label : props.app.name))
const status = computed(() => (props.node ? props.node.status : props.app.health))
const tone = computed(() => toneOf(status.value))
const usage = (u: number | null, c: number | null) => `${formatBytes(u ?? 0)} / ${formatBytes(c ?? 0)}${pctOf(u, c) != null ? ` · ${pctOf(u, c)}%` : ''}`
const lastBackup = computed(() => {
  if (!('last_backup_status' in d.value)) return null
  const at = str('last_backup_at')
  const st = str('last_backup_status')
  return at ? `${st ?? 'done'} · ${stamp(at)} (${relTime(at, props.now)})` : 'none yet'
})
const REF_DB = '${{ db.* }}'
const REF_STORAGE = '${{ storage.* }}'
const DOMAIN_TYPE: Record<string, string> = { default: 'Default address', platform: 'Platform address', custom: 'Custom domain' }

// App node: average per pod against the per-pod limit; each sparkline point is normalised by its own pod count.
const pods = computed(() => props.app.latest_pods || props.app.replicas || 1)
function line(pick: (p: WiringApp['series'][number]) => number, max: number): string {
  const vals = props.app.series.map((p) => pick(p) / Math.max(1, p.pods))
  if (vals.length < 2) return ''
  const w = 120
  const h = 24
  const top = Math.max(max, ...vals, 1)
  return vals.map((v, i) => `${((i / (vals.length - 1)) * w).toFixed(1)},${(h - 1 - (Math.min(v, top) / top) * (h - 2)).toFixed(1)}`).join(' ')
}
const cpuLine = computed(() => line((p) => p.cpu_m, props.app.cpu_m_limit))
const memLine = computed(() => line((p) => p.memory_mb, props.app.memory_mb_limit))
const cpuNow = computed(() => props.app.latest_cpu_m_per_pod ?? null)
const memNow = computed(() => props.app.latest_memory_mb_per_pod ?? null)
const kinds = computed(() => Object.entries((d.value.kinds ?? {}) as Record<string, { last_backup_at?: string | null; last_status?: string | null }>))
const KIND = (k: string) => (k === 'db' ? 'Database' : k === 'bucket' ? 'Blob storage' : k === 'volume' ? 'Volume' : k)
</script>

<template>
  <div class="min-w-0 text-sm">
    <div class="mb-2 flex items-baseline justify-between gap-3 border-b border-pico-border pb-1.5">
      <b class="min-w-0 break-all text-white" :class="node && (node.kind === 'domain' || node.kind === 'app') ? 'mono' : ''">{{ title }}</b>
      <span class="chip shrink-0" :class="`chip-${tone}`">{{ statusText(status) }}</span>
    </div>

    <dl v-if="!node" class="dl">
      <dt>Image</dt><dd class="mono break-all">{{ app.image }}</dd>
      <dt>Replicas</dt><dd class="mono">{{ app.replicas }}</dd>
      <dt>Restarts</dt><dd class="mono">{{ app.restarts }}</dd>
      <dt>Last deploy</dt><dd :title="app.last_deploy_at ? fullTime(app.last_deploy_at) : undefined">{{ when(app.last_deploy_at) }}</dd>
      <dt>CPU</dt>
      <dd>
        <span class="mono">{{ cpuNow ?? '–' }} / {{ app.cpu_m_limit }} m</span>
        <WiringMeter class="mt-1" :used="cpuNow" :cap="app.cpu_m_limit" />
        <svg v-if="cpuLine" viewBox="0 0 120 24" class="mt-1 h-6 w-full" preserveAspectRatio="none" role="img" :aria-label="`CPU per pod, last ${app.series.length} samples`"><polyline :points="cpuLine" fill="none" stroke="var(--fg)" stroke-width="1.2" vector-effect="non-scaling-stroke" /></svg>
      </dd>
      <dt>Memory</dt>
      <dd>
        <span class="mono">{{ memNow ?? '–' }} / {{ app.memory_mb_limit }} MB</span>
        <WiringMeter class="mt-1" :used="memNow" :cap="app.memory_mb_limit" />
        <svg v-if="memLine" viewBox="0 0 120 24" class="mt-1 h-6 w-full" preserveAspectRatio="none" role="img" :aria-label="`Memory per pod, last ${app.series.length} samples`"><polyline :points="memLine" fill="none" stroke="var(--fg)" stroke-width="1.2" vector-effect="non-scaling-stroke" /></svg>
      </dd>
    </dl>
    <p v-if="!node" class="meta mt-1.5">
      <template v-if="app.series.length">Average per pod across {{ pods }} running {{ pods === 1 ? 'pod' : 'pods' }}<template v-if="pods !== app.replicas"> ({{ app.replicas }} desired)</template>, against the per-pod limit.</template>
      <template v-else>No samples yet. Limits are per pod.</template>
    </p>

    <dl v-else-if="node.kind === 'db'" class="dl">
      <dt>Engine</dt><dd>{{ dbEngineLabel(str('engine')) }}</dd>
      <dt>Database</dt><dd class="mono break-all">{{ str('db_name') ?? '–' }}</dd>
      <dt>User</dt><dd class="mono break-all">{{ str('db_user') ?? '–' }}</dd>
      <dt>Usage</dt>
      <dd>
        <span class="mono">{{ usage(num('used_bytes'), num('cap_bytes')) }}</span>
        <WiringMeter class="mt-1" :used="num('used_bytes')" :cap="num('cap_bytes')" :over="d.over_quota === true" />
        <span v-if="d.over_quota === true" class="mt-0.5 block text-xs" style="color: var(--err)">Over quota.</span>
      </dd>
      <dt>Last backup</dt><dd>{{ lastBackup ?? 'not backed up' }}</dd>
      <dt>Env vars</dt><dd><span v-if="names.length" class="mono break-all">{{ names.join(', ') }}</span><span v-else class="text-zinc-400">none map a <span class="mono">{{ REF_DB }}</span> ref</span></dd>
    </dl>

    <dl v-else-if="node.kind === 'bucket'" class="dl">
      <dt>Bucket</dt><dd class="mono break-all">{{ str('bucket') ?? '–' }}</dd>
      <dt>Region</dt><dd class="mono">{{ str('region') ?? '–' }}</dd>
      <dt>Endpoint</dt><dd class="mono break-all">{{ str('endpoint') ?? '–' }}</dd>
      <dt>Usage</dt>
      <dd>
        <span class="mono">{{ usage(num('used_bytes'), num('cap_bytes')) }}</span>
        <WiringMeter class="mt-1" :used="num('used_bytes')" :cap="num('cap_bytes')" :over="d.over_quota === true" />
        <span v-if="d.over_quota === true" class="mt-0.5 block text-xs" style="color: var(--err)">Over quota.</span>
      </dd>
      <dt>Last backup</dt><dd>{{ lastBackup ?? 'not backed up' }}</dd>
      <dt>Env vars</dt><dd><span v-if="names.length" class="mono break-all">{{ names.join(', ') }}</span><span v-else class="text-zinc-400">none map a <span class="mono">{{ REF_STORAGE }}</span> ref</span></dd>
    </dl>

    <dl v-else-if="node.kind === 'volume'" class="dl">
      <dt>Mount path</dt><dd class="mono break-all">{{ str('mount_path') ?? '–' }}</dd>
      <dt>Size</dt><dd class="mono">{{ num('size_gi') ?? '–' }} GiB</dd>
      <dt>Phase</dt><dd>{{ statusText(str('phase') ?? node.status) }}</dd>
      <dt>Usage</dt>
      <dd>
        <span class="mono">{{ num('used_bytes') != null ? usage(num('used_bytes'), num('cap_bytes')) : 'not measured yet' }}</span>
        <WiringMeter v-if="num('used_bytes') != null" class="mt-1" :used="num('used_bytes')" :cap="num('cap_bytes')" :over="node.status === 'over_quota'" />
        <span v-if="str('used_at')" class="meta mt-0.5 block" :title="fullTime(str('used_at')!)">measured {{ relTime(str('used_at')!, now) }}</span>
      </dd>
      <dt>Last backup</dt><dd>{{ lastBackup ?? 'not backed up' }}</dd>
    </dl>

    <dl v-else-if="node.kind === 'backups'" class="dl">
      <dt>Schedule</dt><dd>{{ d.admin_disabled === true ? 'locked by the administrator' : d.enabled === false ? 'off' : (str('schedule') ?? 'off') }}</dd>
      <dt>Last success</dt><dd :title="str('last_success_at') ? fullTime(str('last_success_at')!) : undefined">{{ when(str('last_success_at')) }}</dd>
      <dt>Next run</dt><dd :title="str('next_backup_at') ? fullTime(str('next_backup_at')!) : undefined">{{ str('next_backup_at') ? relTime(str('next_backup_at')!, now) : '–' }}</dd>
      <template v-for="[k, v] in kinds" :key="k"><dt>{{ KIND(k) }}</dt><dd>{{ v.last_status ?? 'none yet' }}<template v-if="v.last_backup_at"> · {{ stamp(v.last_backup_at) }}</template></dd></template>
      <dt>Repository</dt>
      <dd>
        <span class="mono">{{ usage(num('used_bytes'), num('cap_bytes')) }}</span>
        <WiringMeter class="mt-1" :used="num('used_bytes')" :cap="num('cap_bytes')" />
      </dd>
    </dl>

    <template v-else-if="node.kind === 'domain'">
      <dl class="dl">
        <dt>Type</dt><dd>{{ DOMAIN_TYPE[str('type') ?? ''] ?? 'Address' }}</dd>
        <dt>Host</dt><dd class="mono break-all">{{ str('host') ?? node.label }}</dd>
        <template v-if="str('type') === 'custom' && node.status !== 'serving'">
          <dt>CNAME</dt><dd class="mono break-all">{{ str('cname_host') }} → {{ str('cname_target') }}</dd>
          <dt>TXT</dt><dd><span class="mono break-all">{{ str('txt_host') }}</span><span class="meta block">The value is under Custom domain in Settings.</span></dd>
        </template>
        <template v-if="str('verified_at')"><dt>Verified</dt><dd :title="fullTime(str('verified_at')!)">{{ relTime(str('verified_at')!, now) }}</dd></template>
        <template v-if="str('error')"><dt>Error</dt><dd class="wrap-break-word" style="color: var(--err)">{{ str('error') }}</dd></template>
      </dl>
    </template>

    <dl v-else-if="node.kind === 'service'" class="dl">
      <dt>Type</dt><dd class="mono">{{ str('type') ?? 'ClusterIP' }}</dd>
      <dt>Name</dt><dd class="mono break-all">{{ str('name') }} <span class="text-zinc-400">in</span> {{ str('namespace') }}</dd>
      <dt>Cluster DNS</dt><dd class="mono break-all">{{ str('dns') }}</dd>
      <dt>Port</dt><dd class="mono">{{ num('port') }} → {{ num('target_port') }}/TCP</dd>
      <dt>Balancing</dt><dd>{{ str('balancing') }}</dd>
      <dt>Replicas</dt><dd><span class="mono">{{ num('desired') }}</span> desired<template v-if="num('ready') != null">, <span class="mono">{{ num('ready') }}</span> running <span class="meta">({{ str('ready_source') }})</span></template><template v-else>, running count unknown until the first sample</template></dd>
    </dl>

    <dl v-else class="dl">
      <dt>Status</dt><dd>{{ statusText(node.status) }}</dd>
      <template v-if="str('url')"><dt>URL</dt><dd class="mono break-all">{{ str('url') }}</dd></template>
      <template v-if="via || str('env_var')"><dt>Linked by</dt><dd class="mono break-all">{{ via || str('env_var') }}</dd></template>
    </dl>
  </div>
</template>

<style scoped>
.dl { display: grid; grid-template-columns: 5.5rem minmax(0, 1fr); gap: 0.375rem 0.75rem; font-size: 0.78125rem; line-height: 1.35; }
.dl dt { color: var(--mut); }
.chip { padding: 0 6px; font-size: 0.6875rem; line-height: 1.5; border: 1px solid currentColor; border-radius: 4px; }
.chip-ok { color: var(--ok); }
.chip-warn { color: var(--warn); }
.chip-err { color: var(--err); }
.chip-off { color: var(--mut); }
</style>
