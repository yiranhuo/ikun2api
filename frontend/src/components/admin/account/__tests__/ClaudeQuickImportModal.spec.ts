import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { defineComponent } from 'vue'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import AntButton from 'ant-design-vue/es/button'
import ClaudeQuickImportModal from '@/components/admin/account/ClaudeQuickImportModal.vue'

const warningSpy = vi.hoisted(() => vi.fn())
const api = vi.hoisted(() => ({
  getAllWithCount: vi.fn(),
  createProxy: vi.fn(),
  exchangeCode: vi.fn(),
  createAccount: vi.fn()
}))
vi.mock('@/api/admin', () => ({
  adminAPI: {
    proxies: { getAllWithCount: api.getAllWithCount, create: api.createProxy },
    accounts: { exchangeCode: api.exchangeCode, create: api.createAccount }
  }
}))
vi.mock('vue-i18n', async importOriginal => ({
  ...await importOriginal<typeof import('vue-i18n')>(),
  useI18n: () => ({ t: (key: string, params?: Record<string, unknown>) => params ? key + ':' + JSON.stringify(params) : key })
}))
vi.mock('@/stores/app', () => ({
  useAppStore: () => ({ showSuccess: vi.fn(), showError: vi.fn(), showWarning: (msg: string) => { warningSpy(msg) } })
}))

const Drawer = defineComponent({ props: ['show', 'title'], emits: ['close'], template: '<section v-if="show"><slot /><slot name="footer" /></section>' })
const KEY_A = 'sk-ant-sid01-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA'
const KEY_B = 'sk-ant-ort01-BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB'

function render(proxies: unknown[] = []) {
  return mount(ClaudeQuickImportModal, {
    props: { show: true, proxies: proxies as never[], groups: [{ id: 2, name: 'G2' }] as never[] },
    global: { stubs: { AccountDrawer: Drawer } }
  })
}
enableAutoUnmount(afterEach)
beforeEach(() => {
  vi.clearAllMocks()
  warningSpy.mockClear()
  api.getAllWithCount.mockResolvedValue([])
  api.createProxy.mockResolvedValue({ id: 11, protocol: 'socks5', host: '1.2.3.4', port: 1080, username: 'u' })
  api.exchangeCode.mockImplementation(async (_endpoint: string, payload: { code: string }) => ({
    access_token: 'tok-' + payload.code.slice(-4),
    org_uuid: 'org-1',
    account_uuid: 'acc-1',
    email_address: 'a@b.com'
  }))
  api.createAccount.mockImplementation(async (payload: { name: string }) => ({ id: 501, name: payload.name }))
})

describe('ClaudeQuickImportModal', () => {
  it('pastes messy input, creates missing proxy, exchanges key and creates account', async () => {
    const wrapper = render()
    const textarea = wrapper.get('textarea')
    await textarea.setValue(`${KEY_A} | socks5://u:p@1.2.3.4:1080 | name: 主号`)
    await flushPromises()
    expect(wrapper.text()).toContain('admin.accounts.quickImport.foundKeys:{"count":1}')
    const submit = wrapper.findAllComponents(AntButton).find(b => b.text().includes('admin.accounts.quickImport.submit'))!
    await submit.trigger('submit')
    // trigger form submit through the form element
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    await new Promise(resolve => setTimeout(resolve, 0))
    await flushPromises()
    expect(api.getAllWithCount).toHaveBeenCalledTimes(1)
    expect(api.createProxy).toHaveBeenCalledWith({
      name: 'quick-socks5-u@1.2.3.4-1080', protocol: 'socks5', host: '1.2.3.4', port: 1080, username: 'u', password: 'p'
    })
    expect(api.exchangeCode).toHaveBeenCalledWith('/admin/accounts/cookie-auth', { session_id: '', code: KEY_A, proxy_id: 11 })
    expect(api.createAccount).toHaveBeenCalledWith(expect.objectContaining({
      name: '主号',
      platform: 'anthropic',
      type: 'oauth',
      proxy_id: 11,
      concurrency: 1,
      priority: 0,
      group_ids: [],
      extra: expect.objectContaining({ enable_tls_fingerprint: true, org_uuid: 'org-1' }),
      credentials: expect.objectContaining({ access_token: expect.stringContaining('tok-') })
    }))
    expect(wrapper.emitted('created')).toHaveLength(1)
    expect(wrapper.emitted('close')).toHaveLength(1)
  })

  it('reuses an existing proxy instead of creating a new one', async () => {
    api.getAllWithCount.mockResolvedValue([{ id: 4, protocol: 'socks5', host: '1.2.3.4', port: 1080, username: 'u' }])
    api.getAllWithCount.mockClear()
    const wrapper = mount(ClaudeQuickImportModal, {
      props: { show: true, proxies: [{ id: 4, protocol: 'socks5', host: '1.2.3.4', port: 1080, username: 'u' }] as never[], groups: [] as never[] },
      global: { stubs: { AccountDrawer: Drawer } }
    })
    await wrapper.get('textarea').setValue(`${KEY_A}\nhttp://socks5://u:p@1.2.3.4:1080`)
    // use explicit valid pairing
    await wrapper.get('textarea').setValue(`${KEY_A} socks5://u:p@1.2.3.4:1080`)
    await flushPromises()
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    await new Promise(resolve => setTimeout(resolve, 0))
    await flushPromises()
    expect(api.createProxy).not.toHaveBeenCalled()
    expect(api.exchangeCode).toHaveBeenCalledWith('/admin/accounts/cookie-auth', { session_id: '', code: KEY_A, proxy_id: 4 })
  })

  it('uses the setup-token endpoint when setup-token is hinted and reports partial failures', async () => {
    api.exchangeCode.mockImplementationOnce(async () => { throw new Error('bad key') })
    const wrapper = render()
    await wrapper.get('textarea').setValue(`${KEY_A} setup-token socks5://u:p@1.2.3.4:1080\n${KEY_B} socks5://u:p@1.2.3.4:1080`)
    await flushPromises()
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    await new Promise(resolve => setTimeout(resolve, 0))
    await flushPromises()
    expect(api.exchangeCode).toHaveBeenCalledTimes(2)
    expect(api.exchangeCode.mock.calls[0][0]).toBe('/admin/accounts/setup-token-cookie-auth')
    expect(api.exchangeCode.mock.calls[1][0]).toBe('/admin/accounts/cookie-auth')
    expect(api.createAccount).toHaveBeenCalledTimes(1)
    expect(api.createProxy).toHaveBeenCalledTimes(1) // cached per URL within one run
    expect(wrapper.emitted('created')).toHaveLength(1)
    expect(wrapper.emitted('close')).toBeUndefined()
    expect(warningSpy).toHaveBeenCalledWith(expect.stringContaining('admin.accounts.quickImport.partial'))
  })

  it('disables submit when no importable entry exists', async () => {
    const wrapper = render()
    await wrapper.get('textarea').setValue(`${KEY_A} no proxy here`)
    await flushPromises()
    const submit = wrapper.findAllComponents(AntButton).find(b => b.text().includes('admin.accounts.quickImport.submit'))!
    expect(submit.attributes('disabled')).toBeDefined()
  })
})
