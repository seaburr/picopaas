<script setup lang="ts">
import { computed, onMounted, ref, useId, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import IconButton from './IconButton.vue'
import StatusBadge from './StatusBadge.vue'
import { abuseAppDetail, abuseSummary, acknowledgeAbuseApp, acknowledgeSecurityAlert, listAbuseApps } from '../api/admin'
import { ApiError } from '../api/client'
import { ALERT_SEVERITY } from '../composables/advice'
import { useToastStore } from '../stores/toast'
import { ago, formatBytes, stamp, stampTitle } from '../utils/format'
import type { AbuseAlert, AbuseApp, AbuseDetail, AbuseSummary, SecurityAlertSeverity } from '../types'

// Admin > Abuse: the app-level abuse alerts (image list, CPU pinned, proxy-like traffic, outbound scans) per app, with the
// evidence and the existing stop/acknowledge actions. Nothing here acts on its own. Suspend and unsuspend run in the
// parent (it owns the dialogs); `reload()` is called after they finish.
const emit = defineEmits<{
  open: [n: number]
  'suspend-app': [id: number, name: string]
  'unsuspend-app': [id: number, name: string]
  'suspend-user': [id: number]
  'unsuspend-user': [id: number]
}>()
const route = useRoute()
const router = useRouter()
const toast = useToastStore()
const uid = useId()

const KIND: Record<string, string> = {
  image_denylist: 'Image on proxy list', cpu_pinned: 'CPU pinned', proxy_traffic: 'Proxy-like traffic', high_throughput: 'High throughput',
  outbound_host_scan: 'Host scan', outbound_port_scan: 'Port scan', outbound_brute_force: 'Brute-force fan-out', outbound_blocked_ports: 'Blocked ports',
}
const SEV_RANK: Record<string, number> = { high: 3, medium: 2, low: 1 }
const kindName = (k: string) => KIND[k] ?? k
const num = (v: unknown) => (typeof v === 'number' ? v : Number(v ?? 0))
const ports = (v: unknown) => (Array.isArray(v) && v.length ? `, top ports ${v.join(', ')}` : '')

// Evidence as a sentence per kind (counts and ids only; the alert never holds addresses).
function evidenceText(a: AbuseAlert): string {
  const e = a.evidence ?? {}
  const win = e.window_minutes ? ` in ${num(e.window_minutes)} min` : e.window_hours ? ` over ${num(e.window_hours)} h` : ''
  switch (a.kind) {
    case 'outbound_host_scan': return `${num(e.distinct_destinations)} distinct hosts${win}, ${num(e.new_connections)} new connections${ports(e.top_ports)}`
    case 'outbound_port_scan': return `${num(e.distinct_ports)} distinct ports on ${num(e.distinct_destinations)} hosts${win}${ports(e.top_ports)}`
    case 'outbound_brute_force': return `up to ${num(e.brute_max_destinations)} hosts on login ports ${Array.isArray(e.brute_ports) ? e.brute_ports.join(', ') : ''}${win}`
    case 'outbound_blocked_ports': return `${num(e.dropped)} blocked connections${win}${ports(e.top_ports)}`
    case 'image_denylist': return `image matches ${String(e.match ?? 'the list')}`
    case 'cpu_pinned': return `${num(e.pinned_samples)} of ${num(e.samples)} samples at the CPU threshold, limit ${num(e.cpu_limit_m)}m${win}`
    case 'proxy_traffic':
    case 'high_throughput': return `${num(e.rx_mib)} MiB in, ${num(e.tx_mib)} MiB out${win}`
    default: return Object.entries(e).map(([k, v]) => `${k}: ${typeof v === 'object' ? JSON.stringify(v) : v}`).join(', ')
  }
}

const summary = ref<AbuseSummary | null>(null)
const rows = ref<AbuseApp[]>([])
const loading = ref(true)
const error = ref('')
const showAll = ref(false)
const sortBy = ref<'last_seen' | 'severity'>('last_seen')

const sorted = computed(() => {
  const r = [...rows.value]
  if (sortBy.value === 'severity') r.sort((a, b) => (SEV_RANK[b.max_severity ?? ''] ?? 0) - (SEV_RANK[a.max_severity ?? ''] ?? 0) || b.last_seen.localeCompare(a.last_seen))
  else r.sort((a, b) => b.last_seen.localeCompare(a.last_seen))
  return r
})
const kindCounts = computed(() => Object.entries(summary.value?.by_kind ?? {}).filter(([, v]) => v.total > 0))

async function loadList() {
  loading.value = true
  try {
    const [s, r] = await Promise.all([abuseSummary(), listAbuseApps(showAll.value ? 'all' : 'open')])
    summary.value = s
    rows.value = r
    emit('open', s.open)
    error.value = ''
  } catch (e) {
    error.value = e instanceof ApiError ? e.message : "Couldn't load abuse signals."
  } finally {
    loading.value = false
  }
}

// Detail: ?app=<id>, linkable.
const appId = computed(() => {
  const n = Number(route.query.app)
  return Number.isInteger(n) && n > 0 ? n : null
})
const detail = ref<AbuseDetail | null>(null)
const detailLoading = ref(false)
const detailError = ref('')
const busy = ref<number | 'all' | null>(null)
let seq = 0
async function loadDetail() {
  const id = appId.value
  detail.value = null
  detailError.value = ''
  if (id === null) return
  const mine = ++seq
  detailLoading.value = true
  try {
    const d = await abuseAppDetail(id)
    if (mine === seq) detail.value = d
  } catch (e) {
    if (mine === seq) detailError.value = e instanceof ApiError ? e.message : "Couldn't load this app."
  } finally {
    if (mine === seq) detailLoading.value = false
  }
}
async function reload() {
  await Promise.all([loadList(), appId.value !== null ? loadDetail() : Promise.resolve()])
}
defineExpose({ reload })
onMounted(() => { loadList(); loadDetail() })
watch(showAll, loadList)
watch(appId, loadDetail)

const openDetail = (id: number) => router.push({ path: '/admin', query: { tab: 'abuse', app: String(id) } })
const closeDetail = () => router.push({ path: '/admin', query: { tab: 'abuse' } })

async function ack(a: AbuseAlert) {
  busy.value = a.id
  detailError.value = ''
  try {
    await acknowledgeSecurityAlert(a.id)
    await reload()
  } catch (e) {
    detailError.value = e instanceof ApiError ? e.message : "Couldn't acknowledge the alert."
  } finally {
    busy.value = null
  }
}
async function ackAll(d: AbuseDetail) {
  busy.value = 'all'
  detailError.value = ''
  try {
    const r = await acknowledgeAbuseApp(d.app_id)
    toast.success(`${r.acknowledged} alert${r.acknowledged === 1 ? '' : 's'} acknowledged.`)
    await reload()
  } catch (e) {
    detailError.value = e instanceof ApiError ? e.message : "Couldn't acknowledge the alerts."
  } finally {
    busy.value = null
  }
}
const openAlerts = (d: AbuseDetail) => d.alerts.filter((a) => !a.acknowledged_at)

// Charts: plain SVG, same approach as ProjectSpend (no chart library).
const W = 300
const H = 60
const hoursAgo = (h: number) => `${h} h ago`
const cpuChart = computed(() => {
  const pts = detail.value?.cpu ?? []
  if (pts.length < 2) return null
  const t0 = Date.parse(pts[0].ts + 'Z')
  const span = Math.max(Date.parse(pts[pts.length - 1].ts + 'Z') - t0, 1)
  const top = Math.max(...pts.map((p) => Math.max(p.cpu_m, p.limit_m)), 1) * 1.1
  const x = (p: { ts: string }) => ((Date.parse(p.ts + 'Z') - t0) / span) * W
  const y = (v: number) => H - (v / top) * H
  return {
    use: pts.map((p) => `${x(p).toFixed(1)},${y(p.cpu_m).toFixed(1)}`).join(' '),
    limit: pts.map((p) => `${x(p).toFixed(1)},${y(p.limit_m).toFixed(1)}`).join(' '),
    peak: Math.max(...pts.map((p) => p.cpu_m)),
    top: Math.round(top),
  }
})
const trafficChart = computed(() => {
  const pts = detail.value?.traffic ?? []
  if (!pts.length) return null
  const top = Math.max(...pts.map((p) => Math.max(p.rx_bytes, p.tx_bytes)), 1)
  const w = W / pts.length
  const bars = pts.flatMap((p, i) => [
    { k: `${i}r`, cls: 'rx', x: i * w, w: w / 2, h: (p.rx_bytes / top) * H },
    { k: `${i}t`, cls: 'tx', x: i * w + w / 2, w: w / 2, h: (p.tx_bytes / top) * H },
  ])
  return { bars, top, rx: pts.reduce((s, p) => s + p.rx_bytes, 0), tx: pts.reduce((s, p) => s + p.tx_bytes, 0) }
})
const sevTone = (s: SecurityAlertSeverity) => ALERT_SEVERITY[s]
</script>

<template>
  <div class="space-y-3">
    <p class="help">
      App-level abuse signals: images on the proxy list, CPU pinned at the limit, proxy-like traffic and outbound scans. Alerts only; nothing is
      stopped automatically. Open an app to see the evidence, then acknowledge, suspend the app or suspend its owner.
    </p>
    <p v-if="error" role="alert" class="alert-error">{{ error }}</p>

    <!-- Detail -->
    <template v-if="appId !== null">
      <button type="button" class="row-act" @click="closeDetail">Back to list</button>
      <p v-if="detailLoading" class="meta" role="status" aria-busy="true">Loading app…</p>
      <p v-else-if="detailError && !detail" role="alert" class="alert-error">{{ detailError }}</p>
      <div v-else-if="detail" class="space-y-4">
        <p v-if="detailError" role="alert" class="alert-error">{{ detailError }}</p>
        <section class="space-y-1">
          <h2 class="section-title flex flex-wrap items-center gap-x-2"><span class="mono">{{ detail.name }}</span> <StatusBadge v-if="!detail.deleted" :status="detail.status" /><span v-else class="st tone-err"><span class="dot dot-err" aria-hidden="true" />deleted</span></h2>
          <p class="meta mono">{{ detail.hostname }} · {{ detail.image }}</p>
          <p v-if="detail.denylist_match" class="st tone-warn text-sm"><span class="dot dot-warn" aria-hidden="true" />Image matches the proxy list ({{ detail.denylist_match }}).</p>
          <p class="text-sm text-zinc-300">
            Owner <span class="mono">{{ detail.owner_email }}</span> (user {{ detail.owner_id }})
            <span v-if="detail.owner_status === 'suspended'" class="st tone-err"><span class="dot dot-err" aria-hidden="true" />suspended</span>
            · Project {{ detail.project ?? 'none' }}
          </p>
          <p v-if="detail.status === 'suspended'" class="meta">Suspended{{ detail.suspended_via ? ` by ${detail.suspended_via}` : '' }}{{ detail.suspended_reason ? `: ${detail.suspended_reason}` : '' }}</p>
        </section>

        <div class="flex flex-wrap items-center gap-2">
          <IconButton label="Acknowledge all alerts for this app" text="Acknowledge all" sm :disabled="openAlerts(detail).length === 0" :busy="busy === 'all'" @click="ackAll(detail)" />
          <IconButton v-if="detail.deleted" label="Open owner in the Users tab" text="Open in Users" sm :to="`/admin?q=${encodeURIComponent(detail.owner_email)}`" />
          <template v-else>
          <IconButton v-if="detail.status !== 'suspended'" label="Suspend app" text="Suspend app" sm danger @click="emit('suspend-app', detail.app_id, detail.name)" />
          <IconButton v-else-if="detail.suspended_via === 'admin'" label="Unsuspend app" text="Unsuspend app" sm @click="emit('unsuspend-app', detail.app_id, detail.name)" />
          <template v-if="!detail.owner_is_admin">
            <IconButton v-if="detail.owner_status !== 'suspended'" label="Suspend owner" text="Suspend owner" sm danger @click="emit('suspend-user', detail.owner_id)" />
            <IconButton v-else label="Unsuspend owner" text="Unsuspend owner" sm @click="emit('unsuspend-user', detail.owner_id)" />
          </template>
          <IconButton :href="`https://${detail.hostname}`" label="Open app in a new tab" text="Open app" sm />
          <IconButton :to="`/admin?q=${encodeURIComponent(detail.owner_email)}`" label="Open owner in the Users tab" text="Open in Users" sm />
          </template>
        </div>

        <section class="sec" aria-label="Alerts">
          <h3 class="section-title">Alerts</h3>
          <p v-if="detail.alerts.length === 0" class="meta py-2">No abuse signals.</p>
          <div v-else class="overflow-x-auto">
            <table class="tbl tbl-stack md:min-w-[48rem]" aria-label="Abuse alerts for this app">
              <colgroup><col class="w-24" /><col /><col class="w-28" /><col class="w-14" /><col class="w-28" /></colgroup>
              <thead><tr><th scope="col">Severity</th><th scope="col">Signal</th><th scope="col">Last seen</th><th scope="col">Count</th><th scope="col"><span class="sr-only">Actions</span></th></tr></thead>
              <tbody class="text-zinc-200">
                <tr v-for="a in detail.alerts" :key="a.id" class="align-top">
                  <td data-label="Severity"><span :class="['st', `tone-${sevTone(a.severity).tone}`]"><span :class="['dot', `dot-${sevTone(a.severity).tone}`]" aria-hidden="true" />{{ sevTone(a.severity).word }}</span></td>
                  <td class="wrap-break-word">
                    {{ kindName(a.kind) }}
                    <div class="meta wrap-break-word">{{ a.message }}</div>
                    <div class="meta mono wrap-break-word">{{ evidenceText(a) }}</div>
                  </td>
                  <td data-label="Last seen" class="meta whitespace-nowrap" :title="stampTitle(a.last_seen)">{{ ago(a.last_seen) || stamp(a.last_seen) }}</td>
                  <td data-label="Count" class="mono">{{ a.count }}</td>
                  <td>
                    <div class="row-acts">
                      <button v-if="!a.acknowledged_at" type="button" class="row-act" :disabled="busy === a.id" :aria-busy="busy === a.id" @click="ack(a)">Acknowledge</button>
                      <span v-else class="meta" :title="stampTitle(a.acknowledged_at)">Acknowledged</span>
                    </div>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
        </section>

        <section class="sec" aria-label="CPU">
          <h3 class="section-title">CPU, last {{ detail.cpu_window_hours }} h</h3>
          <p v-if="!cpuChart" class="meta py-2">No CPU samples in this window.</p>
          <template v-else>
            <div class="chart">
              <div class="chart-y mono" aria-hidden="true"><span>{{ cpuChart.top }}m</span><span>0</span></div>
              <svg :viewBox="`0 0 ${W} ${H}`" preserveAspectRatio="none" class="h-28 w-full border-b border-l border-zinc-700" role="img" :aria-label="`CPU use, peak ${cpuChart.peak}m, against a limit of ${detail.cpu_limit_m}m per pod`">
                <polyline :points="cpuChart.limit" fill="none" stroke="var(--warn)" stroke-width="1" stroke-dasharray="4 3" vector-effect="non-scaling-stroke" />
                <polyline :points="cpuChart.use" fill="none" stroke="currentColor" class="text-zinc-200" stroke-width="1.5" vector-effect="non-scaling-stroke" />
              </svg>
              <div class="chart-x meta" aria-hidden="true"><span>{{ hoursAgo(detail.cpu_window_hours) }}</span><span>now</span></div>
            </div>
            <p class="meta">Solid: CPU use (peak <span class="mono">{{ cpuChart.peak }}m</span>). Dashed: limit (<span class="mono">{{ detail.cpu_limit_m }}m</span> per pod).</p>
          </template>
        </section>

        <section class="sec" aria-label="Traffic">
          <h3 class="section-title">Traffic, last {{ detail.traffic_window_hours }} h</h3>
          <p v-if="!detail.traffic_sampling_enabled" class="meta py-2">Traffic sampling is off, so there is no traffic series. Proxy-like traffic and high throughput alerts need it.</p>
          <p v-else-if="!trafficChart" class="meta py-2">No traffic samples in this window.</p>
          <template v-else>
            <div class="chart">
              <div class="chart-y mono" aria-hidden="true"><span>{{ formatBytes(trafficChart.top) }}</span><span>0</span></div>
              <svg :viewBox="`0 0 ${W} ${H}`" preserveAspectRatio="none" class="h-28 w-full border-b border-l border-zinc-700" role="img" :aria-label="`Traffic per interval, ${formatBytes(trafficChart.rx)} in and ${formatBytes(trafficChart.tx)} out`">
                <rect v-for="b in trafficChart.bars" :key="b.k" :x="b.x" :y="H - b.h" :width="b.w" :height="b.h" :class="b.cls === 'rx' ? 'fill-zinc-500' : 'fill-zinc-200'" />
              </svg>
              <div class="chart-x meta" aria-hidden="true"><span>{{ hoursAgo(detail.traffic_window_hours) }}</span><span>now</span></div>
            </div>
            <p class="meta">Grey: received ({{ formatBytes(trafficChart.rx) }}). White: sent ({{ formatBytes(trafficChart.tx) }}). Bars show bytes per sample interval; an interval where a counter reset (pod restart) is skipped.</p>
          </template>
        </section>
      </div>
    </template>

    <!-- List -->
    <template v-else>
      <template v-if="summary">
        <dl class="flex flex-wrap gap-x-6 gap-y-1 text-sm" aria-label="Abuse summary">
          <div><dt class="meta inline">Open alerts</dt> <dd class="mono inline">{{ summary.open }}</dd></div>
          <div><dt class="meta inline">High</dt> <dd class="mono inline">{{ summary.by_severity.high }}</dd></div>
          <div><dt class="meta inline">Medium</dt> <dd class="mono inline">{{ summary.by_severity.medium }}</dd></div>
          <div><dt class="meta inline">Low</dt> <dd class="mono inline">{{ summary.by_severity.low }}</dd></div>
          <div><dt class="meta inline">Apps flagged, last 24 h</dt> <dd class="mono inline">{{ summary.apps_flagged_24h }}</dd></div>
          <div><dt class="meta inline">Apps flagged, last 7 d</dt> <dd class="mono inline">{{ summary.apps_flagged_7d }}</dd></div>
        </dl>
        <dl v-if="kindCounts.length" class="flex flex-wrap gap-x-6 gap-y-1 text-sm" aria-label="Open alerts by signal">
          <div v-for="[k, v] in kindCounts" :key="k"><dt class="meta inline">{{ kindName(k) }}</dt> <dd class="mono inline">{{ v.total }}</dd></div>
        </dl>
      </template>
      <div class="flex flex-wrap items-center gap-x-4 gap-y-1">
        <label :for="`${uid}-all`" class="flex items-center gap-2 text-sm text-zinc-300">
          <input :id="`${uid}-all`" v-model="showAll" type="checkbox" class="check" /> Show acknowledged
        </label>
        <span class="flex items-center gap-x-4"><span class="meta">Sort by</span>
        <button type="button" class="row-act" :aria-pressed="sortBy === 'last_seen'" :class="sortBy === 'last_seen' ? 'text-white underline' : ''" @click="sortBy = 'last_seen'">Last seen</button>
        <button type="button" class="row-act" :aria-pressed="sortBy === 'severity'" :class="sortBy === 'severity' ? 'text-white underline' : ''" @click="sortBy = 'severity'">Severity</button></span>
      </div>
      <p v-if="loading && rows.length === 0" class="meta" role="status" aria-busy="true">Loading abuse signals…</p>
      <p v-else-if="!error && rows.length === 0" class="sec meta py-2">No abuse signals.</p>
      <div v-else-if="rows.length" class="overflow-x-auto">
        <table class="tbl tbl-stack md:min-w-[60rem]" aria-label="Flagged apps">
          <colgroup><col class="w-56" /><col class="w-56" /><col class="w-32" /><col /><col class="w-24" /><col class="w-24" /><col class="w-20" /></colgroup>
          <thead>
            <tr><th scope="col">App</th><th scope="col">Owner</th><th scope="col">State</th><th scope="col">Signals</th><th scope="col">First seen</th><th scope="col">Last seen</th><th scope="col"><span class="sr-only">Actions</span></th></tr>
          </thead>
          <tbody class="text-zinc-200">
            <tr v-for="r in sorted" :key="r.app_id" class="align-top">
              <td class="wrap-break-word">
                <div class="mono font-medium text-white">{{ r.name }}</div>
                <div class="meta mono break-all">{{ r.hostname }}</div>
                <div v-if="r.project" class="meta">{{ r.project }}</div>
              </td>
              <td data-label="Owner" class="mono break-all text-zinc-300">{{ r.owner_email }} <span class="meta">#{{ r.owner_id }}</span></td>
              <td data-label="State">
                <span v-if="r.deleted" class="st tone-err"><span class="dot dot-err" aria-hidden="true" />deleted</span>
                <StatusBadge v-else :status="r.status" />
                <div v-if="r.owner_status === 'suspended'" class="st tone-err text-xs"><span class="dot dot-err" aria-hidden="true" />owner suspended</div>
              </td>
              <td data-label="Signals" class="max-md:items-start">
                <div class="min-w-0">
                <div v-for="k in r.open_kinds" :key="k.kind" class="wrap-break-word">
                  <span :class="['st', `tone-${sevTone(k.severity).tone}`]"><span :class="['dot', `dot-${sevTone(k.severity).tone}`]" aria-hidden="true" />{{ kindName(k.kind) }}</span>
                </div>
                <div v-if="r.open_kinds.length === 0" class="meta">All acknowledged</div>
                <div v-if="r.alerts[0]" class="meta mono wrap-break-word">{{ evidenceText(r.alerts[0]) }}</div>
                </div>
              </td>
              <td data-label="First seen" class="meta whitespace-nowrap" :title="stampTitle(r.first_seen)">{{ ago(r.first_seen) || stamp(r.first_seen) }}</td>
              <td data-label="Last seen" class="meta whitespace-nowrap" :title="stampTitle(r.last_seen)">{{ ago(r.last_seen) || stamp(r.last_seen) }}</td>
              <td><div class="row-acts"><button type="button" class="row-act" :aria-label="`Review ${r.name}`" @click="openDetail(r.app_id)">Review</button></div></td>
            </tr>
          </tbody>
        </table>
      </div>
    </template>
  </div>
</template>

<style scoped>
.chart { display: grid; grid-template-columns: auto 1fr; column-gap: 0.375rem; }
.chart-y { display: flex; flex-direction: column; justify-content: space-between; align-items: flex-end; font-size: 0.6875rem; line-height: 1; color: var(--mut); }
.chart-x { grid-column: 2; display: flex; justify-content: space-between; font-size: 0.6875rem; }
</style>
