import { apiClient } from '../client'

const BASE = '/admin/slot-kernel'

export type SlotMode = 'slot' | 'http'
export type SlotAction = 'start' | 'stop' | 'restart' | 'drain'

export interface SlotKernelHTTPFallback {
  enabled: boolean
  on: string[]
  mimic: boolean
}

export interface SlotKernelProcess {
  cli_path: string
  required_version: string
  args: string[]
  tools: string
  max_procs: number
  env_allow: string[]
  start_timeout_seconds: number
  idle_ttl_seconds: number
  restart_backoff: number[]
  max_restarts_per_5min: number
}

export interface SlotKernelCapacity {
  max_slots: number
  max_slots_per_account: number
  queue_timeout_seconds: number
  /** G13 independent per-turn deadline (seconds); 0/absent falls back to queue_timeout_seconds. */
  turn_timeout_seconds?: number
}

export interface SlotKernelTelemetry {
  profile: string
  egress_block: boolean
  blocked_hosts: string[]
  blocked_paths: string[]
}

export interface SlotKernelWire {
  capture_enabled: boolean
  sample_rate: number
  ring_size: number
  drift_alert_threshold: number
}

export interface SlotKernelDrift {
  cch_verify: boolean
  fp3_verify: boolean
  billing_parse: boolean
}

export interface SlotKernelEgress {
  require_bound_proxy: boolean
  proxy_health_interval_seconds: number
  /** C4: gate new native turns on the preflight safety report (default off). */
  require_safety_report?: boolean
}

export interface SlotKernelSession {
  resume_enabled: boolean
  max_resume_chains: number
}

export interface SlotKernelObservability {
  metrics_prefix: string
  debug_file_enabled: boolean
}

/** crag 逐轮原生内核的 persona 预设（后端校验：official / official_full / zero / custom；空串表示未设置）。 */
export type SlotCragPersonaPreset = '' | 'official' | 'official_full' | 'zero' | 'custom'

/** crag caller_system_policy（空串表示 preserve）。 */
export type SlotCragCallerSystemPolicy = '' | 'preserve' | 'replace'

/** crag native_tools_mode（空串表示 caller）。 */
export type SlotCragNativeToolsMode = '' | 'caller' | 'preserve_native' | 'merge_native'

/** crag 自定义 preset 下由运营方提供的一段提示词块（text 必填，type 可省略）。 */
export interface SlotCragPromptBlock {
  type?: string
  text: string
}

/** crag 逐轮原生内核开关与提示词个性化配置（后端 json:"crag,omitempty"）。 */
export interface SlotKernelCrag {
  enabled: boolean
  persona_preset: SlotCragPersonaPreset
  continuation_ttl_seconds: number
  turn_timeout_seconds?: number
  custom_blocks?: SlotCragPromptBlock[]
  caller_system_policy?: SlotCragCallerSystemPolicy
  native_tools_mode?: SlotCragNativeToolsMode
  working_dir?: string
  timezone?: string
  locale?: string
  /** @deprecated 使用 persona_hide_presets；保留以兼容旧配置。 */
  usage_passthrough_presets?: Record<string, boolean>
  /** 隐藏注入遮罩/扣减开关（按 preset 名）。缺省为 true；mimic 回退路径按 official_full 控制。 */
  persona_hide_presets?: Record<string, boolean>
  /**
   * 环境提示开关（按 preset 名）。不再作为顶层 system 块注入：开启时把 "
   * Timezone/Locale 写成 <system-reminder> 放在用户消息开头，并导出 TZ；
   * 缺省仅 official_full 开启（与其他 preset 独立）。
   */
  persona_env_presets?: Record<string, boolean>
}

export interface SlotKernelSettings {
  enabled: boolean
  version: string
  profiles: Record<string, string>
  default_mode: SlotMode
  modes: Record<string, string[]>
  http_fallback: SlotKernelHTTPFallback
  process: SlotKernelProcess
  capacity: SlotKernelCapacity
  telemetry: SlotKernelTelemetry
  wire: SlotKernelWire
  drift: SlotKernelDrift
  egress: SlotKernelEgress
  session: SlotKernelSession
  observability: SlotKernelObservability
  native_passthrough: boolean
  crag?: SlotKernelCrag
}

export interface TelemetryBlockedEntry {
  host: string
  path: string
  count: number
  last_at: string
}

export interface SlotKernelOverview {
  enabled: boolean
  version: string
  pinned_version: string
  pin_percent: number
  slots_total: number
  slots_by_state: Record<string, number>
  drift_score: number
  drift_alert: boolean
  requests_total: number
  requests_by_outcome?: Record<string, number>
  restarts_total: number
  telemetry_blocked_total: number
  telemetry_blocked: TelemetryBlockedEntry[]
}

export interface SlotKernelConsoleProxy {
  id: number
  name: string
  protocol: string
  host: string
  port: number
  status: string
}

export interface SlotKernelConsoleGroupRef {
  id: number
  name: string
}

export interface SlotKernelConsoleUsage {
  requests: number
  input_tokens: number
  output_tokens: number
  cache_creation_tokens: number
  cache_read_tokens: number
  cost: number
  avg_duration_ms: number
  avg_first_token_ms: number
  last_request_at?: string
  last_model?: string
}

export interface SlotKernelConsoleChannel {
  account_id: number
  name: string
  email?: string
  type: string
  status: string
  schedulable: boolean
  error_message?: string
  last_used_at?: string
  proxy?: SlotKernelConsoleProxy
  groups: SlotKernelConsoleGroupRef[]
  route: 'crag' | 'slot' | 'http' | 'disabled' | 'unknown'
  route_reason: string
  model?: string
  active_turns: number
  max_turns: number
  turns_started: number
  turns_ok: number
  turns_failed: number
  pending_handoffs: number
  last_turn_at?: string
  last_error?: string
  last_duration_ms?: number
  /** G16: per-turn latency / first-byte / failure aggregation (CRAG kernel, process lifetime). */
  p95_duration_ms?: number
  p95_first_byte_ms?: number
  failures_top?: Array<{ outcome: string; code: string; count: number }>
  recent_failure?: string
  recent_failure_at?: string
  requests_by_outcome?: Record<string, number>
  /** G6: last-turn usage completion proof (true 0 vs. missing field). */
  usage_complete?: boolean
  usage_missing_fields?: string[]
  usage_complete_turns?: number
  usage_incomplete_turns?: number
  /** C1: observed egress exit of the bound proxy. */
  exit_ip?: string
  exit_country?: string
  exit_checked_at?: string
  /** C5: read-only DoH probe through the bound proxy. */
  dns_ok?: boolean
  dns_latency_ms?: number
  dns_checked_at?: string
  dns_endpoint?: string
  dns_answers?: string[]
  dns_error?: string
  /** C4: preflight safety report summary. */
  safety_passed?: number
  safety_total?: number
  safety_badge?: string
  safety_expires_at?: string
  usage: SlotKernelConsoleUsage
  warnings: string[]
}

export interface SlotKernelConsoleRuntime {
  active_turns: number
  max_turns: number
  max_turns_per_account: number
  pending_handoffs: number
  requests_total: number
  restarts_total: number
  telemetry_blocked_total: number
  drift_score: number
  drift_alert: boolean
}

export interface SlotKernelConsoleSummary {
  channels_total: number
  channels_crag: number
  channels_http: number
  channels_disabled: number
  channels_ready: number
  channels_error: number
  requests_in_window: number
  input_tokens: number
  output_tokens: number
  cache_creation_tokens: number
  cache_read_tokens: number
  cost: number
  pending_handoffs: number
  active_turns: number
}

export interface SlotKernelConsoleConfig {
  enabled: boolean
  crag_enabled: boolean
  persona_preset: string
  default_mode: string
  max_slots: number
  max_slots_per_account: number
  queue_timeout_seconds?: number
  turn_timeout_seconds?: number
  require_bound_proxy: boolean
  require_safety_report?: boolean
  egress_block: boolean
  http_fallback_enabled: boolean
  http_fallback_on: string[]
  timezone: string
  locale: string
  working_dir: string
  native_tools_mode: string
  cli_path: string
  version: string
  pinned_version?: string
  pin_percent: number
  revision: number
  requests_by_outcome: Record<string, number>
}

export interface SlotKernelConsole {
  generated_at: string
  window_hours: number
  runtime: SlotKernelConsoleRuntime
  summary: SlotKernelConsoleSummary
  config: SlotKernelConsoleConfig
  channels: SlotKernelConsoleChannel[]
}

export interface SlotKernelSettingsResponse {
  settings: SlotKernelSettings
  revision: number
}

export interface SlotKernelConfigResponse {
  format: 'yaml'
  yaml: string
  revision: number
}

export interface SlotKernelApplyResponse {
  valid: boolean
  diff: string[]
  applied: boolean
  revision: number
}

export interface SlotKernelSlot {
  id: string
  account_id: number
  state: string
  pid: number
  restarts: number
  last_active: string
  proxy_bound: boolean
}

export interface SlotKernelSlotsResponse {
  slots: SlotKernelSlot[]
}

export interface SlotKernelActionResponse {
  id: string
  action: SlotAction
  ok: boolean
}

export interface SlotKernelWireSample {
  at: string
  account_id: number
  model: string
  has_billing: boolean
  cch_present: boolean
  cch_match: boolean
  fp3_match: boolean
  beta_set: string
  header_names: string[]
  reasons: string[]
}

export interface SlotKernelWireResponse {
  samples: SlotKernelWireSample[]
}

export interface SlotKernelTelemetryBlockedResponse {
  total: number
  entries: TelemetryBlockedEntry[]
}

export interface SlotKernelProbeResponse {
  ok: boolean
  message: string
  slot_id?: string
  latency_ms?: number
}

export interface SlotKernelVersionsResponse {
  current: string
  pinned: string
  percent: number
  profiles: string[]
}

export interface SlotKernelVersionPinResponse {
  current: string
  pinned: string
  percent: number
}

export interface SlotKernelVersionPinRequest {
  version: string
  percent: number
}

export interface SlotKernelSettingsUpdateRequest {
  settings: SlotKernelSettings
  if_match: number
}

export interface SlotKernelApplyRequest {
  yaml: string
  dry_run: boolean
  if_match: number
}

export interface SlotKernelRollbackRequest {
  revision: number
}

export interface SlotKernelProbeRequest {
  i_have_quota: true
}

/**
 * 判断错误是否为乐观并发（revision）冲突。
 * 仓库的 axios 拦截器会把 HTTP 错误拒绝为 `{status, code, message, ...}`，
 * 这里同时兼容 axios 原始 error.response.status 形态。
 */
export function isRevisionConflict(error: unknown): boolean {
  if (typeof error !== 'object' || error === null) return false
  const anyError = error as {
    status?: unknown
    code?: unknown
    response?: { status?: unknown }
  }
  if (anyError.status === 409 || anyError.response?.status === 409) return true
  return typeof anyError.code === 'string' && anyError.code.toUpperCase().includes('CONFLICT')
}

export async function getConsole(hours = 24): Promise<SlotKernelConsole> {
  const { data } = await apiClient.get<SlotKernelConsole>(`${BASE}/console`, {
    params: { hours },
  })
  return data
}

export async function getOverview(): Promise<SlotKernelOverview> {
  const { data } = await apiClient.get<SlotKernelOverview>(`${BASE}/overview`)
  return data
}

export async function getSettings(): Promise<SlotKernelSettingsResponse> {
  const { data } = await apiClient.get<SlotKernelSettingsResponse>(`${BASE}/settings`)
  return data
}

export async function updateSettings(
  settings: SlotKernelSettings,
  ifMatch: number,
): Promise<SlotKernelSettingsResponse> {
  const body: SlotKernelSettingsUpdateRequest = { settings, if_match: ifMatch }
  const { data } = await apiClient.put<SlotKernelSettingsResponse>(`${BASE}/settings`, body)
  return data
}

export async function getConfig(): Promise<SlotKernelConfigResponse> {
  const { data } = await apiClient.get<SlotKernelConfigResponse>(`${BASE}/config`, {
    params: { format: 'yaml' },
  })
  return data
}

export async function applyConfig(
  yaml: string,
  dryRun: boolean,
  ifMatch: number,
): Promise<SlotKernelApplyResponse> {
  const body: SlotKernelApplyRequest = { yaml, dry_run: dryRun, if_match: ifMatch }
  const { data } = await apiClient.post<SlotKernelApplyResponse>(`${BASE}/config/apply`, body)
  return data
}

export async function rollback(revision: number): Promise<SlotKernelSettingsResponse> {
  const body: SlotKernelRollbackRequest = { revision }
  const { data } = await apiClient.post<SlotKernelSettingsResponse>(`${BASE}/rollback`, body)
  return data
}

export async function getSlots(): Promise<SlotKernelSlotsResponse> {
  const { data } = await apiClient.get<SlotKernelSlotsResponse>(`${BASE}/slots`)
  return data
}

export async function slotAction(id: string, action: SlotAction): Promise<SlotKernelActionResponse> {
  const { data } = await apiClient.post<SlotKernelActionResponse>(
    `${BASE}/slots/${encodeURIComponent(id)}/${action}`,
  )
  return data
}

export async function getWire(sample = 20): Promise<SlotKernelWireResponse> {
  const { data } = await apiClient.get<SlotKernelWireResponse>(`${BASE}/wire`, {
    params: { sample },
  })
  return data
}

export async function getTelemetryBlocked(): Promise<SlotKernelTelemetryBlockedResponse> {
  const { data } = await apiClient.get<SlotKernelTelemetryBlockedResponse>(
    `${BASE}/telemetry/blocked`,
  )
  return data
}

export async function probe(): Promise<SlotKernelProbeResponse> {
  const body: SlotKernelProbeRequest = { i_have_quota: true }
  const { data } = await apiClient.post<SlotKernelProbeResponse>(`${BASE}/probe`, body)
  return data
}

export async function getVersions(): Promise<SlotKernelVersionsResponse> {
  const { data } = await apiClient.get<SlotKernelVersionsResponse>(`${BASE}/versions`)
  return data
}

export async function pinVersion(
  version: string,
  percent: number,
): Promise<SlotKernelVersionPinResponse> {
  const body: SlotKernelVersionPinRequest = { version, percent }
  const { data } = await apiClient.post<SlotKernelVersionPinResponse>(`${BASE}/versions/pin`, body)
  return data
}

export const slotKernelAPI = {
  getConsole,
  getOverview,
  getSettings,
  updateSettings,
  getConfig,
  applyConfig,
  rollback,
  getSlots,
  slotAction,
  getWire,
  getTelemetryBlocked,
  probe,
  getVersions,
  pinVersion,
  isRevisionConflict,
}

export default slotKernelAPI
