<script setup lang="ts">
// Loading placeholder shaped like a .tbl: header rule plus pulsing rows. Shown instead of the empty state until data arrives.
withDefaults(defineProps<{ label: string; rows?: number; cols?: number }>(), { rows: 4, cols: 4 })
</script>

<template>
  <div class="border-t border-pico-border" role="status" aria-busy="true" :aria-label="label" data-testid="table-skeleton">
    <div v-for="n in rows" :key="n" class="flex items-center gap-6 border-b border-pico-border last:border-b-0 py-3">
      <span class="skeleton h-4 w-32 shrink-0" />
      <span v-for="c in cols - 1" :key="c" class="skeleton h-3 min-w-0 flex-1" :class="c === 1 ? 'max-w-sm' : 'max-w-[8rem] max-sm:hidden'" />
    </div>
  </div>
</template>
