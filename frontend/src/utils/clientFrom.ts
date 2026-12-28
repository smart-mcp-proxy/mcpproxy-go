import type { ClientAddress } from '@/types/contracts'

export interface ClientFromLabel {
  text: string
  /** Secondary fact: how the address is known. */
  note: string
  /** One sentence for the Manage panel; empty when the label says it all. */
  detail: string
}

/**
 * Where a client connects from, in words (Spec 145 FR-056). A reported address
 * is that proxy's word: it always carries the header's name, and a reported
 * loopback address is never "Local".
 */
export function clientFrom(from?: ClientAddress | null): ClientFromLabel {
  switch (from?.kind) {
    case 'local':
      return { text: 'Local', note: '', detail: 'A program on this computer.' }
    case 'proxy':
      return {
        text: 'Local proxy',
        note: 'address not trusted',
        detail: 'A program on this computer passed the request on with forwarding headers. Any local program can write those, so the address in them is not shown. If it is your reverse proxy, add it to trusted_proxies.',
      }
    case 'network':
      if (from.address) return { text: from.address, note: 'direct', detail: 'Connected to this MCPProxy directly over the network.' }
      break
    case 'forwarded':
      if (from.address) {
        return {
          text: from.address,
          note: from.header ? `reported by ${from.header}` : 'reported by the proxy',
          detail: 'The tunnel or proxy reported this address; MCPProxy cannot verify it. A hosted app such as ChatGPT or claude.ai connects from its provider’s servers, not from your device.',
        }
      }
      return { text: 'Remote', note: 'address not reported', detail: 'Connected through a tunnel or proxy that reported no usable client address.' }
  }
  return { text: '—', note: '', detail: '' }
}
