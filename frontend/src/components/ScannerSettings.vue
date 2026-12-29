<template>
  <section class="mt-6 border-t border-base-300 pt-5" data-test="settings-scanners">
    <h3 class="font-semibold">{{ $t('security.scannerSettings.heading') }}</h3>
    <p class="mb-3 text-sm text-base-content/70">{{ $t('security.scannerSettings.description') }}</p>
    <div v-if="loading" class="text-sm"><span class="loading loading-spinner loading-xs"></span> {{ $t('security.scannerSettings.loading') }}</div>
    <div v-else class="space-y-2">
      <div v-for="scanner in scanners" :key="scanner.id" class="rounded border border-base-300 p-3">
        <div class="flex items-center justify-between gap-3">
          <div><div class="font-medium">{{ scanner.name }}</div><div class="text-xs text-base-content/60">{{ scanner.description || scanner.status }}</div><div v-if="scanner.status === 'error' && scanner.error_message" class="text-xs text-error">{{ scanner.error_message }}</div></div>
          <div class="flex gap-2">
            <button v-if="scanner.status === 'error'" :data-test="`scanner-retry-${scanner.id}`" class="btn btn-sm btn-error btn-outline" @click="retry(scanner)">{{ $t('common.actions.retry') }}</button>
            <button class="btn btn-sm btn-ghost" @click="openConfig(scanner)">{{ $t('security.scannerSettings.configure') }}</button>
            <button class="btn btn-sm" :class="isEnabled(scanner) ? 'btn-outline' : 'btn-primary'" :disabled="scanner.status === 'pulling'" @click="toggle(scanner)">{{ isEnabled(scanner) ? $t('security.scannerSettings.disable') : $t('security.scannerSettings.enable') }}</button>
          </div>
        </div>
      </div>
      <p v-if="!scanners.length" class="text-sm text-base-content/60">{{ $t('security.scannerSettings.empty') }}</p>
    </div>
    <dialog ref="dialog" class="modal"><div class="modal-box"><h4 class="font-bold">{{ $t('security.scannerSettings.dialog.title', { name: configuring?.name }) }}</h4><p class="mt-1 text-sm text-base-content/60">{{ $t('security.scannerSettings.dialog.description') }}</p>
      <label v-for="env in configuredEnvs" :key="env.key" class="form-control mt-3"><span class="label-text">{{ env.label || env.key }} <span v-if="env.optional" class="badge badge-ghost badge-xs">{{ $t('security.scannerSettings.dialog.optional') }}</span></span><input v-model="values[env.key]" class="input input-bordered" :type="env.secret ? 'password' : 'text'" :placeholder="env.configured ? $t('security.scannerSettings.dialog.alreadyConfigured') : $t('security.scannerSettings.dialog.enterValue')" /></label>
      <label class="form-control mt-3"><span class="label-text">{{ $t('security.scannerSettings.dialog.dockerImage') }} <span class="badge badge-ghost badge-xs">{{ $t('security.scannerSettings.dialog.optional') }}</span></span><input v-model="dockerImage" class="input input-bordered font-mono" :placeholder="configuring?.image_override || configuring?.docker_image || $t('security.scannerSettings.dialog.defaultImage')" /></label>
      <div class="divider text-xs">{{ $t('security.scannerSettings.dialog.addCustomVariable') }}</div><div class="flex gap-2"><input v-model="customKey" class="input input-bordered input-sm flex-1" :placeholder="$t('security.scannerSettings.dialog.placeholderKey')" /><input v-model="customValue" class="input input-bordered input-sm flex-1" type="password" :placeholder="$t('security.scannerSettings.dialog.placeholderValue')" /><button class="btn btn-sm btn-outline" :disabled="!customKey || !customValue" @click="addCustom">{{ $t('security.scannerSettings.dialog.add') }}</button></div>
      <div class="modal-action"><button class="btn" @click="dialog?.close()">{{ $t('common.actions.cancel') }}</button><button class="btn btn-primary" @click="saveConfig">{{ $t('common.actions.save') }}</button></div></div></dialog>
  </section>
</template>
<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue'
import api from '@/services/api'
const scanners = ref<any[]>([]); const loading = ref(false); const configuring = ref<any | null>(null); const values = ref<Record<string, string>>({}); const dialog = ref<HTMLDialogElement | null>(null)
const dockerImage = ref(''); const customKey = ref(''); const customValue = ref('')
const configuredEnvs = computed(() => [
  ...(configuring.value?.required_env || []),
  ...(configuring.value?.optional_env || []).map((env: any) => ({ ...env, optional: true })),
])
const isEnabled = (scanner: any) => ['installed', 'configured', 'pulling'].includes(scanner.status)
async function load() { if (typeof api.listScanners !== 'function') return; loading.value = true; const res = await api.listScanners(); loading.value = false; if (res.success) scanners.value = res.data ?? [] }
async function toggle(scanner: any) { if (isEnabled(scanner)) await api.removeScanner(scanner.id); else await api.installScanner(scanner.id); await load() }
async function retry(scanner: any) { await api.installScanner(scanner.id); await load() }
function openConfig(scanner: any) { configuring.value = scanner; values.value = { ...(scanner.configured_env || {}) }; dockerImage.value = scanner.image_override || ''; customKey.value = ''; customValue.value = ''; dialog.value?.showModal?.() }
function addCustom() { if (!customKey.value || !customValue.value) return; values.value = { ...values.value, [customKey.value]: customValue.value }; customKey.value = ''; customValue.value = '' }
async function saveConfig() {
  if (!configuring.value) return
  // The API redacts existing scanner secrets. They are evidence that a value
  // exists, not values that may be written back; resubmitting either form can
  // replace a secret or produce an empty-config validation error.
  const env = Object.fromEntries(Object.entries(values.value).filter(([, value]) => value && value !== '***' && !value.startsWith('${keyring:')))
  const imageChanged = dockerImage.value && dockerImage.value !== (configuring.value.image_override || '')
  if (!Object.keys(env).length && !imageChanged) { dialog.value?.close?.(); return }
  const res = await api.configureScanner(configuring.value.id, env, imageChanged ? dockerImage.value : undefined)
  if (res.success) { dialog.value?.close?.(); await load() }
}
function changed() { void load() }
onMounted(() => { void load(); window.addEventListener('mcpproxy:scanner-changed', changed) }); onUnmounted(() => window.removeEventListener('mcpproxy:scanner-changed', changed))
</script>
