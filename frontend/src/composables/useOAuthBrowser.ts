import { computed, ref } from 'vue'
import { adminAPI } from '@/api/admin'

/**
 * 远程浏览器嵌入式 OAuth 的前端状态机（仅 Claude OAuth 创建账号使用）。
 *
 *   idle -> starting -> ready -> logged_in | needs_manual_code | failed
 *   idle -> starting -> blocked_by_exit（出口被 Cloudflare 挑战，回退本机浏览器流程）
 *
 * 真正的 Chromium/noVNC 运行在网关主机的守护进程里；这里只负责：
 *  - 调后端 start/status/stop
 *  - 轮询状态（starting/ready 期间每 pollIntervalMs 一次）
 *  - 拿到 token_info 后交给创建账号流程（与手动授权共用同一建号路径）
 *  - 页面离开 / 用户关闭弹窗时通过 stop() 让后端杀掉浏览器并清理 profile
 */
export type OAuthBrowserUiState =
  | 'idle'
  | 'starting'
  | 'ready'
  | 'needs_manual_code'
  | 'blocked_by_exit'
  | 'logged_in'
  | 'failed'

export interface UseOAuthBrowserOptions {
  /** 轮询间隔（毫秒），默认 1500。 */
  pollIntervalMs?: number
}

function errorMessageOf(err: unknown, fallback: string): string {
  if (!err || typeof err !== 'object') return fallback
  const anyErr = err as { message?: unknown; response?: { data?: { message?: unknown } } }
  const fromResponse = anyErr.response?.data?.message
  if (typeof fromResponse === 'string' && fromResponse.trim()) return fromResponse
  if (typeof anyErr.message === 'string' && anyErr.message.trim()) return anyErr.message
  return fallback
}

export function useOAuthBrowser(options: UseOAuthBrowserOptions = {}) {
  const pollIntervalMs = options.pollIntervalMs && options.pollIntervalMs > 0 ? options.pollIntervalMs : 1500

  const state = ref<OAuthBrowserUiState>('idle')
  const sessionId = ref('')
  const novncUrl = ref('')
  const wsUrl = ref('')
  const hint = ref('')
  const error = ref('')
  const probe = ref<Record<string, unknown> | null>(null)
  const tokenInfo = ref<Record<string, unknown> | null>(null)

  let timer: ReturnType<typeof setTimeout> | null = null
  // 每次 start/stop 递增；用于丢弃旧轮询回合返回的过期响应。
  let generation = 0

  const stopPolling = () => {
    if (timer !== null) {
      clearTimeout(timer)
      timer = null
    }
  }

  const busy = computed(
    () => state.value === 'starting' || state.value === 'ready'
  )

  const resetFields = () => {
    sessionId.value = ''
    novncUrl.value = ''
    wsUrl.value = ''
    hint.value = ''
    error.value = ''
    probe.value = null
    tokenInfo.value = null
  }

  const schedulePoll = (gen: number) => {
    stopPolling()
    timer = setTimeout(() => {
      timer = null
      void pollOnce(gen)
    }, pollIntervalMs)
  }

  /**
   * 单次状态查询。测试可直接调用；内部轮询也走这条路径。
   * 只有 starting/ready 会继续排下一次轮询。
   */
  const pollOnce = async (gen: number = generation): Promise<void> => {
    const sid = sessionId.value
    if (!sid || gen !== generation) return
    try {
      const res = await adminAPI.oauthBrowser.status(sid)
      if (gen !== generation) return
      if (res.novnc_url) novncUrl.value = res.novnc_url
      if (res.ws_url) wsUrl.value = res.ws_url
      switch (res.state) {
        case 'starting':
        case 'ready':
          state.value = res.state
          schedulePoll(gen)
          return
        case 'needs_manual_code':
          state.value = 'needs_manual_code'
          hint.value = res.hint || ''
          stopPolling()
          return
        case 'blocked_by_exit':
          // 异步判定：真实有头浏览器在 CHALLENGE_TIMEOUT 内仍未通过 Cloudflare 挑战。
          state.value = 'blocked_by_exit'
          hint.value = res.hint || ''
          novncUrl.value = ''
          wsUrl.value = ''
          stopPolling()
          return
        case 'logged_in':
          state.value = 'logged_in'
          tokenInfo.value = res.token_info || null
          if (!tokenInfo.value) {
            state.value = 'failed'
            error.value = 'remoteBrowserErrors.emptyToken'
          }
          stopPolling()
          return
        case 'failed':
        default:
          state.value = 'failed'
          error.value = res.error || 'remoteBrowserErrors.failed'
          stopPolling()
          return
      }
    } catch (err) {
      if (gen !== generation) return
      state.value = 'failed'
      error.value = errorMessageOf(err, 'remoteBrowserErrors.statusFailed')
      stopPolling()
    }
  }

  /**
   * 启动远程浏览器授权会话。proxyId 来自账号表单的 proxy_id（必填，后端拒绝直连出口）。
   * 返回 true 表示浏览器会话已建立（state 为 starting/ready）。
   */
  const start = async (proxyId?: number | null): Promise<boolean> => {
    stopPolling()
    generation += 1
    const gen = generation
    resetFields()
    const pid = typeof proxyId === 'number' && proxyId > 0 ? proxyId : 0
    if (!pid) {
      state.value = 'failed'
      error.value = 'remoteBrowserErrors.proxyRequired'
      return false
    }
    state.value = 'starting'
    try {
      const res = await adminAPI.oauthBrowser.start({ proxy_id: pid })
      if (gen !== generation) return false
      if (res.blocked_by_exit) {
        state.value = 'blocked_by_exit'
        hint.value = res.hint || ''
        probe.value = res.probe || null
        return false
      }
      sessionId.value = res.session_id || ''
      novncUrl.value = res.novnc_url || ''
      wsUrl.value = res.ws_url || ''
      if (!sessionId.value) {
        state.value = 'failed'
        error.value = 'remoteBrowserErrors.startFailed'
        return false
      }
      state.value = res.state === 'ready' || res.status === 'ready' ? 'ready' : 'starting'
      schedulePoll(gen)
      return true
    } catch (err) {
      if (gen !== generation) return false
      state.value = 'failed'
      error.value = errorMessageOf(err, 'remoteBrowserErrors.startFailed')
      return false
    }
  }

  /** 主动结束会话（关闭弹窗 / 返回上一步 / 手动授权成功后调用）。幂等。 */
  const stop = async (): Promise<void> => {
    generation += 1
    stopPolling()
    const sid = sessionId.value
    resetFields()
    state.value = 'idle'
    if (!sid) return
    try {
      await adminAPI.oauthBrowser.stop(sid)
    } catch {
      // 浏览器会话可能已被守护进程回收（TTL 到期 / 已登录自动清理），这里不向用户报错。
    }
  }

  /** 清空本地状态但不再调用后端（例如服务端已自动 stop 的 logged_in 之后）。 */
  const reset = () => {
    generation += 1
    stopPolling()
    resetFields()
    state.value = 'idle'
  }

  return {
    state,
    sessionId,
    novncUrl,
    wsUrl,
    hint,
    error,
    probe,
    tokenInfo,
    busy,
    start,
    stop,
    reset,
    pollOnce
  }
}
