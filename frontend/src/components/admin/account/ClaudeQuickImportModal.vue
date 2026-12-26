<template>
  <BaseDialog
    :show="show"
    :title="t('admin.accounts.quickImport.title')"
    width="extra-wide"
    :close-on-escape="!running"
    :close-on-click-outside="false"
    @close="handleClose"
  >
    <form id="claude-quick-import-form" class="ckq-root" @submit.prevent="handleImport">
      <div class="ckq-hint">{{ t('admin.accounts.quickImport.hint') }}</div>

      <section class="ckq-card">
        <div class="ckq-label">{{ t('admin.accounts.quickImport.inputLabel') }}</div>
        <textarea
          v-model="input"
          :rows="9"
          :disabled="running"
          spellcheck="false"
          autocomplete="off"
          class="input ckq-textarea"
          :placeholder="t('admin.accounts.quickImport.placeholder')"
        ></textarea>
        <div class="ckq-row ckq-between">
          <div class="ckq-summary">
            <template v-if="parsed.entries.length || parsed.keyCount">
              <span>{{ t('admin.accounts.quickImport.foundKeys', { count: parsed.entries.length }) }}</span>
              <span v-if="parsed.proxyCount"> · {{ t('admin.accounts.quickImport.foundProxies', { count: parsed.proxyCount }) }}</span>
              <span v-if="parsed.warnings.length" class="ckq-warn"> · {{ t('admin.accounts.quickImport.warningCount', { count: parsed.warnings.length }) }}</span>
            </template>
            <template v-else>{{ t('admin.accounts.quickImport.emptyHint') }}</template>
          </div>
          <input ref="fileInput" type="file" accept=".txt,.json,.csv,.log" class="ckq-file" @change="handleFile" />
          <button type="button" class="btn btn-secondary btn-sm" :disabled="running" @click="fileInput?.click()">
            {{ t('admin.accounts.quickImport.loadFile') }}
          </button>
        </div>
        <details v-if="parsed.entries.length" class="ckq-preview">
          <summary>{{ t('admin.accounts.quickImport.previewTitle', { count: parsed.entries.length }) }}</summary>
          <ol class="ckq-preview-list">
            <li v-for="entry in previewRows" :key="entry.sessionKey">
              <span class="ckq-mono">{{ maskSessionKey(entry.sessionKey) }}</span>
              <span v-if="entry.type === 'setup-token'" class="ckq-tag">setup-token</span>
              <span v-if="entry.proxyUrl" class="ckq-mono ckq-dim">{{ entry.proxyUrl }}</span>
              <span v-else class="ckq-warn">{{ t('admin.accounts.quickImport.noProxy') }}</span>
            </li>
            <li v-if="parsed.entries.length > previewRows.length" class="ckq-dim">…</li>
          </ol>
        </details>
        <div v-if="parsed.warnings.length" class="ckq-alert">
          {{ parsed.warnings.slice(0, 3).join('；') }}
        </div>
      </section>

      <section class="ckq-card ckq-grid">
        <div class="ckq-field">
          <label class="ckq-label" for="ckq-type">{{ t('admin.accounts.quickImport.defaultType') }}</label>
          <select id="ckq-type" v-model="options.type" class="input ckq-control" :disabled="running">
            <option value="oauth">{{ t('admin.accounts.quickImport.typeOAuth') }}</option>
            <option value="setup-token">{{ t('admin.accounts.quickImport.typeSetupToken') }}</option>
          </select>
        </div>
        <div class="ckq-field">
          <label class="ckq-label" for="ckq-group">{{ t('admin.accounts.quickImport.group') }}</label>
          <select
            id="ckq-group"
            v-model="options.groupIds"
            multiple
            class="input ckq-control ckq-multi"
            :disabled="running"
          >
            <option v-for="g in props.groups" :key="g.id" :value="g.id">{{ g.name }}</option>
          </select>
          <span v-if="!options.groupIds.length" class="ckq-dim ckq-small">{{ t('admin.accounts.quickImport.groupNone') }}</span>
        </div>
        <div class="ckq-field ckq-narrow">
          <label class="ckq-label" for="ckq-concurrency">{{ t('admin.accounts.quickImport.concurrency') }}</label>
          <input id="ckq-concurrency" v-model.number="options.concurrency" type="number" min="1" max="100" :disabled="running" class="input ckq-control" />
        </div>
        <div class="ckq-field ckq-narrow">
          <label class="ckq-label" for="ckq-priority">{{ t('admin.accounts.quickImport.priority') }}</label>
          <input id="ckq-priority" v-model.number="options.priority" type="number" min="0" max="1000" :disabled="running" class="input ckq-control" />
        </div>
        <div class="ckq-field ckq-wide">
          <label class="ckq-check">
            <input v-model="options.tlsFingerprint" type="checkbox" :disabled="running" />
            <span>{{ t('admin.accounts.quickImport.tlsFingerprint') }}</span>
          </label>
          <span class="ckq-dim ckq-small">{{ t('admin.accounts.quickImport.tlsFingerprintHint') }}</span>
        </div>
      </section>

      <div v-if="rows.length" class="ckq-card">
        <div class="ckq-label">{{ t('admin.accounts.quickImport.progressTitle') }}</div>
        <ul class="ckq-results">
          <li v-for="row in rows" :key="row.index" class="ckq-result" :class="row.status">
            <span class="ckq-result-icon">{{ statusIcon(row.status) }}</span>
            <span class="ckq-mono">{{ maskSessionKey(row.sessionKey) }}</span>
            <span class="ckq-result-text">{{ row.message }}</span>
          </li>
        </ul>
      </div>
    </form>

    <template #footer>
      <div class="ckq-footer">
        <div class="ckq-dim ckq-small">{{ t('admin.accounts.quickImport.footerHint') }}</div>
        <div class="ckq-row">
          <button type="button" class="btn btn-secondary" :disabled="running" @click="handleClose">
            {{ t('common.cancel') }}
          </button>
          <button
            type="submit"
            form="claude-quick-import-form"
            class="btn btn-primary"
            :disabled="!canImport"
          >
            {{ running ? t('admin.accounts.quickImport.running') : t('admin.accounts.quickImport.submit', { count: importableCount }) }}
          </button>
        </div>
      </div>
    </template>
  </BaseDialog>
</template>

<script setup lang="ts">
import { computed, reactive, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import BaseDialog from '@/components/common/BaseDialog.vue'
import { adminAPI } from '@/api/admin'
import { useAppStore } from '@/stores/app'
import type { AdminGroup, Proxy as AccountProxy } from '@/types'
import {
  buildAccountCreatePayload,
  buildProxyCreatePayload,
  findMatchingProxy,
  maskSessionKey,
  parseClaudeQuickImport,
  parseProxyUrl,
  type ClaudeImportEntry,
  type QuickImportTokenInfo
} from '@/utils/claudeQuickImport'

interface Props {
  show: boolean
  proxies?: AccountProxy[]
  groups?: AdminGroup[]
}
interface Emits {
  (e: 'close'): void
  (e: 'created'): void
}

const props = withDefaults(defineProps<Props>(), { proxies: () => [], groups: () => [] })
const emit = defineEmits<Emits>()
const { t } = useI18n()
const appStore = useAppStore()

const input = ref('')
const fileInput = ref<HTMLInputElement | null>(null)
const running = ref(false)
const rows = ref<ImportRow[]>([])
const options = reactive<QuickImportOptionsState>({
  type: 'oauth',
  groupIds: [],
  concurrency: 1,
  priority: 0,
  tlsFingerprint: true
})

interface QuickImportOptionsState {
  type: 'oauth' | 'setup-token'
  groupIds: number[]
  concurrency: number
  priority: number
  tlsFingerprint: boolean
}

interface ImportRow {
  index: number
  sessionKey: string
  status: 'pending' | 'proxy' | 'exchange' | 'create' | 'ok' | 'failed'
  message: string
}

const parsed = computed(() => parseClaudeQuickImport(input.value, options.type))
const importableCount = computed(() => parsed.value.entries.filter(e => Boolean(e.proxyUrl)).length)
const canImport = computed(() => importableCount.value > 0 && !running.value)
const previewRows = computed(() => parsed.value.entries.slice(0, 50))

watch(
  () => props.show,
  open => {
    if (open) {
      input.value = ''
      rows.value = []
      options.type = 'oauth'
      options.groupIds = []
      options.concurrency = 1
      options.priority = 0
      options.tlsFingerprint = true
      running.value = false
    }
  }
)

function handleFile(event: Event) {
  const target = event.target as HTMLInputElement
  const file = target.files?.[0]
  target.value = ''
  if (!file) return
  if (file.size > 2 * 1024 * 1024) {
    appStore.showError(t('admin.accounts.quickImport.fileTooLarge'))
    return
  }
  file.text()
    .then(text => {
      input.value = text
    })
    .catch(() => {
      appStore.showError(t('admin.accounts.quickImport.fileReadError'))
    })
}

function handleClose() {
  if (running.value) return
  emit('close')
}

function statusIcon(status: ImportRow['status']): string {
  switch (status) {
    case 'ok':
      return '✓'
    case 'failed':
      return '✗'
    case 'proxy':
    case 'exchange':
    case 'create':
      return '…'
    default:
      return '·'
  }
}

function errorMessage(error: unknown, fallback: string): string {
  const e = error as { response?: { data?: { message?: string; error?: { message?: string } } }; message?: string }
  return e?.response?.data?.error?.message || e?.response?.data?.message || e?.message || fallback
}

/** Resolve (or create) a matching proxy for the pasted URL, caching per URL. */
const proxyCache = new Map<string, number>()

async function ensureProxy(rawUrl: string): Promise<number> {
  const cached = proxyCache.get(rawUrl)
  if (cached) return cached
  const spec = parseProxyUrl(rawUrl)
  if (!spec) throw new Error(t('admin.accounts.quickImport.invalidProxy'))
  let proxies = props.proxies
  if (!proxies.length) proxies = await adminAPI.proxies.getAllWithCount()
  let existing = findMatchingProxy(proxies, spec)
  if (!existing) {
    const created = await adminAPI.proxies.create(buildProxyCreatePayload(spec))
    existing = created as AccountProxy
  }
  const id = Number(existing.id)
  if (!Number.isFinite(id) || id <= 0) throw new Error(t('admin.accounts.quickImport.invalidProxy'))
  proxyCache.set(rawUrl, id)
  return id
}

async function importEntry(entry: ClaudeImportEntry, index: number, total: number, row: ImportRow) {
  row.status = 'proxy'
  row.message = t('admin.accounts.quickImport.stepProxy')
  const proxyId = await ensureProxy(entry.proxyUrl)
  row.status = 'exchange'
  row.message = t('admin.accounts.quickImport.stepExchange')
  const endpoint = entry.type === 'setup-token'
    ? '/admin/accounts/setup-token-cookie-auth'
    : '/admin/accounts/cookie-auth'
  const tokenInfo = await adminAPI.accounts.exchangeCode(endpoint, {
    session_id: '',
    code: entry.sessionKey,
    proxy_id: proxyId
  }) as QuickImportTokenInfo
  if (!tokenInfo || !tokenInfo.access_token) throw new Error(t('admin.accounts.quickImport.exchangeNoToken'))
  row.status = 'create'
  row.message = t('admin.accounts.quickImport.stepCreate')
  const payload = buildAccountCreatePayload(
    entry,
    tokenInfo,
    proxyId,
    {
      type: options.type,
      groupIds: options.groupIds,
      concurrency: Math.max(1, Number(options.concurrency) || 1),
      priority: Math.max(0, Number(options.priority) || 0),
      tlsFingerprint: options.tlsFingerprint
    },
    `Claude ${index}/${total}`
  )
  const created = await adminAPI.accounts.create(payload)
  row.status = 'ok'
  row.message = t('admin.accounts.quickImport.created', { id: created?.id ?? '?', name: created?.name || payload.name })
}

async function handleImport() {
  if (running.value) return
  const entries = parsed.value.entries.filter(e => Boolean(e.proxyUrl))
  if (!entries.length) {
    appStore.showWarning(t('admin.accounts.quickImport.nothingToImport'))
    return
  }
  running.value = true
  rows.value = entries.map((entry, i) => ({
    index: i + 1,
    sessionKey: entry.sessionKey,
    status: 'pending',
    message: t('admin.accounts.quickImport.waiting')
  }))
  proxyCache.clear()
  const rowsBySession = new Map(entries.map((entry, i) => [entry.sessionKey, rows.value[i]]))
  let okCount = 0
  let failedCount = 0
  // Sequential on purpose: cookie-auth talks to claude.ai with per-account proxies.
  for (let i = 0; i < entries.length; i++) {
    const entry = entries[i]
    const row = rowsBySession.get(entry.sessionKey) as ImportRow
    try {
      await importEntry(entry, i + 1, entries.length, row)
      okCount++
    } catch (error) {
      row.status = 'failed'
      row.message = errorMessage(error, t('admin.accounts.quickImport.stepFailed'))
      failedCount++
    }
  }
  running.value = false
  if (okCount > 0) emit('created')
  if (failedCount === 0) {
    appStore.showSuccess(t('admin.accounts.quickImport.allSucceeded', { count: okCount }))
    emit('close')
    return
  }
  appStore.showWarning(t('admin.accounts.quickImport.partial', { ok: okCount, failed: failedCount }))
}
</script>

<style scoped>
.ckq-root { display: flex; flex-direction: column; gap: 14px; }
.ckq-hint { font-size: 13px; line-height: 1.6; color: #6b7280; }
.dark .ckq-hint { color: #9ca3af; }
.ckq-card { border: 1px solid #e5e7eb; border-radius: 10px; padding: 12px; display: flex; flex-direction: column; gap: 10px; }
.dark .ckq-card { border-color: #374151; }
.ckq-label { font-size: 13px; font-weight: 600; }
.ckq-textarea { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 12px; width: 100%; }
.ckq-row { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; }
.ckq-between { justify-content: space-between; }
.ckq-summary { font-size: 12px; color: #6b7280; }
.ckq-warn { color: #d97706; }
.ckq-dim { color: #9ca3af; font-size: 12px; }
.ckq-small { font-size: 12px; }
.ckq-file { display: none; }
.ckq-alert { font-size: 12px; color: #b45309; background: #fffbeb; border: 1px solid #fde68a; border-radius: 6px; padding: 6px 10px; }
.ckq-preview summary { cursor: pointer; font-size: 12px; color: #4f46e5; }
.ckq-preview-list { margin: 8px 0 0; padding-left: 18px; display: flex; flex-direction: column; gap: 4px; font-size: 12px; max-height: 180px; overflow: auto; }
.ckq-preview-list li { display: flex; gap: 8px; align-items: center; flex-wrap: wrap; }
.ckq-mono { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; }
.ckq-tag { font-size: 11px; padding: 0 6px; border-radius: 4px; background: #eef2ff; color: #4338ca; }
.ckq-grid { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); gap: 10px 12px; }
.ckq-field { display: flex; flex-direction: column; gap: 4px; grid-column: span 2; }
.ckq-field.ckq-narrow { grid-column: span 1; }
.ckq-field.ckq-wide { grid-column: 1 / -1; flex-direction: row; align-items: center; gap: 8px; flex-wrap: wrap; }
.ckq-control { width: 100%; }
.ckq-multi { min-height: 72px; }
.ckq-check { display: inline-flex; align-items: center; gap: 6px; font-size: 13px; cursor: pointer; }
.ckq-results { display: flex; flex-direction: column; gap: 6px; max-height: 200px; overflow: auto; margin: 0; padding: 0; list-style: none; font-size: 12px; }
.ckq-result { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.ckq-result.ok .ckq-result-icon { color: #16a34a; }
.ckq-result.failed .ckq-result-icon { color: #dc2626; }
.ckq-result-text { flex: 1; min-width: 0; word-break: break-word; }
.ckq-footer { display: flex; flex-direction: column; gap: 8px; width: 100%; }
.ckq-footer .ckq-row { justify-content: flex-end; }
</style>
