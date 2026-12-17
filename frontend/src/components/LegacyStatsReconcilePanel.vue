<template>
  <div class="rejected-traffic">
    <div class="rejected-traffic-toolbar">
      <h3 class="rejected-traffic-title">{{ $t('ui.rejectedTraffic.title') }}</h3>
      <button
        type="button"
        class="rejected-traffic-refresh"
        :disabled="loading"
        @click="load"
      >
        {{ $t('ui.rejectedTraffic.refresh') }}
      </button>
    </div>

    <p class="rejected-traffic-hint">{{ $t('ui.rejectedTraffic.hint') }}</p>

    <div v-if="error" class="rejected-traffic-error" role="alert">{{ error }}</div>
    <div v-if="success" class="rejected-traffic-success">{{ success }}</div>

    <div v-if="data" class="rejected-traffic-summary">
      <span class="rejected-traffic-pending">{{ $t('ui.rejectedTraffic.pendingCount', { count: data.pendingCount }) }}</span>
      <span v-if="data.blocked" class="rejected-traffic-blocked">{{ $t('ui.rejectedTraffic.recoveryBlocked') }}</span>
      <span v-else class="rejected-traffic-clear">{{ $t('ui.rejectedTraffic.recoveryClear') }}</span>
    </div>

    <div v-if="data && data.records.length === 0" class="rejected-traffic-empty">
      {{ $t('ui.rejectedTraffic.empty') }}
    </div>

    <ul v-if="data && data.records.length > 0" class="rejected-traffic-list">
      <li
        v-for="record in data.records"
        :key="record.id"
        class="rejected-traffic-record"
        :class="'status-' + record.status"
      >
        <label class="rejected-traffic-select-label">
          <input
            v-model="selectedId"
            type="radio"
            name="rejected-traffic-record"
            class="rejected-traffic-select"
            :value="record.id"
            :disabled="record.status !== 'pending'"
          >
          <span class="rejected-traffic-id">{{ record.id }}</span>
        </label>
        <div class="rejected-traffic-meta">
          <span class="rejected-traffic-status">{{ statusText(record.status) }}</span>
          <span class="rejected-traffic-time">{{ formatTime(record.capturedAt) }}</span>
          <span class="rejected-traffic-reason">{{ record.reason }}</span>
          <span class="rejected-traffic-target">{{ $t('ui.rejectedTraffic.target') }}: {{ record.targetHint }}</span>
          <span class="rejected-traffic-usage">{{ $t('ui.rejectedTraffic.usage') }}: {{ record.usage.up }} / {{ record.usage.down }}</span>
        </div>
        <ul class="rejected-traffic-attributions">
          <li v-for="(item, index) in record.attributions" :key="index">
            <span v-if="item.clientId" class="rejected-traffic-client-id">#{{ item.clientId }}</span>
            <span class="rejected-traffic-masked-name">{{ item.nameMasked || '*' }}</span>
            <span v-if="item.inboundMasked" class="rejected-traffic-inbound">{{ item.inboundMasked }}</span>
            <span class="rejected-traffic-attr-usage">{{ item.up }} / {{ item.down }}</span>
          </li>
        </ul>
        <div v-if="record.truncated" class="rejected-traffic-truncated">
          {{ $t('ui.rejectedTraffic.truncated', { count: record.attributionCount }) }}
        </div>
      </li>
    </ul>

    <div v-if="selectedRecord" class="rejected-traffic-confirm">
      <label class="rejected-traffic-check-label">
        <input
          v-model="manualVerified"
          type="checkbox"
          class="rejected-traffic-manual-confirm"
        >
        <span>{{ $t('ui.rejectedTraffic.manualConfirm') }}</span>
      </label>
      <button
        type="button"
        class="rejected-traffic-confirm-button"
        :disabled="!canConfirm"
        @click="confirmRecord"
      >
        {{ $t('ui.rejectedTraffic.confirm') }}
      </button>
    </div>
  </div>
</template>

<script lang="ts" setup>
import { computed, onMounted, ref } from 'vue'
import HttpUtils from '@/plugins/httputil'
import { i18n } from '@/locales'

interface RejectedTrafficAttribution {
  kind: string
  clientId?: number
  nameMasked?: string
  inboundMasked?: string
  origin?: string
  up: number
  down: number
}

interface RejectedTrafficRecord {
  id: string
  capturedAt: string
  reason: string
  targetHint: string
  targetMatches: boolean
  generation: number
  persisted: boolean
  status: string
  enableTraffic: boolean
  bucketSeconds: number
  acknowledgedAt?: string
  acknowledgedBy?: string
  usage: { up: number; down: number }
  attributions: RejectedTrafficAttribution[]
  attributionCount: number
  truncated: boolean
}

interface RejectedTrafficList {
  records: RejectedTrafficRecord[]
  pendingCount: number
  blocked: boolean
  targetHint: string
}

const loading = ref(false)
const error = ref('')
const success = ref('')
const data = ref<RejectedTrafficList | null>(null)
const selectedId = ref('')
const manualVerified = ref(false)

const selectedRecord = computed(() => {
  if (!data.value || !selectedId.value) return null
  const record = data.value.records.find(item => item.id === selectedId.value)
  return record && record.status === 'pending' ? record : null
})

const canConfirm = computed(() => Boolean(selectedRecord.value && manualVerified.value && !loading.value))

const statusText = (status: string) => {
  switch (status) {
    case 'pending': return i18n.global.t('ui.rejectedTraffic.statusPending')
    case 'acknowledged': return i18n.global.t('ui.rejectedTraffic.statusAcknowledged')
    case 'unwritten': return i18n.global.t('ui.rejectedTraffic.statusUnwritten')
    default: return i18n.global.t('ui.rejectedTraffic.statusUnresolved')
  }
}

const formatTime = (value: string) => {
  const date = new Date(value)
  return Number.isNaN(date.getTime()) ? value : date.toLocaleString()
}

const load = async () => {
  loading.value = true
  error.value = ''
  const msg = await HttpUtils.get<RejectedTrafficList>('api/rejectedTraffic')
  if (msg.success && msg.obj) {
    data.value = msg.obj
    if (!msg.obj.records.some(item => item.id === selectedId.value && item.status === 'pending')) {
      selectedId.value = ''
      manualVerified.value = false
    }
  } else {
    error.value = msg.msg || i18n.global.t('ui.rejectedTraffic.loadError')
  }
  loading.value = false
}

const confirmRecord = async () => {
  const record = selectedRecord.value
  if (!record || !manualVerified.value) return
  loading.value = true
  error.value = ''
  success.value = ''
  const msg = await HttpUtils.post<{ pendingCount: number }>('api/reconcileRejectedTraffic', {
    recordId: record.id,
    confirmed: true,
    confirmation: 'manually-verified',
  })
  if (msg.success) {
    success.value = i18n.global.t('ui.rejectedTraffic.confirmSuccess')
    selectedId.value = ''
    manualVerified.value = false
    await load()
  } else {
    error.value = msg.msg || i18n.global.t('ui.rejectedTraffic.confirmError')
  }
  loading.value = false
}

onMounted(load)
</script>

<style scoped>
.rejected-traffic-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  margin-bottom: 8px;
}

.rejected-traffic-title {
  margin: 0;
  font-size: 16px;
  font-weight: 600;
}

.rejected-traffic-hint {
  margin: 0 0 12px;
  opacity: 0.8;
}

.rejected-traffic-summary {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
  margin-bottom: 12px;
}

.rejected-traffic-blocked {
  color: #d4380d;
}

.rejected-traffic-clear {
  color: #389e0d;
}

.rejected-traffic-error {
  color: #cf1322;
  margin-bottom: 8px;
}

.rejected-traffic-success {
  color: #389e0d;
  margin-bottom: 8px;
}

.rejected-traffic-list {
  list-style: none;
  margin: 0;
  padding: 0;
}

.rejected-traffic-record {
  border: 1px solid rgba(128, 128, 128, 0.2);
  border-radius: 6px;
  padding: 10px 12px;
  margin-bottom: 10px;
}

.rejected-traffic-meta {
  display: flex;
  flex-wrap: wrap;
  gap: 10px;
  margin: 6px 0;
}

.rejected-traffic-attributions {
  margin: 4px 0 0;
  padding-left: 18px;
}

.rejected-traffic-attributions li {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.rejected-traffic-confirm {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 12px;
  margin-top: 12px;
}

.rejected-traffic-confirm-button {
  padding: 4px 12px;
  cursor: pointer;
}

.rejected-traffic-confirm-button:disabled {
  cursor: not-allowed;
  opacity: 0.5;
}
</style>
