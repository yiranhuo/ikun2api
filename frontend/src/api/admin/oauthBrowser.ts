import { apiClient } from '../client'

/**
 * 远程浏览器嵌入式 OAuth（admin only）。
 * 后端把真正的 Chromium + noVNC 托管在宿主机守护进程，这里只做管理面 REST。
 * 所有接口都要求完整权限管理员；会话由后端持有 PKCE state，
 * 前端拿到 token_info 后仍走与手动授权相同的建号流程。
 */
export type OAuthBrowserState =
  | 'starting'
  | 'ready'
  | 'logged_in'
  | 'needs_manual_code'
  | 'blocked_by_exit'
  | 'failed'

export interface OAuthBrowserStartResult {
  session_id: string
  novnc_url: string
  ws_url: string
  status: string
  state: string
  blocked_by_exit: boolean
  hint?: string
  probe?: Record<string, unknown>
}

export interface OAuthBrowserStatusResult {
  state: OAuthBrowserState
  session_id?: string
  novnc_url?: string
  ws_url?: string
  error?: string
  hint?: string
  token_info?: Record<string, unknown>
  proxy_id?: number
}

export interface OAuthBrowserStartPayload {
  proxy_id: number
  proxy_url?: string
}

const BASE = '/admin/oauth-browser'

export async function start(payload: OAuthBrowserStartPayload): Promise<OAuthBrowserStartResult> {
  const { data } = await apiClient.post<OAuthBrowserStartResult>(`${BASE}/start`, payload)
  return data
}

export async function status(sessionId: string): Promise<OAuthBrowserStatusResult> {
  const { data } = await apiClient.get<OAuthBrowserStatusResult>(`${BASE}/status`, {
    params: { session_id: sessionId }
  })
  return data
}

export async function stop(sessionId: string): Promise<{ stopped: boolean }> {
  const { data } = await apiClient.post<{ stopped: boolean }>(`${BASE}/stop`, {
    session_id: sessionId
  })
  return data
}

export default { start, status, stop }
