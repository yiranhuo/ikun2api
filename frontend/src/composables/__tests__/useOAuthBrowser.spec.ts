import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

vi.mock('@/api/admin', () => ({
  adminAPI: {
    oauthBrowser: {
      start: vi.fn(),
      status: vi.fn(),
      stop: vi.fn()
    }
  }
}))

import { useOAuthBrowser } from '@/composables/useOAuthBrowser'
import { adminAPI } from '@/api/admin'

type StartRes = Awaited<ReturnType<typeof adminAPI.oauthBrowser.start>>
type StatusRes = Awaited<ReturnType<typeof adminAPI.oauthBrowser.status>>

const startResult = (over: Partial<StartRes> = {}): StartRes =>
  ({
    session_id: 'pkce-session-1',
    novnc_url: 'https://TARGET/oauth-browser-client/ob/tok/vnc.html?autoconnect=1',
    ws_url: 'wss://TARGET/oauth-browser-client/ob/tok/websockify',
    status: 'starting',
    state: 'starting',
    blocked_by_exit: false,
    ...over
  }) as StartRes

const statusResult = (over: Partial<StatusRes> = {}): StatusRes =>
  ({
    state: 'starting',
    session_id: 'pkce-session-1',
    ...over
  }) as StatusRes

describe('useOAuthBrowser state machine', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    vi.mocked(adminAPI.oauthBrowser.start).mockReset()
    vi.mocked(adminAPI.oauthBrowser.status).mockReset()
    vi.mocked(adminAPI.oauthBrowser.stop).mockReset()
    vi.mocked(adminAPI.oauthBrowser.stop).mockResolvedValue({ stopped: true } as any)
  })

  afterEach(() => {
    vi.clearAllTimers()
    vi.useRealTimers()
  })

  it('start → starting → ready → logged_in exposes the token and stops polling', async () => {
    vi.mocked(adminAPI.oauthBrowser.start).mockResolvedValueOnce(startResult())
    vi.mocked(adminAPI.oauthBrowser.status)
      .mockResolvedValueOnce(statusResult({ state: 'starting' }))
      .mockResolvedValueOnce(statusResult({ state: 'ready' }))
      .mockResolvedValueOnce(
        statusResult({ state: 'logged_in', token_info: { access_token: 'tok-a', org_uuid: 'org-1' } } as Partial<StatusRes>)
      )
    const b = useOAuthBrowser({ pollIntervalMs: 10 })

    const ok = await b.start(3)
    expect(ok).toBe(true)
    expect(adminAPI.oauthBrowser.start).toHaveBeenCalledWith({ proxy_id: 3 })
    expect(b.state.value).toBe('starting')
    expect(b.sessionId.value).toBe('pkce-session-1')
    expect(b.novncUrl.value).toContain('/oauth-browser-client/ob/tok/vnc.html')
    expect(b.wsUrl.value).toContain('wss://')
    expect(b.busy.value).toBe(true)

    await vi.advanceTimersByTimeAsync(10)
    expect(b.state.value).toBe('starting')
    expect(adminAPI.oauthBrowser.status).toHaveBeenCalledTimes(1)

    await vi.advanceTimersByTimeAsync(10)
    expect(b.state.value).toBe('ready')
    expect(b.busy.value).toBe(true)

    await vi.advanceTimersByTimeAsync(10)
    expect(b.state.value).toBe('logged_in')
    expect(b.tokenInfo.value).toEqual({ access_token: 'tok-a', org_uuid: 'org-1' })
    expect(b.busy.value).toBe(false)

    // no more polling after a terminal state
    await vi.advanceTimersByTimeAsync(100)
    expect(adminAPI.oauthBrowser.status).toHaveBeenCalledTimes(3)
  })

  it('falls back with blocked_by_exit and keeps the daemon hint', async () => {
    vi.mocked(adminAPI.oauthBrowser.start).mockResolvedValueOnce(
      startResult({
        session_id: '',
        novnc_url: '',
        ws_url: '',
        state: 'blocked_by_exit',
        status: 'blocked_by_exit',
        blocked_by_exit: true,
        hint: 'exit challenged'
      } as Partial<StartRes>)
    )
    const b = useOAuthBrowser({ pollIntervalMs: 10 })

    const ok = await b.start(1)
    expect(ok).toBe(false)
    expect(b.state.value).toBe('blocked_by_exit')
    expect(b.hint.value).toBe('exit challenged')
    expect(b.sessionId.value).toBe('')
    expect(b.busy.value).toBe(false)
    await vi.advanceTimersByTimeAsync(50)
    expect(adminAPI.oauthBrowser.status).not.toHaveBeenCalled()
  })

  it('requires a selected proxy and never calls start without one', async () => {
    const b = useOAuthBrowser()
    expect(await b.start(null)).toBe(false)
    expect(b.state.value).toBe('failed')
    expect(b.error.value).toBe('remoteBrowserErrors.proxyRequired')
    expect(adminAPI.oauthBrowser.start).not.toHaveBeenCalled()
  })

  it('surfaces an asynchronously reported blocked_by_exit and stops polling', async () => {
    vi.mocked(adminAPI.oauthBrowser.start).mockResolvedValueOnce(startResult({ state: 'ready', status: 'ready' }))
    vi.mocked(adminAPI.oauthBrowser.status).mockResolvedValueOnce(
      statusResult({ state: 'blocked_by_exit', hint: 'still challenged after 20s' })
    )
    const b = useOAuthBrowser({ pollIntervalMs: 10 })
    expect(await b.start(1)).toBe(true)
    expect(b.state.value).toBe('ready')
    await vi.advanceTimersByTimeAsync(10)
    expect(b.state.value).toBe('blocked_by_exit')
    expect(b.hint.value).toBe('still challenged after 20s')
    expect(b.novncUrl.value).toBe('')
    expect(b.busy.value).toBe(false)
    await vi.advanceTimersByTimeAsync(100)
    expect(adminAPI.oauthBrowser.status).toHaveBeenCalledTimes(1)
  })

  it('surfaces needs_manual_code with the backend hint', async () => {
    vi.mocked(adminAPI.oauthBrowser.start).mockResolvedValueOnce(startResult({ state: 'ready', status: 'ready' }))
    vi.mocked(adminAPI.oauthBrowser.status).mockResolvedValueOnce(
      statusResult({ state: 'needs_manual_code', hint: 'paste code#state' })
    )
    const b = useOAuthBrowser({ pollIntervalMs: 10 })
    expect(await b.start(3)).toBe(true)
    expect(b.state.value).toBe('ready')
    await vi.advanceTimersByTimeAsync(10)
    expect(b.state.value).toBe('needs_manual_code')
    expect(b.hint.value).toBe('paste code#state')
    expect(b.busy.value).toBe(false)
  })

  it('maps failed state and missing token to visible errors', async () => {
    vi.mocked(adminAPI.oauthBrowser.start).mockResolvedValueOnce(startResult())
    vi.mocked(adminAPI.oauthBrowser.status).mockResolvedValueOnce(statusResult({ state: 'failed', error: 'chrome_exited' }))
    const b = useOAuthBrowser({ pollIntervalMs: 10 })
    await b.start(3)
    await vi.advanceTimersByTimeAsync(10)
    expect(b.state.value).toBe('failed')
    expect(b.error.value).toBe('chrome_exited')

    // missing token_info on logged_in is a failure, not silent success
    const b2 = useOAuthBrowser({ pollIntervalMs: 10 })
    vi.mocked(adminAPI.oauthBrowser.start).mockResolvedValueOnce(startResult())
    vi.mocked(adminAPI.oauthBrowser.status).mockResolvedValueOnce(statusResult({ state: 'logged_in' }))
    await b2.start(3)
    await vi.advanceTimersByTimeAsync(10)
    expect(b2.state.value).toBe('failed')
    expect(b2.error.value).toBe('remoteBrowserErrors.emptyToken')
  })

  it('stop() clears local state, cancels polling and calls the backend', async () => {
    vi.mocked(adminAPI.oauthBrowser.start).mockResolvedValueOnce(startResult())
    vi.mocked(adminAPI.oauthBrowser.status).mockResolvedValue(statusResult({ state: 'ready' }))
    const b = useOAuthBrowser({ pollIntervalMs: 10 })
    await b.start(3)
    await b.stop()
    expect(adminAPI.oauthBrowser.stop).toHaveBeenCalledWith('pkce-session-1')
    expect(b.state.value).toBe('idle')
    expect(b.sessionId.value).toBe('')
    expect(b.novncUrl.value).toBe('')
    await vi.advanceTimersByTimeAsync(50)
    expect(adminAPI.oauthBrowser.status).not.toHaveBeenCalled()
  })

  it('discards stale in-flight responses after a new start', async () => {
    let resolveFirst: (v: StatusRes) => void = () => {}
    vi.mocked(adminAPI.oauthBrowser.start).mockResolvedValueOnce(startResult())
    vi.mocked(adminAPI.oauthBrowser.status)
      .mockImplementationOnce(() => new Promise<StatusRes>((resolve) => { resolveFirst = resolve }))
      .mockResolvedValueOnce(statusResult({ state: 'logged_in', token_info: { access_token: 'new' } }))
    const b = useOAuthBrowser({ pollIntervalMs: 10 })
    await b.start(3)
    await vi.advanceTimersByTimeAsync(10) // first status request is now pending
    await b.stop()

    vi.mocked(adminAPI.oauthBrowser.start).mockResolvedValueOnce(startResult({ session_id: 'pkce-session-2' }))
    await b.start(3)
    resolveFirst(statusResult({ state: 'logged_in', token_info: { access_token: 'stale' } }))
    await Promise.resolve()
    expect(b.sessionId.value).toBe('pkce-session-2')
    expect(b.tokenInfo.value).toBeNull()
    await vi.advanceTimersByTimeAsync(10)
    expect(b.tokenInfo.value).toEqual({ access_token: 'new' })
  })
})
