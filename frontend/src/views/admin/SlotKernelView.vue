<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import AppLayout from '@/components/layout/AppLayout.vue'
import Icon from '@/components/icons/Icon.vue'
import { useAppStore } from '@/stores'
import * as slotKernelAPI from '@/api/admin/slotKernel'
import type {
  SlotAction,
  SlotKernelApplyResponse,
  SlotKernelConfigResponse,
  SlotKernelConsole,
  SlotKernelConsoleChannel,
  SlotKernelOverview,
  SlotKernelProbeResponse,
  SlotKernelSettings,
  SlotKernelSettingsResponse,
  SlotKernelSlot,
  SlotKernelTelemetryBlockedResponse,
  SlotKernelVersionsResponse,
  SlotKernelWireSample,
} from '@/api/admin/slotKernel'

const { t } = useI18n()
const appStore = useAppStore()

const REFRESH_INTERVAL_MS = 10000

const overview = ref<SlotKernelOverview | null>(null)
const consoleData = ref<SlotKernelConsole | null>(null)
const consoleHours = ref<number>(24)
const settingsResponse = ref<SlotKernelSettingsResponse | null>(null)
const configRevision = ref<number>(0)
const slots = ref<SlotKernelSlot[]>([])
const wireSamples = ref<SlotKernelWireSample[]>([])
const sampleCount = ref<number>(20)
const telemetry = ref<SlotKernelTelemetryBlockedResponse | null>(null)
const versions = ref<SlotKernelVersionsResponse | null>(null)

const yamlText = ref('')
const validation = ref<SlotKernelApplyResponse | null>(null)
const rollbackRevision = ref<number | null>(null)
const showJson = ref(false)

const pinVersionValue = ref('')
const pinPercent = ref<number>(0)

const probeResult = ref<SlotKernelProbeResponse | null>(null)

const loading = ref(false)
const busySlotId = ref<string | null>(null)
const configBusy = ref<string | null>(null)
const probing = ref(false)
const autoRefresh = ref(false)
let refreshTimer: ReturnType<typeof setInterval> | null = null

/** Collapsible advanced panels (diagnostics that operators rarely need). */
const showAdvanced = ref(false)

function errorMessage(error: unknown): string {
  if (typeof error === 'object' && error !== null && 'message' in error) {
    const message = (error as { message?: unknown }).message
    if (message) return String(message)
  }
  return t('admin.slotKernel.loadError')
}

const settingsRevision = computed<number>(() => settingsResponse.value?.revision ?? 0)
const prettySettings = computed(() =>
  settingsResponse.value ? JSON.stringify(settingsResponse.value.settings, null, 2) : '',
)
const requestsTotal = computed(() => {
  const fromConsole = consoleData.value?.runtime.requests_total
  if (typeof fromConsole === 'number') return fromConsole
  const raw = overview.value?.requests_total as unknown
  return typeof raw === 'number' ? raw : 0
})
const requestsByOutcome = computed(() => {
  const raw = consoleData.value?.config.requests_by_outcome ?? overview.value?.requests_by_outcome ?? {}
  return Object.entries(raw).sort(([a], [b]) => a.localeCompare(b))
})
const telemetryBlockedTotal = computed(
  () => overview.value?.telemetry_blocked_total ?? telemetry.value?.total ?? 0,
)
const telemetryEntries = computed(() => telemetry.value?.entries ?? overview.value?.telemetry_blocked ?? [])
const versionOptions = computed(() => {
  const set = new Set<string>()
  if (versions.value?.current) set.add(versions.value.current)
  if (versions.value?.pinned) set.add(versions.value.pinned)
  for (const profile of versions.value?.profiles ?? []) set.add(profile)
  return [...set]
})

const channels = computed<SlotKernelConsoleChannel[]>(() => consoleData.value?.channels ?? [])
const runtime = computed(() => consoleData.value?.runtime ?? null)
const summary = computed(() => consoleData.value?.summary ?? null)
const configSummary = computed(() => consoleData.value?.config ?? null)

const successRate = computed<number>(() => {
  const s = summary.value
  if (!s) return 0
  const total = s.channels_total
  if (!total) return 0
  return Math.round((s.channels_ready / total) * 100)
})

const activeChannelRows = computed(() => channels.value)
const personOptions = computed(() => {
  const base = ['', 'official', 'official_full', 'zero', 'custom']
  const cur = settingsResponse.value?.settings.crag?.persona_preset ?? ''
  if (cur && !base.includes(cur)) base.push(cur)
  return base
})

// ---------------------------------------------------------------------------
// Quick config form (operators edit the few knobs that matter day to day)
// ---------------------------------------------------------------------------
interface QuickForm {
  enabled: boolean
  cragEnabled: boolean
  personaPreset: string
  personaHide: boolean
  personaEnv: boolean
  defaultMode: string
  maxSlots: number
  maxSlotsPerAccount: number
  queueTimeoutSeconds: number
  turnTimeoutSeconds: number
  requireBoundProxy: boolean
  requireSafetyReport: boolean
  egressBlock: boolean
  timezone: string
  locale: string
  workingDir: string
  nativeToolsMode: string
  httpFallbackEnabled: boolean
  cliPath: string
}

const emptyQuickForm = (): QuickForm => ({
  enabled: false,
  cragEnabled: false,
  personaPreset: '',
  personaHide: true,
  personaEnv: true,
  defaultMode: 'slot',
  maxSlots: 8,
  maxSlotsPerAccount: 1,
  queueTimeoutSeconds: 120,
  turnTimeoutSeconds: 0,
  requireBoundProxy: true,
  requireSafetyReport: false,
  egressBlock: true,
  timezone: '',
  locale: '',
  workingDir: '',
  nativeToolsMode: '',
  httpFallbackEnabled: false,
  cliPath: '',
})

const quick = reactive<QuickForm>(emptyQuickForm())

function quickFromSettings(): QuickForm {
  const s = settingsResponse.value?.settings
  if (!s) return emptyQuickForm()
  return {
    enabled: !!s.enabled,
    cragEnabled: !!s.crag?.enabled,
    personaPreset: s.crag?.persona_preset ?? '',
    personaHide:
      s.crag?.persona_hide_presets?.official_full ??
      s.crag?.usage_passthrough_presets?.official_full ??
      true,
    personaEnv: s.crag?.persona_env_presets?.official_full ?? true,
    defaultMode: s.default_mode ?? 'slot',
    maxSlots: Number(s.capacity?.max_slots ?? 8),
    maxSlotsPerAccount: Number(s.capacity?.max_slots_per_account ?? 1),
    queueTimeoutSeconds: Number(s.capacity?.queue_timeout_seconds ?? 120),
    // G13: 0 means "follow queue_timeout_seconds" (backend EffectiveTurnTimeout).
    turnTimeoutSeconds: Number(s.capacity?.turn_timeout_seconds ?? 0),
    requireBoundProxy: !!s.egress?.require_bound_proxy,
    requireSafetyReport: !!s.egress?.require_safety_report,
    egressBlock: !!s.telemetry?.egress_block,
    timezone: s.crag?.timezone ?? '',
    locale: s.crag?.locale ?? '',
    workingDir: s.crag?.working_dir ?? '',
    nativeToolsMode: s.crag?.native_tools_mode ?? '',
    httpFallbackEnabled: !!s.http_fallback?.enabled,
    cliPath: s.process?.cli_path ?? '',
  }
}

function resetQuick(): void {
  Object.assign(quick, quickFromSettings())
}

watch(settingsResponse, () => resetQuick())

const quickDirty = computed(() => {
  const a = JSON.stringify(quick)
  const b = JSON.stringify(quickFromSettings())
  return a !== b
})

async function onSaveQuick(): Promise<void> {
  const current = settingsResponse.value
  if (!current) return
  const next = JSON.parse(JSON.stringify(current.settings)) as SlotKernelSettings
  next.enabled = quick.enabled
  next.default_mode = quick.defaultMode === 'http' ? 'http' : 'slot'
  next.capacity = {
    ...next.capacity,
    max_slots: Math.max(1, Math.floor(Number(quick.maxSlots) || 1)),
    max_slots_per_account: Math.max(1, Math.floor(Number(quick.maxSlotsPerAccount) || 1)),
    queue_timeout_seconds: Math.max(5, Math.floor(Number(quick.queueTimeoutSeconds) || 120)),
    turn_timeout_seconds: Math.max(0, Math.floor(Number(quick.turnTimeoutSeconds) || 0)),
  }
  next.egress = {
    ...next.egress,
    require_bound_proxy: quick.requireBoundProxy,
    require_safety_report: quick.requireSafetyReport,
  }
  next.telemetry = { ...next.telemetry, egress_block: quick.egressBlock }
  next.process = { ...next.process, cli_path: quick.cliPath.trim() }
  next.http_fallback = { ...next.http_fallback, enabled: quick.httpFallbackEnabled }
  next.crag = {
    ...(next.crag ?? {
      enabled: false,
      persona_preset: '',
      continuation_ttl_seconds: 60,
    }),
    enabled: quick.cragEnabled,
    persona_preset: quick.personaPreset as NonNullable<typeof next.crag>['persona_preset'],
    persona_hide_presets: {
      ...(next.crag?.persona_hide_presets ?? {}),
      official_full: quick.personaHide,
    },
    persona_env_presets: {
      ...(next.crag?.persona_env_presets ?? {}),
      official_full: quick.personaEnv,
    },
    timezone: quick.timezone.trim(),
    locale: quick.locale.trim(),
    working_dir: quick.workingDir.trim(),
    native_tools_mode: quick.nativeToolsMode as NonNullable<typeof next.crag>['native_tools_mode'],
  }
  configBusy.value = 'quick'
  try {
    const result = await slotKernelAPI.updateSettings(next, settingsRevision.value)
    settingsResponse.value = result
    appStore.showSuccess(t('admin.slotKernel.config.applySuccess'))
    await refreshAll(false)
  } catch (error: unknown) {
    if (slotKernelAPI.isRevisionConflict(error)) {
      appStore.showError(t('admin.slotKernel.config.conflict'))
      await reloadAfterConflict()
    } else {
      appStore.showError(errorMessage(error))
    }
  } finally {
    configBusy.value = null
  }
}

// ---------------------------------------------------------------------------
// Display helpers
// ---------------------------------------------------------------------------
function fmtNum(value: number | undefined | null): string {
  if (value === undefined || value === null || Number.isNaN(Number(value))) return '0'
  return Number(value).toLocaleString('en-US')
}

function fmtCost(value: number | undefined | null): string {
  if (!value) return '$0.0000'
  return `$${Number(value).toFixed(4)}`
}

function fmtDuration(ms: number | undefined | null): string {
  if (!ms || ms <= 0) return '—'
  if (ms < 1000) return `${Math.round(ms)}ms`
  if (ms < 60000) return `${(ms / 1000).toFixed(2)}s`
  return `${(ms / 60000).toFixed(1)}m`
}

function fmtTime(iso: string | undefined | null): string {
  if (!iso) return '—'
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return '—'
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${d.getMonth() + 1}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`
}

function stateColor(state: string): string {
  switch (state.toLowerCase()) {
    case 'running':
    case 'ready':
    case 'active':
      return 'green'
    case 'starting':
    case 'warming':
      return 'blue'
    case 'draining':
    case 'stopped':
    case 'idle':
      return 'orange'
    case 'failed':
    case 'error':
    case 'dead':
      return 'red'
    default:
      return 'default'
  }
}

function routeColor(route: string): string {
  switch (route) {
    case 'crag':
      return 'green'
    case 'slot':
      return 'blue'
    case 'http':
      return 'orange'
    default:
      return 'default'
  }
}

function routeLabel(route: string): string {
  switch (route) {
    case 'crag':
      return t('admin.slotKernel.console.routeCrag')
    case 'slot':
      return t('admin.slotKernel.console.routeSlot')
    case 'http':
      return t('admin.slotKernel.console.routeHttp')
    case 'disabled':
      return t('admin.slotKernel.console.routeDisabled')
    default:
      return route
  }
}

function warningLabel(code: string): string {
  const key = `admin.slotKernel.console.warnings.${code}`
  const label = t(key)
  return label === key ? code : label
}

function proxyLabel(ch: SlotKernelConsoleChannel): string {
  if (!ch.proxy) return t('admin.slotKernel.console.noProxy')
  const p = ch.proxy
  return `${p.name || 'proxy#' + p.id} · ${p.host}:${p.port}`
}

function mark(value: boolean): string {
  return value ? '✓' : '✗'
}

function tagClass(color: string): string {
  switch (color) {
    case 'green':
      return 'sk-tag--green'
    case 'blue':
      return 'sk-tag--blue'
    case 'red':
      return 'sk-tag--red'
    case 'orange':
      return 'sk-tag--orange'
    default:
      return 'sk-tag--default'
  }
}

// ---------------------------------------------------------------------------
// Data loading
// ---------------------------------------------------------------------------
async function loadOverview(): Promise<void> {
  overview.value = await slotKernelAPI.getOverview()
}

async function loadConsole(): Promise<void> {
  consoleData.value = await slotKernelAPI.getConsole(consoleHours.value)
}

async function loadSettings(): Promise<void> {
  settingsResponse.value = await slotKernelAPI.getSettings()
}

async function loadConfig(): Promise<void> {
  const config: SlotKernelConfigResponse = await slotKernelAPI.getConfig()
  yamlText.value = config.yaml
  configRevision.value = config.revision
}

async function loadSlots(): Promise<void> {
  const response = await slotKernelAPI.getSlots()
  slots.value = response.slots ?? []
}

async function loadWire(): Promise<void> {
  const response = await slotKernelAPI.getWire(sampleCount.value)
  wireSamples.value = response.samples ?? []
}

async function loadTelemetry(): Promise<void> {
  telemetry.value = await slotKernelAPI.getTelemetryBlocked()
}

async function loadVersions(): Promise<void> {
  versions.value = await slotKernelAPI.getVersions()
  if (!pinVersionValue.value) {
    pinVersionValue.value = versions.value.pinned || versions.value.current || ''
    pinPercent.value = Number(versions.value.percent ?? 0)
  }
}

async function refreshAll(showSpinner = true): Promise<void> {
  if (showSpinner) loading.value = true
  try {
    const results = await Promise.allSettled([
      loadConsole(),
      loadOverview(),
      loadSettings(),
      loadConfig(),
      loadSlots(),
      loadWire(),
      loadTelemetry(),
      loadVersions(),
    ])
    const rejected = results.find((r) => r.status === 'rejected') as PromiseRejectedResult | undefined
    if (rejected) {
      appStore.showError(errorMessage(rejected.reason))
    }
  } finally {
    if (showSpinner) loading.value = false
  }
}

async function onConsoleHoursChange(): Promise<void> {
  try {
    await loadConsole()
  } catch (error: unknown) {
    appStore.showError(errorMessage(error))
  }
}

async function reloadAfterConflict(): Promise<void> {
  try {
    await Promise.all([loadSettings(), loadConfig()])
  } catch (error: unknown) {
    appStore.showError(errorMessage(error))
  }
}

async function onSlotAction(slot: SlotKernelSlot, action: SlotAction): Promise<void> {
  if (action === 'stop' && !window.confirm(t('admin.slotKernel.slots.confirmStop'))) return
  if (action === 'restart' && !window.confirm(t('admin.slotKernel.slots.confirmRestart'))) return
  busySlotId.value = slot.id
  try {
    const result = await slotKernelAPI.slotAction(slot.id, action)
    if (result.ok) {
      appStore.showSuccess(t('admin.slotKernel.actionSuccess'))
    } else {
      appStore.showError(t('admin.slotKernel.actionFailed'))
    }
    await refreshAll(false)
  } catch (error: unknown) {
    appStore.showError(errorMessage(error))
  } finally {
    busySlotId.value = null
  }
}

async function onSampleCountChange(): Promise<void> {
  try {
    await loadWire()
  } catch (error: unknown) {
    appStore.showError(errorMessage(error))
  }
}

async function onValidate(): Promise<void> {
  configBusy.value = 'validate'
  try {
    const result = await slotKernelAPI.applyConfig(yamlText.value, true, configRevision.value)
    validation.value = result
    appStore.showInfo(result.valid ? t('admin.slotKernel.config.valid') : t('admin.slotKernel.config.invalid'))
  } catch (error: unknown) {
    if (slotKernelAPI.isRevisionConflict(error)) {
      appStore.showError(t('admin.slotKernel.config.conflict'))
      await reloadAfterConflict()
    } else {
      appStore.showError(errorMessage(error))
    }
  } finally {
    configBusy.value = null
  }
}

async function onApply(): Promise<void> {
  if (!window.confirm(t('admin.slotKernel.config.applyConfirm'))) return
  configBusy.value = 'apply'
  try {
    const result = await slotKernelAPI.applyConfig(yamlText.value, false, configRevision.value)
    validation.value = result
    if (result.applied) {
      appStore.showSuccess(t('admin.slotKernel.config.applySuccess'))
    } else if (!result.valid) {
      appStore.showError(t('admin.slotKernel.config.invalid'))
    }
    await refreshAll(false)
  } catch (error: unknown) {
    if (slotKernelAPI.isRevisionConflict(error)) {
      appStore.showError(t('admin.slotKernel.config.conflict'))
      await reloadAfterConflict()
    } else {
      appStore.showError(errorMessage(error))
    }
  } finally {
    configBusy.value = null
  }
}

async function onReloadConfig(): Promise<void> {
  configBusy.value = 'reload'
  try {
    await Promise.all([loadConfig(), loadSettings()])
    validation.value = null
    appStore.showSuccess(t('admin.slotKernel.config.reloadSuccess'))
  } catch (error: unknown) {
    appStore.showError(errorMessage(error))
  } finally {
    configBusy.value = null
  }
}

function onExport(): void {
  const blob = new Blob([yamlText.value], { type: 'application/x-yaml;charset=utf-8' })
  const url = URL.createObjectURL(blob)
  const link = document.createElement('a')
  link.href = url
  link.download = t('admin.slotKernel.config.exportFilename') || 'slot-kernel-settings.yaml'
  document.body.appendChild(link)
  link.click()
  document.body.removeChild(link)
  URL.revokeObjectURL(url)
  appStore.showSuccess(t('admin.slotKernel.config.exportSuccess'))
}

async function onImportFile(event: Event): Promise<void> {
  const target = event.target as HTMLInputElement
  const file = target.files?.[0]
  target.value = ''
  if (!file) {
    appStore.showError(t('admin.slotKernel.config.fileRequired'))
    return
  }
  try {
    yamlText.value = await file.text()
    validation.value = null
    appStore.showSuccess(t('admin.slotKernel.config.importSuccess'))
  } catch (error: unknown) {
    appStore.showError(errorMessage(error))
  }
}

async function onRollback(): Promise<void> {
  const revision = Number(rollbackRevision.value)
  if (!Number.isFinite(revision) || revision <= 0) return
  configBusy.value = 'rollback'
  try {
    const result = await slotKernelAPI.rollback(revision)
    settingsResponse.value = result
    appStore.showSuccess(t('admin.slotKernel.config.rollbackSuccess'))
    await refreshAll(false)
  } catch (error: unknown) {
    if (slotKernelAPI.isRevisionConflict(error)) {
      appStore.showError(t('admin.slotKernel.config.conflict'))
      await reloadAfterConflict()
    } else {
      appStore.showError(errorMessage(error))
    }
  } finally {
    configBusy.value = null
  }
}

async function onPinVersion(): Promise<void> {
  if (!pinVersionValue.value) return
  const percent = Math.min(100, Math.max(0, Math.round(Number(pinPercent.value) || 0)))
  try {
    const result = await slotKernelAPI.pinVersion(pinVersionValue.value, percent)
    if (versions.value) {
      versions.value = {
        ...versions.value,
        current: result.current,
        pinned: result.pinned,
        percent: result.percent,
      }
    }
    appStore.showSuccess(t('admin.slotKernel.versions.pinSuccess'))
    await loadOverview()
  } catch (error: unknown) {
    appStore.showError(errorMessage(error))
  }
}

async function onProbe(): Promise<void> {
  if (!window.confirm(t('admin.slotKernel.probe.confirm'))) return
  probing.value = true
  try {
    probeResult.value = await slotKernelAPI.probe()
    if (probeResult.value.ok) {
      appStore.showSuccess(t('admin.slotKernel.probe.success'))
    } else {
      appStore.showError(t('admin.slotKernel.probe.failed'))
    }
  } catch (error: unknown) {
    appStore.showError(errorMessage(error))
  } finally {
    probing.value = false
  }
}

function stopAutoRefresh(): void {
  if (refreshTimer !== null) {
    clearInterval(refreshTimer)
    refreshTimer = null
  }
}

function startAutoRefresh(): void {
  stopAutoRefresh()
  refreshTimer = setInterval(() => {
    void refreshAll(false)
  }, REFRESH_INTERVAL_MS)
}

watch(autoRefresh, (enabled) => {
  if (enabled) startAutoRefresh()
  else stopAutoRefresh()
})

onMounted(() => {
  void refreshAll()
})

onBeforeUnmount(() => {
  stopAutoRefresh()
})
</script>

<template>
  <AppLayout>
    <div class="slot-kernel-view space-y-6">
      <!-- ================= Header ================= -->
      <section class="slot-kernel-header card">
        <div class="header-main">
          <div class="header-titles">
            <h1 class="page-title">
              {{ t('admin.slotKernel.title') }}
              <span class="sk-tag" :class="tagClass(overview?.enabled ? 'green' : 'default')" data-testid="enabled-badge">
                {{ overview?.enabled ? t('admin.slotKernel.enabled') : t('admin.slotKernel.disabled') }}
              </span>
              <span
                v-if="configSummary?.crag_enabled"
                class="sk-tag sk-tag--green"
                data-testid="crag-badge"
              >{{ t('admin.slotKernel.console.cragActive') }}</span>
            </h1>
            <p class="page-desc">{{ t('admin.slotKernel.description') }}</p>
          </div>
          <div class="header-actions">
            <label class="auto-refresh-toggle" :title="t('admin.slotKernel.autoRefreshHint')">
              <input v-model="autoRefresh" type="checkbox" data-testid="auto-refresh-toggle" />
              <span>{{ t('admin.slotKernel.autoRefresh') }}</span>
            </label>
            <button class="btn btn-secondary" data-testid="refresh-btn" :disabled="loading" @click="refreshAll()">
              <Icon name="refresh" size="sm" />
              {{ t('admin.slotKernel.refresh') }}
            </button>
          </div>
        </div>
        <div class="header-meta">
          <div class="meta-item">
            <span class="meta-label">{{ t('admin.slotKernel.currentVersion') }}</span>
            <code>{{ overview?.version || '—' }}</code>
          </div>
          <div class="meta-item">
            <span class="meta-label">{{ t('admin.slotKernel.pinnedVersion') }}</span>
            <code>{{ overview?.pinned_version || '—' }}</code>
            <span class="meta-sub">{{ overview?.pin_percent ?? 0 }}%</span>
          </div>
          <div class="meta-item">
            <span class="meta-label">{{ t('admin.slotKernel.revision') }}</span>
            <code>{{ settingsRevision }}</code>
          </div>
          <div class="meta-item">
            <span class="meta-label">{{ t('admin.slotKernel.console.concurrency') }}</span>
            <code>{{ runtime?.active_turns ?? 0 }} / {{ runtime?.max_turns ?? 0 }}</code>
          </div>
          <div class="meta-item">
            <span class="meta-label">{{ t('admin.slotKernel.console.pendingHandoffs') }}</span>
            <code>{{ runtime?.pending_handoffs ?? 0 }}</code>
          </div>
        </div>
      </section>

      <!-- ================= Overview KPIs ================= -->
      <section class="overview-grid" data-testid="overview-section">
        <div class="card kpi-card">
          <div class="kpi-label">{{ t('admin.slotKernel.console.activeChannels') }}</div>
          <div class="kpi-value" data-testid="slots-total">{{ summary?.channels_total ?? 0 }}</div>
          <div class="kpi-sub">{{ t('admin.slotKernel.console.channelsReady', { ready: summary?.channels_ready ?? 0 }) }}</div>
        </div>
        <div class="card kpi-card" :class="{ 'drift-alert': overview?.drift_alert }" data-testid="drift-card">
          <div class="kpi-label">{{ t('admin.slotKernel.overview.driftScore') }}</div>
          <div class="kpi-value" data-testid="drift-score">{{ overview?.drift_score ?? 0 }}</div>
          <div class="kpi-sub">
            {{ overview?.drift_alert ? t('admin.slotKernel.overview.driftAlert') : t('admin.slotKernel.console.driftOk') }}
          </div>
        </div>
        <div class="card kpi-card">
          <div class="kpi-label">{{ t('admin.slotKernel.overview.requestsTotal') }}</div>
          <div class="kpi-value" data-testid="requests-total">{{ requestsTotal }}</div>
          <div class="kpi-sub">{{ t('admin.slotKernel.console.requestsWindow', { n: fmtNum(summary?.requests_in_window) }) }}</div>
        </div>
        <div class="card kpi-card">
          <div class="kpi-label">{{ t('admin.slotKernel.console.tokens') }}</div>
          <div class="kpi-value" data-testid="tokens-total">
            {{ fmtNum((summary?.input_tokens ?? 0) + (summary?.output_tokens ?? 0)) }}
          </div>
          <div class="kpi-sub">
            in {{ fmtNum(summary?.input_tokens) }} · out {{ fmtNum(summary?.output_tokens) }} · cache {{ fmtNum(summary?.cache_creation_tokens) }}
          </div>
        </div>
        <div class="card kpi-card">
          <div class="kpi-label">{{ t('admin.slotKernel.console.cost') }}</div>
          <div class="kpi-value" data-testid="cost-total">{{ fmtCost(summary?.cost) }}</div>
          <div class="kpi-sub">{{ t('admin.slotKernel.console.readyRate', { pct: successRate }) }}</div>
        </div>
        <div class="card kpi-card">
          <div class="kpi-label">{{ t('admin.slotKernel.console.safety') }}</div>
          <div class="kpi-value" data-testid="restarts-total">{{ overview?.restarts_total ?? 0 }}</div>
          <div class="kpi-sub">
            {{ t('admin.slotKernel.overview.restartsTotal') }} ·
            <span data-testid="telemetry-blocked-total">{{ telemetryBlockedTotal }}</span>
            {{ t('admin.slotKernel.overview.telemetryBlocked') }}
          </div>
        </div>
      </section>

      <!-- ================= Channels (accounts) ================= -->
      <section class="card channels-card" data-testid="channels-section">
        <div class="section-head">
          <div>
            <h2 class="section-title">{{ t('admin.slotKernel.console.channelsTitle') }}</h2>
            <p class="section-desc">{{ t('admin.slotKernel.console.channelsDesc') }}</p>
          </div>
          <div class="section-tools">
            <label class="label-inline">{{ t('admin.slotKernel.console.window') }}</label>
            <select v-model.number="consoleHours" class="input input-sm" data-testid="console-hours" @change="onConsoleHoursChange">
              <option :value="1">1h</option>
              <option :value="6">6h</option>
              <option :value="24">24h</option>
              <option :value="72">72h</option>
              <option :value="168">7d</option>
            </select>
          </div>
        </div>
        <div class="table-wrap">
          <table class="data-table" data-testid="channels-table">
            <thead>
              <tr>
                <th>{{ t('admin.slotKernel.console.account') }}</th>
                <th>{{ t('admin.slotKernel.console.status') }}</th>
                <th>{{ t('admin.slotKernel.console.route') }}</th>
                <th>{{ t('admin.slotKernel.console.model') }}</th>
                <th>{{ t('admin.slotKernel.console.concurrency') }}</th>
                <th>{{ t('admin.slotKernel.console.proxy') }}</th>
                <th class="num">{{ t('admin.slotKernel.console.requests') }}</th>
                <th class="num">{{ t('admin.slotKernel.console.tokensShort') }}</th>
                <th class="num">{{ t('admin.slotKernel.console.cost') }}</th>
                <th class="num">{{ t('admin.slotKernel.console.latency') }}</th>
                <th>{{ t('admin.slotKernel.console.lastRequest') }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="ch in activeChannelRows" :key="ch.account_id" :data-testid="`channel-${ch.account_id}`">
                <td>
                  <div class="acc-name">
                    {{ ch.name || '—' }} <span class="acc-id">#{{ ch.account_id }}</span>
                  </div>
                  <div class="acc-email">{{ ch.email || '—' }}</div>
                  <div v-if="ch.groups.length" class="acc-groups">
                    <span v-for="g in ch.groups" :key="g.id" class="chip">{{ g.name }}</span>
                  </div>
                </td>
                <td>
                  <span class="sk-tag" :class="tagClass(stateColor(ch.status))">{{ ch.status }}</span>
                  <div class="acc-email">{{ ch.schedulable ? t('admin.slotKernel.console.schedulable') : t('admin.slotKernel.console.unschedulable') }}</div>
                  <div v-if="ch.error_message" class="warn-text" :title="ch.error_message">{{ ch.error_message }}</div>
                  <div class="acc-email" data-testid="channel-safety-badge" :title="ch.safety_passed != null ? `${ch.safety_passed}/${ch.safety_total ?? 6}` : ''">{{ ch.safety_badge || '体检 0/6' }}</div>
                </td>
                <td>
                  <span class="sk-tag" :class="tagClass(routeColor(ch.route))">{{ routeLabel(ch.route) }}</span>
                  <div class="acc-email" :title="ch.route_reason">{{ ch.route_reason }}</div>
                  <div v-for="w in ch.warnings" :key="w" class="warn-text">{{ warningLabel(w) }}</div>
                </td>
                <td>
                  <code class="model-name">{{ ch.model || '—' }}</code>
                  <div v-if="ch.usage.last_model && ch.usage.last_model !== ch.model" class="acc-email">{{ ch.usage.last_model }}</div>
                </td>
                <td>
                  <div class="conc">
                    <span class="conc-now">{{ ch.active_turns }}</span>
                    <span class="conc-max">/ {{ ch.max_turns || runtime?.max_turns_per_account || 1 }}</span>
                  </div>
                  <div class="acc-email">
                    {{ t('admin.slotKernel.console.turnsOk') }} {{ ch.turns_ok }} · {{ t('admin.slotKernel.console.turnsFailed') }} {{ ch.turns_failed }}
                  </div>
                  <div v-if="ch.pending_handoffs" class="acc-email">
                    {{ t('admin.slotKernel.console.pendingHandoffs') }} {{ ch.pending_handoffs }}
                  </div>
                  <div v-if="ch.last_error" class="warn-text" :title="ch.last_error">{{ ch.last_error }}</div>
                  <div v-if="ch.p95_duration_ms || ch.p95_first_byte_ms" class="acc-email" data-testid="channel-latency-p95">
                    p95 {{ fmtDuration(ch.p95_duration_ms || 0) }} · ttfb {{ fmtDuration(ch.p95_first_byte_ms || 0) }}
                  </div>
                  <div v-if="ch.recent_failure" class="warn-text" data-testid="channel-recent-failure" :title="ch.recent_failure">
                    {{ ch.recent_failure }}
                  </div>
                  <div v-if="ch.usage_complete === false" class="warn-text" data-testid="channel-usage-incomplete">
                    {{ t('admin.slotKernel.console.usageIncomplete') }}<span v-if="ch.usage_missing_fields?.length"> ({{ ch.usage_missing_fields.join(', ') }})</span>
                  </div>
                </td>
                <td>
                  <div v-if="ch.proxy" class="proxy-cell">
                    <span class="sk-tag" :class="tagClass(ch.proxy.status === 'active' ? 'green' : 'red')">{{ ch.proxy.status || 'unknown' }}</span>
                    <div class="acc-email">{{ proxyLabel(ch) }}</div>
                  </div>
                  <span v-else class="acc-email">{{ proxyLabel(ch) }}</span>
                  <div v-if="ch.exit_ip || ch.exit_country" class="acc-email" data-testid="channel-exit-info">
                    exit {{ ch.exit_ip || '—' }}<span v-if="ch.exit_country"> · {{ ch.exit_country }}</span>
                  </div>
                  <div v-if="ch.dns_ok != null" class="acc-email" data-testid="channel-dns-info" :title="ch.dns_endpoint">
                    DoH {{ ch.dns_ok ? '✓' : '✗' }}<span v-if="ch.dns_answers?.length"> → {{ ch.dns_answers.join(', ') }}</span><span v-if="ch.dns_latency_ms != null"> · {{ ch.dns_latency_ms }}ms</span>
                  </div>
                </td>
                <td class="num">{{ fmtNum(ch.usage.requests) }}</td>
                <td class="num">
                  <div>{{ fmtNum(ch.usage.input_tokens) }} in</div>
                  <div class="acc-email">{{ fmtNum(ch.usage.output_tokens) }} out · {{ fmtNum(ch.usage.cache_creation_tokens) }} cache</div>
                </td>
                <td class="num">{{ fmtCost(ch.usage.cost) }}</td>
                <td class="num">
                  <div>{{ fmtDuration(ch.usage.avg_duration_ms) }}</div>
                  <div class="acc-email">ttft {{ fmtDuration(ch.usage.avg_first_token_ms) }}</div>
                </td>
                <td>
                  <div>{{ fmtTime(ch.usage.last_request_at || ch.last_used_at) }}</div>
                  <div v-if="ch.last_turn_at" class="acc-email">turn {{ fmtTime(ch.last_turn_at) }}</div>
                </td>
              </tr>
              <tr v-if="!activeChannelRows.length">
                <td colspan="11" class="empty-cell">{{ t('admin.slotKernel.console.noChannels') }}</td>
              </tr>
            </tbody>
          </table>
        </div>
        <div class="outcome-row" v-if="requestsByOutcome.length">
          <span class="meta-label">{{ t('admin.slotKernel.console.requestsByOutcome') }}</span>
          <span v-for="[outcome, count] in requestsByOutcome" :key="outcome" class="chip">{{ outcome }}: {{ count }}</span>
        </div>
      </section>

      <!-- ================= Quick configuration ================= -->
      <section class="card config-card" data-testid="quick-config">
        <div class="section-head">
          <div>
            <h2 class="section-title">{{ t('admin.slotKernel.console.quickConfigTitle') }}</h2>
            <p class="section-desc">{{ t('admin.slotKernel.console.quickConfigDesc') }}</p>
          </div>
          <div class="section-tools">
            <button class="btn btn-secondary btn-sm" :disabled="!quickDirty || configBusy === 'quick'" @click="resetQuick">
              {{ t('admin.slotKernel.console.reset') }}
            </button>
            <button
              class="btn btn-primary btn-sm"
              data-testid="quick-save-btn"
              :disabled="!quickDirty || configBusy === 'quick' || !settingsResponse"
              @click="onSaveQuick"
            >
              {{ configBusy === 'quick' ? t('admin.slotKernel.console.saving') : t('admin.slotKernel.console.save') }}
            </button>
          </div>
        </div>
        <div class="quick-grid">
          <label class="field">
            <span class="field-label">{{ t('admin.slotKernel.console.field.slotKernelEnabled') }}</span>
            <button
              type="button"
              class="toggle-btn"
              :class="{ on: quick.enabled }"
              data-testid="quick-enabled"
              :aria-pressed="quick.enabled"
              @click="quick.enabled = !quick.enabled"
            >
              <span class="toggle-knob" />
            </button>
            <span class="field-hint">{{ t('admin.slotKernel.console.field.slotKernelEnabledHint') }}</span>
          </label>

          <label class="field">
            <span class="field-label">{{ t('admin.slotKernel.console.field.cragEnabled') }}</span>
            <button
              type="button"
              class="toggle-btn"
              :class="{ on: quick.cragEnabled }"
              data-testid="quick-crag-enabled"
              :aria-pressed="quick.cragEnabled"
              @click="quick.cragEnabled = !quick.cragEnabled"
            >
              <span class="toggle-knob" />
            </button>
            <span class="field-hint">{{ t('admin.slotKernel.console.field.cragEnabledHint') }}</span>
          </label>

          <label class="field">
            <span class="field-label">{{ t('admin.slotKernel.console.field.personaPreset') }}</span>
            <select v-model="quick.personaPreset" class="input" data-testid="quick-persona">
              <option v-for="p in personOptions" :key="p" :value="p">{{ p || t('admin.slotKernel.console.field.personaDefault') }}</option>
            </select>
            <span class="field-hint">{{ t('admin.slotKernel.console.field.personaPresetHint') }}</span>
          </label>

          <label class="field">
            <span class="field-label">{{ t('admin.slotKernel.console.field.personaHide') }}</span>
            <button
              type="button"
              class="toggle-btn"
              :class="{ on: quick.personaHide }"
              data-testid="quick-persona-hide"
              :aria-pressed="quick.personaHide"
              @click="quick.personaHide = !quick.personaHide"
            >
              <span class="toggle-knob" />
            </button>
            <span class="field-hint">{{ t('admin.slotKernel.console.field.personaHideHint') }}</span>
          </label>

          <label class="field">
            <span class="field-label">{{ t('admin.slotKernel.console.field.personaEnv') }}</span>
            <button
              type="button"
              class="toggle-btn"
              :class="{ on: quick.personaEnv }"
              data-testid="quick-persona-env"
              :aria-pressed="quick.personaEnv"
              @click="quick.personaEnv = !quick.personaEnv"
            >
              <span class="toggle-knob" />
            </button>
            <span class="field-hint">{{ t('admin.slotKernel.console.field.personaEnvHint') }}</span>
          </label>

          <label class="field">
            <span class="field-label">{{ t('admin.slotKernel.console.field.defaultMode') }}</span>
            <select v-model="quick.defaultMode" class="input" data-testid="quick-default-mode">
              <option value="slot">{{ t('admin.slotKernel.console.field.modeSlot') }}</option>
              <option value="http">{{ t('admin.slotKernel.console.field.modeHttp') }}</option>
            </select>
            <span class="field-hint">{{ t('admin.slotKernel.console.field.defaultModeHint') }}</span>
          </label>

          <label class="field">
            <span class="field-label">{{ t('admin.slotKernel.console.field.maxSlots') }}</span>
            <input v-model.number="quick.maxSlots" type="number" min="1" max="256" class="input" data-testid="quick-max-slots" />
            <span class="field-hint">{{ t('admin.slotKernel.console.field.maxSlotsHint') }}</span>
          </label>

          <label class="field">
            <span class="field-label">{{ t('admin.slotKernel.console.field.maxSlotsPerAccount') }}</span>
            <input v-model.number="quick.maxSlotsPerAccount" type="number" min="1" max="64" class="input" data-testid="quick-max-per-account" />
            <span class="field-hint">{{ t('admin.slotKernel.console.field.maxSlotsPerAccountHint') }}</span>
          </label>

          <label class="field">
            <span class="field-label">{{ t('admin.slotKernel.console.field.queueTimeout') }}</span>
            <input v-model.number="quick.queueTimeoutSeconds" type="number" min="5" max="3600" class="input" data-testid="quick-queue-timeout" />
            <span class="field-hint">{{ t('admin.slotKernel.console.field.queueTimeoutHint') }}</span>
          </label>

          <label class="field">
            <span class="field-label">{{ t('admin.slotKernel.console.field.turnTimeout') }}</span>
            <input v-model.number="quick.turnTimeoutSeconds" type="number" min="0" max="3600" class="input" data-testid="quick-turn-timeout" />
            <span class="field-hint">{{ t('admin.slotKernel.console.field.turnTimeoutHint') }}</span>
          </label>

          <label class="field">
            <span class="field-label">{{ t('admin.slotKernel.console.field.requireBoundProxy') }}</span>
            <button
              type="button"
              class="toggle-btn"
              :class="{ on: quick.requireBoundProxy }"
              data-testid="quick-require-proxy"
              :aria-pressed="quick.requireBoundProxy"
              @click="quick.requireBoundProxy = !quick.requireBoundProxy"
            >
              <span class="toggle-knob" />
            </button>
            <span class="field-hint">{{ t('admin.slotKernel.console.field.requireBoundProxyHint') }}</span>
          </label>
          <label class="field">
            <span class="field-label">{{ t('admin.slotKernel.console.field.requireSafetyReport') }}</span>
            <button
              type="button"
              class="toggle-btn"
              :class="{ on: quick.requireSafetyReport }"
              data-testid="quick-require-safety-report"
              :aria-pressed="quick.requireSafetyReport"
              @click="quick.requireSafetyReport = !quick.requireSafetyReport"
            >
              {{ quick.requireSafetyReport ? t('common.enabled') : t('common.disabled') }}
            </button>
            <span class="field-hint">{{ t('admin.slotKernel.console.field.requireSafetyReportHint') }}</span>
          </label>

          <label class="field">
            <span class="field-label">{{ t('admin.slotKernel.console.field.egressBlock') }}</span>
            <button
              type="button"
              class="toggle-btn"
              :class="{ on: quick.egressBlock }"
              data-testid="quick-egress-block"
              :aria-pressed="quick.egressBlock"
              @click="quick.egressBlock = !quick.egressBlock"
            >
              <span class="toggle-knob" />
            </button>
            <span class="field-hint">{{ t('admin.slotKernel.console.field.egressBlockHint') }}</span>
          </label>

          <label class="field">
            <span class="field-label">{{ t('admin.slotKernel.console.field.httpFallback') }}</span>
            <button
              type="button"
              class="toggle-btn"
              :class="{ on: quick.httpFallbackEnabled }"
              data-testid="quick-http-fallback"
              :aria-pressed="quick.httpFallbackEnabled"
              @click="quick.httpFallbackEnabled = !quick.httpFallbackEnabled"
            >
              <span class="toggle-knob" />
            </button>
            <span class="field-hint">{{ t('admin.slotKernel.console.field.httpFallbackHint') }}</span>
          </label>

          <label class="field">
            <span class="field-label">{{ t('admin.slotKernel.console.field.timezone') }}</span>
            <input v-model="quick.timezone" type="text" class="input" placeholder="America/Chicago" data-testid="quick-timezone" />
            <span class="field-hint">{{ t('admin.slotKernel.console.field.timezoneHint') }}</span>
          </label>

          <label class="field">
            <span class="field-label">{{ t('admin.slotKernel.console.field.locale') }}</span>
            <input v-model="quick.locale" type="text" class="input" placeholder="en-US" data-testid="quick-locale" />
            <span class="field-hint">{{ t('admin.slotKernel.console.field.localeHint') }}</span>
          </label>

          <label class="field">
            <span class="field-label">{{ t('admin.slotKernel.console.field.workingDir') }}</span>
            <input v-model="quick.workingDir" type="text" class="input" placeholder="/app/data/slotkernel/work" data-testid="quick-working-dir" />
            <span class="field-hint">{{ t('admin.slotKernel.console.field.workingDirHint') }}</span>
          </label>

          <label class="field">
            <span class="field-label">{{ t('admin.slotKernel.console.field.nativeToolsMode') }}</span>
            <select v-model="quick.nativeToolsMode" class="input" data-testid="quick-native-tools">
              <option value="">{{ t('admin.slotKernel.console.field.personaDefault') }}</option>
              <option value="caller">caller</option>
              <option value="preserve_native">preserve_native</option>
              <option value="merge_native">merge_native</option>
            </select>
            <span class="field-hint">{{ t('admin.slotKernel.console.field.nativeToolsModeHint') }}</span>
          </label>

          <label class="field">
            <span class="field-label">{{ t('admin.slotKernel.console.field.cliPath') }}</span>
            <input v-model="quick.cliPath" type="text" class="input" placeholder="/opt/claude-code/claude" data-testid="quick-cli-path" />
            <span class="field-hint">{{ t('admin.slotKernel.console.field.cliPathHint') }}</span>
          </label>
        </div>
      </section>

      <!-- ================= Advanced (collapsed) ================= -->
      <section class="card advanced-card">
        <button class="advanced-toggle" data-testid="toggle-advanced" @click="showAdvanced = !showAdvanced">
          <span>{{ showAdvanced ? '▾' : '▸' }} {{ t('admin.slotKernel.console.advanced') }}</span>
          <span class="section-desc">{{ t('admin.slotKernel.console.advancedHint') }}</span>
        </button>

        <div v-show="showAdvanced" class="advanced-body">
          <!-- Legacy resident slots -->
          <div class="sub-section" data-testid="slots-section">
            <div class="sub-head">
              <h3 class="sub-title">{{ t('admin.slotKernel.slots.title') }}</h3>
              <span class="section-desc">{{ t('admin.slotKernel.console.legacySlotsHint') }}</span>
            </div>
            <table class="data-table">
              <thead>
                <tr>
                  <th>{{ t('admin.slotKernel.slots.id') }}</th>
                  <th>{{ t('admin.slotKernel.slots.accountId') }}</th>
                  <th>{{ t('admin.slotKernel.slots.state') }}</th>
                  <th>{{ t('admin.slotKernel.slots.pid') }}</th>
                  <th>{{ t('admin.slotKernel.slots.restarts') }}</th>
                  <th>{{ t('admin.slotKernel.slots.lastActive') }}</th>
                  <th>{{ t('admin.slotKernel.slots.proxyBound') }}</th>
                  <th>{{ t('admin.slotKernel.slots.actions') }}</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="slot in slots" :key="slot.id" :data-testid="`slot-row-${slot.id}`">
                  <td><code>{{ slot.id }}</code></td>
                  <td>{{ slot.account_id }}</td>
                  <td><span class="sk-tag" :class="tagClass(stateColor(slot.state))">{{ slot.state }}</span></td>
                  <td>{{ slot.pid }}</td>
                  <td>{{ slot.restarts }}</td>
                  <td>{{ fmtTime(slot.last_active) }}</td>
                  <td>{{ slot.proxy_bound ? t('admin.slotKernel.slots.yes') : t('admin.slotKernel.slots.no') }}</td>
                  <td class="actions-cell">
                    <button
                      v-for="action in (['start', 'stop', 'restart', 'drain'] as SlotAction[])"
                      :key="action"
                      class="btn btn-secondary btn-sm"
                      :data-testid="`slot-${slot.id}-${action}`"
                      :disabled="busySlotId === slot.id"
                      @click="onSlotAction(slot, action)"
                    >{{ t(`admin.slotKernel.slots.${action}`) }}</button>
                  </td>
                </tr>
                <tr v-if="!slots.length">
                  <td colspan="8" class="empty-cell">{{ t('admin.slotKernel.slots.empty') }}</td>
                </tr>
              </tbody>
            </table>
          </div>

          <!-- Wire samples -->
          <div class="sub-section" data-testid="wire-section">
            <div class="sub-head">
              <h3 class="sub-title">{{ t('admin.slotKernel.wire.title') }}</h3>
              <label class="label-inline">{{ t('admin.slotKernel.wire.sampleCount') }}</label>
              <select v-model.number="sampleCount" class="input input-sm" data-testid="sample-count" @change="onSampleCountChange">
                <option v-for="n in [10, 20, 50, 100]" :key="n" :value="n">{{ n }}</option>
              </select>
            </div>
            <table class="data-table">
              <thead>
                <tr>
                  <th>{{ t('admin.slotKernel.wire.at') }}</th>
                  <th>{{ t('admin.slotKernel.wire.accountId') }}</th>
                  <th>{{ t('admin.slotKernel.wire.model') }}</th>
                  <th>{{ t('admin.slotKernel.wire.hasBilling') }}</th>
                  <th>{{ t('admin.slotKernel.wire.cchMatch') }}</th>
                  <th>{{ t('admin.slotKernel.wire.fp3Match') }}</th>
                  <th>{{ t('admin.slotKernel.wire.reasons') }}</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="(sample, i) in wireSamples" :key="i">
                  <td>{{ fmtTime(sample.at) }}</td>
                  <td>{{ sample.account_id }}</td>
                  <td><code>{{ sample.model }}</code></td>
                  <td>{{ mark(sample.has_billing) }}</td>
                  <td>{{ mark(sample.cch_match) }}</td>
                  <td>{{ mark(sample.fp3_match) }}</td>
                  <td>{{ sample.reasons?.join(', ') || '—' }}</td>
                </tr>
                <tr v-if="!wireSamples.length">
                  <td colspan="7" class="empty-cell">{{ t('admin.slotKernel.wire.empty') }}</td>
                </tr>
              </tbody>
            </table>
          </div>

          <!-- Telemetry blocked -->
          <div class="sub-section" data-testid="telemetry-section">
            <div class="sub-head">
              <h3 class="sub-title">{{ t('admin.slotKernel.telemetry.title') }}</h3>
              <span class="section-desc">{{ t('admin.slotKernel.telemetry.total') }}: {{ telemetryBlockedTotal }}</span>
            </div>
            <table class="data-table">
              <thead>
                <tr>
                  <th>{{ t('admin.slotKernel.telemetry.host') }}</th>
                  <th>{{ t('admin.slotKernel.telemetry.path') }}</th>
                  <th class="num">{{ t('admin.slotKernel.telemetry.count') }}</th>
                  <th>{{ t('admin.slotKernel.telemetry.lastAt') }}</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="(entry, i) in telemetryEntries" :key="i">
                  <td><code>{{ entry.host }}</code></td>
                  <td><code>{{ entry.path }}</code></td>
                  <td class="num">{{ entry.count }}</td>
                  <td>{{ fmtTime(entry.last_at) }}</td>
                </tr>
                <tr v-if="!telemetryEntries.length">
                  <td colspan="4" class="empty-cell">{{ t('admin.slotKernel.telemetry.empty') }}</td>
                </tr>
              </tbody>
            </table>
          </div>

          <!-- YAML config -->
          <div class="sub-section" data-testid="config-section">
            <div class="sub-head">
              <h3 class="sub-title">{{ t('admin.slotKernel.config.title') }}</h3>
              <div class="actions-cell">
                <button class="btn btn-secondary btn-sm" data-testid="validate-btn" :disabled="configBusy !== null" @click="onValidate">
                  {{ t('admin.slotKernel.config.validate') }}
                </button>
                <button class="btn btn-primary btn-sm" data-testid="apply-btn" :disabled="configBusy !== null" @click="onApply">
                  {{ t('admin.slotKernel.config.apply') }}
                </button>
                <button class="btn btn-secondary btn-sm" data-testid="reload-btn" :disabled="configBusy !== null" @click="onReloadConfig">
                  {{ t('admin.slotKernel.config.reload') }}
                </button>
                <button class="btn btn-secondary btn-sm" data-testid="export-btn" @click="onExport">
                  {{ t('admin.slotKernel.config.export') }}
                </button>
                <label class="btn btn-secondary btn-sm" for="import-input">{{ t('admin.slotKernel.config.import') }}</label>
                <input id="import-input" type="file" accept=".yaml,.yml" class="hidden-file" data-testid="import-input" @change="onImportFile" />
              </div>
            </div>
            <textarea v-model="yamlText" class="yaml-editor" rows="12" data-testid="yaml-editor" spellcheck="false" />
            <div class="config-tools">
              <label class="label-inline">{{ t('admin.slotKernel.config.rollbackRevision') }}</label>
              <input v-model.number="rollbackRevision" type="number" class="input input-sm" data-testid="rollback-revision" />
              <button class="btn btn-secondary btn-sm" data-testid="rollback-btn" :disabled="configBusy !== null" @click="onRollback">
                {{ t('admin.slotKernel.config.rollback') }}
              </button>
              <button class="btn btn-secondary btn-sm" data-testid="toggle-json" @click="showJson = !showJson">
                {{ showJson ? t('admin.slotKernel.config.hideJson') : t('admin.slotKernel.config.showJson') }}
              </button>
            </div>
            <pre v-if="showJson" class="json-view" data-testid="json-settings">{{ prettySettings }}</pre>
            <div v-if="validation" class="validation-result" data-testid="validation-result">
              <span class="sk-tag" :class="tagClass(validation.valid ? 'green' : 'red')">
                {{ validation.valid ? t('admin.slotKernel.config.valid') : t('admin.slotKernel.config.invalid') }}
              </span>
              <span v-if="validation.diff?.length" class="diff-lines">
                <code v-for="(line, i) in validation.diff" :key="i">{{ line }}</code>
              </span>
            </div>
          </div>

          <!-- Version pin + probe -->
          <div class="two-col">
            <div class="sub-section" data-testid="versions-section">
              <h3 class="sub-title">{{ t('admin.slotKernel.versions.title') }}</h3>
              <div class="inline-form">
                <input v-model="pinVersionValue" class="input input-sm" list="slotkernel-versions" data-testid="pin-version" />
                <datalist id="slotkernel-versions">
                  <option v-for="v in versionOptions" :key="v" :value="v" />
                </datalist>
                <input v-model.number="pinPercent" type="number" min="0" max="100" class="input input-sm" data-testid="pin-percent" />
                <button class="btn btn-secondary btn-sm" data-testid="pin-btn" @click="onPinVersion">
                  {{ t('admin.slotKernel.versions.pin') }}
                </button>
              </div>
            </div>
            <div class="sub-section" data-testid="probe-section">
              <h3 class="sub-title">{{ t('admin.slotKernel.probe.title') }}</h3>
              <button class="btn btn-secondary btn-sm" data-testid="probe-btn" :disabled="probing" @click="onProbe">
                {{ t('admin.slotKernel.probe.run') }}
              </button>
              <div v-if="probeResult" class="probe-result" data-testid="probe-result">
                <span class="sk-tag" :class="tagClass(probeResult.ok ? 'green' : 'red')">{{ probeResult.ok ? t('admin.slotKernel.probe.success') : t('admin.slotKernel.probe.failed') }}</span>
                <span>{{ probeResult.message }}</span>
                <span v-if="probeResult.latency_ms !== undefined">{{ t('admin.slotKernel.probe.latency') }}: {{ probeResult.latency_ms }}ms</span>
              </div>
            </div>
          </div>
        </div>
      </section>
    </div>
  </AppLayout>
</template>

<style scoped>
.slot-kernel-view { padding-bottom: 40px; }
.slot-kernel-header { display: flex; flex-direction: column; gap: 16px; padding: 20px 24px; }
.header-main { display: flex; justify-content: space-between; align-items: flex-start; gap: 16px; flex-wrap: wrap; }
.page-title { display: flex; align-items: center; gap: 10px; font-size: 20px; font-weight: 600; margin: 0 0 6px; }
.page-desc { margin: 0; font-size: 13px; color: #6b7280; }
.header-actions { display: flex; align-items: center; gap: 12px; }
.auto-refresh-toggle { display: inline-flex; align-items: center; gap: 6px; font-size: 13px; cursor: pointer; }
.header-meta { display: flex; flex-wrap: wrap; gap: 24px; padding-top: 12px; border-top: 1px solid #e5e7eb; }
.meta-item { display: flex; flex-direction: column; gap: 4px; }
.meta-label { font-size: 12px; color: #6b7280; }
.meta-sub { font-size: 12px; color: #6b7280; }
.header-meta code { font-size: 13px; font-weight: 600; }

.overview-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(180px, 1fr)); gap: 14px; }
.kpi-card { padding: 16px 18px; display: flex; flex-direction: column; gap: 6px; }
.kpi-label { font-size: 12px; color: #6b7280; }
.kpi-value { font-size: 26px; font-weight: 600; line-height: 1.2; }
.kpi-sub { font-size: 12px; color: #6b7280; }
.drift-alert { border-color: #fca5a5 !important; }

.card { background: #fff; border: 1px solid #e5e7eb; border-radius: 10px; }
.section-head { display: flex; justify-content: space-between; align-items: flex-start; gap: 16px; padding: 18px 20px 12px; flex-wrap: wrap; }
.section-title { font-size: 16px; font-weight: 600; margin: 0 0 4px; }
.section-desc { font-size: 12px; color: #6b7280; margin: 0; }
.section-tools { display: flex; align-items: center; gap: 8px; }

.channels-card { overflow: hidden; }
.table-wrap { overflow-x: auto; padding: 0 8px 8px; }
.data-table { width: 100%; border-collapse: collapse; font-size: 13px; }
.data-table th { text-align: left; font-size: 12px; font-weight: 500; color: #6b7280; padding: 8px 10px; border-bottom: 1px solid #e5e7eb; white-space: nowrap; }
.data-table td { padding: 10px; border-bottom: 1px solid #f3f4f6; vertical-align: top; }
.data-table td.num, .data-table th.num { text-align: right; white-space: nowrap; }
.empty-cell { text-align: center; color: #9ca3af; padding: 24px !important; }
.acc-name { font-weight: 600; }
.acc-id { font-size: 12px; color: #6b7280; font-weight: 400; }
.acc-email { font-size: 12px; color: #6b7280; word-break: break-all; }
.acc-groups { display: flex; gap: 4px; flex-wrap: wrap; margin-top: 4px; }
.chip { display: inline-block; padding: 1px 8px; border-radius: 999px; background: #f3f4f6; font-size: 11px; color: #374151; }
.warn-text { color: #b45309; font-size: 12px; margin-top: 4px; max-width: 220px; overflow: hidden; text-overflow: ellipsis; }
.model-name { font-size: 12px; }
.conc-now { font-size: 18px; font-weight: 600; }
.conc-max { font-size: 12px; color: #6b7280; }
.outcome-row { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; padding: 10px 20px; border-top: 1px solid #f3f4f6; }

.sk-tag { display: inline-block; padding: 1px 8px; border-radius: 999px; font-size: 12px; font-weight: 500; white-space: nowrap; }
.sk-tag--green { background: #dcfce7; color: #15803d; }
.sk-tag--blue { background: #dbeafe; color: #1d4ed8; }
.sk-tag--red { background: #fee2e2; color: #b91c1c; }
.sk-tag--orange { background: #ffedd5; color: #c2410c; }
.sk-tag--default { background: #f3f4f6; color: #4b5563; }

.config-card { padding-bottom: 8px; }
.quick-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(240px, 1fr)); gap: 18px 24px; padding: 4px 20px 18px; }
.field { display: flex; flex-direction: column; gap: 6px; }
.field-label { font-size: 13px; font-weight: 500; }
.field-hint { font-size: 12px; color: #6b7280; }
.toggle-btn { position: relative; width: 44px; height: 24px; border-radius: 999px; border: none; background: #d1d5db; cursor: pointer; transition: background 0.15s; padding: 0; }
.toggle-btn.on { background: #2563eb; }
.toggle-knob { position: absolute; top: 2px; left: 2px; width: 20px; height: 20px; border-radius: 50%; background: #fff; transition: transform 0.15s; box-shadow: 0 1px 2px rgba(0, 0, 0, 0.2); }
.toggle-btn.on .toggle-knob { transform: translateX(20px); }

.advanced-card { overflow: hidden; }
.advanced-toggle { width: 100%; display: flex; justify-content: space-between; align-items: center; gap: 12px; padding: 14px 20px; background: transparent; border: none; cursor: pointer; font-size: 14px; font-weight: 600; text-align: left; }
.advanced-body { padding: 4px 20px 20px; border-top: 1px solid #f3f4f6; display: flex; flex-direction: column; gap: 20px; }
.sub-section { display: flex; flex-direction: column; gap: 8px; }
.sub-head { display: flex; align-items: center; gap: 12px; flex-wrap: wrap; }
.sub-title { font-size: 14px; font-weight: 600; margin: 0; }
.two-col { display: grid; grid-template-columns: repeat(auto-fit, minmax(280px, 1fr)); gap: 20px; }
.yaml-editor { width: 100%; min-height: 180px; font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 12px; padding: 10px; border: 1px solid #d1d5db; border-radius: 6px; background: #f9fafb; }
.config-tools { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.json-view { background: #f9fafb; border: 1px solid #e5e7eb; border-radius: 6px; padding: 10px; font-size: 11px; max-height: 240px; overflow: auto; }
.validation-result { display: flex; gap: 8px; align-items: flex-start; flex-wrap: wrap; }
.diff-lines { display: flex; flex-direction: column; font-size: 12px; }
.inline-form { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.probe-result { display: flex; gap: 8px; align-items: center; margin-top: 8px; font-size: 12px; }
.actions-cell { display: flex; gap: 4px; flex-wrap: wrap; }
.hidden-file { display: none; }
.label-inline { font-size: 12px; color: #6b7280; }
.input-sm { padding: 4px 8px; font-size: 12px; }

.dark .card, :global(.dark) .card { background: #1f2937; border-color: #374151; }
:global(.dark) .page-desc, :global(.dark) .kpi-label, :global(.dark) .kpi-sub, :global(.dark) .section-desc, :global(.dark) .acc-email, :global(.dark) .meta-label, :global(.dark) .meta-sub, :global(.dark) .field-hint, :global(.dark) .label-inline { color: #9ca3af; }
:global(.dark) .data-table th { color: #9ca3af; border-bottom-color: #374151; }
:global(.dark) .data-table td { border-bottom-color: #374151; }
:global(.dark) .header-meta, :global(.dark) .advanced-body, :global(.dark) .outcome-row { border-color: #374151; }
:global(.dark) .sk-tag--green { background: #14532d; color: #86efac; }
:global(.dark) .sk-tag--blue { background: #1e3a8a; color: #93c5fd; }
:global(.dark) .sk-tag--red { background: #7f1d1d; color: #fca5a5; }
:global(.dark) .sk-tag--orange { background: #7c2d12; color: #fdba74; }
:global(.dark) .sk-tag--default { background: #374151; color: #d1d5db; }
:global(.dark) .chip { background: #374151; color: #d1d5db; }
:global(.dark) .yaml-editor, :global(.dark) .json-view { background: #111827; border-color: #374151; color: #e5e7eb; }
</style>
