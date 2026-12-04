<template>
  <BaseDialog :show="show" :title="t('admin.accounts.xmClaudeFingerprint.title')" width="normal" @close="emit('close')">
    <div class="space-y-4">
      <div v-if="loading" class="flex items-center justify-center py-8 text-sm text-gray-500">
        {{ t('common.loading') }}
      </div>

      <template v-else-if="status">
        <div class="rounded-lg border border-gray-200 p-3 dark:border-dark-600">
          <p class="text-xs text-gray-500 dark:text-gray-400">{{ account?.name || '-' }}</p>
          <p
            class="mt-1 text-sm font-medium"
            :class="status.ready ? 'text-emerald-600 dark:text-emerald-400' : 'text-amber-600 dark:text-amber-400'"
          >
            {{ status.ready ? t('admin.accounts.xmClaudeFingerprint.ready') : t('admin.accounts.xmClaudeFingerprint.notReady') }}
          </p>
          <p class="mt-1 text-xs" :class="status.gate_enabled ? 'text-gray-500 dark:text-gray-400' : 'text-amber-600 dark:text-amber-400'">
            {{ status.gate_enabled ? t('admin.accounts.xmClaudeFingerprint.gateOn') : t('admin.accounts.xmClaudeFingerprint.gateOff') }}
          </p>
        </div>

        <div
          v-if="!status.ready"
          class="rounded-lg border border-amber-200 bg-amber-50 p-3 text-sm text-amber-800 dark:border-amber-500/30 dark:bg-amber-500/10 dark:text-amber-300"
        >
          {{ t('admin.accounts.xmClaudeFingerprint.notReadyHint') }}
        </div>

        <div class="rounded-lg border border-gray-200 p-3 dark:border-dark-600">
          <p class="text-xs text-gray-500 dark:text-gray-400">{{ t('admin.accounts.xmClaudeFingerprint.seedKey') }}</p>
          <div class="mt-1 flex items-center gap-2">
            <code class="min-w-0 flex-1 break-all rounded bg-gray-100 px-2 py-1 text-xs dark:bg-dark-700">{{ status.seed_api_key || '-' }}</code>
            <button
              v-if="status.seed_api_key"
              type="button"
              class="btn btn-secondary btn-sm shrink-0"
              @click="copyToClipboard(status.seed_api_key, t('admin.accounts.xmClaudeFingerprint.copied'))"
            >
              {{ t('admin.accounts.xmClaudeFingerprint.copy') }}
            </button>
          </div>
          <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">
            {{ status.seed_api_key_name }} · {{ t('admin.accounts.xmClaudeFingerprint.seedGroup') }}: {{ status.seed_group_name || status.seed_group_id }}
          </p>
          <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ t('admin.accounts.xmClaudeFingerprint.seedKeyHint') }}</p>
          <p class="mt-2 text-xs text-gray-500 dark:text-gray-400">{{ t('admin.accounts.xmClaudeFingerprint.clientId') }}</p>
          <code class="mt-1 block break-all text-xs">{{ status.client_id || '-' }}</code>
          <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ t('admin.accounts.xmClaudeFingerprint.clientIdHint') }}</p>
        </div>

        <div
          v-if="status.pending"
          class="rounded-lg border border-sky-200 bg-sky-50 p-3 text-sm text-sky-800 dark:border-sky-500/30 dark:bg-sky-500/10 dark:text-sky-300"
        >
          <p>
            {{ t('admin.accounts.xmClaudeFingerprint.pendingHint', {
              version: status.pending.version,
              current: status.fingerprint?.version || '-',
              min: status.pending_min_allowed_version || '-'
            }) }}
          </p>
          <button type="button" class="btn btn-primary btn-sm mt-2" :disabled="upgrading" @click="showUpgradeConfirm = true">
            {{ t('admin.accounts.xmClaudeFingerprint.upgrade', { version: status.pending.version }) }}
          </button>
        </div>

        <div v-if="status.fingerprint" class="rounded-lg border border-gray-200 p-3 text-sm dark:border-dark-600">
          <dl class="grid grid-cols-[auto,1fr] gap-x-3 gap-y-1">
            <dt class="text-gray-500 dark:text-gray-400">{{ t('admin.accounts.xmClaudeFingerprint.version') }}</dt>
            <dd class="font-medium">{{ status.fingerprint.version }}</dd>
            <dt class="text-gray-500 dark:text-gray-400">{{ t('admin.accounts.xmClaudeFingerprint.minAllowed') }}</dt>
            <dd>{{ t('admin.accounts.xmClaudeFingerprint.minAllowedValue', { min: status.min_allowed_version || '-', lag: status.max_patch_lag }) }}</dd>
            <dt class="text-gray-500 dark:text-gray-400">{{ t('admin.accounts.xmClaudeFingerprint.entrypoint') }}</dt>
            <dd>{{ status.fingerprint.entrypoint }}</dd>
            <dt class="text-gray-500 dark:text-gray-400">{{ t('admin.accounts.xmClaudeFingerprint.userAgent') }}</dt>
            <dd class="break-all font-mono text-xs">{{ status.fingerprint.user_agent }}</dd>
            <dt class="text-gray-500 dark:text-gray-400">{{ t('admin.accounts.xmClaudeFingerprint.clientId') }}</dt>
            <dd class="break-all font-mono text-xs">{{ status.fingerprint.client_id }}</dd>
            <dt class="text-gray-500 dark:text-gray-400">{{ t('admin.accounts.xmClaudeFingerprint.sessionHeader') }}</dt>
            <dd>{{ status.fingerprint.session_header ? t('admin.accounts.xmClaudeFingerprint.yes') : t('admin.accounts.xmClaudeFingerprint.no') }}</dd>
            <dt class="text-gray-500 dark:text-gray-400">{{ t('admin.accounts.xmClaudeFingerprint.seededAt') }}</dt>
            <dd>{{ seededAtText }}</dd>
            <dt class="text-gray-500 dark:text-gray-400">{{ t('admin.accounts.xmClaudeFingerprint.seededIp') }}</dt>
            <dd>{{ status.fingerprint.seeded_ip || '-' }}</dd>
          </dl>
          <p class="mt-3 text-xs text-gray-500 dark:text-gray-400">{{ t('admin.accounts.xmClaudeFingerprint.headers') }}</p>
          <pre class="mt-1 overflow-x-auto rounded bg-gray-100 p-2 text-xs dark:bg-dark-700">{{ headersText }}</pre>
        </div>
      </template>
    </div>

    <template #footer>
      <div class="flex justify-end gap-3">
        <button type="button" class="btn btn-secondary" @click="emit('close')">{{ t('common.close') }}</button>
        <button
          v-if="status?.ready"
          type="button"
          class="btn btn-danger"
          :disabled="resetting"
          @click="showResetConfirm = true"
        >
          {{ t('admin.accounts.xmClaudeFingerprint.reset') }}
        </button>
      </div>
    </template>
  </BaseDialog>

  <ConfirmDialog
    :show="showResetConfirm"
    :title="t('admin.accounts.xmClaudeFingerprint.reset')"
    :message="t('admin.accounts.xmClaudeFingerprint.resetConfirm')"
    danger
    @confirm="handleReset"
    @cancel="showResetConfirm = false"
  />
  <ConfirmDialog
    :show="showUpgradeConfirm"
    :title="t('admin.accounts.xmClaudeFingerprint.upgrade', { version: status?.pending?.version || '' })"
    :message="t('admin.accounts.xmClaudeFingerprint.upgradeConfirm', {
      version: status?.pending?.version || '',
      min: status?.pending_min_allowed_version || ''
    })"
    @confirm="handleUpgrade"
    @cancel="showUpgradeConfirm = false"
  />
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useAppStore } from '@/stores/app'
import { useClipboard } from '@/composables/useClipboard'
import type { Account } from '@/types'
import BaseDialog from '@/components/common/BaseDialog.vue'
import ConfirmDialog from '@/components/common/ConfirmDialog.vue'
import { formatDateTime } from '@/utils/format'
import {
  getXMClaudeFingerprint,
  resetXMClaudeFingerprint,
  upgradeXMClaudeFingerprint,
  type XMClaudeFingerprintStatus
} from '@/api/admin/xmClaudeFingerprint'

const props = defineProps<{ show: boolean; account: Account | null }>()
const emit = defineEmits<{ close: [] }>()

const { t } = useI18n()
const appStore = useAppStore()
const { copyToClipboard } = useClipboard()

const loading = ref(false)
const resetting = ref(false)
const showResetConfirm = ref(false)
const upgrading = ref(false)
const showUpgradeConfirm = ref(false)
const status = ref<XMClaudeFingerprintStatus | null>(null)
let requestVersion = 0

const seededAtText = computed(() => {
  const ts = status.value?.fingerprint?.seeded_at
  return ts ? formatDateTime(new Date(ts * 1000)) : '-'
})

const headersText = computed(() => {
  const headers = status.value?.fingerprint?.headers || {}
  return Object.keys(headers)
    .sort()
    .map((key) => `${key}: ${headers[key]}`)
    .join('\n')
})

const load = async () => {
  if (!props.account) return
  const version = ++requestVersion
  loading.value = true
  try {
    const result = await getXMClaudeFingerprint(props.account.id)
    if (version === requestVersion) status.value = result
  } catch (error: any) {
    if (version === requestVersion) appStore.showError(error?.message || t('admin.accounts.xmClaudeFingerprint.loadFailed'))
  } finally {
    if (version === requestVersion) loading.value = false
  }
}

const handleReset = async () => {
  showResetConfirm.value = false
  if (!props.account) return
  resetting.value = true
  try {
    status.value = await resetXMClaudeFingerprint(props.account.id)
    appStore.showSuccess(t('admin.accounts.xmClaudeFingerprint.resetSuccess'))
  } catch (error: any) {
    appStore.showError(error?.message || t('admin.accounts.xmClaudeFingerprint.resetFailed'))
  } finally {
    resetting.value = false
  }
}

const handleUpgrade = async () => {
  showUpgradeConfirm.value = false
  if (!props.account) return
  upgrading.value = true
  try {
    status.value = await upgradeXMClaudeFingerprint(props.account.id)
    appStore.showSuccess(t('admin.accounts.xmClaudeFingerprint.upgradeSuccess'))
  } catch (error: any) {
    appStore.showError(error?.message || t('admin.accounts.xmClaudeFingerprint.upgradeFailed'))
  } finally {
    upgrading.value = false
  }
}

watch(
  () => [props.show, props.account?.id] as const,
  ([visible]) => {
    if (visible) {
      status.value = null
      void load()
    }
  },
  { immediate: true }
)
</script>
