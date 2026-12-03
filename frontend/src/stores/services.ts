import { defineStore } from 'pinia'
import { ref } from 'vue'
import type { ServiceView } from '@/types/api'
import api from '@/services/api'

// Services (config "services"): helper processes mcpproxy keeps running for
// the servers that need them. `services.changed` is an invalidation: the store
// refetches. Administrator-only: a scoped caller gets 403 and an empty list.
export const SERVICES_CHANGED_EVENT = 'mcpproxy:services.changed'

const STATE_LABELS: Record<string, string> = { running: 'Running', starting: 'Starting', restarting: 'Restarting', idle: 'Not needed', disabled: 'Disabled' }
export function serviceStateLabel(state: string): string {
  return STATE_LABELS[state] ?? state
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
      error.value = err instanceof Error ? err.message : 'Failed to load services'
    } finally {
      if (mine === ticket) loading.value = false
    }
  }

  /** The services that list server in used_by. */
  function forServer(server: string): ServiceView[] {
    return services.value.filter(s => s.used_by?.includes(server))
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
