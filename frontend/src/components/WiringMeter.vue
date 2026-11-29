<script setup lang="ts">
import { computed } from 'vue'

// Thin usage bar in the state colour. Decorative: the numbers next to it carry the meaning.
const props = defineProps<{ used: number | null | undefined; cap: number | null | undefined; over?: boolean }>()
const pct = computed(() => (props.cap && props.used != null ? (props.used / props.cap) * 100 : 0))
const tone = computed(() => (props.over || pct.value >= 90 ? 'err' : pct.value >= 75 ? 'warn' : 'ok'))
</script>

<template>
  <div class="h-1.5 w-full overflow-hidden rounded-xs bg-pico-muted" aria-hidden="true">
    <div class="h-full" :style="{ width: Math.max(0, Math.min(100, pct)) + '%', background: `var(--${tone})` }" />
  </div>
</template>
