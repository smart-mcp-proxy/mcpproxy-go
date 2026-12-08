<template>
  <!--
    SECURITY INVARIANT — no `v-html` here either. Finding messages, evidence and
    schema field text all come from (or quote) attacker-authored tool metadata;
    everything reaches the DOM through `{{ }}` or ToolDescription, which escapes
    and reveals hidden characters. Guarded by tool-description-no-v-html.spec.ts.
  -->
  <div
    :id="id"
    class="mt-3 rounded-lg border border-base-300 bg-base-200/60 p-3 space-y-3"
    data-test="tool-finding-details"
  >
    <div
      v-for="(finding, i) in findings"
      :key="i"
      class="space-y-1.5"
      :data-test="`tool-finding-${i}`"
    >
      <div class="flex items-center gap-2 flex-wrap text-xs">
        <span
          class="badge badge-sm"
          :class="finding.threat_level === 'dangerous' ? 'badge-error' : 'badge-warning badge-outline'"
        >{{ levelLabel(finding) }}</span>
        <span v-if="finding.severity" class="badge badge-sm badge-ghost uppercase" data-test="tool-finding-severity">{{ finding.severity }}</span>
        <code class="font-mono text-xs break-all" data-test="tool-finding-rule">{{ finding.rule_id || finding.title }}</code>
        <router-link
          v-if="reportLink(finding)"
          :to="reportLink(finding)!"
          class="link link-primary ml-auto"
          data-test="tool-finding-report-link"
        >Open in scan report</router-link>
      </div>
      <p class="text-sm text-base-content/80 break-words" data-test="tool-finding-message">
        {{ finding.description || finding.title }}
      </p>

      <ul v-if="fieldsOf(finding).length" class="space-y-1.5">
        <li
          v-for="field in fieldsOf(finding)"
          :key="field.path"
          class="text-xs"
          data-test="tool-finding-field"
        >
          <span class="text-base-content/60">Found in</span>
          <code class="ml-1 bg-base-300 px-1 rounded break-all" :title="field.path">{{ readableFieldPath(field.path) }}</code>
          <span v-if="field.path === 'description'" class="ml-1 text-base-content/60">(marked above)</span>
          <!-- The schema field the match is in, with the match marked in place.
               ToolDescription verifies each span against this live value and
               draws credentials as their mask. -->
          <ToolDescription
            v-else-if="fieldValue(field.path) !== null"
            :description="fieldValue(field.path)"
            :findings="[finding]"
            :path="field.path"
            class="ml-1"
          />
          <span v-else class="ml-1 text-base-content/60" data-test="tool-finding-field-unavailable">
            (this field is not part of the tool list; see the scan report)
          </span>
        </li>
      </ul>

      <div v-if="finding.evidence" class="text-xs" data-test="tool-finding-evidence">
        <span class="text-base-content/60">Matched:</span>
        <code class="ml-1 bg-base-300 px-1 rounded break-all">{{ finding.evidence }}</code>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import ToolDescription from '@/components/ToolDescription.vue'
import type { SecurityScanFinding } from '@/types/api'
import {
  findingFields,
  findingReportLink,
  readableFieldPath,
  schemaFieldValue,
  type FindingField,
} from '@/utils/findingFields'

/**
 * What a tool card's finding chip opens (#2197): for each finding on the tool,
 * the rule, severity and message, the field the match is in, that field's text
 * with the match marked (input-schema fields; the description is marked in the
 * card itself), the evidence, and a link to the finding in the scan report.
 */
const props = defineProps<{
  id?: string
  findings: SecurityScanFinding[]
  inputSchema?: Record<string, any> | null
  jobId?: string | null
}>()

function levelLabel(finding: SecurityScanFinding): string {
  return finding.threat_level === 'dangerous' ? 'Dangerous' : 'Review'
}

function fieldsOf(finding: SecurityScanFinding): FindingField[] {
  return findingFields(finding)
}

function fieldValue(path: string): string | null {
  return schemaFieldValue(props.inputSchema, path)
}

function reportLink(finding: SecurityScanFinding) {
  return findingReportLink(props.jobId, finding)
}
</script>
