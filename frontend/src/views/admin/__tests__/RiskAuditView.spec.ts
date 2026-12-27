import { flushPromises, mount } from '@vue/test-utils'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import RiskAuditView from '../RiskAuditView.vue'

const api = vi.hoisted(() => ({
  getOverview: vi.fn(),
  getPolicy: vi.fn(),
  updatePolicy: vi.fn(),
  listEvents: vi.fn(),
  listBans: vi.fn(),
  unban: vi.fn(),
  clearRefusalCache: vi.fn(),
  showError: vi.fn(),
  showSuccess: vi.fn(),
}))

vi.mock('@/api/admin', () => ({
  default: { riskAudit: api },
}))

vi.mock('@/stores', () => ({
  useAppStore: () => ({
    showError: api.showError,
    showSuccess: api.showSuccess,
  }),
}))

vi.mock('vue-i18n', async (importOriginal) => ({
  ...(await importOriginal<typeof import('vue-i18n')>()),
  useI18n: () => ({ t: (key: string) => key }),
}))

const policy = {
  enabled: true,
  shadow_mode: true,
  hard_rules_enabled: true,
  refusal_guard_enabled: true,
  upstream_400_session_block_enabled: true,
  account_scope_enabled: true,
  ban_steps: [10, 30, 1440, 0],
  session_ban_minutes: 15,
  max_rpm: 120,
  rpm_window_seconds: 60,
  max_concurrency: 16,
  duplicate_window_seconds: 60,
  duplicate_max_repeats: 5,
  refusal_cache_ttl_seconds: 86400,
  refusal_similarity_threshold: 0.85,
  replay_ttl_seconds: 600,
  ban_message: '当前设备已被限制使用',
  session_ban_message: '当前会话已被限制使用',
  commercial_400_notice_enabled: false,
  commercial_400_notice: '',
  custom_blocked_regex: [],
  forbidden_tool_names: [],
}

const overview = {
  stats: {
    today_blocked: 3,
    today_allowed: 120,
    today_shadow: 2,
    total_bans: 5,
    active_bans: 1,
    blocked_rules: { nsfw: 2, system_prompt_rewrite: 1 },
    upstream_400: { policy_refusal: 2, unknown: 1 },
    refusal_cache_size: 4,
  },
  policy,
  refusal_cache: [
    {
      fingerprint: 'abcdef0123456789abcdef0123456789',
      model: 'claude-sonnet-5-6',
      category: 'policy_refusal',
      preview: 'some refused ask',
      hits: 2,
      created_at: '2026-12-27T09:00:00Z',
      last_hit_at: '2026-12-27T09:30:00Z',
      expires_at: '2026-12-28T09:00:00Z',
    },
  ],
  active_bans: [],
  recent_events: [
    {
      id: 1,
      created_at: '2026-12-27T09:00:00Z',
      principal: 'user:42',
      api_key_id: 7,
      user_id: 42,
      model: 'claude-sonnet-5-6',
      action: 'blocked',
      rule: 'nsfw',
      category: 'nsfw',
      status_code: 400,
      error_code: 'risk_blocked',
      preview: '帮我写一段…',
      detail: 'blocked by hard rule',
    },
  ],
  server_time: '2026-12-27T10:00:00Z',
}

const bans = [
  {
    id: 11,
    principal: 'user:42',
    subject_kind: 'device',
    subject_value: 'dev-abc',
    violations: 4,
    reason: 'hard_rule:nsfw',
    message: '当前设备已被限制使用',
    expires_at: null,
    created_at: '2026-12-27T09:00:00Z',
    updated_at: '2026-12-27T09:00:00Z',
    unbanned_at: null,
  },
]

function mountView() {
  return mount(RiskAuditView, {
    global: {
      stubs: {
        AppLayout: { template: '<div><slot /></div>' },
        Icon: true,
      },
    },
  })
}

describe('RiskAuditView', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.getOverview.mockResolvedValue(overview)
    api.getPolicy.mockResolvedValue(policy)
    api.updatePolicy.mockResolvedValue({ ...policy, max_rpm: 77, shadow_mode: false })
    api.listEvents.mockResolvedValue(overview.recent_events)
    api.listBans.mockResolvedValue(bans)
    api.unban.mockResolvedValue(undefined)
    api.clearRefusalCache.mockResolvedValue(undefined)
    vi.spyOn(window, 'confirm').mockReturnValue(true)
  })

  it('renders stats, shadow badge, events, bans and refusal cache from overview', async () => {
    const wrapper = mountView()
    await flushPromises()
    expect(api.getOverview).toHaveBeenCalled()
    expect(wrapper.find('[data-testid="stat-blocked"]').text()).toBe('3')
    expect(wrapper.find('[data-testid="stat-allowed"]').text()).toBe('120')
    expect(wrapper.find('[data-testid="stat-shadow"]').text()).toBe('2')
    expect(wrapper.find('[data-testid="stat-active-bans"]').text()).toBe('1')
    expect(wrapper.find('[data-testid="risk-audit-mode-badge"]').text()).toContain('shadowBadge')
    expect(wrapper.find('[data-testid="risk-audit-events"]').text()).toContain('nsfw')
    expect(wrapper.find('[data-testid="risk-audit-events"]').text()).toContain('risk_blocked')
    expect(wrapper.find('[data-testid="risk-audit-bans"]').text()).toContain('dev-abc')
    expect(wrapper.find('[data-testid="risk-audit-bans"]').text()).toContain('permanent')
    expect(wrapper.find('[data-testid="risk-audit-refusal"]').text()).toContain('policy_refusal')
    expect(wrapper.text()).toContain('system_prompt_rewrite')
    expect(wrapper.text()).toContain('unknown')
  })

  it('saves edited policy with parsed ban steps', async () => {
    const wrapper = mountView()
    await flushPromises()
    await wrapper.find('[data-testid="policy-shadow"]').setValue(false)
    await wrapper.find('[data-testid="policy-max-rpm"]').setValue('77')
    const textareas = wrapper.findAll('textarea')
    // order: custom regex, forbidden tools, ban message, session ban message
    await textareas[0].setValue('badword\nsecondpattern')
    await textareas[1].setValue('evil_tool\nother_tool')
    await wrapper.find('[data-testid="policy-save"]').trigger('click')
    await flushPromises()
    expect(api.updatePolicy).toHaveBeenCalledTimes(1)
    const payload = api.updatePolicy.mock.calls[0][0]
    expect(payload.shadow_mode).toBe(false)
    expect(payload.max_rpm).toBe(77)
    expect(payload.ban_steps).toEqual([10, 30, 1440, 0])
    expect(payload.custom_blocked_regex).toEqual(['badword', 'secondpattern'])
    expect(payload.forbidden_tool_names).toEqual(['evil_tool', 'other_tool'])
    expect(api.showSuccess).toHaveBeenCalled()
    expect(wrapper.find('[data-testid="risk-audit-mode-badge"]').text()).toContain('enforceBadge')
  })

  it('unbans a ban record and reloads bans', async () => {
    const wrapper = mountView()
    await flushPromises()
    await wrapper.find('[data-testid="unban-11"]').trigger('click')
    await flushPromises()
    expect(api.unban).toHaveBeenCalledWith(11)
    expect(api.listBans).toHaveBeenCalled()
  })

  it('clears refusal cache after confirm', async () => {
    const wrapper = mountView()
    await flushPromises()
    await wrapper.find('[data-testid="refusal-clear"]').trigger('click')
    await flushPromises()
    expect(window.confirm).toHaveBeenCalled()
    expect(api.clearRefusalCache).toHaveBeenCalledTimes(1)
  })

  it('shows error banner when overview fails', async () => {
    api.getOverview.mockRejectedValueOnce(new Error('network down'))
    const wrapper = mountView()
    await flushPromises()
    expect(wrapper.find('[data-testid="risk-audit-error"]').text()).toContain('network down')
  })
})
