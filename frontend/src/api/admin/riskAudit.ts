import { apiClient } from '../client'

/**
 * 风险审计（风控 1/2 档、封禁记录、上游 400 分类）。
 * 所有接口都要求完整权限管理员。
 */
export interface RiskKeyException {
  skip_distillation?: boolean
  skip_hard_regex?: boolean
  note?: string
}

export interface RiskPolicy {
  enabled: boolean
  shadow_mode: boolean
  hard_rules_enabled: boolean
  refusal_guard_enabled: boolean
  upstream_400_session_block_enabled: boolean
  account_scope_enabled: boolean
  ban_steps: number[]
  session_ban_minutes: number
  max_rpm: number
  rpm_window_seconds: number
  max_concurrency: number
  duplicate_window_seconds: number
  duplicate_max_repeats: number
  refusal_cache_ttl_seconds: number
  refusal_similarity_threshold: number
  replay_ttl_seconds: number
  ban_message: string
  session_ban_message: string
  commercial_400_notice_enabled: boolean
  commercial_400_notice: string
  custom_blocked_regex?: string[]
  forbidden_tool_names?: string[]
  blocked_accounts?: number[]
  key_exceptions?: Record<string, RiskKeyException>
}

export interface RiskBan {
  id: number
  principal: string
  subject_kind: string
  subject_value: string
  violations: number
  reason: string
  message: string
  expires_at?: string | null
  created_at: string
  updated_at: string
  unbanned_at?: string | null
  unbanned_by?: string
}

export interface RiskEvent {
  id: number
  created_at: string
  principal: string
  api_key_id?: number
  user_id?: number
  account_id?: number
  model?: string
  action: string
  rule?: string
  category?: string
  status_code?: number
  error_code?: string
  device_id?: string
  session_id?: string
  preview?: string
  detail?: string
}

export interface RiskStats {
  today_blocked: number
  today_allowed: number
  today_shadow: number
  total_bans: number
  active_bans: number
  blocked_rules: Record<string, number>
  upstream_400: Record<string, number>
  refusal_cache_size: number
}

export interface RiskRefusalEntry {
  fingerprint: string
  model: string
  category: string
  preview: string
  hits: number
  created_at: string
  last_hit_at: string
  expires_at: string
}

export interface RiskAuditOverview {
  stats: RiskStats
  policy: RiskPolicy
  refusal_cache: RiskRefusalEntry[] | null
  active_bans: RiskBan[] | null
  recent_events: RiskEvent[] | null
  server_time: string
  shadow_mode_hint?: string
}

const BASE = '/admin/risk-audit'

async function getOverview(): Promise<RiskAuditOverview> {
  const { data } = await apiClient.get<RiskAuditOverview>(`${BASE}/overview`)
  return normalizeOverview(data)
}

function normalizeOverview(raw: RiskAuditOverview): RiskAuditOverview {
  return {
    ...raw,
    refusal_cache: raw.refusal_cache ?? [],
    active_bans: raw.active_bans ?? [],
    recent_events: raw.recent_events ?? [],
  }
}

async function getPolicy(): Promise<RiskPolicy> {
  const { data } = await apiClient.get<RiskPolicy>(`${BASE}/policy`)
  return data
}

async function updatePolicy(policy: RiskPolicy): Promise<RiskPolicy> {
  const { data } = await apiClient.put<RiskPolicy>(`${BASE}/policy`, policy)
  return data
}

async function listEvents(params: { limit?: number; action?: string; rule?: string } = {}): Promise<RiskEvent[]> {
  const { data } = await apiClient.get<{ items: RiskEvent[] | null }>(`${BASE}/events`, { params })
  return data.items ?? []
}

async function listBans(params: { limit?: number; include_inactive?: boolean } = {}): Promise<RiskBan[]> {
  const { data } = await apiClient.get<{ items: RiskBan[] | null }>(`${BASE}/bans`, { params })
  return data.items ?? []
}

async function unban(id: number): Promise<void> {
  await apiClient.post(`${BASE}/bans/${id}/unban`)
}

async function clearRefusalCache(): Promise<void> {
  await apiClient.post(`${BASE}/refusal-cache/clear`)
}

export const riskAuditAPI = {
  getOverview,
  getPolicy,
  updatePolicy,
  listEvents,
  listBans,
  unban,
  clearRefusalCache,
}

export default riskAuditAPI
