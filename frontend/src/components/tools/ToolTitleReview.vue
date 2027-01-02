<template>
  <div v-if="fields.length > 0" class="space-y-2 rounded border border-base-300 p-3 text-sm" data-test="review-titles">
    <div v-for="f in fields" :key="f.id" class="space-y-1">
      <div class="font-medium">{{ f.label }}</div>
      <template v-if="f.pending">
        <div class="grid gap-1 sm:grid-cols-2">
          <div class="min-w-0 rounded bg-base-200 p-2"><div class="text-xs text-base-content/70">Approved</div><div class="break-words" :data-test="`review-${f.id}-approved`" v-text="f.approved ? revealHidden(f.approved) : 'None'"></div></div>
          <div class="min-w-0 rounded bg-warning/10 p-2"><div class="text-xs text-base-content/70">Waiting for review</div><div class="break-words" :data-test="`review-${f.id}-pending`" v-text="revealHidden(f.pending)"></div></div>
        </div>
        <p v-if="f.evidence" class="text-xs text-base-content/70" :data-test="`review-${f.id}-evidence`">{{ titleHeldText(f.evidence.reason) }}<template v-if="f.evidence.signals?.length">: <span class="break-words" v-text="f.evidence.signals.join(', ')"></span></template></p>
      </template>
      <p v-if="f.invalid" class="text-xs text-warning break-words" :data-test="`review-${f.id}-invalid`">The server's title is not used: {{ titleInvalidText(f.invalid.reason) }}. It starts with “<span v-text="f.invalid.preview"></span>”.</p>
    </div>
    <div v-if="approvable" class="flex flex-wrap items-center gap-3">
      <button v-if="!quarantined && tool.approval_status === 'approved'" type="button" class="btn btn-sm" :disabled="disabled" data-test="review-title-approve" :aria-label="`Approve the title of ${tool.name}`" @click="emit('approve')">Approve title</button>
      <label v-else class="label cursor-pointer gap-2 justify-start p-0"><input type="checkbox" class="checkbox checkbox-sm" :checked="selected" :disabled="disabled" :aria-label="`Also approve the title of ${tool.name}`" data-test="review-title-select" @change="emit('select', ($event.target as HTMLInputElement).checked)"><span class="label-text">{{ quarantined ? 'Approve this title with the server' : 'Also approve this title' }}</span></label>
    </div>
    <p v-if="tool.title_pending" class="text-xs text-base-content/70">A waiting title does not block the tool. Agents do not see it until it is approved.</p>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import type { ReviewTool } from '@/types/api'
import { revealHidden } from '@/utils/instructions'
import { titleApprovable, titleHeldText, titleInvalidText } from '@/utils/toolListing'

// Spec 137 FR-021: the titles of one reviewed tool. Upstream text: v-text only.
const props = defineProps<{ tool: ReviewTool; quarantined: boolean; selected: boolean; disabled?: boolean }>()
const emit = defineEmits<{ select: [on: boolean]; approve: [] }>()
const approvable = computed(() => titleApprovable(props.tool, props.quarantined))
const fields = computed(() => {
  const t = props.tool
  return [
    { id: 'title', label: 'Title', approved: t.approved_title, pending: t.pending_title, invalid: t.title_invalid, evidence: t.title_evidence },
    { id: 'annotations-title', label: 'Title in the annotations', approved: t.approved_annotations_title, pending: t.pending_annotations_title, invalid: t.annotations_title_invalid, evidence: t.annotations_title_evidence },
  ].filter(f => f.pending || f.invalid)
})
</script>
