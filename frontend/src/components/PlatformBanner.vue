<script setup lang="ts">
import type { Banner } from '../api/admin'
import { markdown } from '../utils/markdown'

// The platform notice bar. The text is Markdown. info and warning share one slim bar.
const props = defineProps<{ banner: Pick<Banner, 'level' | 'text'>; slim?: boolean }>()
const Body = () => markdown(props.banner.text)
</script>

<template>
  <div
    role="note"
    class="notice"
    :class="[banner.level === 'info' ? 'alert-info' : 'alert-warn', slim ? 'rounded-none border-x-0 border-t-0 !border-b-2 px-5 py-1.5 text-center text-sm leading-relaxed' : '']"
  >
    <Body />
  </div>
</template>

<style scoped>
.notice { overflow-wrap: anywhere; }
.notice :deep(p + p), .notice :deep(p + :is(ul, ol)), .notice :deep(:is(ul, ol) + p) { margin-top: 0.25rem; }
.notice :deep(:is(ul, ol)) { display: table; margin-inline: auto; padding-left: 1.25rem; text-align: left; }
.notice :deep(ul) { list-style: disc; }
.notice :deep(ol) { list-style: decimal; }
.notice :deep(code) { font-family: var(--font-mono); font-size: 0.9em; }
.notice :deep(a) { color: inherit; }
</style>
