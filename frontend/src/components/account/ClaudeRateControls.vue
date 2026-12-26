<script setup lang="ts">
import { useI18n } from 'vue-i18n'
import { claude429Fields, readClaudeRateControls, type ClaudeRateControls } from './claudeRateControls'

const { t } = useI18n()
const controls = defineModel<ClaudeRateControls>({ required: true })
const quota = 'admin.accounts.quotaControl'

function patch(changes: Partial<ClaudeRateControls>) {
  controls.value = { ...controls.value, ...changes }
}

function numberInput(value: string | number) {
  return value === '' ? null : Number(value)
}

// 恢复建议值只重置数值与 RPM，不改变滚动冷却开关本身。
function restoreDefaults() {
  controls.value = { ...readClaudeRateControls(true), rolling: controls.value.rolling }
}
</script>

<template>
  <div class="rounded-lg border border-gray-200 p-4 dark:border-dark-600 space-y-4">
    <!-- RPM Limit -->
    <div>
      <div class="mb-3 flex items-center justify-between">
        <div>
          <label class="input-label mb-0">{{ t(quota + '.rpmLimit.label') }}</label>
          <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ t(quota + '.rpmLimit.hint') }}</p>
        </div>
        <button
          type="button"
          :aria-label="t(quota + '.rpmLimit.label')"
          :aria-pressed="controls.enabled"
          @click="patch({ enabled: !controls.enabled })"
          :class="[
            'relative inline-flex h-6 w-11 flex-shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none focus:ring-2 focus:ring-primary-500 focus:ring-offset-2',
            controls.enabled ? 'bg-primary-600' : 'bg-gray-200 dark:bg-dark-600'
          ]"
        >
          <span
            :class="[
              'pointer-events-none inline-block h-5 w-5 transform rounded-full bg-white shadow ring-0 transition duration-200 ease-in-out',
              controls.enabled ? 'translate-x-5' : 'translate-x-0'
            ]"
          />
        </button>
      </div>

      <div v-if="controls.enabled" class="space-y-4">
        <div>
          <label class="input-label">{{ t(quota + '.rpmLimit.baseRpm') }}</label>
          <input
            :value="controls.base ?? ''"
            @input="patch({ base: numberInput(($event.target as HTMLInputElement).value) })"
            type="number"
            min="1"
            max="1000"
            step="1"
            class="input"
            :aria-label="t(quota + '.rpmLimit.baseRpm')"
            :placeholder="controls.oauth ? '10' : t(quota + '.rpmLimit.baseRpmPlaceholder')"
          />
          <p class="input-hint">{{ t(quota + (controls.oauth ? '.claudeProtection.rpmHint' : '.rpmLimit.baseRpmHint')) }}</p>
        </div>

        <div>
          <label class="input-label">{{ t(quota + '.rpmLimit.strategy') }}</label>
          <div class="flex gap-2">
            <button
              type="button"
              @click="patch({ strategy: 'tiered' })"
              :aria-pressed="controls.strategy === 'tiered'"
              :title="t(quota + '.rpmLimit.strategyTieredHint')"
              :class="[
                'flex-1 rounded-lg px-3 py-2 text-sm font-medium transition-all',
                controls.strategy === 'tiered'
                  ? 'bg-primary-100 text-primary-700 dark:bg-primary-900/30 dark:text-primary-400'
                  : 'bg-gray-100 text-gray-600 hover:bg-gray-200 dark:bg-dark-600 dark:text-gray-400 dark:hover:bg-dark-500'
              ]"
            >
              <div class="text-center">
                <div>{{ t(quota + '.rpmLimit.strategyTiered') }}</div>
                <div class="mt-0.5 text-[10px] opacity-70">{{ t(quota + '.rpmLimit.strategyTieredHint') }}</div>
              </div>
            </button>
            <button
              type="button"
              @click="patch({ strategy: 'sticky_exempt' })"
              :aria-pressed="controls.strategy === 'sticky_exempt'"
              :title="t(quota + '.rpmLimit.strategyStickyExemptHint')"
              :class="[
                'flex-1 rounded-lg px-3 py-2 text-sm font-medium transition-all',
                controls.strategy === 'sticky_exempt'
                  ? 'bg-primary-100 text-primary-700 dark:bg-primary-900/30 dark:text-primary-400'
                  : 'bg-gray-100 text-gray-600 hover:bg-gray-200 dark:bg-dark-600 dark:text-gray-400 dark:hover:bg-dark-500'
              ]"
            >
              <div class="text-center">
                <div>{{ t(quota + '.rpmLimit.strategyStickyExempt') }}</div>
                <div class="mt-0.5 text-[10px] opacity-70">{{ t(quota + '.rpmLimit.strategyStickyExemptHint') }}</div>
              </div>
            </button>
          </div>
        </div>

        <div v-if="controls.strategy === 'tiered'">
          <label class="input-label">{{ t(quota + '.rpmLimit.stickyBuffer') }}</label>
          <input
            :value="controls.buffer ?? ''"
            @input="patch({ buffer: numberInput(($event.target as HTMLInputElement).value) })"
            type="number"
            min="1"
            step="1"
            class="input"
            :aria-label="t(quota + '.rpmLimit.stickyBuffer')"
            :placeholder="t(quota + (controls.oauth ? '.claudeProtection.auto' : '.rpmLimit.stickyBufferPlaceholder'))"
          />
          <p class="input-hint">{{ t(quota + (controls.oauth ? '.claudeProtection.bufferHint' : '.rpmLimit.stickyBufferHint')) }}</p>
        </div>
      </div>
    </div>

    <!-- Claude OAuth standard 429 rolling cooldown (opt-in) -->
    <div v-if="controls.oauth" class="border-t border-gray-200 pt-4 dark:border-dark-600">
      <div class="mb-3 flex items-center justify-between">
        <div>
          <label class="input-label mb-0">{{ t(quota + '.claudeProtection.title') }}</label>
          <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ t(quota + '.claudeProtection.hint') }}</p>
        </div>
        <button
          type="button"
          :aria-label="t(quota + '.claudeProtection.title')"
          :aria-pressed="controls.rolling"
          @click="patch({ rolling: !controls.rolling })"
          :class="[
            'relative inline-flex h-6 w-11 flex-shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none focus:ring-2 focus:ring-primary-500 focus:ring-offset-2',
            controls.rolling ? 'bg-primary-600' : 'bg-gray-200 dark:bg-dark-600'
          ]"
        >
          <span
            :class="[
              'pointer-events-none inline-block h-5 w-5 transform rounded-full bg-white shadow ring-0 transition duration-200 ease-in-out',
              controls.rolling ? 'translate-x-5' : 'translate-x-0'
            ]"
          />
        </button>
      </div>

      <p v-if="!controls.rolling" class="input-hint">{{ t(quota + '.claudeProtection.off') }}</p>
      <div v-else class="space-y-4">
        <div v-for="field in claude429Fields" :key="field.key">
          <label class="input-label">{{ t(quota + '.claudeProtection.' + field.label) }}</label>
          <input
            :value="controls[field.key] ?? ''"
            @input="patch({ [field.key]: numberInput(($event.target as HTMLInputElement).value) } as Partial<ClaudeRateControls>)"
            @blur="controls[field.key] == null && patch({ [field.key]: field.initial } as Partial<ClaudeRateControls>)"
            type="number"
            min="1"
            :max="field.max"
            step="1"
            class="input"
            :aria-label="t(quota + '.claudeProtection.' + field.label)"
            :placeholder="String(field.initial)"
          />
        </div>
        <p class="input-hint">{{ t(quota + '.claudeProtection.summary', {
          window: controls.claude_429_window_minutes ?? 5,
          threshold: controls.claude_429_threshold ?? 2,
          cooldown: controls.claude_429_cooldown_minutes ?? 5
        }) }}</p>
        <button type="button" class="text-sm text-primary-600 dark:text-primary-400 hover:underline" @click="restoreDefaults">
          {{ t(quota + '.claudeProtection.recommend') }}
        </button>
      </div>
    </div>
  </div>
</template>
