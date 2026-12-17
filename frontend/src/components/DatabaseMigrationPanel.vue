<template>
  <a-card :bordered="false" size="small" class="db-migration">
    <template #title>
      {{ $t('ui.dbAdmin.migrationTitle') }}
    </template>

    <a-alert
      type="info"
      show-icon
      class="db-admin-block"
      :message="$t('ui.dbAdmin.migrationSnapshotNotice')"
    />
    <a-alert
      type="warning"
      show-icon
      class="db-admin-block db-migration-offline-note"
      :message="$t('ui.dbAdmin.migrationOfflineSwitchRequired')"
      :description="$t('ui.dbAdmin.migrationSourceStopUnmeasured')"
    />

    <a-form layout="vertical" class="db-migration-form">
      <a-row :gutter="[12, 0]">
        <a-col :xs="24" :md="12">
          <a-form-item :label="$t('ui.dbAdmin.migrationSource')">
            <a-radio-group v-model:value="sourceKind" class="db-migration-source">
              <a-radio value="snapshot">{{ $t('ui.dbAdmin.migrationSourceSnapshot') }}</a-radio>
              <a-radio value="backup">{{ $t('ui.dbAdmin.migrationSourceBackup') }}</a-radio>
              <a-radio value="upload">{{ $t('ui.dbAdmin.migrationSourceUpload') }}</a-radio>
            </a-radio-group>
          </a-form-item>
        </a-col>
        <a-col :xs="24" :md="12">
          <a-form-item :label="$t('ui.dbAdmin.migrationTarget')">
            <a-select
              v-model:value="targetKind"
              class="db-migration-target"
              :options="targetOptions"
            />
          </a-form-item>
        </a-col>
      </a-row>

      <a-form-item v-if="sourceKind === 'backup'" :label="$t('ui.dbAdmin.migrationBackupId')">
        <a-select
          v-model:value="backupId"
          class="db-migration-backup"
          :options="backupOptions"
          :placeholder="$t('ui.dbAdmin.migrationBackupPlaceholder')"
        />
      </a-form-item>

      <a-form-item v-if="sourceKind === 'upload'" :label="$t('ui.dbAdmin.migrationUploadLabel')">
        <input
          type="file"
          accept=".suibak"
          class="db-migration-upload"
          @change="onFileChange"
        >
        <div class="db-migration-hint">{{ $t('ui.dbAdmin.migrationUploadHint') }}</div>
      </a-form-item>

      <a-space wrap align="center" :size="12">
        <a-checkbox v-model:checked="includeHistory">
          {{ $t('ui.dbAdmin.migrationIncludeHistory') }}
        </a-checkbox>
        <a-button
          type="primary"
          class="db-migration-preflight"
          :loading="loading"
          :disabled="preflightDisabled"
          @click="preflight"
        >
          {{ $t('ui.dbAdmin.migrationPreflight') }}
        </a-button>
      </a-space>
    </a-form>

    <a-alert
      v-if="targetHint"
      type="warning"
      show-icon
      class="db-admin-block"
      :message="targetHint"
    />
    <a-alert
      v-if="error"
      type="error"
      show-icon
      class="db-admin-block db-migration-error"
      :message="error"
    />
    <a-alert
      v-if="successMessage"
      type="success"
      show-icon
      class="db-admin-block"
      :message="successMessage"
    />

    <template v-if="view">
      <a-divider orientation="left">
        {{ $t('ui.dbAdmin.migrationPreflightResult') }}
      </a-divider>
      <a-alert
        v-if="!view.valid"
        type="error"
        show-icon
        class="db-admin-block"
        :message="$t('ui.dbAdmin.migrationInvalid')"
      />

      <a-descriptions
        :column="{ xs: 1, sm: 2 }"
        size="small"
        bordered
        class="db-admin-block db-migration-preview"
      >
        <a-descriptions-item :label="$t('ui.dbAdmin.migrationSource')">
          {{ view.sourceKind }} / {{ view.sourceType }} / {{ view.sourceVersion }}
        </a-descriptions-item>
        <a-descriptions-item :label="$t('ui.dbAdmin.migrationTarget')">
          {{ view.targetType }} - {{ view.targetLabel }}
          <span v-if="view.targetId"> [{{ view.targetId }}]</span>
        </a-descriptions-item>
        <a-descriptions-item :label="$t('ui.dbAdmin.migrationSourceSize')">
          {{ formatBytes(view.sourceSizeBytes) }}
        </a-descriptions-item>
        <a-descriptions-item :label="$t('ui.dbAdmin.migrationEstimateTemp')">
          {{ formatBytes(view.estimatedTempBytes) }}
        </a-descriptions-item>
        <a-descriptions-item :label="$t('ui.dbAdmin.migrationSourceStopMeasured')">
          {{ view.sourceWriteStopMeasured ? $t('ui.dbAdmin.yes') : $t('ui.dbAdmin.no') }}
        </a-descriptions-item>
        <a-descriptions-item :label="$t('ui.dbAdmin.migrationOfflineSwitchRequired')">
          {{ view.offlineSwitchRequired ? $t('ui.dbAdmin.yes') : $t('ui.dbAdmin.no') }}
        </a-descriptions-item>
        <a-descriptions-item :label="$t('ui.dbAdmin.migrationOverwriteRisk')">
          {{ $t('ui.dbAdmin.migrationOverwriteSafe') }}
          <span v-if="view.targetExists || view.overwrite"> (targetExists={{ view.targetExists }}, overwrite={{ view.overwrite }})</span>
        </a-descriptions-item>
        <a-descriptions-item :label="$t('ui.dbAdmin.migrationExpires')">
          {{ view.expiresAt ? formatDateTime(view.expiresAt) : '-' }}
        </a-descriptions-item>
        <a-descriptions-item :label="$t('ui.dbAdmin.migrationIncludedTables')" :span="2">
          <div class="db-migration-tags">
            <span v-for="(rows, name) in view.tables" :key="name" class="db-migration-tag">
              {{ name }}: {{ rows }}
            </span>
          </div>
        </a-descriptions-item>
        <a-descriptions-item :label="$t('ui.dbAdmin.migrationExcludedTables')" :span="2">
          {{ view.excluded && view.excluded.length > 0 ? view.excluded.join(', ') : $t('ui.dbAdmin.migrationNone') }}
        </a-descriptions-item>
      </a-descriptions>

      <a-alert
        v-if="view.conflicts && view.conflicts.length > 0"
        type="warning"
        show-icon
        class="db-admin-block db-migration-conflicts"
        :message="$t('ui.dbAdmin.migrationConflicts')"
      >
        <template #description>
          <div
            v-for="(conflict, index) in view.conflicts"
            :key="index"
            class="db-migration-conflict"
          >
            [{{ conflict.severity }}] {{ conflict.kind }} {{ conflict.table }}
            <span v-if="conflict.objectId">#{{ conflict.objectId }}</span>
            <span v-if="conflict.count"> x{{ conflict.count }}</span>
            - {{ conflict.message }}
          </div>
        </template>
      </a-alert>
      <div v-else class="db-admin-block db-migration-no-conflicts">
        {{ $t('ui.dbAdmin.migrationNoConflicts') }}
      </div>

      <a-alert
        type="info"
        show-icon
        class="db-admin-block"
        :message="$t('ui.dbAdmin.migrationStopWrite')"
        :description="view.stopWriteImpact"
      />
      <a-alert
        type="info"
        show-icon
        class="db-admin-block"
        :message="$t('ui.dbAdmin.migrationSwitch')"
        :description="view.switchInstructions"
      />
      <a-alert
        type="info"
        show-icon
        class="db-admin-block"
        :message="$t('ui.dbAdmin.migrationRollback')"
        :description="view.rollbackInstructions"
      />

      <a-space wrap class="db-admin-block">
        <a-button
          type="primary"
          danger
          class="db-migration-confirm"
          :loading="loading"
          :disabled="!view.valid || loading"
          @click="confirm"
        >
          {{ $t('ui.dbAdmin.migrationConfirm') }}
        </a-button>
        <a-button
          class="db-migration-cancel"
          :disabled="loading"
          @click="cancel"
        >
          {{ $t('ui.dbAdmin.migrationCancel') }}
        </a-button>
      </a-space>
    </template>

    <template v-if="lastResult">
      <a-divider orientation="left">
        {{ $t('ui.dbAdmin.migrationResult') }}
      </a-divider>
      <a-alert
        :type="lastResult.status === 'success' ? 'success' : 'error'"
        show-icon
        class="db-admin-block db-migration-result"
        :message="lastResult.status === 'success' ? $t('ui.dbAdmin.migrationResultSuccess') : $t('ui.dbAdmin.migrationResultFailed')"
        :description="lastResult.error || ''"
      />
      <a-descriptions
        :column="{ xs: 1, sm: 2 }"
        size="small"
        bordered
        class="db-admin-block db-migration-result-detail"
      >
        <a-descriptions-item :label="$t('ui.dbAdmin.migrationSource')">
          {{ lastResult.sourceKind }} / {{ lastResult.sourceType }} / {{ lastResult.sourceVersion }}
        </a-descriptions-item>
        <a-descriptions-item :label="$t('ui.dbAdmin.migrationTarget')">
          {{ lastResult.targetType }} - {{ lastResult.targetLabel }}
          <span v-if="lastResult.targetId"> [{{ lastResult.targetId }}]</span>
        </a-descriptions-item>
        <a-descriptions-item :label="$t('ui.dbAdmin.migrationVerified')">
          <a-tag :color="lastResult.verified ? 'success' : 'error'">
            {{ lastResult.verified ? $t('ui.dbAdmin.yes') : $t('ui.dbAdmin.no') }}
          </a-tag>
        </a-descriptions-item>
        <a-descriptions-item :label="$t('ui.dbAdmin.migrationDuration')">
          {{ lastResult.totalDurationMs }} ms
        </a-descriptions-item>
        <a-descriptions-item :label="$t('ui.dbAdmin.migrationTargetSwitchDuration')">
          {{ lastResult.targetSwitchDurationMs }} ms
        </a-descriptions-item>
        <a-descriptions-item :label="$t('ui.dbAdmin.migrationSourceStopMeasured')">
          {{ lastResult.sourceWriteStopMeasured ? $t('ui.dbAdmin.yes') : $t('ui.dbAdmin.no') }}
        </a-descriptions-item>
        <a-descriptions-item :label="$t('ui.dbAdmin.migrationOfflineSwitchRequired')">
          {{ lastResult.offlineSwitchRequired ? $t('ui.dbAdmin.yes') : $t('ui.dbAdmin.no') }}
        </a-descriptions-item>
        <a-descriptions-item :label="$t('ui.dbAdmin.migrationPeakMemory')">
          {{ formatBytes(lastResult.peakMemoryBytes) }}
        </a-descriptions-item>
        <a-descriptions-item :label="$t('ui.dbAdmin.migrationTempDisk')">
          {{ formatBytes(lastResult.tempDiskBytes) }}
        </a-descriptions-item>
        <a-descriptions-item :label="$t('ui.dbAdmin.migrationExcludedTables')">
          {{ lastResult.excluded && lastResult.excluded.length > 0 ? lastResult.excluded.join(', ') : $t('ui.dbAdmin.migrationNone') }}
        </a-descriptions-item>
        <a-descriptions-item
          v-if="lastResult.verification && lastResult.verification.length > 0"
          :label="$t('ui.dbAdmin.migrationVerification')"
          :span="2"
        >
          {{ lastResult.verification.join(', ') }}
        </a-descriptions-item>
      </a-descriptions>
      <a-alert
        v-if="lastResult.targetMayHaveChanged"
        type="error"
        show-icon
        class="db-admin-block db-migration-may-have-changed"
        :message="$t('ui.dbAdmin.migrationTargetMayHaveChanged')"
        :description="$t('ui.dbAdmin.migrationTargetMayHaveChangedHint')"
      />
      <a-alert
        type="info"
        show-icon
        class="db-admin-block"
        :message="$t('ui.dbAdmin.migrationSwitch')"
        :description="lastResult.switchInstructions"
      />
      <a-alert
        type="info"
        show-icon
        class="db-admin-block"
        :message="$t('ui.dbAdmin.migrationRollback')"
        :description="lastResult.rollbackInstructions"
      />
    </template>
  </a-card>
</template>

<script lang="ts" setup>
import { computed, h, ref } from 'vue'
import { Modal } from 'ant-design-vue'
import { i18n } from '@/locales'
import HttpUtils from '@/plugins/httputil'
import { formatDateTime } from '@/utils/formatDate'
import {
  buildMigrationConfirmText,
  formBoolean,
  formatBytes,
  isMigrationBusyResponse,
  isOldChangesExcludedMigrationError,
  type DatabaseAdminStatus,
  type MigrationPreflightView,
  type MigrationResultView,
  type MigrationTargetCapability,
} from '@/utils/databaseAdmin'

const t = (key: string) => i18n.global.t(key)
const props = defineProps<{ status: DatabaseAdminStatus }>()
const emit = defineEmits<{ (e: 'refresh'): void }>()

const sourceKind = ref<'snapshot' | 'backup' | 'upload'>('snapshot')
const backupId = ref('')
const targetKind = ref<'sqlite' | 'postgres'>('sqlite')
const includeHistory = ref(false)
const uploadFile = ref<File | null>(null)
const loading = ref(false)
const error = ref('')
const successMessage = ref('')
const view = ref<MigrationPreflightView | null>(null)
const result = ref<MigrationResultView | null>(null)

const backupOptions = computed(() => (props.status.backups || []).map(b => ({
  label: `${b.id} (${b.kind})`,
  value: b.id,
})))

const targetCapabilities = computed<MigrationTargetCapability[]>(() => {
  const caps = props.status.restore?.migrationTargets
  if (Array.isArray(caps) && caps.length > 0) return caps
  return [
    { type: 'sqlite', available: true },
    { type: 'postgres', available: false, hint: t('ui.dbAdmin.migrationPostgresMissingHint') },
  ]
})

const targetOptions = computed(() => targetCapabilities.value.map(cap => ({
  label: cap.type === 'postgres' ? t('ui.dbAdmin.migrationTargetPostgres') : t('ui.dbAdmin.migrationTargetSqlite'),
  value: cap.type,
  disabled: !cap.available,
})))

const targetHint = computed(() => {
  const cap = targetCapabilities.value.find(item => item.type === targetKind.value)
  if (!cap) return ''
  if (!cap.available) return cap.hint || t('ui.dbAdmin.migrationPostgresMissingHint')
  return cap.type === 'postgres' ? (cap.hint || '') : ''
})

const preflightDisabled = computed(() => {
  if (loading.value) return true
  if (sourceKind.value === 'backup' && !backupId.value) return true
  if (sourceKind.value === 'upload' && !uploadFile.value) return true
  const cap = targetCapabilities.value.find(item => item.type === targetKind.value)
  return Boolean(cap && !cap.available)
})

const lastResult = computed<MigrationResultView | null>(() => {
  if (result.value) return result.value
  return props.status.lastMigration || null
})

function onFileChange(event: Event) {
  const file = (event.target as HTMLInputElement).files?.[0]
  uploadFile.value = file || null
}

async function preflight() {
  if (preflightDisabled.value) return
  error.value = ''
  successMessage.value = ''
  loading.value = true
  try {
    let msg
    if (sourceKind.value === 'upload' && uploadFile.value) {
      const formData = new FormData()
      formData.append('sourceKind', 'upload')
      formData.append('targetKind', targetKind.value)
      formData.append('includeHistory', formBoolean(includeHistory.value))
      formData.append('sourceUpload', uploadFile.value)
      msg = await HttpUtils.post<MigrationPreflightView>('api/databaseMigrationPreflight', formData as unknown as object, {
        headers: { 'Content-Type': 'multipart/form-data' },
      })
    } else {
      msg = await HttpUtils.post<MigrationPreflightView>('api/databaseMigrationPreflight', {
        sourceKind: sourceKind.value,
        backupId: backupId.value,
        targetKind: targetKind.value,
        includeHistory: formBoolean(includeHistory.value),
      })
    }
    if (!msg || !msg.success) {
      const raw = msg?.msg || ''
      error.value = isOldChangesExcludedMigrationError(raw)
        ? t('ui.dbAdmin.migrationOldBackupReexport')
        : (raw || t('ui.dbAdmin.migrationPreflightFailed'))
      return
    }
    const obj = msg.obj as unknown
    if (!obj || typeof obj !== 'object' || Array.isArray(obj)) {
      error.value = t('ui.dbAdmin.migrationPreflightFailed')
      return
    }
    view.value = obj as MigrationPreflightView
  } finally {
    loading.value = false
  }
}

async function executeConfirm() {
  const current = view.value
  if (!current || !current.valid || !current.migrationId) return
  error.value = ''
  successMessage.value = ''
  loading.value = true
  try {
    const msg = await HttpUtils.post<MigrationResultView>('api/databaseMigrationConfirm', {
      migrationId: current.migrationId,
    })
    if (!msg || !msg.success) {
      const obj = msg?.obj as unknown
      if (isMigrationBusyResponse(obj)) {
        // Structured busy response from the server: keep the current preview
        // for retry without parsing any human-readable error text.
        error.value = t('ui.dbAdmin.migrationBusy')
        return
      }
      if (obj && typeof obj === 'object' && !Array.isArray(obj)) {
        result.value = obj as MigrationResultView
        error.value = ''
      } else {
        error.value = msg?.msg || t('ui.dbAdmin.migrationFailed')
      }
      view.value = null
      return
    }
    const obj = msg.obj as unknown
    if (obj && typeof obj === 'object' && !Array.isArray(obj)) {
      result.value = obj as MigrationResultView
    }
    view.value = null
    successMessage.value = t('ui.dbAdmin.migrationSuccess')
    emit('refresh')
  } finally {
    loading.value = false
  }
}

function confirm() {
  const current = view.value
  if (!current || !current.valid || !current.migrationId) return
  Modal.confirm({
    title: t('ui.dbAdmin.migrationConfirmTitle'),
    content: h('pre', { style: 'white-space: pre-wrap; max-height: 320px; overflow: auto;' }, buildMigrationConfirmText(current)),
    okText: t('ui.dbAdmin.migrationConfirmAction'),
    cancelText: t('no'),
    okType: 'danger',
    onOk: async () => { await executeConfirm() },
  })
}

async function cancel() {
  const current = view.value
  if (!current || !current.migrationId) return
  error.value = ''
  loading.value = true
  try {
    const msg = await HttpUtils.post('api/databaseMigrationCancel', { migrationId: current.migrationId })
    if (!msg || !msg.success) {
      error.value = msg?.msg || t('ui.dbAdmin.migrationFailed')
      return
    }
    view.value = null
    successMessage.value = t('ui.dbAdmin.migrationCancelled')
    emit('refresh')
  } finally {
    loading.value = false
  }
}
</script>

<style scoped>
.db-migration-hint {
  margin-top: 4px;
  color: rgba(0, 0, 0, 0.55);
  font-size: 12px;
}

.db-migration-tags {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}

.db-migration-tag {
  padding: 1px 6px;
  border: 1px solid #d9d9d9;
  border-radius: 3px;
  font-size: 12px;
}

.db-migration-conflict {
  white-space: pre-wrap;
  word-break: break-word;
}

.db-migration-no-conflicts {
  font-size: 13px;
  color: #389e0d;
}
</style>
