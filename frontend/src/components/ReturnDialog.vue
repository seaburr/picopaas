<script setup lang="ts">
import ConfirmDialog from './ConfirmDialog.vue'

// Asked on the build page and on the app page before a build that moved out goes back into Kaisen.
defineProps<{ open: boolean; busy: boolean }>()
defineEmits<{ confirm: []; cancel: [] }>()
</script>

<template>
  <ConfirmDialog
    :open="open"
    title="Return to Kaisen?"
    message="Kaisen goes on from its own copy of the code, without the changes made outside it. If those are still on the branch, Kaisen's next push goes to a new branch and leaves theirs alone. Before you merge that one, check it on GitHub: merging can undo the other changes."
    confirm-label="Return to Kaisen"
    :busy="busy"
    busy-label="Returning…"
    @confirm="$emit('confirm')"
    @cancel="$emit('cancel')"
  />
</template>
