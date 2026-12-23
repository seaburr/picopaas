<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref } from 'vue'

// Seasonal snow: a fixed, click-through canvas. Renders nothing under prefers-reduced-motion.
const canvas = ref<HTMLCanvasElement | null>(null)
const reduced = typeof window !== 'undefined' && window.matchMedia?.('(prefers-reduced-motion: reduce)').matches

interface Flake { x: number; y: number; r: number; vy: number; phase: number; sway: number }
let flakes: Flake[] = []
let w = 0
let h = 0
let raf = 0
let last = 0

function spawn(randomY: boolean): Flake {
  return {
    x: Math.random() * w,
    y: randomY ? Math.random() * h : -5,
    r: 1 + Math.random() * 2,
    vy: 20 + Math.random() * 30, // px per second
    phase: Math.random() * Math.PI * 2,
    sway: 8 + Math.random() * 14,
  }
}

function resize() {
  const c = canvas.value
  if (!c) return
  const dpr = Math.min(window.devicePixelRatio || 1, 2)
  w = window.innerWidth
  h = window.innerHeight
  c.width = Math.round(w * dpr)
  c.height = Math.round(h * dpr)
  c.getContext('2d')?.setTransform(dpr, 0, 0, dpr, 0, 0)
  const n = Math.max(30, Math.min(80, Math.round((w * h) / 18000)))
  while (flakes.length < n) flakes.push(spawn(true))
  flakes.length = n
}

function frame(t: number) {
  raf = 0
  const ctx = canvas.value?.getContext('2d')
  if (!ctx || document.hidden) return
  const dt = Math.min((t - (last || t)) / 1000, 0.1)
  last = t
  ctx.clearRect(0, 0, w, h)
  ctx.fillStyle = 'rgba(255, 255, 255, 0.85)'
  ctx.shadowColor = 'rgba(0, 0, 0, 0.25)' // keeps flakes visible on the light theme
  ctx.shadowBlur = 2
  for (const f of flakes) {
    f.y += f.vy * dt
    f.phase += dt
    const x = f.x + Math.sin(f.phase) * f.sway
    if (f.y > h + 5) Object.assign(f, spawn(false))
    ctx.beginPath()
    ctx.arc(x, f.y, f.r, 0, Math.PI * 2)
    ctx.fill()
  }
  raf = requestAnimationFrame(frame)
}

function start() {
  if (!raf && !document.hidden) {
    last = 0
    raf = requestAnimationFrame(frame)
  }
}
function onVisibility() {
  if (document.hidden) {
    if (raf) cancelAnimationFrame(raf)
    raf = 0
  } else start()
}

onMounted(() => {
  if (reduced) return
  resize()
  window.addEventListener('resize', resize)
  document.addEventListener('visibilitychange', onVisibility)
  start()
})
onBeforeUnmount(() => {
  if (raf) cancelAnimationFrame(raf)
  window.removeEventListener('resize', resize)
  document.removeEventListener('visibilitychange', onVisibility)
})
</script>

<template>
  <!-- z-40: above page content, below toasts (z-60); open dialogs use the top layer, so they sit above it. -->
  <canvas v-if="!reduced" ref="canvas" aria-hidden="true" data-testid="snow" class="pointer-events-none fixed inset-0 z-40 h-full w-full"></canvas>
</template>
