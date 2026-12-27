import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import SlotKernelView from '../SlotKernelView.vue'

const api = vi.hoisted(() => ({
  getConsole: vi.fn(),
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
  getConsole: api.getConsole,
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
  requests_total: 16,
  requests_by_outcome: { ok: 14, error: 2 },
  restarts_total: 5,
  telemetry_blocked_total: 9,
  telemetry_blocked: [
    { host: 'statsig.anthropic.com', path: '/v1/log', count: 9, last_at: '2026-12-23T01:00:00Z' },
  ],
}

const settings = {
  enabled: true,
  version: '2.1.353',
  profiles: {},
  default_mode: 'slot',
  modes: {},
  http_fallback: { enabled: true, on: ['no_capacity'], mimic: false },
  process: {
    cli_path: '/opt/claude-code/claude',
    required_version: '2.1.353',
    args: [],
    tools: '',
    max_procs: 1,
    env_allow: [],
    start_timeout_seconds: 30,
    idle_ttl_seconds: 900,
    restart_backoff: [],
    max_restarts_per_5min: 5,
  },
  capacity: { max_slots: 8, max_slots_per_account: 1, queue_timeout_seconds: 120 },
  telemetry: { profile: 'off', egress_block: true, blocked_hosts: [], blocked_paths: [] },
  wire: { capture_enabled: true, sample_rate: 0.1, ring_size: 100, drift_alert_threshold: 3 },
  drift: { cch_verify: true, fp3_verify: true, billing_parse: true },
  egress: { require_bound_proxy: true, proxy_health_interval_seconds: 30 },
  session: { resume_enabled: true, max_resume_chains: 200 },
  observability: { metrics_prefix: 'slotkernel_', debug_file_enabled: false },
  native_passthrough: false,
  crag: {
    enabled: true,
    persona_preset: 'official_full',
    continuation_ttl_seconds: 60,
    working_dir: '/app/data/slotkernel/work',
    timezone: 'America/Chicago',
    locale: 'en-US',
    native_tools_mode: 'caller',
  },
}

const consoleData = {
  generated_at: '2026-12-26T14:00:00Z',
  window_hours: 24,
  runtime: {
    active_turns: 1,
    max_turns: 8,
    max_turns_per_account: 1,
    pending_handoffs: 0,
    requests_total: 16,
    restarts_total: 5,
    telemetry_blocked_total: 9,
    drift_score: 7,
    drift_alert: true,
  },
  summary: {
    channels_total: 2,
    channels_crag: 1,
    channels_http: 1,
    channels_disabled: 0,
    channels_ready: 1,
    channels_error: 1,
    requests_in_window: 38,
    input_tokens: 12759,
    output_tokens: 13115,
    cache_creation_tokens: 3632,
    cache_read_tokens: 0,
    cost: 0.00039,
    pending_handoffs: 0,
    active_turns: 1,
  },
  config: {
    enabled: true,
    crag_enabled: true,
    persona_preset: 'official_full',
    default_mode: 'slot',
    max_slots: 8,
    max_slots_per_account: 1,
    require_bound_proxy: true,
    egress_block: true,
    http_fallback_enabled: true,
    http_fallback_on: ['no_capacity'],
    timezone: 'America/Chicago',
    locale: 'en-US',
    working_dir: '/app/data/slotkernel/work',
    native_tools_mode: 'caller',
    cli_path: '/opt/claude-code/claude',
    version: '2.1.353',
    pinned_version: '2.1.350',
    pin_percent: 25,
    revision: 7,
    requests_by_outcome: { ok: 14, error: 2 },
  },
  channels: [
    {
      account_id: 1038,
      name: '123',
      email: 'a@example.com',
      type: 'oauth',
      status: 'active',
      schedulable: true,
      proxy: { id: 3, name: 'CRAG-US', protocol: 'http', host: '172.19.0.1', port: 18091, status: 'active' },
      groups: [{ id: 1001, name: 'claude 满血' }],
      route: 'crag',
      route_reason: 'crag_enabled',
      model: 'claude-opus-5-5',
      active_turns: 1,
      max_turns: 1,
      turns_started: 4,
      turns_ok: 4,
      turns_failed: 0,
      pending_handoffs: 0,
      usage: {
        requests: 38,
        input_tokens: 12759,
        output_tokens: 13115,
        cache_creation_tokens: 3632,
        cache_read_tokens: 0,
        cost: 0.00039,
        avg_duration_ms: 1200.5,
        avg_first_token_ms: 80,
        last_request_at: '2026-12-26T13:00:00Z',
        last_model: 'claude-opus-5-5',
      },
      warnings: [],
    },
  ],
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
    api.getConsole.mockResolvedValue(consoleData)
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
    expect(wrapper.get('[data-testid="slots-total"]').text()).toBe('2')
    expect(wrapper.get('[data-testid="drift-score"]').text()).toBe('7')
    expect(wrapper.get('[data-testid="drift-card"]').classes()).toContain('drift-alert')
    expect(wrapper.get('[data-testid="restarts-total"]').text()).toBe('5')
    expect(wrapper.get('[data-testid="telemetry-blocked-total"]').text()).toBe('9')
    expect(wrapper.get('[data-testid="requests-total"]').text()).toBe('16')
    expect(wrapper.text()).toContain('slot/1')
    expect(wrapper.text()).toContain('cch_mismatch')
    wrapper.unmount()
  })

  it('renders channel console table from console api', async () => {
    const wrapper = mountView()
    await flushPromises()

    expect(api.getConsole).toHaveBeenCalledWith(24)
    const row = wrapper.get('[data-testid="channel-1038"]')
    expect(row.text()).toContain('123')
    expect(row.text()).toContain('#1038')
    expect(row.text()).toContain('a@example.com')
    expect(row.text()).toContain('claude 满血')
    expect(row.text()).toContain('crag_enabled')
    expect(row.text()).toContain('claude-opus-5-5')
    expect(row.text()).toContain('CRAG-US')
    expect(row.text()).toContain('38')
    expect(wrapper.get('[data-testid="cost-total"]').text()).toBe('$0.0004')
    expect(wrapper.get('[data-testid="tokens-total"]').text()).toBe('25,874')
    wrapper.unmount()
  })

  it('saves quick config with optimistic lock revision', async () => {
    const wrapper = mountView()
    await flushPromises()

    api.updateSettings.mockResolvedValue({ settings: { ...settings, capacity: { ...settings.capacity, max_slots: 4 } }, revision: 8 })
    const input = wrapper.get('[data-testid="quick-max-slots"]')
    await input.setValue(4)
    await wrapper.get('[data-testid="quick-save-btn"]').trigger('click')
    await flushPromises()

    expect(api.updateSettings).toHaveBeenCalled()
    const [payload, ifMatch] = api.updateSettings.mock.calls[0]
    expect(ifMatch).toBe(7)
    expect(payload.capacity.max_slots).toBe(4)
    expect(payload.crag.persona_preset).toBe('official_full')
    expect(api.showSuccess).toHaveBeenCalled()
    wrapper.unmount()
  })

  it('saves G13 queue and turn timeouts separately in quick config', async () => {
    const wrapper = mountView()
    await flushPromises()

    expect((wrapper.get('[data-testid="quick-queue-timeout"]').element as HTMLInputElement).value).toBe('120')
    expect((wrapper.get('[data-testid="quick-turn-timeout"]').element as HTMLInputElement).value).toBe('0')

    api.updateSettings.mockResolvedValue({ settings, revision: 8 })
    await wrapper.get('[data-testid="quick-queue-timeout"]').setValue(90)
    await wrapper.get('[data-testid="quick-turn-timeout"]').setValue(240)
    await wrapper.get('[data-testid="quick-save-btn"]').trigger('click')
    await flushPromises()

    expect(api.updateSettings).toHaveBeenCalled()
    const [payload, ifMatch] = api.updateSettings.mock.calls[0]
    expect(ifMatch).toBe(7)
    expect(payload.capacity.queue_timeout_seconds).toBe(90)
    expect(payload.capacity.turn_timeout_seconds).toBe(240)
    wrapper.unmount()
  })

  it('persists the persona hide toggle into persona_hide_presets.official_full', async () => {
    const wrapper = mountView()
    await flushPromises()

    // Default ON when neither map carries an entry.
    const toggle = wrapper.get('[data-testid="quick-persona-hide"]')
    expect(toggle.attributes('aria-pressed')).toBe('true')

    api.updateSettings.mockResolvedValue({ settings: settings, revision: 8 })
    await toggle.trigger('click')
    expect(toggle.attributes('aria-pressed')).toBe('false')
    await wrapper.get('[data-testid="quick-save-btn"]').trigger('click')
    await flushPromises()

    expect(api.updateSettings).toHaveBeenCalled()
    const [payload, ifMatch] = api.updateSettings.mock.calls[0]
    expect(ifMatch).toBe(7)
    expect(payload.crag.persona_hide_presets).toEqual({ official_full: false })
    wrapper.unmount()
  })

  it('persists the G4 env reminder toggle into crag.persona_env_presets.official_full', async () => {
    const wrapper = mountView()
    await flushPromises()

    const toggle = wrapper.get('[data-testid="quick-persona-env"]')
    expect(toggle.attributes('aria-pressed')).toBe('true')

    api.updateSettings.mockResolvedValue({ settings: settings, revision: 8 })
    await toggle.trigger('click')
    expect(toggle.attributes('aria-pressed')).toBe('false')
    await wrapper.get('[data-testid="quick-save-btn"]').trigger('click')
    await flushPromises()

    expect(api.updateSettings).toHaveBeenCalled()
    const [payload, ifMatch] = api.updateSettings.mock.calls[0]
    expect(ifMatch).toBe(7)
    expect(payload.crag.persona_env_presets).toEqual({ official_full: false })
    wrapper.unmount()
  })

  it('persists the C4 safety-report gate into egress.require_safety_report (default off)', async () => {
    const wrapper = mountView()
    await flushPromises()

    const toggle = wrapper.get('[data-testid="quick-require-safety-report"]')
    expect(toggle.attributes('aria-pressed')).toBe('false')

    api.updateSettings.mockResolvedValue({ settings: settings, revision: 8 })
    await toggle.trigger('click')
    expect(toggle.attributes('aria-pressed')).toBe('true')
    await wrapper.get('[data-testid="quick-save-btn"]').trigger('click')
    await flushPromises()

    expect(api.updateSettings).toHaveBeenCalled()
    const [payload, ifMatch] = api.updateSettings.mock.calls[0]
    expect(ifMatch).toBe(7)
    expect(payload.egress.require_safety_report).toBe(true)
    wrapper.unmount()
  })

  it('renders G16 p95 latency / recent failure and G6 usage-incomplete hints per channel', async () => {
    api.getConsole.mockResolvedValue({
      ...consoleData,
      channels: [
        {
          ...consoleData.channels[0],
          p95_duration_ms: 2100,
          p95_first_byte_ms: 420,
          recent_failure: 'upstream_abort:upstream_529 — boom',
          requests_by_outcome: { ok: 6, upstream_abort: 2 },
          usage_complete: false,
          usage_missing_fields: ['input_tokens'],
        },
      ],
    })
    const wrapper = mountView()
    await flushPromises()

    expect(wrapper.get('[data-testid="channel-latency-p95"]').text()).toContain('p95')
    expect(wrapper.get('[data-testid="channel-recent-failure"]').text()).toContain('upstream_abort:upstream_529')
    const incomplete = wrapper.get('[data-testid="channel-usage-incomplete"]')
    expect(incomplete.text()).toContain('admin.slotKernel.console.usageIncomplete')
    expect(incomplete.text()).toContain('input_tokens')
    wrapper.unmount()
  })

  it('sends dry-run validate, apply and conflict handling still works', async () => {
    const wrapper = mountView()
    await flushPromises()
    // Advanced panel is collapsed by default but present in DOM via v-show.
    await wrapper.get('[data-testid="validate-btn"]').trigger('click')
    await flushPromises()
    expect(api.applyConfig).toHaveBeenCalledWith('enabled: true\n', true, 7)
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
