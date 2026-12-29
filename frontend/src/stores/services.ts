import { defineStore } from 'pinia'
import { ref } from 'vue'
import type { ServiceView } from '@/types/api'
import api from '@/services/api'
import { i18n } from '@/i18n'

// Services (config "services"): helper processes mcpproxy keeps running for
// the servers that need them. `services.changed` is an invalidation: the store
// refetches. Administrator-only: a scoped caller gets 403 and an empty list.
export const SERVICES_CHANGED_EVENT = 'mcpproxy:services.changed'

const STATE_KEYS: Record<string, string> = { running: 'services.state.running', starting: 'services.state.starting', restarting: 'services.state.restarting', idle: 'services.state.idle', disabled: 'services.state.disabled' }
export function serviceStateLabel(state: string): string {
  const key = STATE_KEYS[state]
  return key ? i18n.global.t(key) : state
}
const REFETCH_DEBOUNCE_MS = 250

export const useServicesStore = defineStore('services', () => {
  const services = ref<ServiceView[]>([])
  const loading = ref(false)
  const loaded = ref(false)
  const error = ref<string | null>(null)

  let ticket = 0
  async function fetchServices(): Promise<void> {
    const mine = ++ticket
    loading.value = true
    try {
      const list = await api.getServices()
      if (mine !== ticket) return
      services.value = list
      error.value = null
      loaded.value = true
    } catch (err) {
      if (mine !== ticket) return
      error.value = err instanceof Error ? err.message : i18n.global.t('services.loadFailed')
    } finally {
      if (mine === ticket) loading.value = false
    }
  }

  /** Each name in a server's depends_on with its service, if one has that name. */
  function forServer(dependsOn: string[] | undefined): Array<{ name: string; service?: ServiceView }> {
    return (dependsOn ?? []).map(name => ({ name, service: services.value.find(s => s.name === name) }))
  }

  let timer: ReturnType<typeof setTimeout> | null = null
  let listening = 0
  function invalidate(): void {
    if (timer) clearTimeout(timer)
    timer = setTimeout(() => { timer = null; void fetchServices() }, REFETCH_DEBOUNCE_MS)
  }
  /** Keeps the list current while a page shows it; returns the stop function. */
  function listen(): () => void {
    if (listening++ === 0) window.addEventListener(SERVICES_CHANGED_EVENT, invalidate)
    return () => {
      if (--listening === 0) window.removeEventListener(SERVICES_CHANGED_EVENT, invalidate)
    }
  }

  return { services, loading, loaded, error, fetchServices, forServer, listen }
})
