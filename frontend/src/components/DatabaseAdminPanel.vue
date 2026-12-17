<template>
  <div class="db-admin">
    <a-alert
      v-if="loadError"
      type="error"
      show-icon
      :message="loadError"
      class="db-admin-block"
    />

    <a-spin :spinning="loading">
      <template v-if="status">
        <a-alert
          v-if="storedMismatch"
          type="warning"
          show-icon
          class="db-admin-block"
          :message="$t('ui.dbAdmin.schemaMismatch', { stored: status.engine.storedSchemaVersion, current: status.engine.schemaVersion })"
        />

        <div class="db-admin-summary">
          <div class="db-admin-summary-item">
            <span class="db-admin-summary-label">{{ $t('ui.dbAdmin.engine') }}</span>
            <span class="db-admin-summary-value">
              {{ status.engine.type }}
              <a-tag :color="status.engine.connected ? 'success' : 'error'">
                {{ status.engine.connected ? $t('ui.dbAdmin.connected') : $t('ui.dbAdmin.disconnected') }}
              </a-tag>
            </span>
            <span v-if="status.engine.databaseName" class="db-admin-summary-sub">{{ status.engine.databaseName }}</span>
            <div v-if="status.engine.connectionError" class="db-admin-error-text">
              {{ status.engine.connectionError }}
            </div>
          </div>
          <div class="db-admin-summary-item">
            <span class="db-admin-summary-label">{{ $t('ui.dbAdmin.databaseSize') }}</span>
            <span class="db-admin-summary-value">{{ formatBytes(status.capacity.databaseBytes) }}</span>
          </div>
          <div class="db-admin-summary-item">
            <span class="db-admin-summary-label">{{ $t('ui.dbAdmin.lastBackup') }}</span>
            <span class="db-admin-summary-value">
              {{ status.lastBackup.at ? formatDateTime(status.lastBackup.at) : $t('ui.never') }}
              <a-tag :color="statusColor(status.lastBackup.status)">
                {{ statusLabel(status.lastBackup.status) }}
              </a-tag>
            </span>
            <span v-if="status.lastBackup.sizeBytes" class="db-admin-summary-sub">
              {{ $t('ui.dbAdmin.size') }}: {{ formatBytes(status.lastBackup.sizeBytes) }}
            </span>
            <a-button
              v-if="status.lastBackup.fileId && managedBackupDownloadUrl(status.lastBackup.fileId)"
              size="small"
              type="link"
              class="db-admin-download-last"
              @click="downloadBackup(status.lastBackup.fileId)"
            >
              {{ $t('ui.dbAdmin.download') }}
            </a-button>
          </div>
        </div>

        <a-alert
          v-if="status.lastBackup.error"
          type="error"
          show-icon
          class="db-admin-block"
          :message="`${$t('ui.dbAdmin.error')}: ${status.lastBackup.error}`"
        />
        <a-alert
          v-if="status.lastBackup.warning"
          type="warning"
          show-icon
          class="db-admin-block"
          :message="`${$t('ui.dbAdmin.warning')}: ${status.lastBackup.warning}`"
        />

        <div class="db-admin-actions">
          <a-space wrap :size="[8, 8]">
            <a-button
              type="primary"
              class="db-admin-download-local"
              @click="downloadLocal"
            >
              <template #icon>
                <AppIcon name="download" />
              </template>
              {{ $t('ui.dbAdmin.downloadLocal') }}
            </a-button>
            <a-button
              type="primary"
              class="db-admin-backup-now"
              :loading="backupBusy"
              :disabled="backupBusy"
              @click="backupNow"
            >
              {{ $t('ui.dbAdmin.backupToServer') }}
            </a-button>
            <a-button class="db-admin-restore" @click="restore">
              <template #icon>
                <AppIcon name="upload" />
              </template>
              {{ $t('ui.dbAdmin.uploadRestore') }}
            </a-button>
            <a-button @click="downloadConfig">
              {{ $t('main.backup.sbConfig') }}
            </a-button>
          </a-space>

          <div class="db-admin-options">
            <span class="db-admin-options-label">{{ $t('ui.excludeLabel') }}</span>
            <a-checkbox-group v-model:value="exclude">
              <a-space wrap>
                <a-checkbox value="stats">
                  {{ $t('main.backup.exclStats') }}
                </a-checkbox>
                <a-checkbox value="changes">
                  {{ $t('main.backup.exclChanges') }}
                </a-checkbox>
              </a-space>
            </a-checkbox-group>
            <a-checkbox v-model:checked="includeHistory" class="db-admin-include-history">
              {{ $t('ui.dbAdmin.includeHistory') }}
            </a-checkbox>
          </div>
          <a-alert
            v-if="exclude.includes('changes')"
            type="warning"
            show-icon
            class="db-admin-block db-admin-changes-warning"
            :message="$t('ui.dbAdmin.changesSameDbOnly')"
          />
        </div>

        <a-alert
          v-if="actionSuccess"
          type="success"
          show-icon
          :message="actionSuccess"
          class="db-admin-block"
        />
        <a-alert
          v-if="actionError"
          type="error"
          show-icon
          :message="actionError"
          class="db-admin-block"
        />
        <a-alert
          type="info"
          show-icon
          class="db-admin-block db-admin-restore-scope"
          :message="$t('ui.dbAdmin.sameDbRestoreHint')"
        />
        <a-alert
          type="info"
          show-icon
          class="db-admin-block"
          :message="$t('ui.dbAdmin.restoreHint')"
        />

        <a-collapse class="db-admin-more">
          <a-collapse-panel key="schedule" :header="$t('ui.dbAdmin.scheduledSection')">
            <a-form layout="vertical" class="db-admin-schedule">
              <a-row :gutter="[12, 0]">
                <a-col :xs="24" :sm="12" :md="6">
                  <a-form-item :label="$t('ui.dbAdmin.enabled')">
                    <a-switch v-model:checked="schedule.enabled" />
                  </a-form-item>
                </a-col>
                <a-col :xs="24" :sm="12" :md="6">
                  <a-form-item :label="$t('ui.dbAdmin.time')">
                    <a-input v-model:value="schedule.time" placeholder="03:00" class="db-admin-time" />
                  </a-form-item>
                </a-col>
                <a-col :xs="24" :sm="12" :md="6">
                  <a-form-item :label="$t('ui.dbAdmin.timezone')">
                    <a-input v-model:value="schedule.timezone" placeholder="Asia/Shanghai" class="db-admin-timezone" />
                  </a-form-item>
                </a-col>
                <a-col :xs="24" :sm="12" :md="6">
                  <a-form-item :label="$t('ui.dbAdmin.retention')">
                    <a-input-number
                      v-model:value="schedule.retention"
                      :min="1"
                      :max="100"
                      class="db-admin-retention"
                    />
                  </a-form-item>
                </a-col>
              </a-row>
              <a-space wrap align="center">
                <a-checkbox v-model:checked="schedule.includeHistory">
                  {{ $t('ui.dbAdmin.includeHistory') }}
                </a-checkbox>
                <a-button
                  type="primary"
                  class="db-admin-save-schedule"
                  :loading="scheduleBusy"
                  :disabled="scheduleBusy"
                  @click="saveSchedule"
                >
                  {{ $t('ui.dbAdmin.saveSchedule') }}
                </a-button>
              </a-space>
            </a-form>
            <a-alert
              v-if="scheduleError"
              type="error"
              show-icon
              class="db-admin-block"
              :message="scheduleError"
            />
            <a-alert
              v-if="scheduleSaved"
              type="success"
              show-icon
              class="db-admin-block"
              :message="$t('ui.dbAdmin.scheduleSaved')"
            />

            <a-descriptions
              :column="{ xs: 1, sm: 2, md: 2 }"
              size="small"
              bordered
              class="db-admin-block db-admin-schedule-status"
            >
              <a-descriptions-item :label="$t('ui.dbAdmin.nextRun')">
                {{ status.scheduled.nextRunAt ? formatScheduleTime(status.scheduled.nextRunAt, status.scheduled.timezone) : $t('ui.dbAdmin.disabled') }}
              </a-descriptions-item>
              <a-descriptions-item :label="$t('ui.dbAdmin.lastRun')">
                {{ status.scheduled.lastRunAt ? formatDateTime(status.scheduled.lastRunAt) : $t('ui.never') }}
                <a-tag :color="statusColor(status.scheduled.lastStatus)">
                  {{ statusLabel(status.scheduled.lastStatus) }}
                </a-tag>
              </a-descriptions-item>
              <a-descriptions-item :label="$t('ui.dbAdmin.lastSuccess')">
                {{ status.scheduled.lastSuccessAt ? formatDateTime(status.scheduled.lastSuccessAt) : $t('ui.never') }}
                <span v-if="status.scheduled.lastSuccessFileId"> ({{ status.scheduled.lastSuccessFileId }})</span>
              </a-descriptions-item>
              <a-descriptions-item v-if="status.scheduled.lastError" :label="$t('ui.dbAdmin.lastError')" :span="2">
                <span class="db-admin-error-text">{{ status.scheduled.lastError }}</span>
              </a-descriptions-item>
            </a-descriptions>
          </a-collapse-panel>

          <a-collapse-panel key="details" :header="$t('ui.dbAdmin.detailsSection')">
            <a-descriptions
              :column="{ xs: 1, sm: 2, md: 2 }"
              size="small"
              bordered
              class="db-admin-engine"
            >
              <a-descriptions-item :label="$t('ui.dbAdmin.databaseName')">
                {{ status.engine.databaseName || '-' }}
              </a-descriptions-item>
              <a-descriptions-item :label="$t('ui.dbAdmin.serverVersion')">
                {{ status.engine.serverVersion || '-' }}
              </a-descriptions-item>
              <a-descriptions-item :label="$t('ui.dbAdmin.schemaVersion')">
                {{ status.engine.schemaVersion || '-' }}
              </a-descriptions-item>
              <a-descriptions-item :label="$t('ui.dbAdmin.storedSchemaVersion')">
                {{ status.engine.storedSchemaVersion || '-' }}
              </a-descriptions-item>
              <a-descriptions-item :label="$t('ui.dbAdmin.capacity')">
                <div class="db-admin-kv">
                  <span>{{ $t('ui.dbAdmin.diskUsage') }}: {{ formatBytes(status.capacity.diskBytes) }}</span>
                  <span>{{ $t('ui.dbAdmin.managedBackupUsage') }}: {{ formatBytes(status.capacity.managedBackupBytes) }} ({{ status.capacity.managedBackupCount }})</span>
                </div>
              </a-descriptions-item>
              <a-descriptions-item :label="$t('ui.dbAdmin.counts')">
                <div class="db-admin-kv">
                  <span>{{ $t('ui.dbAdmin.clients') }}: {{ status.capacity.clients }}</span>
                  <span>{{ $t('ui.dbAdmin.panelUsers') }}: {{ status.capacity.panelUsers }}</span>
                  <span>{{ $t('ui.dbAdmin.statsRows') }}: {{ status.capacity.statsRows }}</span>
                </div>
              </a-descriptions-item>
            </a-descriptions>
          </a-collapse-panel>

          <a-collapse-panel key="migration" :header="$t('ui.dbAdmin.crossMigration')">
            <div class="db-admin-migration">
              <DatabaseMigrationPanel
                v-if="status.restore.crossDatabaseMigration"
                :status="status"
                @refresh="load(false)"
              />
              <a-alert
                v-else
                type="warning"
                show-icon
                :message="$t('ui.dbAdmin.crossMigration')"
                :description="status.restore.crossDatabaseNote"
              />
            </div>
          </a-collapse-panel>
        </a-collapse>

        <div class="db-admin-block db-admin-history">
          <div class="db-admin-section-title">{{ $t('ui.dbAdmin.backups') }}</div>
          <a-table
            v-if="status.backups && status.backups.length > 0"
            :columns="backupColumns"
            :data-source="status.backups"
            :pagination="false"
            :scroll="{ x: 'max-content' }"
            row-key="id"
            size="small"
            class="db-admin-backups"
          >
            <template #bodyCell="{ column, record }">
              <template v-if="column.key === 'createdAt'">
                {{ formatDateTime(record.createdAt) }}
              </template>
              <template v-else-if="column.key === 'sizeBytes'">
                {{ formatBytes(record.sizeBytes) }}
              </template>
              <template v-else-if="column.key === 'action'">
                <a-button size="small" type="link" @click="downloadBackup(record.id)">
                  {{ $t('ui.dbAdmin.download') }}
                </a-button>
              </template>
            </template>
          </a-table>
          <div v-else class="db-admin-no-backups">
            {{ $t('ui.dbAdmin.noBackups') }}
          </div>
        </div>

        <a-alert
          type="warning"
          show-icon
          class="db-admin-block"
          :message="$t('ui.dbAdmin.plaintextRisk')"
        />
      </template>
      <div v-else-if="!loadError" class="db-admin-block db-admin-empty">
        {{ $t('ui.dbAdmin.noData') }}
      </div>
    </a-spin>
  </div>
</template>

<script lang="ts" setup>
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { i18n } from '@/locales'
import HttpUtils from '@/plugins/httputil'
import { pickBackupFile } from '@/utils/restoreBackup'
import DatabaseMigrationPanel from '@/components/DatabaseMigrationPanel.vue'
import { formatDateTime } from '@/utils/formatDate'
import {
  DEFAULT_LOCAL_BACKUP_EXCLUDES,
  buildLocalBackupDownloadUrl,
  formBoolean,
  formatBytes,
  formatUnixInTimezone,
  managedBackupDownloadUrl,
  scheduleFormParams,
  validateScheduleInput,
  type DatabaseAdminStatus,
  type ManagedBackupInfo,
  type ScheduledBackupUpdate,
} from '@/utils/databaseAdmin'

const t = (key: string, params?: Record<string, unknown>) => i18n.global.t(key, params ?? {})
const emit = defineEmits<{ (e: 'restore'): void }>()

const loading = ref(false)
const status = ref<DatabaseAdminStatus | null>(null)
const loadError = ref('')
const actionError = ref('')
const actionSuccess = ref('')
const backupBusy = ref(false)
const scheduleBusy = ref(false)
const scheduleError = ref('')
const scheduleSaved = ref(false)
const includeHistory = ref(false)
const exclude = ref<string[]>([...DEFAULT_LOCAL_BACKUP_EXCLUDES])

const schedule = reactive<ScheduledBackupUpdate>({
  enabled: false,
  time: '03:00',
  timezone: 'UTC',
  retention: 7,
  includeHistory: false,
})

const backupColumns = computed(() => [
  { title: t('ui.dbAdmin.file'), dataIndex: 'id', key: 'id' },
  { title: t('ui.dbAdmin.kind'), dataIndex: 'kind', key: 'kind' },
  { title: t('ui.dbAdmin.createdAt'), dataIndex: 'createdAt', key: 'createdAt' },
  { title: t('ui.dbAdmin.size'), dataIndex: 'sizeBytes', key: 'sizeBytes' },
  { title: t('ui.dbAdmin.actions'), key: 'action' },
])

const storedMismatch = computed(() => {
  const stored = status.value?.engine?.storedSchemaVersion
  const current = status.value?.engine?.schemaVersion
  return Boolean(stored && current && stored !== current)
})

function applyStatus(data: DatabaseAdminStatus) {
  status.value = data
  if (data.scheduled) {
    schedule.enabled = Boolean(data.scheduled.enabled)
    schedule.time = data.scheduled.time || '03:00'
    schedule.timezone = data.scheduled.timezone || 'UTC'
    schedule.retention = Number(data.scheduled.retention) || 7
    schedule.includeHistory = Boolean(data.scheduled.includeHistory)
  }
}

async function load(showSpinner = true) {
  if (showSpinner) loading.value = true
  loadError.value = ''
  try {
    const msg = await HttpUtils.get<DatabaseAdminStatus>('api/databaseAdmin')
    if (!msg || !msg.success) {
      loadError.value = msg?.msg || t('ui.dbAdmin.loadError')
      return
    }
    const data = msg.obj as unknown
    if (!data || typeof data !== 'object' || Array.isArray(data)) {
      status.value = null
      return
    }
    applyStatus(data as DatabaseAdminStatus)
  } finally {
    if (showSpinner) loading.value = false
  }
}

function downloadLocal() {
  localStorage.setItem('lastBackupAt', String(Date.now()))
  window.location.href = buildLocalBackupDownloadUrl(exclude.value)
}

function downloadConfig() {
  window.location.href = 'api/singbox-config'
}

async function backupNow() {
  if (backupBusy.value) return
  actionError.value = ''
  actionSuccess.value = ''
  backupBusy.value = true
  try {
    const msg = await HttpUtils.post<ManagedBackupInfo>('api/databaseBackupNow', {
      includeHistory: formBoolean(includeHistory.value),
    })
    if (!msg || !msg.success) {
      actionError.value = msg?.msg || t('ui.dbAdmin.backupFailed')
      return
    }
    actionSuccess.value = t('ui.dbAdmin.backupDone')
    await load(false)
  } finally {
    backupBusy.value = false
  }
}

async function saveSchedule() {
  if (scheduleBusy.value) return
  scheduleError.value = ''
  scheduleSaved.value = false
  const validation = validateScheduleInput({ ...schedule })
  if (validation) {
    scheduleError.value = t(`ui.dbAdmin.${validation}`)
    return
  }
  scheduleBusy.value = true
  try {
    const msg = await HttpUtils.post('api/databaseScheduleSave', scheduleFormParams({ ...schedule }))
    if (!msg || !msg.success) {
      scheduleError.value = msg?.msg || t('ui.dbAdmin.scheduleFailed')
      return
    }
    await load(false)
    scheduleSaved.value = true
  } finally {
    scheduleBusy.value = false
  }
}

function downloadBackup(id: string) {
  const url = managedBackupDownloadUrl(id)
  if (url) window.location.href = url
}

function restore() {
  pickBackupFile()
  emit('restore')
}

function formatScheduleTime(unixSeconds: number, timezone: string) {
  return formatUnixInTimezone(unixSeconds, timezone || 'UTC')
}

function statusLabel(value: string) {
  if (value === 'success') return t('ui.dbAdmin.statusSuccess')
  if (value === 'failed') return t('ui.dbAdmin.statusFailed')
  if (value === 'skipped') return t('ui.dbAdmin.statusSkipped')
  return t('ui.dbAdmin.statusNever')
}

function statusColor(value: string) {
  if (value === 'success') return 'success'
  if (value === 'failed') return 'error'
  return 'default'
}

watch(
  () => [schedule.enabled, schedule.time, schedule.timezone, schedule.retention, schedule.includeHistory],
  () => { scheduleSaved.value = false },
)

onMounted(() => {
  void load()
})
</script>

<style scoped>
.db-admin-block {
  margin-top: 16px;
}

.db-admin-summary {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 12px;
}

.db-admin-summary-item {
  display: flex;
  flex-direction: column;
  gap: 4px;
  min-width: 0;
  padding: 12px;
  border: 1px solid #f0f0f0;
  border-radius: 6px;
}

.db-admin-summary-label,
.db-admin-summary-sub,
.db-admin-options-label {
  color: rgba(0, 0, 0, 0.55);
  font-size: 12px;
}

.db-admin-summary-value {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 4px;
  font-weight: 500;
  word-break: break-word;
}

.db-admin-actions {
  display: flex;
  flex-direction: column;
  gap: 12px;
  margin-top: 16px;
}

.db-admin-options {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 16px;
  font-size: 13px;
}

.db-admin-more {
  margin-top: 16px;
}

.db-admin-history {
  min-width: 0;
}

.db-admin-section-title {
  margin-bottom: 8px;
  font-weight: 500;
}

.db-admin-kv {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.db-admin-error-text {
  color: #cf1322;
  white-space: pre-wrap;
  word-break: break-word;
}

.db-admin-migration :deep(.ant-card) {
  border: 0;
  box-shadow: none;
}

.db-admin-migration :deep(.ant-card-head) {
  padding-left: 0;
}

@media (max-width: 640px) {
  .db-admin-summary {
    grid-template-columns: 1fr;
  }
}
</style>
