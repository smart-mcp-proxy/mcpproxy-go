<template>
  <div class="text-center py-20">
    <h1 class="text-6xl font-bold text-base-content/50 mb-4">404</h1>
    <h2 class="text-2xl font-semibold mb-4">{{ t('diagnostics.notFound.title') }}</h2>
    <p class="text-base-content/70 mb-8">
      {{ t('diagnostics.notFound.body') }}
    </p>
    <router-link to="/" class="btn btn-primary">
      {{ t('diagnostics.notFound.goHome') }}
    </router-link>
  </div>
</template>

<script setup lang="ts">
import { useI18n } from 'vue-i18n'

// This is a simple 404 page
const { t } = useI18n()
</script>
