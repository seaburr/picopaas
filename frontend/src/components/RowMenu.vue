<script setup lang="ts">
import { nextTick, onBeforeUnmount, ref, watch } from 'vue'

// Overflow menu for long row action lists ("More…"): the common action stays visible in the row, the rest sits here.
// Text only. Fixed position so a table's horizontal scroller can't clip it; opens upward near the bottom of the screen.
// Keyboard: Enter/Space/ArrowDown opens, Arrow keys and Home/End move, Escape closes and returns focus, Tab closes.
export interface RowMenuItem {
  label: string
  danger?: boolean
  disabled?: boolean
  title?: string
  run: () => void
}
const props = defineProps<{ label: string; items: RowMenuItem[]; trigger?: string }>()
const open = ref(false)
const root = ref<HTMLElement | null>(null)
const btn = ref<HTMLButtonElement | null>(null)
const menu = ref<HTMLElement | null>(null)
const pos = ref<Record<string, string>>({})

function place() {
  const r = btn.value?.getBoundingClientRect()
  if (!r) return
  const w = Math.min(208, window.innerWidth - 16)
  const left = Math.max(8, Math.min(r.right - w, window.innerWidth - w - 8))
  const need = props.items.length * 36 + 16
  const up = window.innerHeight - r.bottom < need && r.top > need
  pos.value = { left: `${left}px`, width: `${w}px`, ...(up ? { bottom: `${window.innerHeight - r.top + 4}px` } : { top: `${r.bottom + 4}px` }) }
}
const entries = () => Array.from(menu.value?.querySelectorAll<HTMLButtonElement>('[role="menuitem"]:not([disabled])') ?? [])
function close(refocus = false) {
  open.value = false
  if (refocus) btn.value?.focus()
}
async function openMenu() {
  open.value = true
  await nextTick()
  entries()[0]?.focus()
}
function pick(i: RowMenuItem) {
  if (i.disabled) return
  close()
  i.run()
}
function onDoc(e: Event) {
  if (root.value && !root.value.contains(e.target as Node)) open.value = false
}
function onKey(e: KeyboardEvent) {
  if (!open.value) return
  const list = entries()
  const at = list.indexOf(document.activeElement as HTMLButtonElement)
  if (e.key === 'Escape') {
    e.preventDefault()
    e.stopPropagation()
    close(true)
  } else if (e.key === 'ArrowDown') {
    e.preventDefault()
    list[(at + 1) % list.length]?.focus()
  } else if (e.key === 'ArrowUp') {
    e.preventDefault()
    list[(at - 1 + list.length) % list.length]?.focus()
  } else if (e.key === 'Home') {
    e.preventDefault()
    list[0]?.focus()
  } else if (e.key === 'End') {
    e.preventDefault()
    list[list.length - 1]?.focus()
  } else if (e.key === 'Tab') open.value = false
}
function onTriggerKey(e: KeyboardEvent) {
  if (e.key === 'ArrowDown' && !open.value) {
    e.preventDefault()
    openMenu()
  }
}
watch(open, (v) => {
  if (v) {
    place()
    window.addEventListener('resize', place)
    window.addEventListener('scroll', place, true)
    document.addEventListener('click', onDoc)
    document.addEventListener('keydown', onKey, true)
  } else {
    window.removeEventListener('resize', place)
    window.removeEventListener('scroll', place, true)
    document.removeEventListener('click', onDoc)
    document.removeEventListener('keydown', onKey, true)
  }
})
onBeforeUnmount(() => {
  window.removeEventListener('resize', place)
  window.removeEventListener('scroll', place, true)
  document.removeEventListener('click', onDoc)
  document.removeEventListener('keydown', onKey, true)
})
</script>

<template>
  <div ref="root" class="relative ml-2.5 inline-flex">
    <button ref="btn" type="button" class="row-act" aria-haspopup="menu" :aria-expanded="open" :aria-label="label" @click="open ? close() : openMenu()" @keydown="onTriggerKey">
      {{ trigger ?? 'More…' }}
    </button>
    <div v-if="open" ref="menu" role="menu" :aria-label="label" class="fixed z-30 rounded-md border border-pico-border bg-pico-panel py-1 shadow-lg" :style="pos">
      <button
        v-for="i in items"
        :key="i.label"
        type="button"
        role="menuitem"
        :disabled="i.disabled"
        :title="i.title"
        class="block w-full px-3 py-1.5 text-left text-sm hover:bg-pico-card focus-visible:bg-pico-card disabled:cursor-not-allowed disabled:opacity-60 max-md:min-h-[44px]"
        :class="i.danger ? 'text-danger-light' : 'text-zinc-200'"
        @click="pick(i)"
      >{{ i.label }}</button>
    </div>
  </div>
</template>
