<template>
  <div class="hub-link-panel">
    <a-alert
      v-if="status.envControlled"
      type="info"
      show-icon
      :message="$t('hubLink.envControlledHint', { source: sourceLabel })"
      style="margin-bottom: 16px;"
    />

    <div class="status-bar">
      <a-space
        wrap
        :size="10"
      >
        <a-tag :color="connTagColor">
          {{ connLabel }}
        </a-tag>
        <a-tag color="default">
          {{ $t('hubLink.source') }}: {{ sourceLabel }}
        </a-tag>
        <a-typography-text
          v-if="status.connected && status.connectedAt"
          type="secondary"
          class="tabular"
        >
          {{ $t('hubLink.connectedSince') }}: {{ formatTime(status.connectedAt) }}
        </a-typography-text>
      </a-space>
      <a-button
        size="small"
        :loading="loading"
        @click="fetchStatus"
      >
        {{ $t('nodes.refresh') }}
      </a-button>
    </div>

    <a-alert
      v-if="status.lastError && !status.connected"
      type="error"
      show-icon
      :message="status.lastError"
      style="margin-bottom: 16px;"
    />

    <a-form
      layout="vertical"
      class="hub-form"
    >
      <a-form-item>
        <a-switch v-model:checked="form.enabled" />
        <span style="margin-left: 8px;">{{ $t('hubLink.enableSwitch') }}</span>
      </a-form-item>

      <a-form-item :label="$t('hubLink.hubUrl')">
        <a-input
          v-model:value="form.hubUrl"
          placeholder="https://hub.example.com:2095/app"
        />
      </a-form-item>

      <a-row :gutter="12">
        <a-col
          :xs="24"
          :md="12"
        >
          <a-form-item :label="$t('hubLink.nodeKey')">
            <a-input
              v-model:value="form.nodeKey"
              placeholder="nd_xxxxxxxxxxxxxxxx"
            />
          </a-form-item>
        </a-col>
        <a-col
          :xs="24"
          :md="12"
        >
          <a-form-item :label="$t('hubLink.secret')">
            <a-input-password
              v-model:value="form.secret"
              :placeholder="status.hasSecret ? $t('hubLink.keepSecretHint') : $t('hubLink.secretPlaceholder')"
            />
          </a-form-item>
        </a-col>
      </a-row>

      <a-form-item>
        <a-checkbox v-model:checked="form.insecure">
          {{ $t('hubLink.insecureTls') }}
        </a-checkbox>
      </a-form-item>

      <a-form-item>
        <a-space>
          <a-button
            type="primary"
            :loading="saving"
            @click="saveAndConnect"
          >
            {{ $t('hubLink.saveAndConnect') }}
          </a-button>
        </a-space>
      </a-form-item>
    </a-form>
  </div>
</template>

<script lang="ts" setup>
import { computed, onMounted, reactive, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { push } from 'notivue'
import HttpUtils from '@/plugins/httputil'
import type { HubLinkStatus } from '@/types/nodes'

const { t } = useI18n()

const loading = ref(false)
const saving = ref(false)
const status = reactive<HubLinkStatus>({
  source: 'none',
  envControlled: false,
  enabled: false,
  hubUrl: '',
  nodeKey: '',
  hasSecret: false,
  insecure: false,
  connected: false,
  connectedAt: 0,
  lastError: '',
})

const form = reactive({
  enabled: false,
  hubUrl: '',
  nodeKey: '',
  secret: '',
  insecure: false,
})

const sourceLabel = computed(() => {
  if (status.source === 'env') return t('hubLink.srcEnv')
  if (status.source === 'file') return t('hubLink.srcFile')
  if (status.source === 'db') return t('hubLink.srcDb')
  return t('hubLink.srcNone')
})

const connTagColor = computed(() => {
  if (status.connected) return 'success'
  if (status.enabled || status.envControlled) return 'warning'
  return 'default'
})

const connLabel = computed(() => {
  if (status.connected) return t('hubLink.connected')
  if (status.enabled || status.envControlled) return t('hubLink.disconnected')
  return t('hubLink.disabled')
})

const formatTime = (unixSec: number): string => {
  if (!unixSec) return ''
  return new Date(unixSec * 1000).toLocaleString()
}

const applyStatus = (s: HubLinkStatus, syncForm = true) => {
  Object.assign(status, s)
  if (syncForm) {
    form.enabled = s.enabled
    form.hubUrl = s.hubUrl
    form.nodeKey = s.nodeKey
    form.insecure = s.insecure
    form.secret = ''
  }
}

const fetchStatus = async (syncForm = true) => {
  loading.value = true
  try {
    const msg = await HttpUtils.get<HubLinkStatus>('api/hubLink')
    if (msg.success && msg.obj) {
      applyStatus(msg.obj, syncForm)
    }
  } finally {
    loading.value = false
  }
}

const saveAndConnect = async () => {
  saving.value = true
  try {
    const msg = await HttpUtils.post<HubLinkStatus>('api/hubLink', {
      enabled: form.enabled,
      hubUrl: form.hubUrl.trim(),
      nodeKey: form.nodeKey.trim(),
      secret: form.secret.trim(),
      insecure: form.insecure,
    }, {
      headers: { 'Content-Type': 'application/json' },
    }, true)
    if (msg.success && msg.obj) {
      applyStatus(msg.obj, true)
      if (msg.obj.overriddenByEnv) {
        push.warning({ message: t('hubLink.savedOverridden') })
      } else {
        push.success({ message: t('hubLink.saved') })
      }
      setTimeout(() => void fetchStatus(false), 1500)
    } else {
      push.error({ message: msg.msg || t('failed') })
    }
  } finally {
    saving.value = false
  }
}

onMounted(() => {
  void fetchStatus(true)
})
</script>

<style scoped>
.hub-link-panel {
  max-width: 720px;
  padding-top: 4px;
}

.status-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
  margin-bottom: 16px;
}

.tabular {
  font-variant-numeric: tabular-nums;
}
</style>
