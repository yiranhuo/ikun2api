<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import AppLayout from '@/components/layout/AppLayout.vue'
import Icon from '@/components/icons/Icon.vue'
import { useAppStore } from '@/stores'
import * as slotKernelAPI from '@/api/admin/slotKernel'
import type {
  SlotAction,
  SlotKernelApplyResponse,
  SlotKernelConfigResponse,
  SlotKernelOverview,
  SlotKernelProbeResponse,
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
const requestEntries = computed(() =>
  Object.entries(overview.value?.requests_total ?? {}).sort(([a], [b]) => a.localeCompare(b)),
)
const stateEntries = computed(() =>
  Object.entries(overview.value?.slots_by_state ?? {}).sort(([a], [b]) => a.localeCompare(b)),
)
const requestsTotal = computed(() =>
  requestEntries.value.reduce((sum, [, count]) => sum + Number(count || 0), 0),
)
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

async function loadOverview(): Promise<void> {
  overview.value = await slotKernelAPI.getOverview()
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
    await Promise.all([
      loadOverview(),
      loadSettings(),
      loadConfig(),
      loadSlots(),
      loadWire(),
      loadTelemetry(),
      loadVersions(),
    ])
  } catch (error: unknown) {
    appStore.showError(errorMessage(error))
  } finally {
    if (showSpinner) loading.value = false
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
      <section class="slot-kernel-header card">
        <div class="header-main">
          <div class="title-row">
            <h1 class="page-title">{{ t("admin.slotKernel.title") }}</h1>
            <template v-if="overview">
              <span class="sk-tag" :class="tagClass(overview.enabled ? 'green' : 'default')"  data-testid="enabled-badge">
                {{ overview.enabled ? t("admin.slotKernel.enabled") : t("admin.slotKernel.disabled") }}
              </span>
            </template>
          </div>
          <p class="page-desc">{{ t("admin.slotKernel.description") }}</p>
          <div v-if="overview" class="header-meta">
            <span>
              {{ t("admin.slotKernel.currentVersion") }}:
              <code>{{ overview.version }}</code>
            </span>
            <span>
              {{ t("admin.slotKernel.pinnedVersion") }}:
              <code>{{ overview.pinned_version || "-" }}</code>
            </span>
            <span>
              {{ t("admin.slotKernel.pinPercent") }}:
              <strong>{{ overview.pin_percent }}%</strong>
            </span>
            <span>
              {{ t("admin.slotKernel.revision") }}:
              <strong>{{ settingsRevision }}</strong>
            </span>
          </div>
        </div>
        <div class="header-actions">
          <button class="btn btn-secondary" :disabled="loading" data-testid="refresh-btn" @click="refreshAll()">
            <Icon name="refresh" size="sm" />
            {{ t("admin.slotKernel.refresh") }}
          </button>
          <label class="auto-refresh-toggle" :title="t('admin.slotKernel.autoRefreshHint')">
            <input v-model="autoRefresh" type="checkbox" data-testid="auto-refresh-toggle" />
            <span>{{ t("admin.slotKernel.autoRefresh") }}</span>
          </label>
        </div>
      </section>

      <div v-if="loading && !overview" class="loading-block">{{ t("admin.slotKernel.loading") }}</div>

      <!-- Overview cards -->
      <section v-if="overview" class="overview-grid" data-testid="overview-section">
        <div class="card overview-card">
          <div class="overview-label">{{ t("admin.slotKernel.overview.slotsTotal") }}</div>
          <div class="overview-value" data-testid="slots-total">{{ overview.slots_total }}</div>
          <ul v-if="stateEntries.length" class="state-list">
            <li v-for="[state, count] in stateEntries" :key="state">
              <span class="sk-tag" :class="tagClass(stateColor(state))" >{{ state }}</span>
              <span>{{ count }}</span>
            </li>
          </ul>
        </div>
        <div class="card overview-card" :class="{ 'drift-alert': overview.drift_alert }" data-testid="drift-card">
          <div class="overview-label">{{ t("admin.slotKernel.overview.driftScore") }}</div>
          <div class="overview-value" data-testid="drift-score">{{ overview.drift_score }}</div>
          <span class="sk-tag sk-tag--red" v-if="overview.drift_alert" >{{ t("admin.slotKernel.overview.driftAlert") }}</span>
        </div>
        <div class="card overview-card">
          <div class="overview-label">{{ t("admin.slotKernel.overview.restartsTotal") }}</div>
          <div class="overview-value" data-testid="restarts-total">{{ overview.restarts_total }}</div>
        </div>
        <div class="card overview-card">
          <div class="overview-label">{{ t("admin.slotKernel.overview.telemetryBlocked") }}</div>
          <div class="overview-value" data-testid="telemetry-blocked-total">{{ telemetryBlockedTotal }}</div>
        </div>
        <div class="card overview-card">
          <div class="overview-label">{{ t("admin.slotKernel.overview.requestsTotal") }}</div>
          <div class="overview-value" data-testid="requests-total">{{ requestsTotal }}</div>
          <ul v-if="requestEntries.length" class="state-list">
            <li v-for="[key, count] in requestEntries" :key="key">
              <span class="mono">{{ key }}</span>
              <span>{{ count }}</span>
            </li>
          </ul>
          <div v-else class="muted">{{ t("admin.slotKernel.overview.noRequests") }}</div>
        </div>
      </section>

      <!-- Slots table -->
      <section class="card block-card" data-testid="slots-section">
        <h2 class="block-title">{{ t("admin.slotKernel.slots.title") }}</h2>
        <div class="table-scroll">
          <table class="data-table">
            <thead>
              <tr>
                <th>{{ t("admin.slotKernel.slots.id") }}</th>
                <th>{{ t("admin.slotKernel.slots.accountId") }}</th>
                <th>{{ t("admin.slotKernel.slots.state") }}</th>
                <th>{{ t("admin.slotKernel.slots.pid") }}</th>
                <th>{{ t("admin.slotKernel.slots.restarts") }}</th>
                <th>{{ t("admin.slotKernel.slots.lastActive") }}</th>
                <th>{{ t("admin.slotKernel.slots.proxyBound") }}</th>
                <th>{{ t("admin.slotKernel.slots.actions") }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="slot in slots" :key="slot.id" :data-slot-id="slot.id">
                <td class="mono">{{ slot.id }}</td>
                <td>{{ slot.account_id }}</td>
                <td><span class="sk-tag" :class="tagClass(stateColor(slot.state))" >{{ slot.state }}</span></td>
                <td class="mono">{{ slot.pid }}</td>
                <td>{{ slot.restarts }}</td>
                <td>{{ slot.last_active }}</td>
                <td>{{ slot.proxy_bound ? t("admin.slotKernel.slots.yes") : t("admin.slotKernel.slots.no") }}</td>
                <td class="actions-cell">
                  <button
                    v-for="action in (['start', 'stop', 'restart', 'drain'] as SlotAction[])"
                    :key="action"
                    class="btn btn-secondary btn-sm"
                    :disabled="busySlotId === slot.id"
                    :data-testid="`slot-${slot.id}-${action}`"
                    @click="onSlotAction(slot, action)"
                  >
                    {{ t(`admin.slotKernel.slots.${action}`) }}
                  </button>
                </td>
              </tr>
              <tr v-if="slots.length === 0">
                <td colspan="8" class="empty-cell">{{ t("admin.slotKernel.slots.empty") }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </section>

      <!-- Wire samples -->
      <section class="card block-card" data-testid="wire-section">
        <div class="block-head">
          <h2 class="block-title">{{ t("admin.slotKernel.wire.title") }}</h2>
          <label class="inline-field">
            <span>{{ t("admin.slotKernel.wire.sampleCount") }}</span>
            <select v-model.number="sampleCount" data-testid="sample-count" @change="onSampleCountChange">
              <option v-for="n in [10, 20, 50, 100]" :key="n" :value="n">{{ n }}</option>
            </select>
          </label>
        </div>
        <div class="table-scroll">
          <table class="data-table">
            <thead>
              <tr>
                <th>{{ t("admin.slotKernel.wire.at") }}</th>
                <th>{{ t("admin.slotKernel.wire.accountId") }}</th>
                <th>{{ t("admin.slotKernel.wire.model") }}</th>
                <th>{{ t("admin.slotKernel.wire.hasBilling") }}</th>
                <th>{{ t("admin.slotKernel.wire.cchPresent") }}</th>
                <th>{{ t("admin.slotKernel.wire.cchMatch") }}</th>
                <th>{{ t("admin.slotKernel.wire.fp3Match") }}</th>
                <th>{{ t("admin.slotKernel.wire.betaSet") }}</th>
                <th>{{ t("admin.slotKernel.wire.reasons") }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="(sample, index) in wireSamples" :key="`${sample.at}-${index}`">
                <td>{{ sample.at }}</td>
                <td>{{ sample.account_id }}</td>
                <td>{{ sample.model }}</td>
                <td class="mark">{{ mark(sample.has_billing) }}</td>
                <td class="mark">{{ mark(sample.cch_present) }}</td>
                <td class="mark">{{ mark(sample.cch_match) }}</td>
                <td class="mark">{{ mark(sample.fp3_match) }}</td>
                <td>{{ sample.beta_set }}</td>
                <td>{{ (sample.reasons ?? []).join(", ") }}</td>
              </tr>
              <tr v-if="wireSamples.length === 0">
                <td colspan="9" class="empty-cell">{{ t("admin.slotKernel.wire.empty") }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </section>

      <!-- Telemetry blocked -->
      <section class="card block-card" data-testid="telemetry-section">
        <div class="block-head">
          <h2 class="block-title">{{ t("admin.slotKernel.telemetry.title") }}</h2>
          <span class="muted">
            {{ t("admin.slotKernel.telemetry.total") }}: {{ telemetry?.total ?? 0 }}
          </span>
        </div>
        <div class="table-scroll">
          <table class="data-table">
            <thead>
              <tr>
                <th>{{ t("admin.slotKernel.telemetry.host") }}</th>
                <th>{{ t("admin.slotKernel.telemetry.path") }}</th>
                <th>{{ t("admin.slotKernel.telemetry.count") }}</th>
                <th>{{ t("admin.slotKernel.telemetry.lastAt") }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="(entry, index) in telemetryEntries" :key="`${entry.host}-${entry.path}-${index}`">
                <td>{{ entry.host }}</td>
                <td class="mono">{{ entry.path }}</td>
                <td>{{ entry.count }}</td>
                <td>{{ entry.last_at }}</td>
              </tr>
              <tr v-if="telemetryEntries.length === 0">
                <td colspan="4" class="empty-cell">{{ t("admin.slotKernel.telemetry.empty") }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </section>

      <!-- Config editor -->
      <section class="card block-card" data-testid="config-section">
        <h2 class="block-title">{{ t("admin.slotKernel.config.title") }}</h2>
        <label class="input-label" for="slot-kernel-yaml">{{ t("admin.slotKernel.config.yamlLabel") }}</label>
        <textarea
          id="slot-kernel-yaml"
          v-model="yamlText"
          class="yaml-editor"
          rows="14"
          spellcheck="false"
          data-testid="yaml-editor"
        ></textarea>
        <div class="config-actions">
          <button class="btn btn-secondary" :disabled="configBusy !== null" data-testid="validate-btn" @click="onValidate">
            {{ t("admin.slotKernel.config.validate") }}
          </button>
          <button class="btn btn-primary" :disabled="configBusy !== null" data-testid="apply-btn" @click="onApply">
            {{ t("admin.slotKernel.config.apply") }}
          </button>
          <button class="btn btn-secondary" :disabled="configBusy !== null" data-testid="reload-btn" @click="onReloadConfig">
            {{ t("admin.slotKernel.config.reload") }}
          </button>
          <button class="btn btn-secondary" data-testid="export-btn" @click="onExport">
            {{ t("admin.slotKernel.config.export") }}
          </button>
          <label class="btn btn-secondary file-button">
            {{ t("admin.slotKernel.config.import") }}
            <input type="file" accept=".yaml,.yml,text/yaml,text/plain" data-testid="import-input" @change="onImportFile" />
          </label>
        </div>
        <div class="rollback-row">
          <label class="inline-field">
            <span>{{ t("admin.slotKernel.config.rollbackRevision") }}</span>
            <input v-model.number="rollbackRevision" type="number" min="1" data-testid="rollback-revision" />
          </label>
          <button class="btn btn-secondary" :disabled="configBusy !== null" data-testid="rollback-btn" @click="onRollback">
            {{ t("admin.slotKernel.config.rollback") }}
          </button>
        </div>

        <div v-if="validation" class="validation-result" data-testid="validation-result">
          <div class="validation-head">
            <span class="sk-tag" :class="tagClass(validation.valid ? 'green' : 'red')" >
              {{ validation.valid ? t("admin.slotKernel.config.valid") : t("admin.slotKernel.config.invalid") }}
            </span>
            <span class="muted">{{ t("admin.slotKernel.config.revisionValue", { revision: validation.revision }) }}</span>
          </div>
          <div class="diff-title">{{ t("admin.slotKernel.config.diff") }}</div>
          <ul v-if="validation.diff.length" class="diff-lines">
            <li v-for="(line, index) in validation.diff" :key="index">{{ line }}</li>
          </ul>
          <div v-else class="muted">{{ t("admin.slotKernel.config.noDiff") }}</div>
        </div>

        <div class="json-block">
          <button class="btn btn-secondary" data-testid="toggle-json" @click="showJson = !showJson">
            {{ showJson ? t("admin.slotKernel.config.hideJson") : t("admin.slotKernel.config.showJson") }}
            <span class="muted">({{ t("admin.slotKernel.config.revisionValue", { revision: settingsRevision }) }})</span>
          </button>
          <pre v-if="showJson" class="json-view" data-testid="json-settings">{{ prettySettings }}</pre>
        </div>
      </section>

      <!-- Version pin -->
      <section class="card block-card" data-testid="versions-section">
        <h2 class="block-title">{{ t("admin.slotKernel.versions.title") }}</h2>
        <div v-if="versions" class="versions-meta">
          <span>{{ t("admin.slotKernel.versions.current") }}: <code>{{ versions.current }}</code></span>
          <span>
            {{ t("admin.slotKernel.versions.existingPinned", { version: versions.pinned || "-", percent: versions.percent }) }}
          </span>
        </div>
        <div class="pin-row">
          <label class="inline-field">
            <span>{{ t("admin.slotKernel.versions.version") }}</span>
            <select v-model="pinVersionValue" data-testid="pin-version">
              <option v-for="option in versionOptions" :key="option" :value="option">{{ option }}</option>
            </select>
          </label>
          <label class="inline-field">
            <span>{{ t("admin.slotKernel.versions.percent") }}</span>
            <input v-model.number="pinPercent" type="number" min="0" max="100" data-testid="pin-percent" />
          </label>
          <button class="btn btn-primary" data-testid="pin-btn" @click="onPinVersion">
            {{ t("admin.slotKernel.versions.pin") }}
          </button>
        </div>
      </section>

      <!-- Probe -->
      <section class="card block-card" data-testid="probe-section">
        <h2 class="block-title">{{ t("admin.slotKernel.probe.title") }}</h2>
        <button class="btn btn-primary" :disabled="probing" data-testid="probe-btn" @click="onProbe">
          {{ t("admin.slotKernel.probe.run") }}
        </button>
        <div v-if="probeResult" class="probe-result" data-testid="probe-result">
          <span class="sk-tag" :class="tagClass(probeResult.ok ? 'green' : 'red')" >
            {{ probeResult.ok ? t("admin.slotKernel.probe.success") : t("admin.slotKernel.probe.failed") }}
          </span>
          <span>{{ t("admin.slotKernel.probe.message") }}: {{ probeResult.message }}</span>
          <span v-if="probeResult.slot_id">
            {{ t("admin.slotKernel.probe.slot") }}: <code>{{ probeResult.slot_id }}</code>
          </span>
          <span v-if="probeResult.latency_ms !== undefined">
            {{ t("admin.slotKernel.probe.latency") }}: {{ probeResult.latency_ms }} ms
          </span>
        </div>
      </section>
    </div>
  </AppLayout>
</template>

<style scoped>

.sk-tag {
  display: inline-flex;
  align-items: center;
  padding: 0 8px;
  border-radius: 9999px;
  font-size: 12px;
  line-height: 20px;
  font-weight: 600;
  border: 1px solid transparent;
}
.sk-tag--green { background: #dcfce7; color: #15803d; }
.sk-tag--blue { background: #dbeafe; color: #1d4ed8; }
.sk-tag--red { background: #fee2e2; color: #b91c1c; }
.sk-tag--orange { background: #ffedd5; color: #c2410c; }
.sk-tag--default { background: #f3f4f6; color: #4b5563; }
:global(.dark) .sk-tag--green { background: rgba(34,197,94,.2); color: #86efac; }
:global(.dark) .sk-tag--blue { background: rgba(59,130,246,.2); color: #93c5fd; }
:global(.dark) .sk-tag--red { background: rgba(239,68,68,.2); color: #fca5a5; }
:global(.dark) .sk-tag--orange { background: rgba(249,115,22,.2); color: #fdba74; }
:global(.dark) .sk-tag--default { background: rgba(107,114,128,.3); color: #d1d5db; }

.slot-kernel-view {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.slot-kernel-header {
  display: flex;
  flex-wrap: wrap;
  justify-content: space-between;
  gap: 12px;
}

.title-row {
  display: flex;
  align-items: center;
  gap: 8px;
}

.page-title {
  font-size: 1.25rem;
  font-weight: 600;
}

.page-desc {
  margin-top: 4px;
  font-size: 0.875rem;
  opacity: 0.75;
}

.header-meta {
  display: flex;
  flex-wrap: wrap;
  gap: 16px;
  margin-top: 8px;
  font-size: 0.8125rem;
}

.header-actions {
  display: flex;
  align-items: center;
  gap: 12px;
}

.auto-refresh-toggle {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  cursor: pointer;
  font-size: 0.875rem;
}

.overview-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(180px, 1fr));
  gap: 12px;
}

.overview-label {
  font-size: 0.8125rem;
  opacity: 0.7;
}

.overview-value {
  font-size: 1.5rem;
  font-weight: 600;
  margin-top: 4px;
}

.overview-card.drift-alert {
  border-color: #ef4444;
  box-shadow: 0 0 0 1px rgba(239, 68, 68, 0.35);
}

.state-list {
  list-style: none;
  padding: 0;
  margin: 8px 0 0;
  display: flex;
  flex-wrap: wrap;
  gap: 6px 12px;
  font-size: 0.8125rem;
}

.block-head {
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 12px;
  flex-wrap: wrap;
}

.block-title {
  font-size: 1rem;
  font-weight: 600;
  margin-bottom: 8px;
}

.table-scroll {
  overflow-x: auto;
}

.data-table {
  width: 100%;
  border-collapse: collapse;
  font-size: 0.8125rem;
}

.data-table th,
.data-table td {
  padding: 8px 10px;
  text-align: left;
  border-bottom: 1px solid rgba(127, 127, 127, 0.2);
  white-space: nowrap;
}

.actions-cell {
  display: flex;
  gap: 6px;
}

.empty-cell {
  text-align: center;
  opacity: 0.6;
}

.mono,
code {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
}

.mark {
  text-align: center;
}

.yaml-editor {
  width: 100%;
  min-height: 220px;
  padding: 10px;
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 0.8125rem;
  border: 1px solid rgba(127, 127, 127, 0.3);
  border-radius: 6px;
  background: transparent;
  color: inherit;
}

.config-actions,
.rollback-row,
.pin-row,
.probe-result,
.versions-meta {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  margin-top: 10px;
}

.file-button {
  position: relative;
  overflow: hidden;
  cursor: pointer;
}

.file-button input[type='file'] {
  position: absolute;
  inset: 0;
  opacity: 0;
  cursor: pointer;
}

.inline-field {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-size: 0.8125rem;
}

.inline-field input,
.inline-field select {
  padding: 4px 8px;
  border: 1px solid rgba(127, 127, 127, 0.3);
  border-radius: 6px;
  background: transparent;
  color: inherit;
}

.validation-result {
  margin-top: 12px;
  padding: 10px;
  border: 1px solid rgba(127, 127, 127, 0.25);
  border-radius: 6px;
}

.validation-head {
  display: flex;
  align-items: center;
  gap: 8px;
}

.diff-title {
  margin-top: 8px;
  font-size: 0.8125rem;
  font-weight: 600;
}

.diff-lines {
  margin: 6px 0 0;
  padding-left: 18px;
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 0.8125rem;
}

.json-block {
  margin-top: 12px;
}

.json-view {
  margin-top: 8px;
  padding: 10px;
  max-height: 360px;
  overflow: auto;
  font-size: 0.75rem;
  border: 1px solid rgba(127, 127, 127, 0.25);
  border-radius: 6px;
}

.muted {
  opacity: 0.65;
  font-size: 0.8125rem;
}

.loading-block {
  padding: 16px;
  text-align: center;
  opacity: 0.7;
}
</style>
