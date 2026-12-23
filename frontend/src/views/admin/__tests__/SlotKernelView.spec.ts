import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import SlotKernelView from '../SlotKernelView.vue'

const api = vi.hoisted(() => ({
  getOverview: vi.fn(),
  getSettings: vi.fn(),
  updateSettings: vi.fn(),
  getConfig: vi.fn(),
  applyConfig: vi.fn(),
  rollback: vi.fn(),
  getSlots: vi.fn(),
  slotAction: vi.fn(),
  getWire: vi.fn(),
  getTelemetryBlocked: vi.fn(),
  probe: vi.fn(),
  getVersions: vi.fn(),
  pinVersion: vi.fn(),
  isRevisionConflict: vi.fn((error: unknown) => {
    const status = (error as { status?: number } | null)?.status
    return status === 409
  }),
  showError: vi.fn(),
  showSuccess: vi.fn(),
  showInfo: vi.fn(),
}))

vi.mock('@/api/admin/slotKernel', () => ({
  getOverview: api.getOverview,
  getSettings: api.getSettings,
  updateSettings: api.updateSettings,
  getConfig: api.getConfig,
  applyConfig: api.applyConfig,
  rollback: api.rollback,
  getSlots: api.getSlots,
  slotAction: api.slotAction,
  getWire: api.getWire,
  getTelemetryBlocked: api.getTelemetryBlocked,
  probe: api.probe,
  getVersions: api.getVersions,
  pinVersion: api.pinVersion,
  isRevisionConflict: api.isRevisionConflict,
}))

vi.mock('@/stores', () => ({
  useAppStore: () => ({
    showError: api.showError,
    showSuccess: api.showSuccess,
    showInfo: api.showInfo,
  }),
}))

vi.mock('vue-i18n', async (importOriginal) => ({
  ...(await importOriginal<typeof import('vue-i18n')>()),
  useI18n: () => ({ t: (key: string, params?: Record<string, unknown>) => (params ? `${key} ${JSON.stringify(params)}` : key) }),
}))

const overview = {
  enabled: true,
  version: '2.1.353',
  pinned_version: '2.1.350',
  pin_percent: 25,
  slots_total: 3,
  slots_by_state: { running: 2, stopped: 1 },
  drift_score: 7,
  drift_alert: true,
  requests_total: { slot: 12, http: 4 },
  restarts_total: 5,
  telemetry_blocked_total: 9,
  telemetry_blocked: [
    { host: 'statsig.anthropic.com', path: '/v1/log', count: 9, last_at: '2026-12-23T01:00:00Z' },
  ],
}

const settings = {
  enabled: true,
  version: '2.1.353',
  default_mode: 'slot',
}

const slot = {
  id: 'slot/1',
  account_id: 42,
  state: 'running',
  pid: 1234,
  restarts: 1,
  last_active: '2026-12-23T01:00:00Z',
  proxy_bound: true,
}

function mountView() {
  return mount(SlotKernelView, {
    global: {
      stubs: {
        AppLayout: { template: '<div><slot /></div>' },
        Icon: true,
        AntTag: { template: '<span class="ant-tag"><slot /></span>' },
      },
    },
  })
}

describe('SlotKernelView', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.getOverview.mockResolvedValue(overview)
    api.getSettings.mockResolvedValue({ settings, revision: 7 })
    api.getConfig.mockResolvedValue({ format: 'yaml', yaml: 'enabled: true\n', revision: 7 })
    api.getSlots.mockResolvedValue({ slots: [slot] })
    api.getWire.mockResolvedValue({
      samples: [
        {
          at: '2026-12-23T01:00:00Z',
          account_id: 42,
          model: 'claude-sonnet',
          has_billing: true,
          cch_present: true,
          cch_match: false,
          fp3_match: true,
          beta_set: 'b1',
          header_names: ['x-a'],
          reasons: ['cch_mismatch'],
        },
      ],
    })
    api.getTelemetryBlocked.mockResolvedValue({
      total: 9,
      entries: [{ host: 'statsig.anthropic.com', path: '/v1/log', count: 9, last_at: '2026-12-23T01:00:00Z' }],
    })
    api.getVersions.mockResolvedValue({
      current: '2.1.353',
      pinned: '2.1.350',
      percent: 25,
      profiles: ['2.1.350', '2.1.353', '2.1.360'],
    })
    api.pinVersion.mockResolvedValue({ current: '2.1.353', pinned: '2.1.360', percent: 50 })
    api.slotAction.mockResolvedValue({ id: 'slot/1', action: 'start', ok: true })
    api.applyConfig.mockResolvedValue({ valid: true, diff: ['+ enabled: true'], applied: false, revision: 8 })
    api.probe.mockResolvedValue({ ok: true, message: 'pong', latency_ms: 12 })
    vi.spyOn(window, 'confirm').mockReturnValue(true)
  })

  it('renders the overview after load', async () => {
    const wrapper = mountView()
    await flushPromises()

    expect(api.getOverview).toHaveBeenCalledTimes(1)
    expect(wrapper.get('[data-testid="slots-total"]').text()).toBe('3')
    expect(wrapper.get('[data-testid="drift-score"]').text()).toBe('7')
    expect(wrapper.get('[data-testid="drift-card"]').classes()).toContain('drift-alert')
    expect(wrapper.get('[data-testid="restarts-total"]').text()).toBe('5')
    expect(wrapper.get('[data-testid="telemetry-blocked-total"]').text()).toBe('9')
    expect(wrapper.get('[data-testid="requests-total"]').text()).toBe('16')
    expect(wrapper.text()).toContain('slot/1')
    expect(wrapper.text()).toContain('cch_mismatch')
    wrapper.unmount()
  })

  it('calls the slot action api for start and stop', async () => {
    const wrapper = mountView()
    await flushPromises()

    await wrapper.get('[data-testid="slot-slot/1-start"]').trigger('click')
    await flushPromises()
    expect(api.slotAction).toHaveBeenCalledWith('slot/1', 'start')

    api.slotAction.mockClear()
    await wrapper.get('[data-testid="slot-slot/1-stop"]').trigger('click')
    await flushPromises()
    expect(window.confirm).toHaveBeenCalled()
    expect(api.slotAction).toHaveBeenCalledWith('slot/1', 'stop')
    wrapper.unmount()
  })

  it('sends dry-run validate and shows diff', async () => {
    const wrapper = mountView()
    await flushPromises()

    await wrapper.get('[data-testid="validate-btn"]').trigger('click')
    await flushPromises()

    expect(api.applyConfig).toHaveBeenCalledWith('enabled: true\n', true, 7)
    const result = wrapper.get('[data-testid="validation-result"]').text()
    expect(result).toContain('admin.slotKernel.config.valid')
    expect(result).toContain('+ enabled: true')
    wrapper.unmount()
  })

  it('applies config with dry_run false after confirmation', async () => {
    const wrapper = mountView()
    await flushPromises()

    api.applyConfig.mockResolvedValueOnce({ valid: true, diff: [], applied: true, revision: 8 })
    await wrapper.get('[data-testid="apply-btn"]').trigger('click')
    await flushPromises()

    expect(window.confirm).toHaveBeenCalled()
    expect(api.applyConfig).toHaveBeenCalledWith('enabled: true\n', false, 7)
    wrapper.unmount()
  })

  it('reloads settings and config after a 409 conflict', async () => {
    const wrapper = mountView()
    await flushPromises()

    api.applyConfig.mockRejectedValueOnce({ status: 409, message: 'revision mismatch' })
    api.getSettings.mockClear()
    api.getConfig.mockClear()
    await wrapper.get('[data-testid="apply-btn"]').trigger('click')
    await flushPromises()

    expect(api.showError).toHaveBeenCalledWith('admin.slotKernel.config.conflict')
    expect(api.getSettings).toHaveBeenCalled()
    expect(api.getConfig).toHaveBeenCalled()
    wrapper.unmount()
  })

  it('pins a version with percent', async () => {
    const wrapper = mountView()
    await flushPromises()

    await wrapper.get('[data-testid="pin-version"]').setValue('2.1.360')
    await wrapper.get('[data-testid="pin-percent"]').setValue('50')
    await wrapper.get('[data-testid="pin-btn"]').trigger('click')
    await flushPromises()

    expect(api.pinVersion).toHaveBeenCalledWith('2.1.360', 50)
    wrapper.unmount()
  })

  it('runs probe only after confirmation', async () => {
    const wrapper = mountView()
    await flushPromises()

    await wrapper.get('[data-testid="probe-btn"]').trigger('click')
    await flushPromises()

    expect(window.confirm).toHaveBeenCalledWith('admin.slotKernel.probe.confirm')
    expect(api.probe).toHaveBeenCalledTimes(1)
    expect(wrapper.get('[data-testid="probe-result"]').text()).toContain('pong')
    wrapper.unmount()
  })

  it('cleans up the auto-refresh interval on unmount', async () => {
    vi.useFakeTimers()
    const wrapper = mountView()
    await flushPromises()
    await wrapper.get('[data-testid="auto-refresh-toggle"]').setValue(true)
    const calls = api.getOverview.mock.calls.length
    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(api.getOverview.mock.calls.length).toBeGreaterThan(calls)
    wrapper.unmount()
    const after = api.getOverview.mock.calls.length
    await vi.advanceTimersByTimeAsync(20000)
    await flushPromises()
    expect(api.getOverview.mock.calls.length).toBe(after)
    vi.useRealTimers()
  })
})
