import { afterEach } from 'vitest'
import { config, enableAutoUnmount } from '@vue/test-utils'
import { i18n } from '@/i18n'

// Every spec mounts with the real i18n instance. English is the reference
// locale, so a component's English output stays byte-identical to the
// literals it replaced and existing assertions keep their meaning (D15).
i18n.global.locale.value = 'en'
config.global.plugins = [i18n]

// A spec that mounts a component with a polling `setInterval` (e.g.
// OnboardingWizard.vue's onboarding-state poll) leaves it running against the
// shared mocked api module for the rest of the file if nothing ever unmounts
// the wrapper — no test here called `wrapper.unmount()` in an `afterEach`, so
// a leaked interval from one test could consume a call a LATER test's mock
// only returns once (see onboarding-wizard-verify-states.spec.ts). Auto-unmount
// every wrapper after each test closes that gap suite-wide instead of adding
// the same afterEach to every spec file individually.
enableAutoUnmount(afterEach)
