<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, useId, watch } from 'vue'
import { useRouter } from 'vue-router'
import { getWiring } from '../api/apps'
import { ApiError } from '../api/client'
import { useNow, dbEngineLabel } from '../composables/appUi'
import { formatBytes } from '../utils/format'
import IconButton from './IconButton.vue'
import WiringDetail from './WiringDetail.vue'
import WiringMeter from './WiringMeter.vue'
import type { Wiring, WiringEdge, WiringNode } from '../types'

// App health: the app, what it uses, what routes to it and what it references, drawn from GET /apps/{id}/wiring.
// Deterministic column layout: domains | app | db, bucket, volume | backups; referenced apps in a row underneath.
// Hover or keyboard focus shows telemetry; click/Enter opens the settings (or app) behind the node. Touch and the
// stacked (narrow) layout select first and show the details under the diagram; "Open" or a second tap navigates.
const props = defineProps<{ appId: number }>()
const router = useRouter()
const now = useNow()
const uid = useId()

const data = ref<Wiring | null>(null)
const error = ref('')
const loading = ref(true)
let seq = 0
let gone = false
async function load() {
  const my = ++seq
  try {
    const w = await getWiring(props.appId)
    if (gone || my !== seq) return
    data.value = w
    error.value = ''
  } catch (e) {
    if (gone || my !== seq) return
    error.value = e instanceof ApiError ? e.message : "Couldn't load the wiring."
  } finally {
    if (!gone && my === seq) loading.value = false
  }
}
defineExpose({ reload: load })

// ---- layout ----
const NODE_H = 54
const APP_H = 78
const ROW = 70
const box = ref<HTMLElement | null>(null)
const W = ref(1000)
let ro: ResizeObserver | null = null
// The box only exists once data has loaded: (re)attach the observer when it appears.
watch(box, (el) => {
  ro?.disconnect()
  if (!el) return
  W.value = el.clientWidth || W.value
  ro = new ResizeObserver(() => (W.value = box.value?.clientWidth || W.value))
  ro.observe(el)
})
onMounted(() => {
  void load()
  window.addEventListener('keydown', onKey)
})
onBeforeUnmount(() => {
  gone = true
  ro?.disconnect()
  window.removeEventListener('keydown', onKey)
})

const nodes = computed(() => data.value?.nodes ?? [])
const edges = computed(() => data.value?.edges ?? [])
const selfId = computed(() => `app:${props.appId}`)
const domains = computed(() => nodes.value.filter((n) => n.kind === 'domain'))
const resources = computed(() => nodes.value.filter((n) => n.kind === 'db' || n.kind === 'bucket' || n.kind === 'volume'))
const backups = computed(() => nodes.value.filter((n) => n.kind === 'backups'))
const refs = computed(() => nodes.value.filter((n) => n.kind === 'app'))
const minimal = computed(() => nodes.value.every((n) => n.kind === 'domain'))

interface Rect { x: number; y: number; w: number; h: number }
const gap = computed(() => (W.value >= 900 ? 72 : 56))
const cols = computed(() => {
  const c: string[] = []
  if (domains.value.length) c.push('dom')
  c.push('app')
  if (resources.value.length) c.push('res')
  if (backups.value.length) c.push('bk')
  return c
})
const nodeW = computed(() => Math.min(230, (W.value - 24 - (cols.value.length - 1) * gap.value) / cols.value.length))
const stacked = computed(() => W.value < 600 || nodeW.value < 116)

const layout = computed(() => {
  const n = cols.value.length
  const nw = nodeW.value
  const total = n * nw + (n - 1) * gap.value
  const x0 = Math.max(12, (W.value - total) / 2)
  const colX = (i: number) => x0 + i * (nw + gap.value)
  const block = (count: number) => (count ? (count - 1) * ROW + NODE_H : 0)
  const Hc = Math.max(block(domains.value.length), block(resources.value.length), APP_H) + 0
  const rects: Record<string, Rect> = {}
  const place = (list: WiringNode[], col: number) => {
    const top = (Hc - block(list.length)) / 2
    list.forEach((nd, i) => (rects[nd.id] = { x: colX(col), y: top + i * ROW, w: nw, h: NODE_H }))
  }
  const ci = (k: string) => cols.value.indexOf(k)
  if (ci('dom') >= 0) place(domains.value, ci('dom'))
  rects[selfId.value] = { x: colX(ci('app')), y: (Hc - APP_H) / 2, w: nw, h: APP_H }
  if (ci('res') >= 0) place(resources.value, ci('res'))
  if (ci('bk') >= 0) place(backups.value, ci('bk'))
  const ai = ci('app')
  const order = [ai, ...Array.from({ length: n - 1 }, (_, k) => (ai + 1 + k) % n)]
  const yRef = Hc + 44
  refs.value.forEach((nd, i) => (rects[nd.id] = { x: colX(order[i % n]), y: yRef + Math.floor(i / n) * ROW, w: nw, h: NODE_H }))
  const rows = Math.ceil(refs.value.length / n)
  const H = (refs.value.length ? yRef + (rows - 1) * ROW + NODE_H : Hc) + 6
  return { rects, H, Hc }
})

interface DrawnEdge { e: WiringEdge; d: string; lx: number; ly: number; key: string }
const drawn = computed<DrawnEdge[]>(() => {
  const { rects, Hc } = layout.value
  const out: DrawnEdge[] = []
  for (const e of edges.value) {
    const a = rects[e.from]
    const b = rects[e.to]
    if (!a || !b) continue
    const key = `${e.from}>${e.to}:${e.kind}`
    if (e.kind === 'references' || Math.abs(a.x - b.x) < 1) {
      const ax = a.x + a.w / 2
      const ay = a.y + a.h
      const bx = b.x + b.w / 2
      const by = b.y
      const m = Hc + 22
      const r = 10
      const dir = bx > ax ? 1 : -1
      const d = Math.abs(ax - bx) < 1 ? `M${ax} ${ay} L${bx} ${by}` : `M${ax} ${ay} V${m - r} Q${ax} ${m} ${ax + dir * r} ${m} H${bx - dir * r} Q${bx} ${m} ${bx} ${m + r} V${by}`
      out.push({ e, d, lx: bx, ly: (m + by) / 2 + 4, key })
    } else {
      const right = a.x < b.x
      const x1 = right ? a.x + a.w : a.x
      const x2 = right ? b.x : b.x + b.w
      const y1 = a.y + a.h / 2
      const y2 = b.y + b.h / 2
      const c = (x2 - x1) / 2
      out.push({ e, d: `M${x1} ${y1} C${x1 + c} ${y1} ${x2 - c} ${y2} ${x2} ${y2}`, lx: (x1 + x2) / 2, ly: (y1 + y2) / 2 - 5, key })
    }
  }
  return out
})

// ---- state, text ----
type Tone = 'ok' | 'warn' | 'err' | 'off'
const TONE: Record<string, Tone> = {
  ok: 'ok', healthy: 'ok', running: 'ok', verified: 'ok', active: 'ok', ready: 'ok', bound: 'ok', Bound: 'ok',
  over_quota: 'err', failing: 'err', unhealthy: 'err', failed: 'err', error: 'err', Lost: 'err',
  stale: 'warn', pending: 'warn', starting: 'warn', Pending: 'warn', pending_verification: 'warn', unverified: 'warn', verifying: 'warn',
  disabled: 'off', suspended: 'off',
}
const toneOf = (s: string): Tone => TONE[s] ?? (/fail|error|over/i.test(s) ? 'err' : /pend|stale|verif/i.test(s) ? 'warn' : 'off')
const appTone = computed(() => toneOf(data.value?.app.health ?? ''))
const dstr = (n: WiringNode, k: string) => (typeof n.detail[k] === 'string' ? (n.detail[k] as string) : '')
const dnum = (n: WiringNode, k: string) => (typeof n.detail[k] === 'number' ? (n.detail[k] as number) : null)
// "12.0/50.0 MB" when both share a unit (fits a node at 1280); "900 KB / 1.0 MB" otherwise.
function usage(n: WiringNode): string {
  const u = formatBytes(dnum(n, 'used_bytes') ?? 0)
  const c = formatBytes(dnum(n, 'cap_bytes') ?? 0)
  const [un, uu] = [u.slice(0, u.lastIndexOf(' ')), u.slice(u.lastIndexOf(' ') + 1)]
  const cu = c.slice(c.lastIndexOf(' ') + 1)
  return uu === cu ? `${un}/${c}` : `${u} / ${c}`
}
function sub(n: WiringNode): string {
  switch (n.kind) {
    case 'db': return `${dbEngineLabel(dstr(n, 'engine'))} · ${usage(n)}`
    case 'bucket': return usage(n)
    case 'volume': return `${dstr(n, 'mount_path')} · ${usage(n)}`
    case 'backups': return `${n.detail.admin_disabled === true ? 'locked' : n.detail.enabled === false ? 'off' : dstr(n, 'schedule') || 'on'} · ${n.status}`
    case 'domain': return n.status.replace(/_/g, ' ')
    default: return dstr(n, 'url') || n.status
  }
}
const hasMeter = (n: WiringNode) => ['db', 'bucket', 'volume', 'backups'].includes(n.kind) && dnum(n, 'cap_bytes')
const appSub = computed(() => {
  const a = data.value?.app
  return a ? `${a.image.split('/').pop()} · ${a.health}` : ''
})
const viaOf = (n: WiringNode) => edges.value.find((e) => e.kind === 'references' && e.to === n.id)?.label
const nameOf = (id: string) => (id === selfId.value ? data.value?.app.name ?? 'this app' : nodes.value.find((n) => n.id === id)?.label ?? id)
const VERB: Record<string, string> = { uses: 'uses', backs_up: 'backs up', routes: 'routes to', references: 'references' }
const edgeText = (e: WiringEdge) => `${nameOf(e.from)} ${VERB[e.kind] ?? e.kind} ${nameOf(e.to)}${e.label ? ` (${e.label})` : ''}`

function href(n: WiringNode): string | null {
  const l = n.link
  if (!l) return null
  if (l.page === 'settings') return `/apps/${l.app_id}/edit${l.anchor ? '#' + l.anchor : ''}`
  if (l.page === 'backups') return `/apps/${l.app_id}#${l.anchor || 'backups'}`
  if (l.page === 'health') return `/apps/${l.app_id}`
  return null
}
const where = (n: WiringNode) => (n.link?.page === 'settings' ? 'Settings' : n.link?.page === 'backups' ? 'Backups' : 'App health')
const ariaFor = (n: WiringNode) => `${n.label}: ${n.status.replace(/_/g, ' ')}. ${sub(n)}.${href(n) ? ` Opens ${where(n)}.` : ''}`

const summary = computed(() => {
  if (!data.value) return ''
  const parts = nodes.value.map((n) => `${n.label} (${n.kind}, ${n.status.replace(/_/g, ' ')})`)
  return `Wiring of ${data.value.app.name}, health ${data.value.app.health}. Connected: ${parts.join('; ') || 'nothing yet'}.`
})
const hot = computed(() => hoverId.value ?? selId.value)
const lit = (e: WiringEdge) => !!hot.value && (e.from === hot.value || e.to === hot.value)

// ---- interaction ----
const hoverId = ref<string | null>(null)
const selId = ref<string | null>(null)
const hoverEl = ref<HTMLElement | null>(null)
const canvas = ref<HTMLElement | null>(null)
const selNode = computed(() => (selId.value === selfId.value ? null : nodes.value.find((n) => n.id === selId.value) ?? null))
const hoverNode = computed(() => (hoverId.value === selfId.value ? null : nodes.value.find((n) => n.id === hoverId.value) ?? null))
const selOpen = computed(() => !!selId.value)

function show(id: string, e: Event) {
  const el = e.currentTarget as HTMLElement
  if (stacked.value) return
  if (e.type === 'focus' && !el.matches(':focus-visible')) return
  if (e.type === 'pointerenter' && (e as PointerEvent).pointerType !== 'mouse') return
  hoverId.value = id
  hoverEl.value = el
}
function hide(id: string) {
  if (hoverId.value === id) hoverId.value = null
}
function onKey(e: KeyboardEvent) {
  if (e.key === 'Escape') {
    hoverId.value = null
    selId.value = null
  }
}
function activate(id: string, n: WiringNode | null, e: MouseEvent) {
  const touch = stacked.value || (e as PointerEvent).pointerType === 'touch'
  const target = n ? href(n) : null
  if (!target || (touch && selId.value !== id)) {
    selId.value = selId.value === id && !target ? null : id
    hoverId.value = null
    return
  }
  void router.push(target)
}
const selTarget = computed(() => (selNode.value ? href(selNode.value) : null))

// Popover position: fixed and clamped to the viewport. Anchored to the diagram's edge (below it, above when there is no
// room), never over it, so the part being hovered and its neighbours stay visible; horizontally centred on the node.
const popStyle = computed(() => {
  void hoverId.value
  const el = hoverEl.value
  const cv = canvas.value
  if (!el || !cv || !hoverId.value) return {}
  const r = el.getBoundingClientRect()
  const c = cv.getBoundingClientRect()
  const vw = window.innerWidth
  const vh = window.innerHeight
  const w = Math.min(300, vw - 16)
  const left = Math.min(Math.max(8, r.left + r.width / 2 - w / 2), vw - w - 8)
  const below = vh - c.bottom
  const place = below >= 200 || below >= c.top ? { top: `${c.bottom + 6}px`, maxHeight: `${Math.max(120, below - 14)}px` } : { bottom: `${vh - c.top + 6}px`, maxHeight: `${Math.max(120, c.top - 14)}px` }
  return { left: `${left}px`, width: `${w}px`, ...place }
})
const nodeStyle = (r: Rect) => ({ left: `${r.x}px`, top: `${r.y}px`, width: `${r.w}px`, height: `${r.h}px` })
const edgeDash = (k: string) => (k === 'backs_up' ? '6 4' : k === 'references' ? '2 4' : undefined)
</script>

<template>
  <section class="sec sec-pad min-w-0" aria-labelledby="h-wiring" data-testid="wiring">
    <div class="mb-2 flex flex-wrap items-baseline gap-x-3 pt-2">
      <h2 id="h-wiring" class="section-title">Wiring</h2>
      <span class="meta">What this app uses and what reaches it. Hover or focus a part for telemetry.</span>
    </div>

    <div v-if="loading && !data" class="h-40 animate-pulse rounded-sm bg-pico-muted" aria-busy="true" aria-label="Loading wiring" data-testid="wiring-loading" />
    <div v-else-if="error && !data" role="alert" class="alert-warn flex items-start justify-between gap-2">
      <span>{{ error }}</span>
      <IconButton label="Retry" text="Retry" @click="load" />
    </div>

    <template v-if="data">
      <p v-if="error" class="meta mb-1" role="status">Showing the last loaded wiring: {{ error }}</p>
      <p v-if="minimal" class="meta mb-2" data-testid="wiring-hint">Add a database, storage or a custom domain in Settings and it shows up here.</p>

      <!-- Text alternative for the picture: every node and edge. -->
      <ul class="sr-only" aria-label="Wiring as a list">
        <li>{{ data.app.name }}: health {{ data.app.health }}, {{ data.app.replicas }} replicas.</li>
        <li v-for="n in nodes" :key="n.id">{{ n.label }} ({{ n.kind }}): {{ n.status.replace(/_/g, ' ') }}. {{ sub(n) }}</li>
        <li v-for="e in edges" :key="e.from + e.to + e.kind">{{ edgeText(e) }}</li>
      </ul>

      <div ref="box" class="w-full min-w-0">
        <!-- Desktop: columns with curved edges. -->
        <div v-if="!stacked" ref="canvas" class="relative overflow-hidden rounded-sm border border-pico-border" :style="{ height: layout.H + 'px' }" data-testid="wiring-canvas">
          <svg class="absolute inset-0" :width="W" :height="layout.H" role="img" :aria-label="summary" focusable="false">
            <defs>
              <pattern :id="`${uid}-dots`" width="18" height="18" patternUnits="userSpaceOnUse"><circle cx="1" cy="1" r="1" fill="var(--edge)" opacity="0.35" /></pattern>
            </defs>
            <rect width="100%" height="100%" :fill="`url(#${uid}-dots)`" />
            <g v-for="x in drawn" :key="x.key">
              <path :d="x.d" fill="none" :stroke="lit(x.e) ? 'var(--fg)' : 'var(--edge)'" :stroke-width="lit(x.e) ? 2 : 1.6" :stroke-dasharray="edgeDash(x.e.kind)" :class="edgeDash(x.e.kind) ? 'wire-flow' : ''" />
              <text v-if="x.e.label" :x="x.lx" :y="x.ly" text-anchor="middle" class="wire-label">{{ x.e.label }}</text>
            </g>
          </svg>
          <button
            type="button" class="wnode wnode-app" :class="`tone-${appTone}`" :style="nodeStyle(layout.rects[selfId])"
            :aria-label="`${data.app.name}: ${data.app.health}. ${appSub}. Telemetry on hover or focus.`" data-testid="wiring-node" data-node-id="app"
            @pointerenter="show(selfId, $event)" @pointerleave="hide(selfId)" @focus="show(selfId, $event)" @blur="hide(selfId)" @click="activate(selfId, null, $event)"
          >
            <span class="flex items-center gap-1.5"><span class="dot shrink-0" :class="`dot-${appTone}`" aria-hidden="true" /><b class="truncate">{{ data.app.name }}</b></span>
            <span class="mono block truncate text-xs text-zinc-400">{{ appSub }}</span>
            <span class="mt-1 block"><WiringMeter :used="data.app.latest_cpu_m" :cap="data.app.cpu_m_limit" /></span>
            <span class="mt-0.5 block"><WiringMeter :used="data.app.latest_memory_mb" :cap="data.app.memory_mb_limit" /></span>
          </button>
          <button
            v-for="n in nodes" :key="n.id" type="button" class="wnode" :class="`tone-${toneOf(n.status)}`" :style="nodeStyle(layout.rects[n.id])"
            :aria-label="ariaFor(n)" data-testid="wiring-node" :data-node-id="n.id"
            @pointerenter="show(n.id, $event)" @pointerleave="hide(n.id)" @focus="show(n.id, $event)" @blur="hide(n.id)" @click="activate(n.id, n, $event)"
          >
            <span class="flex items-center gap-1.5"><span class="dot shrink-0" :class="`dot-${toneOf(n.status)}`" aria-hidden="true" /><b class="truncate" :class="n.kind === 'domain' || n.kind === 'app' ? 'mono' : ''">{{ n.label }}</b></span>
            <span class="mono block truncate text-xs text-zinc-400">{{ sub(n) }}</span>
            <span v-if="hasMeter(n)" class="mt-1 block"><WiringMeter :used="dnum(n, 'used_bytes')" :cap="dnum(n, 'cap_bytes')" :over="n.status === 'over_quota'" /></span>
          </button>
        </div>

        <!-- Narrow: the app, then its connections as rows. -->
        <div v-else class="space-y-2" data-testid="wiring-stacked">
          <button
            type="button" class="wnode wnode-app wnode-row" :class="`tone-${appTone}`" :aria-label="`${data.app.name}: ${data.app.health}. ${appSub}.`"
            :aria-pressed="selId === selfId" data-testid="wiring-node" data-node-id="app" @click="activate(selfId, null, $event)"
          >
            <span class="flex items-center gap-1.5"><span class="dot shrink-0" :class="`dot-${appTone}`" aria-hidden="true" /><b class="truncate">{{ data.app.name }}</b></span>
            <span class="mono block truncate text-xs text-zinc-400">{{ appSub }}</span>
            <span class="mt-1 grid grid-cols-2 gap-2 text-xs text-zinc-400">
              <span>CPU <span class="mono">{{ data.app.latest_cpu_m ?? '–' }}/{{ data.app.cpu_m_limit }} m</span><WiringMeter :used="data.app.latest_cpu_m" :cap="data.app.cpu_m_limit" /></span>
              <span>Memory <span class="mono">{{ data.app.latest_memory_mb ?? '–' }}/{{ data.app.memory_mb_limit }} MB</span><WiringMeter :used="data.app.latest_memory_mb" :cap="data.app.memory_mb_limit" /></span>
            </span>
          </button>
          <ul class="border-t border-pico-border">
            <li v-for="n in nodes" :key="n.id" class="border-b border-pico-border">
              <button type="button" class="wrow" :aria-label="ariaFor(n)" :aria-pressed="selId === n.id" data-testid="wiring-node" :data-node-id="n.id" @click="activate(n.id, n, $event)">
                <span class="flex items-baseline justify-between gap-2">
                  <span class="flex min-w-0 items-center gap-1.5"><span class="dot shrink-0" :class="`dot-${toneOf(n.status)}`" aria-hidden="true" /><b class="truncate" :class="n.kind === 'domain' || n.kind === 'app' ? 'mono' : ''">{{ n.label }}</b></span>
                  <span class="meta shrink-0">{{ edges.find((e) => e.from === n.id || e.to === n.id)?.kind.replace('_', ' ') }}</span>
                </span>
                <span class="mono block truncate text-xs text-zinc-400">{{ sub(n) }}</span>
                <span v-if="hasMeter(n)" class="mt-1 block"><WiringMeter :used="dnum(n, 'used_bytes')" :cap="dnum(n, 'cap_bytes')" :over="n.status === 'over_quota'" /></span>
              </button>
            </li>
          </ul>
        </div>
      </div>

      <!-- Hover / focus popover (pointer and keyboard). -->
      <div v-if="hoverId && !stacked" class="fixed z-30 overflow-y-auto rounded-md border border-pico-border bg-pico-panel p-3 shadow-lg" :style="popStyle" role="tooltip" data-testid="wiring-tip">
        <WiringDetail :app="data.app" :node="hoverNode" :via="hoverNode ? viaOf(hoverNode) : undefined" :now="now" />
      </div>

      <!-- Tap / click selection: the same telemetry, in the page. -->
      <div v-if="selOpen" class="mt-2 border-t border-pico-border pt-2" role="region" aria-label="Selected part" data-testid="wiring-panel">
        <WiringDetail :app="data.app" :node="selNode" :via="selNode ? viaOf(selNode) : undefined" :now="now" />
        <div class="mt-2 flex gap-2">
          <IconButton v-if="selTarget" :label="`Open ${selNode ? where(selNode) : ''}`" text="Open" @click="router.push(selTarget)" />
          <IconButton label="Close" text="Close" @click="selId = null" />
        </div>
      </div>
    </template>
  </section>
</template>

<style scoped>
.wnode {
  position: absolute;
  display: block;
  min-width: 0;
  overflow: hidden;
  padding: 7px 10px;
  text-align: left;
  font-size: 0.8125rem;
  line-height: 1.3;
  color: var(--fg);
  background: var(--bg);
  border: 1px solid var(--line);
  border-radius: 6px;
  box-shadow: 0 1px 0 var(--line);
  cursor: pointer;
}
.wnode-row { position: static; width: 100%; height: auto; }
.wnode:hover, .wnode:focus-visible { border-color: var(--fg); }
.wnode:focus-visible, .wrow:focus-visible { outline: 2px solid var(--fg); outline-offset: 2px; }
.wnode.tone-err { border-color: var(--err); }
.wnode.tone-warn { border-color: var(--warn); }
.wnode-app { border-color: color-mix(in oklab, var(--fg) 55%, var(--bg)); box-shadow: 0 0 0 3px color-mix(in oklab, var(--fg) 10%, transparent); }
.wnode-app.tone-err { border-color: var(--err); }
.wrow { display: block; width: 100%; padding: 7px 2px; text-align: left; font-size: 0.8125rem; }
.wire-label { font-size: 11px; fill: var(--mut); paint-order: stroke; stroke: var(--bg); stroke-width: 4px; stroke-linejoin: round; font-family: var(--font-mono); }
@media (prefers-reduced-motion: no-preference) {
  .wire-flow { animation: wire-march 1.6s linear infinite; }
}
@keyframes wire-march { to { stroke-dashoffset: -20; } }
</style>
