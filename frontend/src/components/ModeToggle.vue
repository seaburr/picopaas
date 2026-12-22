<script setup lang="ts">
import type { KaisenRunMode } from '../types'

// Build / Discuss for the next message. A radio group, so it is keyboard and screen-reader friendly.
defineProps<{ modelValue: KaisenRunMode; disabled?: boolean }>()
const emit = defineEmits<{ 'update:modelValue': [v: KaisenRunMode] }>()
const opts: { v: KaisenRunMode; label: string }[] = [{ v: 'build', label: 'Build' }, { v: 'discuss', label: 'Discuss' }]
</script>

<template>
  <div role="radiogroup" aria-label="What should Kaisen do with this message" class="inline-flex overflow-hidden rounded-md border border-pico-border text-xs">
    <label
      v-for="o in opts" :key="o.v"
      :class="['cursor-pointer focus-within:outline focus-within:outline-2 focus-within:-outline-offset-2 focus-within:outline-zinc-300 px-2.5 py-1 max-md:min-h-[36px] max-md:leading-[28px]', modelValue === o.v ? 'bg-pico-card text-white' : 'text-zinc-400 hover:text-zinc-200', disabled ? 'opacity-60' : '']"
    >
      <input type="radio" class="sr-only" name="kaisen-mode" :value="o.v" :checked="modelValue === o.v" :disabled="disabled" @change="emit('update:modelValue', o.v)" />{{ o.label }}
    </label>
  </div>
</template>
