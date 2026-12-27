<template>
  <AppLayout>
    <div class="space-y-6" data-testid="risk-audit-view">
      <!-- Header -->
      <div class="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 class="text-xl font-semibold text-gray-900 dark:text-gray-100">{{ t('admin.riskAudit.title') }}</h1>
          <p class="mt-1 text-sm text-gray-500 dark:text-gray-400">{{ t('admin.riskAudit.subtitle') }}</p>
        </div>
        <div class="flex items-center gap-2">
          <span
            v-if="overview"
            class="inline-flex items-center rounded-full px-2.5 py-0.5 text-xs font-medium"
            :class="badgeClass"
            data-testid="risk-audit-mode-badge"
          >{{ badgeText }}</span>
          <button type="button" class="btn btn-secondary" :disabled="loading" @click="refreshAll">
            <Icon name="refresh" size="sm" class="mr-1" />{{ t('admin.riskAudit.refresh') }}
          </button>
        </div>
      </div>

      <div
        v-if="errorMessage"
        class="rounded-lg border border-red-200 bg-red-50 p-3 text-sm text-red-700 dark:border-red-800 dark:bg-red-900/20 dark:text-red-300"
        data-testid="risk-audit-error"
      >{{ errorMessage }}</div>

      <!-- Stats -->
      <div class="card p-4 sm:p-6">
        <h2 class="mb-4 text-base font-semibold text-gray-900 dark:text-gray-100">{{ t('admin.riskAudit.stats.title') }}</h2>
        <div class="grid grid-cols-2 gap-4 sm:grid-cols-3 lg:grid-cols-6">
          <div class="rounded-lg border border-gray-200 p-3 dark:border-gray-700">
            <div class="text-xs text-gray-500">{{ t('admin.riskAudit.stats.todayBlocked') }}</div>
            <div class="mt-1 text-2xl font-semibold text-red-600" data-testid="stat-blocked">{{ stats.today_blocked }}</div>
          </div>
          <div class="rounded-lg border border-gray-200 p-3 dark:border-gray-700">
            <div class="text-xs text-gray-500">{{ t('admin.riskAudit.stats.todayAllowed') }}</div>
            <div class="mt-1 text-2xl font-semibold text-green-600" data-testid="stat-allowed">{{ stats.today_allowed }}</div>
          </div>
          <div class="rounded-lg border border-gray-200 p-3 dark:border-gray-700">
            <div class="text-xs text-gray-500">{{ t('admin.riskAudit.stats.todayShadow') }}</div>
            <div class="mt-1 text-2xl font-semibold text-amber-600" data-testid="stat-shadow">{{ stats.today_shadow }}</div>
          </div>
          <div class="rounded-lg border border-gray-200 p-3 dark:border-gray-700">
            <div class="text-xs text-gray-500">{{ t('admin.riskAudit.stats.activeBans') }}</div>
            <div class="mt-1 text-2xl font-semibold" data-testid="stat-active-bans">{{ stats.active_bans }}</div>
          </div>
          <div class="rounded-lg border border-gray-200 p-3 dark:border-gray-700">
            <div class="text-xs text-gray-500">{{ t('admin.riskAudit.stats.totalBans') }}</div>
            <div class="mt-1 text-2xl font-semibold">{{ stats.total_bans }}</div>
          </div>
          <div class="rounded-lg border border-gray-200 p-3 dark:border-gray-700">
            <div class="text-xs text-gray-500">{{ t('admin.riskAudit.stats.refusalCache') }}</div>
            <div class="mt-1 text-2xl font-semibold" data-testid="stat-cache">{{ stats.refusal_cache_size }}</div>
          </div>
        </div>
        <div class="mt-5 grid grid-cols-1 gap-5 lg:grid-cols-2">
          <div>
            <h3 class="mb-2 text-sm font-medium text-gray-700 dark:text-gray-300">{{ t('admin.riskAudit.stats.blockedRules') }}</h3>
            <table class="w-full text-sm">
              <tbody>
                <tr v-for="(count, rule) in stats.blocked_rules" :key="rule" class="border-b border-gray-100 dark:border-gray-800">
                  <td class="py-1.5 pr-3 font-mono text-xs">{{ rule }}</td>
                  <td class="py-1.5 text-right font-medium">{{ count }}</td>
                </tr>
                <tr v-if="!Object.keys(stats.blocked_rules || {}).length">
                  <td class="py-1.5 text-gray-400">{{ t('admin.riskAudit.stats.empty') }}</td>
                </tr>
              </tbody>
            </table>
          </div>
          <div>
            <h3 class="mb-2 text-sm font-medium text-gray-700 dark:text-gray-300">{{ t('admin.riskAudit.stats.upstream400') }}</h3>
            <table class="w-full text-sm">
              <tbody>
                <tr v-for="(count, cat) in stats.upstream_400" :key="cat" class="border-b border-gray-100 dark:border-gray-800">
                  <td class="py-1.5 pr-3 font-mono text-xs">{{ cat }}</td>
                  <td class="py-1.5 text-right font-medium">{{ count }}</td>
                </tr>
                <tr v-if="!Object.keys(stats.upstream_400 || {}).length">
                  <td class="py-1.5 text-gray-400">{{ t('admin.riskAudit.stats.empty') }}</td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </div>

      <!-- Policy -->
      <div class="card p-4 sm:p-6">
        <div class="mb-4 flex items-center justify-between">
          <h2 class="text-base font-semibold text-gray-900 dark:text-gray-100">{{ t('admin.riskAudit.policy.title') }}</h2>
          <button type="button" class="btn btn-primary" :disabled="savingPolicy" data-testid="policy-save" @click="savePolicy">
            {{ t('admin.riskAudit.policy.save') }}
          </button>
        </div>
        <div class="grid grid-cols-1 gap-4 md:grid-cols-2 lg:grid-cols-3">
          <label class="flex items-center gap-2 text-sm">
            <input v-model="policy.enabled" type="checkbox" class="rounded border-gray-300 text-blue-600" data-testid="policy-enabled" />
            <span>{{ t('admin.riskAudit.policy.enabled') }}</span>
          </label>
          <label class="flex items-center gap-2 text-sm">
            <input v-model="policy.shadow_mode" type="checkbox" class="rounded border-gray-300 text-blue-600" data-testid="policy-shadow" />
            <span>{{ t('admin.riskAudit.policy.shadow_mode') }}</span>
          </label>
          <label class="flex items-center gap-2 text-sm">
            <input v-model="policy.hard_rules_enabled" type="checkbox" class="rounded border-gray-300 text-blue-600" />
            <span>{{ t('admin.riskAudit.policy.hard_rules_enabled') }}</span>
          </label>
          <label class="flex items-center gap-2 text-sm">
            <input v-model="policy.refusal_guard_enabled" type="checkbox" class="rounded border-gray-300 text-blue-600" />
            <span>{{ t('admin.riskAudit.policy.refusal_guard_enabled') }}</span>
          </label>
          <label class="flex items-center gap-2 text-sm">
            <input v-model="policy.upstream_400_session_block_enabled" type="checkbox" class="rounded border-gray-300 text-blue-600" />
            <span>{{ t('admin.riskAudit.policy.upstream_400_session_block_enabled') }}</span>
          </label>
          <div>
            <label class="flex items-center gap-2 text-sm opacity-70">
              <input v-model="policy.account_scope_enabled" type="checkbox" class="rounded border-gray-300 text-blue-600" data-testid="policy-account-scope" />
              <span>{{ t('admin.riskAudit.policy.account_scope_enabled') }}</span>
            </label>
            <p class="mt-1 text-xs text-amber-600 dark:text-amber-400">{{ t('admin.riskAudit.policy.account_scope_enabled_hint') }}</p>
          </div>
          <div>
            <label class="input-label">{{ t('admin.riskAudit.policy.ban_steps') }}</label>
            <input v-model="banStepsText" type="text" class="input" placeholder="10,30,1440,0" />
            <p class="mt-1 text-xs text-gray-500">{{ t('admin.riskAudit.policy.ban_stepsHint') }}</p>
          </div>
          <div>
            <label class="input-label">{{ t('admin.riskAudit.policy.session_ban_minutes') }}</label>
            <input v-model.number="policy.session_ban_minutes" type="number" min="1" class="input" />
          </div>
          <div>
            <label class="input-label">{{ t('admin.riskAudit.policy.max_rpm') }}</label>
            <input v-model.number="policy.max_rpm" type="number" min="0" class="input" data-testid="policy-max-rpm" />
          </div>
          <div>
            <label class="input-label">{{ t('admin.riskAudit.policy.max_concurrency') }}</label>
            <input v-model.number="policy.max_concurrency" type="number" min="0" class="input" />
          </div>
          <div>
            <label class="input-label">{{ t('admin.riskAudit.policy.duplicate_window_seconds') }}</label>
            <input v-model.number="policy.duplicate_window_seconds" type="number" min="1" class="input" />
          </div>
          <div>
            <label class="input-label">{{ t('admin.riskAudit.policy.duplicate_max_repeats') }}</label>
            <input v-model.number="policy.duplicate_max_repeats" type="number" min="0" class="input" />
          </div>
          <div>
            <label class="input-label">{{ t('admin.riskAudit.policy.refusal_cache_ttl_seconds') }}</label>
            <input v-model.number="policy.refusal_cache_ttl_seconds" type="number" min="60" class="input" />
          </div>
          <div>
            <label class="input-label">{{ t('admin.riskAudit.policy.refusal_similarity_threshold') }}</label>
            <input v-model.number="policy.refusal_similarity_threshold" type="number" step="0.01" min="0" max="1" class="input" />
          </div>
          <div>
            <label class="input-label">{{ t('admin.riskAudit.policy.replay_ttl_seconds') }}</label>
            <input v-model.number="policy.replay_ttl_seconds" type="number" min="0" class="input" />
          </div>
          <div class="md:col-span-2 lg:col-span-3">
            <label class="input-label">{{ t('admin.riskAudit.policy.custom_blocked_regex') }}</label>
            <textarea v-model="customRegexText" rows="3" class="input w-full font-mono text-xs"></textarea>
          </div>
          <div>
            <label class="input-label">{{ t('admin.riskAudit.policy.forbidden_tool_names') }}</label>
            <textarea v-model="forbiddenToolsText" rows="3" class="input w-full font-mono text-xs"></textarea>
          </div>
          <div>
            <label class="input-label">{{ t('admin.riskAudit.policy.ban_message') }}</label>
            <textarea v-model="policy.ban_message" rows="2" class="input w-full text-sm"></textarea>
          </div>
          <div>
            <label class="input-label">{{ t('admin.riskAudit.policy.session_ban_message') }}</label>
            <textarea v-model="policy.session_ban_message" rows="2" class="input w-full text-sm"></textarea>
          </div>
          <label class="flex items-center gap-2 text-sm">
            <input v-model="policy.commercial_400_notice_enabled" type="checkbox" class="rounded border-gray-300 text-blue-600" />
            <span>{{ t('admin.riskAudit.policy.commercial_400_notice_enabled') }}</span>
          </label>
          <div class="md:col-span-2">
            <label class="input-label">{{ t('admin.riskAudit.policy.commercial_400_notice') }}</label>
            <input v-model="policy.commercial_400_notice" type="text" class="input w-full" />
          </div>
        </div>
      </div>

      <!-- Events -->
      <div class="card p-4 sm:p-6">
        <div class="mb-4 flex flex-wrap items-center justify-between gap-3">
          <h2 class="text-base font-semibold text-gray-900 dark:text-gray-100">{{ t('admin.riskAudit.events.title') }}</h2>
          <div class="flex flex-wrap items-center gap-2">
            <input v-model.trim="filterAction" type="text" class="input w-36 text-sm" :placeholder="t('admin.riskAudit.events.filterAction')" />
            <input v-model.trim="filterRule" type="text" class="input w-36 text-sm" :placeholder="t('admin.riskAudit.events.filterRule')" />
            <button type="button" class="btn btn-secondary text-sm" @click="reloadEvents">{{ t('admin.riskAudit.refresh') }}</button>
          </div>
        </div>
        <div class="overflow-x-auto">
          <table class="w-full text-sm" data-testid="risk-audit-events">
            <thead>
              <tr class="border-b border-gray-200 text-left text-xs uppercase text-gray-500 dark:border-gray-700">
                <th class="py-2 pr-3">{{ t('admin.riskAudit.events.time') }}</th>
                <th class="py-2 pr-3">{{ t('admin.riskAudit.events.action') }}</th>
                <th class="py-2 pr-3">{{ t('admin.riskAudit.events.rule') }}</th>
                <th class="py-2 pr-3">{{ t('admin.riskAudit.events.category') }}</th>
                <th class="py-2 pr-3">{{ t('admin.riskAudit.events.principal') }}</th>
                <th class="py-2 pr-3">{{ t('admin.riskAudit.events.model') }}</th>
                <th class="py-2 pr-3">{{ t('admin.riskAudit.events.status') }}</th>
                <th class="py-2 pr-3">{{ t('admin.riskAudit.events.code') }}</th>
                <th class="py-2">{{ t('admin.riskAudit.events.detail') }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="ev in events" :key="ev.id" class="border-b border-gray-100 dark:border-gray-800">
                <td class="whitespace-nowrap py-1.5 pr-3 text-xs text-gray-500">{{ formatTime(ev.created_at) }}</td>
                <td class="py-1.5 pr-3">
                  <span class="rounded-full px-2 py-0.5 text-xs font-medium" :class="actionClass(ev.action)">{{ ev.action }}</span>
                </td>
                <td class="py-1.5 pr-3 font-mono text-xs">{{ ev.rule || '-' }}</td>
                <td class="py-1.5 pr-3 text-xs">{{ ev.category || '-' }}</td>
                <td class="py-1.5 pr-3 font-mono text-xs">{{ ev.principal || '-' }}</td>
                <td class="py-1.5 pr-3 text-xs">{{ ev.model || '-' }}</td>
                <td class="py-1.5 pr-3 text-xs">{{ ev.status_code || '-' }}</td>
                <td class="py-1.5 pr-3 font-mono text-xs">{{ ev.error_code || '-' }}</td>
                <td class="max-w-xs truncate py-1.5 text-xs text-gray-500" :title="ev.preview || ev.detail || ''">{{ ev.detail || ev.preview || '-' }}</td>
              </tr>
              <tr v-if="!events.length">
                <td colspan="9" class="py-6 text-center text-gray-400">{{ t('admin.riskAudit.events.empty') }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- Bans -->
      <div class="card p-4 sm:p-6">
        <div class="mb-4 flex flex-wrap items-center justify-between gap-3">
          <h2 class="text-base font-semibold text-gray-900 dark:text-gray-100">{{ t('admin.riskAudit.bans.title') }}</h2>
          <label class="flex items-center gap-2 text-sm">
            <input v-model="includeInactive" type="checkbox" class="rounded border-gray-300 text-blue-600" @change="reloadBans" />
            <span>{{ t('admin.riskAudit.bans.includeInactive') }}</span>
          </label>
        </div>
        <div class="overflow-x-auto">
          <table class="w-full text-sm" data-testid="risk-audit-bans">
            <thead>
              <tr class="border-b border-gray-200 text-left text-xs uppercase text-gray-500 dark:border-gray-700">
                <th class="py-2 pr-3">{{ t('admin.riskAudit.bans.id') }}</th>
                <th class="py-2 pr-3">{{ t('admin.riskAudit.bans.principal') }}</th>
                <th class="py-2 pr-3">{{ t('admin.riskAudit.bans.kind') }}</th>
                <th class="py-2 pr-3">{{ t('admin.riskAudit.bans.value') }}</th>
                <th class="py-2 pr-3">{{ t('admin.riskAudit.bans.violations') }}</th>
                <th class="py-2 pr-3">{{ t('admin.riskAudit.bans.reason') }}</th>
                <th class="py-2 pr-3">{{ t('admin.riskAudit.bans.expiresAt') }}</th>
                <th class="py-2 pr-3">{{ t('admin.riskAudit.bans.createdAt') }}</th>
                <th class="py-2">{{ t('admin.riskAudit.bans.unban') }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="b in bans" :key="b.id" class="border-b border-gray-100 dark:border-gray-800">
                <td class="py-1.5 pr-3 text-xs">{{ b.id }}</td>
                <td class="py-1.5 pr-3 font-mono text-xs">{{ b.principal }}</td>
                <td class="py-1.5 pr-3 text-xs">{{ b.subject_kind === 'device' ? t('admin.riskAudit.bans.kindDevice') : t('admin.riskAudit.bans.kindSession') }}</td>
                <td class="max-w-[180px] truncate py-1.5 pr-3 font-mono text-xs" :title="b.subject_value">{{ b.subject_value }}</td>
                <td class="py-1.5 pr-3 text-xs">{{ b.violations }}</td>
                <td class="py-1.5 pr-3 font-mono text-xs">{{ b.reason }}</td>
                <td class="py-1.5 pr-3 text-xs">
                  <span v-if="b.unbanned_at" class="text-gray-400">{{ t('admin.riskAudit.bans.inactive') }}</span>
                  <span v-else-if="!b.expires_at" class="font-medium text-red-600">{{ t('admin.riskAudit.bans.permanent') }}</span>
                  <span v-else>{{ formatTime(b.expires_at) }}</span>
                </td>
                <td class="py-1.5 pr-3 text-xs text-gray-500">{{ formatTime(b.created_at) }}</td>
                <td class="py-1.5">
                  <button
                    v-if="!b.unbanned_at"
                    type="button"
                    class="btn btn-secondary text-xs"
                    :data-testid="'unban-' + b.id"
                    @click="unbanBan(b)"
                  >{{ t('admin.riskAudit.bans.unban') }}</button>
                  <span v-else class="text-xs text-gray-400">{{ b.unbanned_by || '-' }}</span>
                </td>
              </tr>
              <tr v-if="!bans.length">
                <td colspan="9" class="py-6 text-center text-gray-400">{{ t('admin.riskAudit.bans.empty') }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <!-- Refusal cache -->
      <div class="card p-4 sm:p-6">
        <div class="mb-4 flex flex-wrap items-center justify-between gap-3">
          <h2 class="text-base font-semibold text-gray-900 dark:text-gray-100">{{ t('admin.riskAudit.refusal.title') }}</h2>
          <button type="button" class="btn btn-secondary text-sm" data-testid="refusal-clear" @click="clearRefusalCache">
            {{ t('admin.riskAudit.refusal.clear') }}
          </button>
        </div>
        <div class="overflow-x-auto">
          <table class="w-full text-sm" data-testid="risk-audit-refusal">
            <thead>
              <tr class="border-b border-gray-200 text-left text-xs uppercase text-gray-500 dark:border-gray-700">
                <th class="py-2 pr-3">{{ t('admin.riskAudit.refusal.fingerprint') }}</th>
                <th class="py-2 pr-3">{{ t('admin.riskAudit.refusal.model') }}</th>
                <th class="py-2 pr-3">{{ t('admin.riskAudit.refusal.category') }}</th>
                <th class="py-2 pr-3">{{ t('admin.riskAudit.refusal.preview') }}</th>
                <th class="py-2 pr-3">{{ t('admin.riskAudit.refusal.hits') }}</th>
                <th class="py-2">{{ t('admin.riskAudit.refusal.expiresAt') }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="r in refusalCache" :key="r.fingerprint" class="border-b border-gray-100 dark:border-gray-800">
                <td class="py-1.5 pr-3 font-mono text-xs">{{ r.fingerprint.slice(0, 16) }}…</td>
                <td class="py-1.5 pr-3 text-xs">{{ r.model }}</td>
                <td class="py-1.5 pr-3 text-xs">{{ r.category }}</td>
                <td class="max-w-xs truncate py-1.5 pr-3 text-xs text-gray-500" :title="r.preview">{{ r.preview }}</td>
                <td class="py-1.5 pr-3 text-xs">{{ r.hits }}</td>
                <td class="py-1.5 text-xs text-gray-500">{{ formatTime(r.expires_at) }}</td>
              </tr>
              <tr v-if="!refusalCache.length">
                <td colspan="6" class="py-6 text-center text-gray-400">{{ t('admin.riskAudit.refusal.empty') }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </div>
  </AppLayout>
</template>

<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import AppLayout from '@/components/layout/AppLayout.vue'
import Icon from '@/components/icons/Icon.vue'
import { useAppStore } from '@/stores'
import adminAPI from '@/api/admin'
import type { RiskBan, RiskEvent, RiskPolicy, RiskRefusalEntry, RiskStats } from '@/api/admin/riskAudit'

const { t } = useI18n()
const appStore = useAppStore()

const loading = ref(false)
const savingPolicy = ref(false)
const errorMessage = ref('')
const stats = ref<RiskStats>(emptyStats())
const policy = reactive<RiskPolicy>(defaultPolicy())
const events = ref<RiskEvent[]>([])
const bans = ref<RiskBan[]>([])
const refusalCache = ref<RiskRefusalEntry[]>([])
const includeInactive = ref(false)
const filterAction = ref('')
const filterRule = ref('')
const banStepsText = ref('10,30,1440,0')
const customRegexText = ref('')
const forbiddenToolsText = ref('')

const overview = ref(true)

function emptyStats(): RiskStats {
  return {
    today_blocked: 0,
    today_allowed: 0,
    today_shadow: 0,
    total_bans: 0,
    active_bans: 0,
    blocked_rules: {},
    upstream_400: {},
    refusal_cache_size: 0,
  }
}

function defaultPolicy(): RiskPolicy {
  return {
    enabled: true,
    shadow_mode: true,
    hard_rules_enabled: true,
    refusal_guard_enabled: true,
    upstream_400_session_block_enabled: true,
    account_scope_enabled: true,
    ban_steps: [10, 30, 1440, 0],
    session_ban_minutes: 15,
    max_rpm: 0,
    rpm_window_seconds: 60,
    max_concurrency: 0,
    duplicate_window_seconds: 60,
    duplicate_max_repeats: 0,
    refusal_cache_ttl_seconds: 86400,
    refusal_similarity_threshold: 0.85,
    replay_ttl_seconds: 600,
    ban_message: '',
    session_ban_message: '',
    commercial_400_notice_enabled: false,
    commercial_400_notice: '',
    custom_blocked_regex: [],
    forbidden_tool_names: [],
  }
}

const badgeText = computed(() => {
  if (!policy.enabled) return t('admin.riskAudit.disabledBadge')
  return policy.shadow_mode ? t('admin.riskAudit.shadowBadge') : t('admin.riskAudit.enforceBadge')
})
const badgeClass = computed(() => {
  if (!policy.enabled) return 'bg-gray-100 text-gray-600'
  return policy.shadow_mode ? 'bg-amber-100 text-amber-800' : 'bg-green-100 text-green-800'
})

function formatTime(v?: string | null): string {
  if (!v) return '-'
  const d = new Date(v)
  if (Number.isNaN(d.getTime())) return v
  return d.toLocaleString()
}

function actionClass(action: string): string {
  switch (action) {
    case 'blocked':
      return 'bg-red-100 text-red-700'
    case 'shadow':
      return 'bg-amber-100 text-amber-800'
    case 'banned':
      return 'bg-red-200 text-red-800'
    case 'allowed':
      return 'bg-green-100 text-green-700'
    default:
      return 'bg-gray-100 text-gray-600'
  }
}

function applyPolicy(p: RiskPolicy) {
  Object.assign(policy, defaultPolicy(), p)
  banStepsText.value = (policy.ban_steps || []).join(',')
  customRegexText.value = (policy.custom_blocked_regex || []).join('\n')
  forbiddenToolsText.value = (policy.forbidden_tool_names || []).join('\n')
}

function parseLines(text: string): string[] {
  return text
    .split(/\r?\n/)
    .map((s) => s.trim())
    .filter(Boolean)
}

function buildPolicyPayload(): RiskPolicy {
  const steps = banStepsText.value
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean)
    .map((s) => Number(s))
  return {
    ...policy,
    ban_steps: steps.length ? steps : [10, 30, 1440, 0],
    custom_blocked_regex: parseLines(customRegexText.value),
    forbidden_tool_names: parseLines(forbiddenToolsText.value),
  }
}

async function refreshAll() {
  loading.value = true
  errorMessage.value = ''
  try {
    const ov = await adminAPI.riskAudit.getOverview()
    stats.value = { ...emptyStats(), ...(ov.stats || {}) }
    applyPolicy(ov.policy || defaultPolicy())
    refusalCache.value = ov.refusal_cache || []
    events.value = ov.recent_events || []
    await Promise.all([reloadBans(), reloadEvents()])
  } catch (err: any) {
    errorMessage.value = err?.message || t('admin.riskAudit.loadError')
  } finally {
    loading.value = false
  }
}

async function reloadEvents() {
  try {
    events.value = await adminAPI.riskAudit.listEvents({ limit: 100, action: filterAction.value || undefined, rule: filterRule.value || undefined })
  } catch (err: any) {
    appStore.showError(err?.message || t('admin.riskAudit.loadError'))
  }
}

async function reloadBans() {
  try {
    bans.value = await adminAPI.riskAudit.listBans({ limit: 100, include_inactive: includeInactive.value || undefined })
  } catch (err: any) {
    appStore.showError(err?.message || t('admin.riskAudit.loadError'))
  }
}

async function savePolicy() {
  savingPolicy.value = true
  try {
    const updated = await adminAPI.riskAudit.updatePolicy(buildPolicyPayload())
    applyPolicy(updated)
    appStore.showSuccess(t('admin.riskAudit.policy.saved'))
  } catch (err: any) {
    appStore.showError(err?.message || t('admin.riskAudit.actionFailed'))
  } finally {
    savingPolicy.value = false
  }
}

async function unbanBan(b: RiskBan) {
  if (!window.confirm(t('admin.riskAudit.bans.unbanConfirm'))) return
  try {
    await adminAPI.riskAudit.unban(b.id)
    appStore.showSuccess(t('admin.riskAudit.actionSuccess'))
    await Promise.all([reloadBans(), refreshStatsOnly()])
  } catch (err: any) {
    appStore.showError(err?.message || t('admin.riskAudit.actionFailed'))
  }
}

async function refreshStatsOnly() {
  try {
    const ov = await adminAPI.riskAudit.getOverview()
    stats.value = { ...emptyStats(), ...(ov.stats || {}) }
    refusalCache.value = ov.refusal_cache || []
  } catch {
    /* keep previous stats */
  }
}

async function clearRefusalCache() {
  if (!window.confirm(t('admin.riskAudit.refusal.clearConfirm'))) return
  try {
    await adminAPI.riskAudit.clearRefusalCache()
    appStore.showSuccess(t('admin.riskAudit.actionSuccess'))
    await refreshStatsOnly()
  } catch (err: any) {
    appStore.showError(err?.message || t('admin.riskAudit.actionFailed'))
  }
}

onMounted(() => {
  void refreshAll()
})
</script>
