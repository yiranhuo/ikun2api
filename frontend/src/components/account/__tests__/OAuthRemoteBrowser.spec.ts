import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { nextTick } from 'vue'

vi.mock('vue-i18n', () => ({
  useI18n: () => ({ t: (key: string) => key })
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    oauthBrowser: {
      start: vi.fn(),
      status: vi.fn(),
      stop: vi.fn()
    }
  }
}))

import OAuthRemoteBrowser from '@/components/account/OAuthRemoteBrowser.vue'
import { adminAPI } from '@/api/admin'

type StartRes = Awaited<ReturnType<typeof adminAPI.oauthBrowser.start>>
type StatusRes = Awaited<ReturnType<typeof adminAPI.oauthBrowser.status>>

const startRes = (over: Partial<StartRes> = {}): StartRes =>
  ({
    session_id: 'pkce-1',
    novnc_url: 'https://TARGET/oauth-browser-client/ob/tok/vnc.html?autoconnect=1&resize=remote&path=websockify',
    ws_url: 'wss://TARGET/oauth-browser-client/ob/tok/websockify',
    status: 'ready',
    state: 'ready',
    blocked_by_exit: false,
    ...over
  }) as StartRes

const statusRes = (over: Partial<StatusRes> = {}): StatusRes =>
  ({ state: 'ready', session_id: 'pkce-1', ...over }) as StatusRes

const stubs = { Icon: true }

describe('OAuthRemoteBrowser', () => {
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

  it('idle: renders the entry button and warns when no proxy is selected', () => {
    const wrapper = mount(OAuthRemoteBrowser, { props: { proxyId: null }, global: { stubs } })
    expect(wrapper.find('[data-testid="oauth-remote-browser"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="oauth-remote-browser-start"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="oauth-remote-browser-proxy-missing"]').exists()).toBe(true)
  })

  it('starts the session and embeds the same-origin noVNC iframe', async () => {
    vi.mocked(adminAPI.oauthBrowser.start).mockResolvedValueOnce(startRes())
    const wrapper = mount(OAuthRemoteBrowser, { props: { proxyId: 3 }, global: { stubs } })
    expect(wrapper.find('[data-testid="oauth-remote-browser-proxy-missing"]').exists()).toBe(false)

    await wrapper.find('[data-testid="oauth-remote-browser-start"]').trigger('click')
    await nextTick()
    expect(adminAPI.oauthBrowser.start).toHaveBeenCalledWith({ proxy_id: 3 })
    const iframe = wrapper.find('[data-testid="oauth-remote-browser-iframe"]')
    expect(iframe.exists()).toBe(true)
    expect(iframe.attributes('src')).toBe(startRes().novnc_url)
    expect(wrapper.find('[data-testid="oauth-remote-browser-ready"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('emits logged-in with the token once status reports logged_in', async () => {
    vi.mocked(adminAPI.oauthBrowser.start).mockResolvedValueOnce(startRes())
    vi.mocked(adminAPI.oauthBrowser.status).mockResolvedValueOnce(
      statusRes({ state: 'logged_in', token_info: { access_token: 'a', org_uuid: 'o' } } as Partial<StatusRes>)
    )
    const wrapper = mount(OAuthRemoteBrowser, { props: { proxyId: 3 }, global: { stubs } })
    await wrapper.find('[data-testid="oauth-remote-browser-start"]').trigger('click')
    await nextTick()
    await vi.advanceTimersByTimeAsync(1600)
    await nextTick()
    const emitted = wrapper.emitted('logged-in')
    expect(emitted).toBeTruthy()
    expect(emitted![0][0]).toEqual({ access_token: 'a', org_uuid: 'o' })
    expect(wrapper.find('[data-testid="oauth-remote-browser-logged-in"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('blocked_by_exit renders the Cloudflare fallback box and emits fallback-manual', async () => {
    vi.mocked(adminAPI.oauthBrowser.start).mockResolvedValueOnce(
      startRes({ state: 'blocked_by_exit', blocked_by_exit: true, hint: 'cf challenge', session_id: '', novnc_url: '' } as Partial<StartRes>)
    )
    const wrapper = mount(OAuthRemoteBrowser, { props: { proxyId: 1 }, global: { stubs } })
    await wrapper.find('[data-testid="oauth-remote-browser-start"]').trigger('click')
    await nextTick()
    expect(wrapper.find('[data-testid="oauth-remote-browser-blocked"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="oauth-remote-browser-iframe"]').exists()).toBe(false)
    await wrapper.find('[data-testid="oauth-remote-browser-switch-manual"]').trigger('click')
    expect(wrapper.emitted('fallback-manual')).toBeTruthy()
    // no live session exists for a blocked exit → nothing to stop
    expect(adminAPI.oauthBrowser.stop).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('stops the hosted browser when unmounted (dialog closed)', async () => {
    vi.mocked(adminAPI.oauthBrowser.start).mockResolvedValueOnce(startRes())
    const wrapper = mount(OAuthRemoteBrowser, { props: { proxyId: 3 }, global: { stubs } })
    await wrapper.find('[data-testid="oauth-remote-browser-start"]').trigger('click')
    await nextTick()
    wrapper.unmount()
    await nextTick()
    expect(adminAPI.oauthBrowser.stop).toHaveBeenCalledWith('pkce-1')
  })
})

describe('OAuthRemoteBrowser auto-start (add-account dialog)', () => {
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

  it('auto-starts exactly once with the bound proxy when autoStart is on', async () => {
    vi.mocked(adminAPI.oauthBrowser.start).mockResolvedValueOnce(startRes())
    const wrapper = mount(OAuthRemoteBrowser, { props: { proxyId: 7, autoStart: true }, global: { stubs } })
    await nextTick()
    await nextTick()
    await nextTick()
    expect(adminAPI.oauthBrowser.start).toHaveBeenCalledTimes(1)
    expect(adminAPI.oauthBrowser.start).toHaveBeenCalledWith({ proxy_id: 7 })
    expect(wrapper.find('[data-testid="oauth-remote-browser-iframe"]').exists()).toBe(true)
    // A parent re-render with the same proxy must not spawn a second browser.
    await wrapper.setProps({ proxyId: 7 })
    await nextTick()
    expect(adminAPI.oauthBrowser.start).toHaveBeenCalledTimes(1)
    wrapper.unmount()
  })

  it('does not auto-start while no proxy is bound', async () => {
    const wrapper = mount(OAuthRemoteBrowser, { props: { proxyId: null, autoStart: true }, global: { stubs } })
    await nextTick()
    expect(adminAPI.oauthBrowser.start).not.toHaveBeenCalled()
    expect(wrapper.find('[data-testid="oauth-remote-browser-start"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('stays on the manual entry button when autoStart is off', async () => {
    const wrapper = mount(OAuthRemoteBrowser, { props: { proxyId: 7 }, global: { stubs } })
    await nextTick()
    expect(adminAPI.oauthBrowser.start).not.toHaveBeenCalled()
    expect(wrapper.find('[data-testid="oauth-remote-browser-start"]').exists()).toBe(true)
    wrapper.unmount()
  })

  it('does not loop after a failed start; the retry button is the only way back', async () => {
    vi.mocked(adminAPI.oauthBrowser.start).mockRejectedValueOnce(new Error('launch_failed'))
    const wrapper = mount(OAuthRemoteBrowser, { props: { proxyId: 7, autoStart: true }, global: { stubs } })
    await nextTick()
    await nextTick()
    expect(adminAPI.oauthBrowser.start).toHaveBeenCalledTimes(1)
    expect(wrapper.find('[data-testid="oauth-remote-browser-failed"]').exists()).toBe(true)
    await wrapper.setProps({ proxyId: 7 })
    await nextTick()
    expect(adminAPI.oauthBrowser.start).toHaveBeenCalledTimes(1)
    vi.mocked(adminAPI.oauthBrowser.start).mockResolvedValueOnce(startRes())
    await wrapper.find('[data-testid="oauth-remote-browser-retry"]').trigger('click')
    await nextTick()
    expect(adminAPI.oauthBrowser.start).toHaveBeenCalledTimes(2)
    wrapper.unmount()
  })

  it('does not resurrect a session the operator explicitly stopped', async () => {
    vi.mocked(adminAPI.oauthBrowser.start).mockResolvedValueOnce(startRes())
    const wrapper = mount(OAuthRemoteBrowser, { props: { proxyId: 7, autoStart: true }, global: { stubs } })
    await nextTick()
    expect(adminAPI.oauthBrowser.start).toHaveBeenCalledTimes(1)
    await wrapper.find('[data-testid="oauth-remote-browser-stop"]').trigger('click')
    await nextTick()
    await nextTick()
    expect(adminAPI.oauthBrowser.start).toHaveBeenCalledTimes(1)
    expect(wrapper.find('[data-testid="oauth-remote-browser-start"]').exists()).toBe(true)
    wrapper.unmount()
  })
})
