<template>
  <div
    v-if="show"
    class="rounded-lg border border-blue-300 bg-white/80 p-4 dark:border-blue-600 dark:bg-gray-800/80"
    data-testid="oauth-remote-browser"
  >
    <div class="flex items-start gap-3">
      <div
        class="flex h-6 w-6 flex-shrink-0 items-center justify-center rounded-full bg-blue-600 text-white"
      >
        <Icon name="globe" size="sm" />
      </div>
      <div class="min-w-0 flex-1">
        <div class="flex items-center justify-between gap-2">
          <p class="font-medium text-blue-900 dark:text-blue-200">
            {{ t('admin.accounts.oauth.remoteBrowser.title') }}
          </p>
          <button
            v-if="hasLiveSession"
            type="button"
            class="btn btn-secondary text-xs"
            data-testid="oauth-remote-browser-stop"
            @click="handleStop"
          >
            {{ t('admin.accounts.oauth.remoteBrowser.stop') }}
          </button>
        </div>
        <p class="mt-1 text-xs text-blue-700 dark:text-blue-300">
          {{ t('admin.accounts.oauth.remoteBrowser.desc') }}
        </p>

        <!-- idle: entry button -->
        <div v-if="browser.state.value === 'idle'" class="mt-3 space-y-2">
          <p v-if="!proxyId" class="text-xs text-amber-700 dark:text-amber-400" data-testid="oauth-remote-browser-proxy-missing">
            {{ t('admin.accounts.oauth.remoteBrowser.proxyMissing') }}
          </p>
          <button
            type="button"
            class="btn btn-primary text-sm"
            data-testid="oauth-remote-browser-start"
            @click="handleStart"
          >
            <Icon name="globe" size="sm" class="mr-2" />
            {{ t('admin.accounts.oauth.remoteBrowser.start') }}
          </button>
        </div>

        <!-- starting -->
        <div
          v-else-if="browser.state.value === 'starting'"
          class="mt-3 flex items-center gap-2 text-sm text-blue-800 dark:text-blue-200"
          data-testid="oauth-remote-browser-starting"
        >
          <svg class="h-4 w-4 animate-spin" fill="none" viewBox="0 0 24 24">
            <circle class="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" stroke-width="4"></circle>
            <path
              class="opacity-75"
              fill="currentColor"
              d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4zm2 5.291A7.962 7.962 0 014 12H0c0 3.042 1.135 5.824 3 7.938l3-2.647z"
            ></path>
          </svg>
          {{ browser.novncUrl.value ? t('admin.accounts.oauth.remoteBrowser.connecting') : t('admin.accounts.oauth.remoteBrowser.starting') }}
        </div>

        <!-- ready / needs_manual / logged_in: embed noVNC -->
        <div v-if="hasFrame" class="mt-3 space-y-2">
          <iframe
            v-if="browser.novncUrl.value"
            :src="browser.novncUrl.value"
            :title="t('admin.accounts.oauth.remoteBrowser.iframeTitle')"
            class="h-[540px] w-full rounded-lg border border-blue-200 bg-black dark:border-blue-700"
            allow="clipboard-read; clipboard-write"
            referrerpolicy="no-referrer"
            data-testid="oauth-remote-browser-iframe"
          ></iframe>
          <div class="flex flex-wrap items-center justify-between gap-2">
            <p class="text-xs text-blue-700 dark:text-blue-300">
              {{ t('admin.accounts.oauth.remoteBrowser.noVncHint') }}
            </p>
            <a
              v-if="browser.novncUrl.value"
              :href="browser.novncUrl.value"
              target="_blank"
              rel="noopener noreferrer"
              class="inline-flex items-center gap-1 text-xs text-blue-600 hover:text-blue-700 dark:text-blue-400"
              data-testid="oauth-remote-browser-newtab"
            >
              <Icon name="externalLink" size="xs" />
              {{ t('admin.accounts.oauth.remoteBrowser.openInNewTab') }}
            </a>
          </div>
        </div>

        <!-- state messages -->
        <p
          v-if="browser.state.value === 'ready'"
          class="mt-2 text-sm text-blue-800 dark:text-blue-200"
          data-testid="oauth-remote-browser-ready"
        >
          {{ t('admin.accounts.oauth.remoteBrowser.ready') }}
        </p>
        <p
          v-else-if="browser.state.value === 'logged_in'"
          class="mt-2 text-sm text-green-700 dark:text-green-400"
          data-testid="oauth-remote-browser-logged-in"
        >
          {{ t('admin.accounts.oauth.remoteBrowser.loggedIn') }}
        </p>

        <div
          v-if="browser.state.value === 'blocked_by_exit'"
          class="mt-3 rounded-lg border border-amber-300 bg-amber-50 p-3 dark:border-amber-700 dark:bg-amber-900/30"
          data-testid="oauth-remote-browser-blocked"
        >
          <p class="text-sm font-medium text-amber-800 dark:text-amber-300">
            {{ t('admin.accounts.oauth.remoteBrowser.blockedTitle') }}
          </p>
          <p class="mt-1 text-xs text-amber-800 dark:text-amber-300">
            {{ t('admin.accounts.oauth.remoteBrowser.blockedBody') }}
          </p>
          <p class="mt-1 text-xs text-amber-700 dark:text-amber-400">
            {{ t('admin.accounts.oauth.remoteBrowser.blockedTip') }}
          </p>
          <p v-if="browser.hint.value" class="mt-2 text-xs text-amber-900 dark:text-amber-200">{{ browser.hint.value }}</p>
          <div class="mt-2 flex flex-wrap gap-2">
            <button
              type="button"
              class="btn btn-secondary text-xs"
              data-testid="oauth-remote-browser-retry"
              @click="handleStart"
            >
              {{ t('admin.accounts.oauth.remoteBrowser.retry') }}
            </button>
            <button
              type="button"
              class="btn btn-primary text-xs"
              data-testid="oauth-remote-browser-switch-manual"
              @click="handleFallbackToManual"
            >
              {{ t('admin.accounts.oauth.remoteBrowser.useLocalBrowser') }}
            </button>
          </div>
        </div>

        <div
          v-else-if="browser.state.value === 'needs_manual_code'"
          class="mt-3 rounded-lg border border-amber-300 bg-amber-50 p-3 dark:border-amber-700 dark:bg-amber-900/30"
          data-testid="oauth-remote-browser-manual"
        >
          <p class="text-xs text-amber-800 dark:text-amber-300">
            {{ t('admin.accounts.oauth.remoteBrowser.needsManual') }}
          </p>
          <p v-if="browser.hint.value" class="mt-1 text-xs text-amber-900 dark:text-amber-200">{{ browser.hint.value }}</p>
          <button
            type="button"
            class="btn btn-secondary mt-2 text-xs"
            data-testid="oauth-remote-browser-switch-manual"
            @click="handleFallbackToManual"
          >
            {{ t('admin.accounts.oauth.remoteBrowser.useLocalBrowser') }}
          </button>
        </div>

        <div
          v-else-if="browser.state.value === 'failed'"
          class="mt-3 rounded-lg border border-red-200 bg-red-50 p-3 dark:border-red-700 dark:bg-red-900/30"
          data-testid="oauth-remote-browser-failed"
        >
          <p class="text-sm font-medium text-red-700 dark:text-red-400">
            {{ t('admin.accounts.oauth.remoteBrowser.failedTitle') }}
          </p>
          <p class="mt-1 whitespace-pre-line text-xs text-red-600 dark:text-red-400">{{ resolvedError }}</p>
          <div class="mt-2 flex gap-2">
            <button
              type="button"
              class="btn btn-secondary text-xs"
              data-testid="oauth-remote-browser-retry"
              @click="handleStart"
            >
              {{ t('admin.accounts.oauth.remoteBrowser.retry') }}
            </button>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import Icon from '@/components/icons/Icon.vue'
import { useOAuthBrowser } from '@/composables/useOAuthBrowser'

interface Props {
  show?: boolean
  proxyId?: number | null
  /** Start the hosted browser automatically once a proxy is bound (add-account dialog default). */
  autoStart?: boolean
}

const props = withDefaults(defineProps<Props>(), {
  show: true,
  proxyId: null,
  autoStart: false
})

const emit = defineEmits<{
  'logged-in': [tokenInfo: Record<string, unknown>]
  'fallback-manual': []
}>()

const { t } = useI18n()
const browser = useOAuthBrowser()
// polling interval override for tests: read once at setup
const hasLiveSession = computed(
  () =>
    browser.state.value === 'starting' ||
    browser.state.value === 'ready' ||
    browser.state.value === 'needs_manual_code'
)
const hasFrame = computed(
  () =>
    browser.state.value === 'ready' ||
    browser.state.value === 'needs_manual_code' ||
    browser.state.value === 'logged_in'
)

const resolvedError = computed(() => {
  const err = browser.error.value
  if (!err) return ''
  if (err.startsWith('remoteBrowserErrors.')) {
    return t(`admin.accounts.oauth.${err}`)
  }
  return err
})

const handleStart = async () => {
  if (browser.busy.value) return
  await browser.start(props.proxyId)
}

// Auto-start: only once per bound proxy. Manual stop / failure keeps the idle
// state stable (the watcher below only fires on a proxyId change).
let autoStartedProxyId: number | null = null
const tryAutoStart = async () => {
  if (!props.autoStart) return
  const pid = typeof props.proxyId === 'number' && props.proxyId > 0 ? props.proxyId : 0
  if (!pid) return
  if (autoStartedProxyId === pid) return
  if (browser.state.value !== 'idle' && browser.state.value !== 'failed') return
  autoStartedProxyId = pid
  await browser.start(pid)
}

onMounted(() => {
  void tryAutoStart()
})

watch(
  () => props.proxyId,
  () => {
    void tryAutoStart()
  }
)

watch(
  () => props.autoStart,
  (enabled) => {
    if (enabled) void tryAutoStart()
  }
)

const handleStop = async () => {
  await browser.stop()
}

const handleFallbackToManual = async () => {
  await browser.stop()
  emit('fallback-manual')
}

watch(
  () => browser.state.value,
  (state) => {
    if (state === 'logged_in' && browser.tokenInfo.value) {
      emit('logged-in', browser.tokenInfo.value)
    }
  }
)

onBeforeUnmount(() => {
  // Kill chrome + VNC + delete profile on the host when the dialog goes away.
  void browser.stop()
})
</script>
