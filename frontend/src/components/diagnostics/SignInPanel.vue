<template>
  <!--
    MCP-1821 — calm OAuth Sign-in CTA.

    Replaces the red "Server Error / file a bug" panel for OAuth-protected
    upstreams that simply need the user to authenticate. A first-time login is
    a calm amber prompt; an expired/revoked session keeps an error tone but
    still leads with the actionable Re-login button.
  -->
  <div
    class="alert"
    :class="isReauth ? 'alert-error' : 'alert-warning'"
    role="alert"
    :aria-label="title"
    data-test="oauth-signin-panel"
  >
    <UiIcon name="key" class="w-6 h-6 shrink-0" />
    <div class="w-full">
      <h3 class="font-bold" data-test="oauth-signin-title">{{ title }}</h3>
      <p class="text-sm mt-1" data-test="oauth-signin-body">{{ body }}</p>

      <!-- A server's own sign-in page: the user sees where Log in goes (host
           first, then the full URL) before agreeing to open it. -->
      <p v-if="signInUrl" class="text-sm mt-2" data-test="oauth-signin-url">
        <template v-if="signInHost">Log in opens a page on <strong data-test="oauth-signin-host">{{ signInHost }}</strong>:</template>
        <template v-else>Log in opens this page:</template>
        <span class="block break-all font-mono text-xs mt-1" data-test="oauth-signin-full-url">{{ signInUrl }}</span>
      </p>

      <!-- Quarantine coexists: login is allowed while quarantined, but tools
           stay blocked until the server is approved. Clarify both gates. -->
      <p
        v-if="quarantined"
        class="text-xs opacity-80 mt-2"
        data-test="oauth-signin-quarantine-note"
      >
        This server is also quarantined. You can sign in now, but its tools stay
        blocked until you Approve the server.
      </p>

      <div class="mt-3 flex items-center gap-3 flex-wrap">
        <button
          type="button"
          class="btn btn-sm"
          :class="isReauth ? 'btn-error' : 'btn-warning'"
          :disabled="loading"
          data-test="oauth-signin-login-btn"
          @click="$emit('login', signInUrl)"
        >
          <span v-if="loading" class="loading loading-spinner loading-xs"></span>
          {{ buttonLabel }}
        </button>

        <a
          v-if="resolvedDocsUrl"
          :href="resolvedDocsUrl"
          target="_blank"
          rel="noopener noreferrer"
          class="link link-hover text-xs"
          data-test="oauth-signin-docs-link"
        >
          Learn about OAuth sign-in →
        </a>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import UiIcon from '@/components/UiIcon.vue'
import { computed } from 'vue'
import type { OAuthSignInState } from '@/utils/health'

interface Props {
  serverName: string
  state: OAuthSignInState
  docsUrl?: string
  quarantined?: boolean
  loading?: boolean
  // The server's own message (health.detail) for a sign-in it asked for
  // itself with a URL elicitation; signInUrl is the page Log in opens.
  detail?: string
  signInUrl?: string
}

const props = defineProps<Props>()

// login carries the sign-in URL this panel shows, if any: the only URL a
// Log in may confirm (the user saw it here).
defineEmits<{
  (e: 'login', signInUrl?: string): void
}>()

const DEFAULT_DOCS_URL = 'https://docs.mcpproxy.app/features/oauth-authentication'

const isReauth = computed(() => props.state === 'reauth')

const title = computed(() =>
  isReauth.value
    ? `Session expired — sign in to ${props.serverName}`
    : `Sign in to ${props.serverName}`,
)

const body = computed(() =>
  props.detail ||
  (isReauth.value
    ? `Your session for ${props.serverName} expired or was revoked. Sign in again to reconnect.`
    : `${props.serverName} needs you to sign in before mcpproxy can connect and discover its tools.`),
)

const signInHost = computed(() => {
  if (!props.signInUrl) return ''
  try {
    return new URL(props.signInUrl).host
  } catch {
    return ''
  }
})

const buttonLabel = computed(() => (isReauth.value ? 'Re-login' : 'Log in'))

const resolvedDocsUrl = computed(() => props.docsUrl || DEFAULT_DOCS_URL)
</script>
