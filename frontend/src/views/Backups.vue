<template>
  <div class="backups-page">
    <!-- Top 4 Equal-Height KPI Cards -->
    <div class="kpi-grid">
      <a-card
        size="small"
        class="kpi-card"
      >
        <div class="kpi-title">
          {{ $t('backups.kpiArchives') }}
        </div>
        <div class="kpi-value tabular">
          {{ store.totalArchives }}
        </div>
        <div class="kpi-sub tabular">
          {{ $t('backups.kpiCovered', { count: store.targetCount }) }}
        </div>
      </a-card>

      <a-card
        size="small"
        class="kpi-card"
      >
        <div class="kpi-title">
          {{ $t('backups.kpiSpace') }}
        </div>
        <div class="kpi-value tabular">
          {{ formatBytes(store.totalBytes) }}
        </div>
        <div class="kpi-sub">
          {{ $t('backups.storedOnPrimary') }}
        </div>
      </a-card>

      <a-card
        size="small"
        class="kpi-card"
      >
        <div class="kpi-title">
          {{ $t('backups.kpiPlans') }}
        </div>
        <div class="kpi-value tabular">
          {{ enabledPlansCount }}
        </div>
        <div class="kpi-sub tabular">
          {{ $t('backups.kpiPlansTotal', { count: store.plans.length }) }}
        </div>
      </a-card>

      <a-card
        size="small"
        class="kpi-card"
      >
        <div class="kpi-title">
          {{ $t('backups.kpi24h') }}
        </div>
        <div class="kpi-value tabular kpi-value--pair">
          <span class="is-success">{{ recentOkCount }}</span>
          <span class="pair-sep">/</span>
          <span :class="{ 'is-danger': recentFailCount > 0 }">{{ recentFailCount }}</span>
        </div>
        <div class="kpi-sub">
          {{ $t('backups.kpi24hSub') }}
        </div>
      </a-card>
    </div>

    <!-- Lightweight Backup Coverage Health Alert -->
    <a-alert
      v-if="store.coverage"
      :type="coverageHasIssue ? 'warning' : 'success'"
      show-icon
      class="coverage-alert"
    >
      <template #message>
        <div class="coverage-row">
          <span v-if="!coverageHasIssue">
            {{ $t('backups.coverageHealthy', { count: store.coverage.totalSupported }) }}
          </span>
          <span v-else>
            {{ $t('backups.coverageWarning', { detail: coverageSummaryText }) }}
          </span>
          <a-button
            v-if="coverageNeedsBackupKeys.length > 0"
            size="small"
            type="primary"
            ghost
            :loading="store.running"
            @click="backfillMissing"
          >
            {{ $t('backups.backfillNow') }}
          </a-button>
        </div>
      </template>
    </a-alert>

    <!-- Main Tabs Card -->
    <a-card size="small">
      <a-tabs v-model:activeKey="activeTab">
        <!-- Tab 1: Archives & Two-Step Restore -->
        <a-tab-pane
          key="archives"
          :tab="$t('backups.tabArchives')"
        >
          <div class="toolbar">
            <div class="toolbar-left">
              <a-input-search
                v-model:value="archiveFilter.search"
                :placeholder="$t('backups.searchPlaceholder')"
                allow-clear
                class="toolbar-search"
                @search="reloadArchives(1)"
              />
              <a-select
                v-model:value="archiveFilter.targetKey"
                :placeholder="$t('backups.allTargets')"
                allow-clear
                class="toolbar-select"
                @change="reloadArchives(1)"
              >
                <a-select-option
                  v-for="tgt in store.targets"
                  :key="tgt.targetKey"
                  :value="tgt.targetKey"
                >
                  [{{ roleLabel(tgt.role) }}] {{ tgt.name }}
                </a-select-option>
                <a-select-option value="external">
                  [{{ $t('backups.roleExternal') }}] {{ $t('backups.uploadTargetExternal') }}
                </a-select-option>
              </a-select>
              <a-select
                v-model:value="archiveFilter.trigger"
                :placeholder="$t('backups.allTriggers')"
                allow-clear
                class="toolbar-select-sm"
                @change="reloadArchives(1)"
              >
                <a-select-option value="manual">
                  {{ $t('backups.triggerManual') }}
                </a-select-option>
                <a-select-option value="scheduled">
                  {{ $t('backups.triggerScheduled') }}
                </a-select-option>
                <a-select-option value="upload">
                  {{ $t('backups.triggerUpload') }}
                </a-select-option>
              </a-select>
              <a-button
                :loading="store.loadingArchives"
                class="toolbar-btn"
                @click="reloadAll"
              >
                <template #icon>
                  <AppIcon name="refresh" />
                </template>
                {{ $t('backups.refresh') }}
              </a-button>
              <a-button
                v-if="selectedArchiveIds.length > 0"
                danger
                class="toolbar-btn"
                @click="confirmBatchDelete"
              >
                <template #icon>
                  <AppIcon name="delete" />
                </template>
                {{ $t('backups.batchDelete', { count: selectedArchiveIds.length }) }}
              </a-button>
            </div>
            <div class="toolbar-right">
              <a-button
                class="toolbar-btn"
                @click="openUploadModal"
              >
                <template #icon>
                  <AppIcon name="upload" />
                </template>
                {{ $t('backups.uploadBtn') }}
              </a-button>
              <a-button
                type="primary"
                class="toolbar-btn"
                @click="openRunModal"
              >
                <template #icon>
                  <AppIcon name="backup-restore" />
                </template>
                {{ $t('backups.runNowBtn') }}
              </a-button>
            </div>
          </div>

          <a-table
            class="fleet-table"
            :columns="archiveColumns"
            :data-source="store.archives"
            :row-key="(r: FleetBackupArchive) => r.id"
            :row-selection="archiveRowSelection"
            :loading="store.loadingArchives"
            :pagination="archivePagination"
            :scroll="{ x: 1200 }"
            size="middle"
            style="margin-top: 12px;"
            @change="onArchiveTableChange"
          >
            <template #bodyCell="{ column, record }">
              <template v-if="column.key === 'target'">
                <div class="target-cell">
                  <a-tag
                    :color="roleColor(record.targetRole)"
                    class="tight-tag"
                  >
                    {{ roleLabel(record.targetRole) }}
                  </a-tag>
                  <a-typography-text strong>
                    {{ record.targetName }}
                  </a-typography-text>
                  <a-tag
                    v-if="record.locked"
                    color="gold"
                    class="tight-tag"
                  >
                    <LockOutlined /> {{ $t('backups.lockedTag') }}
                  </a-tag>
                </div>
              </template>

              <template v-else-if="column.key === 'trigger'">
                <a-tag
                  :color="triggerColor(record.trigger)"
                  class="tight-tag"
                >
                  {{ triggerLabel(record.trigger) }}
                </a-tag>
              </template>

              <template v-else-if="column.key === 'schema'">
                <div class="tabular">
                  <div>{{ record.dbType }} · {{ record.schemaLayout }}</div>
                  <div class="sub-text">
                    v{{ record.schemaVersion }}
                    <span v-if="record.includeHistory"> · +{{ $t('backups.withHistory') }}</span>
                  </div>
                </div>
              </template>

              <template v-else-if="column.key === 'size'">
                <span class="tabular">{{ formatBytes(record.sizeBytes) }}</span>
              </template>

              <template v-else-if="column.key === 'sha'">
                <a-tooltip :title="record.payloadSha256">
                  <a-typography-text
                    code
                    class="sha-chip tabular"
                    @click="copyText(record.payloadSha256)"
                  >
                    {{ (record.payloadSha256 || '').slice(0, 12) }}…
                  </a-typography-text>
                </a-tooltip>
              </template>

              <template v-else-if="column.key === 'createdAt'">
                <span class="tabular">{{ formatTime(record.createdAt) }}</span>
              </template>

              <template v-else-if="column.key === 'remark'">
                <div class="remark-cell">
                  <span class="sub-text remark-text">{{ record.remark || '—' }}</span>
                  <a-button
                    type="link"
                    size="small"
                    :title="$t('backups.editRemark')"
                    @click="openRemarkModal(record)"
                  >
                    <template #icon>
                      <AppIcon name="pencil" />
                    </template>
                  </a-button>
                </div>
              </template>

              <template v-else-if="column.key === 'actions'">
                <div class="actions-cell">
                  <a-tooltip :title="record.locked ? $t('backups.unlock') : $t('backups.lock')">
                    <a-button
                      size="small"
                      @click="toggleLock(record)"
                    >
                      <template #icon>
                        <LockOutlined v-if="record.locked" />
                        <UnlockOutlined v-else />
                      </template>
                    </a-button>
                  </a-tooltip>
                  <a-button
                    size="small"
                    @click="openDetailDrawer(record)"
                  >
                    {{ $t('backups.detail') }}
                  </a-button>
                  <a-button
                    type="primary"
                    size="small"
                    @click="openRestoreModal(record)"
                  >
                    {{ $t('backups.restore') }}
                  </a-button>
                  <a-button
                    size="small"
                    @click="downloadArchive(record)"
                  >
                    {{ $t('backups.download') }}
                  </a-button>
                  <a-tooltip :title="record.locked ? $t('backups.lockedNoDeleteHint') : ''">
                    <a-button
                      danger
                      size="small"
                      :disabled="record.locked"
                      @click="confirmDeleteArchive(record)"
                    >
                      {{ $t('backups.delete') }}
                    </a-button>
                  </a-tooltip>
                </div>
              </template>
            </template>
          </a-table>
        </a-tab-pane>

        <!-- Tab 2: Scheduled Backup Plans -->
        <a-tab-pane
          key="plans"
          :tab="$t('backups.tabPlans')"
        >
          <div class="toolbar">
            <div class="toolbar-left">
              <a-button
                :loading="store.loadingPlans"
                class="toolbar-btn"
                @click="store.fetchPlans()"
              >
                <template #icon>
                  <AppIcon name="refresh" />
                </template>
                {{ $t('backups.refresh') }}
              </a-button>
            </div>
            <a-button
              type="primary"
              class="toolbar-btn"
              @click="openCreatePlanModal()"
            >
              <template #icon>
                <AppIcon name="plus" />
              </template>
              {{ $t('backups.addPlan') }}
            </a-button>
          </div>

          <a-table
            class="fleet-table"
            :columns="planColumns"
            :data-source="store.plans"
            :row-key="(r: FleetBackupPlan) => r.id"
            :loading="store.loadingPlans"
            :pagination="{ pageSize: 20, hideOnSinglePage: true }"
            :scroll="{ x: 1080 }"
            size="middle"
            style="margin-top: 12px;"
          >
            <template #bodyCell="{ column, record }">
              <template v-if="column.key === 'name'">
                <a-typography-text strong>
                  {{ record.name }}
                </a-typography-text>
              </template>

              <template v-else-if="column.key === 'targets'">
                <div class="tags-wrap">
                  <a-tag
                    v-if="record.allTargets || parsePlanTargetKeys(record.targetsJson).includes('*')"
                    color="blue"
                    class="tight-tag"
                  >
                    {{ $t('backups.allTargetsDynamicTag') }}
                  </a-tag>
                  <template v-else>
                    <a-tag
                      v-for="tk in parsePlanTargetKeys(record.targetsJson)"
                      :key="tk"
                      :color="tk === 'local' ? 'blue' : 'default'"
                      class="tight-tag"
                    >
                      {{ targetLabel(tk) }}
                    </a-tag>
                  </template>
                </div>
              </template>

              <template v-else-if="column.key === 'schedule'">
                <div class="tabular">
                  <div>{{ formatSchedule(record) }}</div>
                  <div
                    v-if="record.timezone"
                    class="sub-text"
                  >
                    {{ record.timezone }}
                  </div>
                </div>
              </template>

              <template v-else-if="column.key === 'nextRun'">
                <span class="tabular">{{ record.enabled && record.nextRunAt ? formatTime(record.nextRunAt) : '—' }}</span>
              </template>

              <template v-else-if="column.key === 'lastRun'">
                <div
                  v-if="record.lastRunAt"
                  class="tabular"
                >
                  <a-tag
                    :color="statusColor(record.lastStatus)"
                    class="tight-tag"
                  >
                    {{ statusLabel(record.lastStatus) }}
                  </a-tag>
                  <div class="sub-text">
                    {{ formatTime(record.lastRunAt) }}
                  </div>
                </div>
                <span
                  v-else
                  class="sub-text"
                >—</span>
              </template>

              <template v-else-if="column.key === 'retention'">
                <span class="tabular">{{ $t('backups.keepCopies', { count: record.retention }) }}</span>
              </template>

              <template v-else-if="column.key === 'enabled'">
                <a-switch
                  :checked="record.enabled"
                  size="small"
                  @change="(val: boolean | string | number) => togglePlan(record, Boolean(val))"
                />
              </template>

              <template v-else-if="column.key === 'actions'">
                <div class="actions-cell">
                  <a-button
                    type="primary"
                    size="small"
                    :loading="store.running"
                    @click="doRunPlanNow(record)"
                  >
                    {{ $t('backups.executeNow') }}
                  </a-button>
                  <a-button
                    size="small"
                    @click="openEditPlanModal(record)"
                  >
                    {{ $t('backups.edit') }}
                  </a-button>
                  <a-button
                    danger
                    size="small"
                    @click="confirmDeletePlan(record)"
                  >
                    {{ $t('backups.delete') }}
                  </a-button>
                </div>
              </template>
            </template>
          </a-table>
        </a-tab-pane>

        <!-- Tab 3: Backup & Restore Logs -->
        <a-tab-pane
          key="logs"
          :tab="$t('backups.tabLogs')"
        >
          <div class="toolbar">
            <div class="toolbar-left">
              <a-select
                v-model:value="logFilter.action"
                :placeholder="$t('backups.allActions')"
                allow-clear
                class="toolbar-select-sm"
                @change="reloadLogs(1)"
              >
                <a-select-option value="backup">
                  {{ $t('backups.actionBackup') }}
                </a-select-option>
                <a-select-option value="restore">
                  {{ $t('backups.actionRestore') }}
                </a-select-option>
              </a-select>
              <a-select
                v-model:value="logFilter.status"
                :placeholder="$t('backups.allStatuses')"
                allow-clear
                class="toolbar-select-sm"
                @change="reloadLogs(1)"
              >
                <a-select-option value="success">
                  {{ $t('backups.statusSuccess') }}
                </a-select-option>
                <a-select-option value="failed">
                  {{ $t('backups.statusFailed') }}
                </a-select-option>
                <a-select-option value="skipped">
                  {{ $t('backups.statusSkipped') }}
                </a-select-option>
              </a-select>
              <a-select
                v-model:value="logFilter.trigger"
                :placeholder="$t('backups.allTriggers')"
                allow-clear
                class="toolbar-select-sm"
                @change="reloadLogs(1)"
              >
                <a-select-option value="manual">
                  {{ $t('backups.triggerManual') }}
                </a-select-option>
                <a-select-option value="scheduled">
                  {{ $t('backups.triggerScheduled') }}
                </a-select-option>
                <a-select-option value="upload">
                  {{ $t('backups.triggerUpload') }}
                </a-select-option>
              </a-select>
              <a-select
                v-model:value="logFilter.targetKey"
                :placeholder="$t('backups.allTargets')"
                allow-clear
                class="toolbar-select"
                @change="reloadLogs(1)"
              >
                <a-select-option
                  v-for="tgt in store.targets"
                  :key="tgt.targetKey"
                  :value="tgt.targetKey"
                >
                  [{{ roleLabel(tgt.role) }}] {{ tgt.name }}
                </a-select-option>
              </a-select>
              <a-button
                :loading="store.loadingLogs"
                class="toolbar-btn"
                @click="reloadLogs(logFilter.page)"
              >
                <template #icon>
                  <AppIcon name="refresh" />
                </template>
                {{ $t('backups.refresh') }}
              </a-button>
            </div>
            <div class="toolbar-right">
              <a-button
                danger
                ghost
                class="toolbar-btn"
                @click="pruneModalOpen = true"
              >
                <template #icon>
                  <AppIcon name="delete" />
                </template>
                {{ $t('backups.pruneLogs') }}
              </a-button>
            </div>
          </div>

          <a-table
            class="fleet-table"
            :columns="logColumns"
            :data-source="store.logs"
            :row-key="(r: FleetBackupLog) => r.id"
            :loading="store.loadingLogs"
            :pagination="logPagination"
            :scroll="{ x: 1180 }"
            size="middle"
            style="margin-top: 12px;"
            @change="onLogTableChange"
          >
            <template #bodyCell="{ column, record }">
              <template v-if="column.key === 'runId'">
                <a-typography-text
                  code
                  class="tabular"
                >
                  {{ record.runId }}
                </a-typography-text>
              </template>
              <template v-else-if="column.key === 'action'">
                <a-tag
                  :color="record.action === 'restore' ? 'orange' : 'blue'"
                  class="tight-tag"
                >
                  {{ record.action === 'restore' ? $t('backups.actionRestore') : $t('backups.actionBackup') }}
                </a-tag>
              </template>
              <template v-else-if="column.key === 'target'">
                <div class="target-cell">
                  <a-tag
                    :color="roleColor(record.targetRole)"
                    class="tight-tag"
                  >
                    {{ roleLabel(record.targetRole) }}
                  </a-tag>
                  <span>{{ record.targetName }}</span>
                </div>
              </template>
              <template v-else-if="column.key === 'trigger'">
                <span>{{ triggerLabel(record.trigger) }}</span>
              </template>
              <template v-else-if="column.key === 'status'">
                <a-tag
                  :color="statusColor(record.status)"
                  class="tight-tag"
                >
                  {{ statusLabel(record.status) }}
                </a-tag>
              </template>
              <template v-else-if="column.key === 'size'">
                <span class="tabular">{{ record.sizeBytes > 0 ? formatBytes(record.sizeBytes) : '—' }}</span>
              </template>
              <template v-else-if="column.key === 'duration'">
                <span class="tabular">{{ record.durationMs }} ms</span>
              </template>
              <template v-else-if="column.key === 'startedAt'">
                <span class="tabular">{{ formatTime(record.startedAt) }}</span>
              </template>
              <template v-else-if="column.key === 'detail'">
                <a-tooltip
                  v-if="record.errorDetail || record.message"
                  :title="record.errorDetail || record.message"
                >
                  <span
                    class="detail-ellipsis"
                    :class="{ 'is-danger': Boolean(record.errorDetail) }"
                  >
                    {{ record.errorDetail || record.message }}
                  </span>
                </a-tooltip>
                <span v-else>—</span>
              </template>
              <template v-else-if="column.key === 'actions'">
                <div class="actions-cell">
                  <a-button
                    v-if="canRetryLog(record)"
                    type="primary"
                    ghost
                    size="small"
                    :loading="store.running"
                    @click="retryFailedLog(record)"
                  >
                    {{ $t('backups.retry') }}
                  </a-button>
                </div>
              </template>
            </template>
          </a-table>
        </a-tab-pane>
      </a-tabs>
    </a-card>

    <!-- Upload External .suibak Modal -->
    <a-modal
      v-model:open="uploadModalOpen"
      :title="$t('backups.uploadModalTitle')"
      :confirm-loading="store.running"
      :width="520"
      @ok="submitUpload"
    >
      <a-form
        layout="vertical"
        style="margin-top: 12px;"
      >
        <a-form-item
          :label="$t('backups.uploadFileLabel')"
          required
        >
          <input
            ref="uploadInputRef"
            type="file"
            accept=".suibak"
            @change="onUploadFileChange"
          >
        </a-form-item>
        <a-form-item :label="$t('backups.uploadTargetLabel')">
          <a-select v-model:value="uploadForm.targetKey">
            <a-select-option value="external">
              {{ $t('backups.uploadTargetExternal') }}
            </a-select-option>
            <a-select-option
              v-for="tgt in restorableTargets"
              :key="tgt.targetKey"
              :value="tgt.targetKey"
            >
              [{{ roleLabel(tgt.role) }}] {{ tgt.name }}
            </a-select-option>
          </a-select>
        </a-form-item>
        <a-form-item :label="$t('backups.remark')">
          <a-input
            v-model:value="uploadForm.remark"
            :placeholder="$t('backups.remarkPlaceholder')"
          />
        </a-form-item>
      </a-form>
    </a-modal>

    <!-- Edit Remark Modal -->
    <a-modal
      v-model:open="remarkModalOpen"
      :title="$t('backups.editRemarkTitle')"
      :width="460"
      @ok="submitRemark"
    >
      <a-input
        v-model:value="remarkDraft"
        :placeholder="$t('backups.remarkPlaceholder')"
        style="margin-top: 12px;"
      />
    </a-modal>

    <!-- Archive Details & Integrity Verify Drawer -->
    <a-drawer
      v-model:open="detailDrawerOpen"
      :title="$t('backups.detailTitle')"
      :width="580"
    >
      <template v-if="detailArchive">
        <a-descriptions
          size="small"
          bordered
          :column="1"
        >
          <a-descriptions-item :label="$t('backups.colTarget')">
            <a-space :size="6">
              <a-tag
                :color="roleColor(detailArchive.targetRole)"
                class="tight-tag"
              >
                {{ roleLabel(detailArchive.targetRole) }}
              </a-tag>
              <span>{{ detailArchive.targetName }}</span>
            </a-space>
          </a-descriptions-item>
          <a-descriptions-item :label="$t('backups.colSchema')">
            <span class="tabular">{{ detailArchive.dbType }} · {{ detailArchive.schemaLayout }} (v{{ detailArchive.schemaVersion }})</span>
          </a-descriptions-item>
          <a-descriptions-item :label="$t('backups.colSize')">
            <span class="tabular">{{ formatBytes(detailArchive.sizeBytes) }}</span>
          </a-descriptions-item>
          <a-descriptions-item label="SHA256">
            <a-typography-text
              code
              class="sha-chip tabular"
              @click="copyText(detailArchive.payloadSha256)"
            >
              {{ detailArchive.payloadSha256 }}
            </a-typography-text>
          </a-descriptions-item>
          <a-descriptions-item :label="$t('backups.colTime')">
            <span class="tabular">{{ formatTime(detailArchive.createdAt) }}</span>
          </a-descriptions-item>
          <a-descriptions-item :label="$t('backups.remark')">
            {{ detailArchive.remark || '—' }}
          </a-descriptions-item>
        </a-descriptions>

        <div class="verify-bar">
          <a-button
            type="primary"
            :loading="verifyLoading"
            @click="runVerify"
          >
            {{ $t('backups.verifyNow') }}
          </a-button>
        </div>

        <a-alert
          v-if="verifyResult"
          :type="verifyResult.valid ? 'success' : 'error'"
          show-icon
          :message="verifyResult.valid ? $t('backups.verifyValid') : $t('backups.verifyInvalid', { error: verifyResult.error || '' })"
          style="margin-bottom: 12px;"
        />

        <a-table
          :data-source="detailTables"
          :columns="previewTableColumns"
          :row-key="(r: { name: string }) => r.name"
          :pagination="false"
          size="small"
          :scroll="{ y: 320 }"
        />
      </template>
    </a-drawer>

    <!-- Prune Old Logs Modal -->
    <a-modal
      v-model:open="pruneModalOpen"
      :title="$t('backups.pruneLogsTitle')"
      :width="420"
      @ok="submitPruneLogs"
    >
      <a-form
        layout="vertical"
        style="margin-top: 12px;"
      >
        <a-form-item :label="$t('backups.pruneLogsDays')">
          <a-space
            :size="8"
            style="margin-bottom: 8px;"
          >
            <a-button
              size="small"
              @click="pruneDays = 7"
            >
              7d
            </a-button>
            <a-button
              size="small"
              @click="pruneDays = 30"
            >
              30d
            </a-button>
            <a-button
              size="small"
              @click="pruneDays = 90"
            >
              90d
            </a-button>
          </a-space>
          <a-input-number
            v-model:value="pruneDays"
            :min="0"
            :max="365"
            style="width: 100%;"
          />
        </a-form-item>
      </a-form>
    </a-modal>

    <!-- Run Immediate Centralized Backup Modal -->
    <a-modal
      v-model:open="runModalOpen"
      :title="$t('backups.runModalTitle')"
      :confirm-loading="store.running"
      :width="560"
      @ok="submitRunBackup"
    >
      <a-form
        layout="vertical"
        style="margin-top: 12px;"
      >
        <a-form-item
          :label="$t('backups.selectTargets')"
          required
        >
          <div style="margin-bottom: 8px;">
            <a-button
              size="small"
              @click="selectAllSupportedForRun"
            >
              {{ $t('backups.selectAllSupported') }}
            </a-button>
          </div>
          <a-checkbox-group
            v-model:value="runForm.targetKeys"
            style="width: 100%;"
          >
            <div class="target-check-list">
              <div
                v-for="tgt in store.targets"
                :key="tgt.targetKey"
                class="target-check-item"
              >
                <a-checkbox
                  :value="tgt.targetKey"
                  :disabled="!tgt.backupSupported || !tgt.online"
                >
                  <a-space :size="6">
                    <a-tag
                      :color="roleColor(tgt.role)"
                      class="tight-tag"
                    >
                      {{ roleLabel(tgt.role) }}
                    </a-tag>
                    <span>{{ tgt.name }}</span>
                    <a-tag
                      v-if="!tgt.backupSupported"
                      color="cyan"
                      class="tight-tag"
                    >
                      {{ $t('nodes.tagMonitor') }}
                    </a-tag>
                    <a-tag
                      v-else-if="!tgt.online"
                      color="error"
                      class="tight-tag"
                    >
                      {{ $t('nodes.kpiOffline') }}
                    </a-tag>
                  </a-space>
                </a-checkbox>
              </div>
            </div>
          </a-checkbox-group>
        </a-form-item>

        <a-form-item>
          <a-switch v-model:checked="runForm.includeHistory" />
          <span style="margin-left: 8px;">{{ $t('backups.includeHistory') }}</span>
        </a-form-item>

        <a-form-item :label="$t('backups.remark')">
          <a-input
            v-model:value="runForm.remark"
            :placeholder="$t('backups.remarkPlaceholder')"
          />
        </a-form-item>
      </a-form>
    </a-modal>

    <!-- Create / Edit Scheduled Backup Plan Modal -->
    <a-modal
      v-model:open="planModalOpen"
      :title="editingPlanId ? $t('backups.editPlan') : $t('backups.addPlan')"
      :confirm-loading="savingPlan"
      :width="600"
      @ok="submitPlan"
    >
      <a-form
        layout="vertical"
        style="margin-top: 12px;"
      >
        <a-form-item
          :label="$t('backups.planName')"
          required
        >
          <a-input v-model:value="planForm.name" />
        </a-form-item>

        <a-form-item>
          <a-switch v-model:checked="planForm.allTargets" />
          <span style="margin-left: 8px;">{{ $t('backups.allTargetsDynamic') }}</span>
        </a-form-item>

        <a-alert
          v-if="planForm.allTargets"
          type="info"
          show-icon
          :message="$t('backups.allTargetsHint')"
          style="margin-bottom: 12px;"
        />

        <a-form-item
          v-else
          :label="$t('backups.selectTargets')"
          required
        >
          <div style="margin-bottom: 8px;">
            <a-button
              size="small"
              @click="selectAllSupportedForPlan"
            >
              {{ $t('backups.selectAllSupported') }}
            </a-button>
          </div>
          <a-checkbox-group
            v-model:value="planForm.targetKeys"
            style="width: 100%;"
          >
            <div class="target-check-list">
              <div
                v-for="tgt in store.targets"
                :key="tgt.targetKey"
                class="target-check-item"
              >
                <a-checkbox
                  :value="tgt.targetKey"
                  :disabled="!tgt.backupSupported"
                >
                  <a-space :size="6">
                    <a-tag
                      :color="roleColor(tgt.role)"
                      class="tight-tag"
                    >
                      {{ roleLabel(tgt.role) }}
                    </a-tag>
                    <span>{{ tgt.name }}</span>
                    <a-tag
                      v-if="!tgt.backupSupported"
                      color="cyan"
                      class="tight-tag"
                    >
                      {{ $t('nodes.tagMonitor') }}
                    </a-tag>
                  </a-space>
                </a-checkbox>
              </div>
            </div>
          </a-checkbox-group>
        </a-form-item>

        <a-row :gutter="12">
          <a-col :span="12">
            <a-form-item :label="$t('backups.scheduleType')">
              <a-select v-model:value="planForm.scheduleType">
                <a-select-option value="daily">
                  {{ $t('backups.schedDaily') }}
                </a-select-option>
                <a-select-option value="weekly">
                  {{ $t('backups.schedWeekly') }}
                </a-select-option>
                <a-select-option value="interval">
                  {{ $t('backups.schedInterval') }}
                </a-select-option>
              </a-select>
            </a-form-item>
          </a-col>
          <a-col
            v-if="planForm.scheduleType !== 'interval'"
            :span="12"
          >
            <a-form-item :label="$t('backups.timeOfDay')">
              <a-time-picker
                v-model:value="planForm.timeOfDay"
                format="HH:mm"
                value-format="HH:mm"
                style="width: 100%;"
              />
            </a-form-item>
          </a-col>
          <a-col
            v-else
            :span="12"
          >
            <a-form-item :label="$t('backups.intervalHours')">
              <a-input-number
                v-model:value="planForm.intervalHours"
                :min="1"
                :max="168"
                style="width: 100%;"
              />
            </a-form-item>
          </a-col>
        </a-row>

        <a-row :gutter="12">
          <a-col
            v-if="planForm.scheduleType === 'weekly'"
            :span="8"
          >
            <a-form-item :label="$t('backups.weekday')">
              <a-select v-model:value="planForm.weekday">
                <a-select-option
                  v-for="(label, idx) in weekdayOptions"
                  :key="idx"
                  :value="idx"
                >
                  {{ label }}
                </a-select-option>
              </a-select>
            </a-form-item>
          </a-col>
          <a-col :span="planForm.scheduleType === 'weekly' ? 8 : 12">
            <a-form-item :label="$t('backups.timezone')">
              <a-auto-complete
                v-model:value="planForm.timezone"
                :options="timezoneOptions"
                placeholder="Asia/Shanghai"
                style="width: 100%;"
              />
            </a-form-item>
          </a-col>
          <a-col :span="planForm.scheduleType === 'weekly' ? 8 : 12">
            <a-form-item :label="$t('backups.retention')">
              <a-input-number
                v-model:value="planForm.retention"
                :min="1"
                :max="100"
                style="width: 100%;"
              />
            </a-form-item>
          </a-col>
        </a-row>

        <a-form-item>
          <a-space :size="20">
            <span>
              <a-switch v-model:checked="planForm.enabled" />
              <span style="margin-left: 8px;">{{ $t('backups.planEnabled') }}</span>
            </span>
            <span>
              <a-switch v-model:checked="planForm.includeHistory" />
              <span style="margin-left: 8px;">{{ $t('backups.includeHistory') }}</span>
            </span>
          </a-space>
        </a-form-item>
      </a-form>
    </a-modal>

    <!-- Two-Step Safe Restore Wizard Modal -->
    <a-modal
      v-model:open="restoreModalOpen"
      :title="$t('backups.restoreWizardTitle')"
      :width="640"
      :footer="null"
    >
      <div
        v-if="restoreArchive"
        class="restore-wizard"
      >
        <a-descriptions
          size="small"
          bordered
          :column="2"
        >
          <a-descriptions-item :label="$t('backups.sourceServer')">
            <a-tag
              :color="roleColor(restoreArchive.targetRole)"
              class="tight-tag"
            >
              {{ roleLabel(restoreArchive.targetRole) }}
            </a-tag>
            {{ restoreArchive.targetName }}
          </a-descriptions-item>
          <a-descriptions-item :label="$t('backups.colSize')">
            <span class="tabular">{{ formatBytes(restoreArchive.sizeBytes) }}</span>
          </a-descriptions-item>
          <a-descriptions-item :label="$t('backups.colSchema')">
            {{ restoreArchive.dbType }} · {{ restoreArchive.schemaLayout }}
          </a-descriptions-item>
          <a-descriptions-item :label="$t('backups.colTime')">
            <span class="tabular">{{ formatTime(restoreArchive.createdAt) }}</span>
          </a-descriptions-item>
        </a-descriptions>

        <a-form
          layout="vertical"
          style="margin-top: 12px;"
        >
          <a-form-item :label="$t('backups.restoreTarget')">
            <a-select
              v-model:value="restoreTargetKey"
              @change="resetRestorePreview"
            >
              <a-select-option
                v-for="tgt in restorableTargets"
                :key="tgt.targetKey"
                :value="tgt.targetKey"
                :disabled="!tgt.online"
              >
                [{{ roleLabel(tgt.role) }}] {{ tgt.name }}
                <template v-if="tgt.targetKey === restoreArchive.targetKey">
                  ({{ $t('backups.originalServer') }})
                </template>
                <template v-if="!tgt.online">
                  ({{ $t('nodes.kpiOffline') }})
                </template>
              </a-select-option>
            </a-select>
          </a-form-item>
        </a-form>

        <a-alert
          v-if="restoreTargetKey && restoreTargetKey !== restoreArchive.targetKey"
          type="warning"
          show-icon
          :message="$t('backups.crossTargetWarning')"
          style="margin-bottom: 12px;"
        />

        <div
          v-if="!restorePreviewData"
          class="wizard-actions"
        >
          <a-button @click="restoreModalOpen = false">
            {{ $t('backups.cancel') }}
          </a-button>
          <a-button
            type="primary"
            :loading="previewLoading"
            @click="doRestorePreview"
          >
            {{ $t('backups.previewVerify') }}
          </a-button>
        </div>

        <template v-else>
          <a-alert
            :type="restorePreviewData.compatible ? 'success' : 'error'"
            show-icon
            :message="restorePreviewData.compatible ? $t('backups.previewOk') : (restorePreviewData.reason || $t('backups.previewIncompatible'))"
            style="margin-bottom: 12px;"
          />

          <div class="preview-meta tabular">
            <span>{{ $t('backups.targetEngine') }}: <strong>{{ restorePreviewData.currentDbType }}</strong> (v{{ restorePreviewData.currentVersion }})</span>
            <span>{{ $t('backups.sourceEngine') }}: <strong>{{ restorePreviewData.manifest.dbType }}</strong> ({{ restorePreviewData.manifest.schemaLayout }})</span>
          </div>

          <a-table
            :data-source="restorePreviewData.tables"
            :columns="previewTableColumns"
            :row-key="(r: { name: string }) => r.name"
            :pagination="false"
            size="small"
            :scroll="{ y: 180 }"
            style="margin-top: 8px; margin-bottom: 12px;"
          />

          <a-checkbox
            v-model:checked="restoreConfirmedCheck"
            style="margin-bottom: 12px;"
          >
            {{ $t('backups.restoreConfirmCheckbox', { name: restorePreviewData.targetName }) }}
          </a-checkbox>

          <div class="wizard-actions">
            <a-button @click="resetRestorePreview">
              {{ $t('backups.rePreview') }}
            </a-button>
            <a-button
              type="primary"
              danger
              :disabled="!restorePreviewData.compatible || !restoreConfirmedCheck"
              :loading="confirmLoading"
              @click="doRestoreConfirm"
            >
              {{ $t('backups.confirmRestoreBtn') }}
            </a-button>
          </div>
        </template>
      </div>
    </a-modal>
  </div>
</template>

<script lang="ts" setup>
import { computed, onMounted, reactive, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { LockOutlined, UnlockOutlined } from '@ant-design/icons-vue'
import { Modal } from 'ant-design-vue'
import { push } from 'notivue'
import useFleetBackupsStore from '@/store/modules/fleetBackups'
import {
  parsePlanTargetKeys,
  type FleetBackupArchive,
  type FleetBackupLog,
  type FleetBackupPlan,
  type FleetBackupVerifyResult,
  type FleetRestorePreviewResult,
  type FleetScheduleType,
} from '@/types/fleetBackups'

const { t } = useI18n()
const store = useFleetBackupsStore()

const activeTab = ref<'archives' | 'plans' | 'logs'>('archives')

const archiveFilter = reactive({
  page: 1,
  pageSize: 20,
  targetKey: undefined as string | undefined,
  trigger: undefined as string | undefined,
  search: '',
})
const selectedArchiveIds = ref<number[]>([])

const logFilter = reactive({
  page: 1,
  pageSize: 20,
  action: undefined as string | undefined,
  status: undefined as string | undefined,
  trigger: undefined as string | undefined,
  targetKey: undefined as string | undefined,
})

const uploadModalOpen = ref(false)
const uploadInputRef = ref<HTMLInputElement | null>(null)
const uploadFile = ref<File | null>(null)
const uploadForm = reactive({
  targetKey: 'external',
  remark: '',
})

const remarkModalOpen = ref(false)
const remarkTargetId = ref<number | null>(null)
const remarkDraft = ref('')

const detailDrawerOpen = ref(false)
const detailArchive = ref<FleetBackupArchive | null>(null)
const verifyLoading = ref(false)
const verifyResult = ref<FleetBackupVerifyResult | null>(null)

const pruneModalOpen = ref(false)
const pruneDays = ref(30)

const runModalOpen = ref(false)
const runForm = reactive({
  targetKeys: [] as string[],
  includeHistory: false,
  remark: '',
})

const planModalOpen = ref(false)
const editingPlanId = ref<number | null>(null)
const savingPlan = ref(false)
const planForm = reactive({
  name: '',
  allTargets: false,
  targetKeys: [] as string[],
  scheduleType: 'daily' as FleetScheduleType,
  timeOfDay: '03:00',
  weekday: 0,
  intervalHours: 24,
  timezone: Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC',
  retention: 7,
  enabled: true,
  includeHistory: false,
})

const timezoneOptions = [
  'Asia/Shanghai',
  'Asia/Hong_Kong',
  'Asia/Tokyo',
  'Asia/Singapore',
  'UTC',
  'America/Los_Angeles',
  'America/New_York',
  'Europe/London',
].map((v) => ({ value: v }))

const restoreModalOpen = ref(false)
const restoreArchive = ref<FleetBackupArchive | null>(null)
const restoreTargetKey = ref('')
const restorePreviewData = ref<FleetRestorePreviewResult | null>(null)
const previewLoading = ref(false)
const confirmLoading = ref(false)
const restoreConfirmedCheck = ref(false)

const enabledPlansCount = computed(() => store.plans.filter((p) => p.enabled).length)
const restorableTargets = computed(() => store.targets.filter((x) => x.backupSupported))

const coverageHasIssue = computed(() => {
  const c = store.coverage
  if (!c) return false
  return c.neverBackedUp > 0 || c.staleOver7Days > 0 || c.uncovered > 0
})

const coverageNeedsBackupKeys = computed(() => {
  const c = store.coverage
  if (!c) return []
  return c.targets
    .filter((x) => x.backupSupported && x.online && (x.neverBackedUp || x.staleOver7Days))
    .map((x) => x.targetKey)
})

const coverageSummaryText = computed(() => {
  const c = store.coverage
  if (!c) return ''
  const parts: string[] = []
  const never = c.targets.filter((x) => x.backupSupported && x.neverBackedUp).map((x) => x.name)
  const stale = c.targets.filter((x) => x.backupSupported && !x.neverBackedUp && x.staleOver7Days).map((x) => x.name)
  const uncov = c.targets.filter((x) => x.backupSupported && !x.coveredByPlan).map((x) => x.name)
  if (never.length > 0) parts.push(t('backups.coverageNeverItem', { names: never.join(', ') }))
  if (stale.length > 0) parts.push(t('backups.coverageStaleItem', { names: stale.join(', ') }))
  if (uncov.length > 0) parts.push(t('backups.coverageUncoveredItem', { names: uncov.join(', ') }))
  return parts.join(' · ')
})

const recentOkCount = computed(() => {
  const cutoff = Math.floor(Date.now() / 1000) - 86400
  return store.logs.filter((l) => l.startedAt >= cutoff && l.status === 'success').length
})
const recentFailCount = computed(() => {
  const cutoff = Math.floor(Date.now() / 1000) - 86400
  return store.logs.filter((l) => l.startedAt >= cutoff && l.status === 'failed').length
})

const archivePagination = computed(() => ({
  current: archiveFilter.page,
  pageSize: archiveFilter.pageSize,
  total: store.archivesTotal,
  showSizeChanger: true,
}))

const logPagination = computed(() => ({
  current: logFilter.page,
  pageSize: logFilter.pageSize,
  total: store.logsTotal,
  showSizeChanger: true,
}))

const archiveRowSelection = computed(() => ({
  selectedRowKeys: selectedArchiveIds.value,
  onChange: (keys: (string | number)[]) => {
    selectedArchiveIds.value = keys.map(Number)
  },
  getCheckboxProps: (record: FleetBackupArchive) => ({
    disabled: record.locked,
    title: record.locked ? t('backups.lockedNoDeleteHint') : '',
  }),
}))

const archiveColumns = computed(() => [
  { title: t('backups.colTarget'), key: 'target', width: 220 },
  { title: t('backups.colTrigger'), key: 'trigger', width: 90 },
  { title: t('backups.colSchema'), key: 'schema', width: 150 },
  { title: t('backups.colSize'), key: 'size', width: 100 },
  { title: 'SHA256', key: 'sha', width: 130 },
  { title: t('backups.colTime'), key: 'createdAt', width: 165 },
  { title: t('backups.remark'), key: 'remark', width: 150 },
  { title: t('backups.colActions'), key: 'actions', width: 280, align: 'right' as const, fixed: 'right' as const },
])

const planColumns = computed(() => [
  { title: t('backups.planName'), key: 'name', width: 165 },
  { title: t('backups.colTargets'), key: 'targets', width: 230 },
  { title: t('backups.colSchedule'), key: 'schedule', width: 155 },
  { title: t('backups.colNextRun'), key: 'nextRun', width: 165 },
  { title: t('backups.colLastRun'), key: 'lastRun', width: 165 },
  { title: t('backups.retention'), key: 'retention', width: 105 },
  { title: t('backups.colEnabled'), key: 'enabled', width: 80 },
  { title: t('backups.colActions'), key: 'actions', width: 205, align: 'right' as const, fixed: 'right' as const },
])

const logColumns = computed(() => [
  { title: t('backups.colRunId'), key: 'runId', width: 155 },
  { title: t('backups.colAction'), key: 'action', width: 85 },
  { title: t('backups.colTarget'), key: 'target', width: 185 },
  { title: t('backups.colTrigger'), key: 'trigger', width: 85 },
  { title: t('backups.colStatus'), key: 'status', width: 90 },
  { title: t('backups.colSize'), key: 'size', width: 100 },
  { title: t('backups.colDuration'), key: 'duration', width: 95 },
  { title: t('backups.colTime'), key: 'startedAt', width: 165 },
  { title: t('backups.colDetail'), key: 'detail', width: 190 },
  { title: t('backups.colActions'), key: 'actions', width: 90, align: 'right' as const, fixed: 'right' as const },
])

const previewTableColumns = computed(() => [
  { title: t('backups.tableName'), dataIndex: 'name', key: 'name' },
  { title: t('backups.rowCount'), dataIndex: 'rows', key: 'rows', align: 'right' as const, width: 100 },
])

const weekdayOptions = computed(() => [
  t('backups.weekSun'),
  t('backups.weekMon'),
  t('backups.weekTue'),
  t('backups.weekWed'),
  t('backups.weekThu'),
  t('backups.weekFri'),
  t('backups.weekSat'),
])

const detailTables = computed<{ name: string; rows: number }[]>(() => {
  if (verifyResult.value?.tables?.length) return verifyResult.value.tables
  if (!detailArchive.value?.tablesSummary) return []
  try {
    const parsed = JSON.parse(detailArchive.value.tablesSummary)
    return Array.isArray(parsed) ? parsed : []
  } catch {
    return []
  }
})

const roleLabel = (role: string): string => {
  if (role === 'primary') return t('nodes.rolePrimary')
  if (role === 'external') return t('backups.roleExternal')
  return t('nodes.roleSecondary')
}

const roleColor = (role: string): string => {
  if (role === 'primary') return 'blue'
  if (role === 'external') return 'purple'
  return 'default'
}

const triggerLabel = (tr: string): string => {
  if (tr === 'scheduled') return t('backups.triggerScheduled')
  if (tr === 'upload') return t('backups.triggerUpload')
  return t('backups.triggerManual')
}

const triggerColor = (tr: string): string => {
  if (tr === 'scheduled') return 'cyan'
  if (tr === 'upload') return 'purple'
  return 'geekblue'
}

const formatBytes = (bytes: number): string => {
  if (!bytes || bytes <= 0) return '0 B'
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB']
  let val = bytes
  let idx = 0
  while (val >= 1024 && idx < units.length - 1) {
    val /= 1024
    idx++
  }
  return `${val >= 100 || idx === 0 ? val.toFixed(0) : val.toFixed(1)} ${units[idx]}`
}

const formatTime = (unixSec: number): string => {
  if (!unixSec) return '—'
  return new Date(unixSec * 1000).toLocaleString()
}

const targetLabel = (key: string): string => {
  const found = store.targets.find((tgt) => tgt.targetKey === key)
  if (found) return found.role === 'primary' ? `${t('nodes.rolePrimary')}: ${found.name}` : found.name
  return key === 'local' ? t('nodes.rolePrimary') : key
}

const formatSchedule = (p: FleetBackupPlan): string => {
  if (p.scheduleType === 'interval') return t('backups.everyHours', { n: p.intervalHours })
  if (p.scheduleType === 'weekly') return `${weekdayOptions.value[p.weekday] ?? ''} ${p.timeOfDay}`
  return `${t('backups.schedDaily')} ${p.timeOfDay}`
}

const statusColor = (st: string): string => {
  if (st === 'success') return 'success'
  if (st === 'partial' || st === 'skipped') return 'warning'
  if (st === 'failed') return 'error'
  return 'processing'
}

const statusLabel = (st: string): string => {
  if (st === 'success') return t('backups.statusSuccess')
  if (st === 'partial') return t('backups.statusPartial')
  if (st === 'failed') return t('backups.statusFailed')
  if (st === 'skipped') return t('backups.statusSkipped')
  return st || '—'
}

const reloadArchives = (page = archiveFilter.page) => {
  archiveFilter.page = page
  void store.fetchArchives({
    page: archiveFilter.page,
    pageSize: archiveFilter.pageSize,
    targetKey: archiveFilter.targetKey,
    trigger: archiveFilter.trigger,
    search: archiveFilter.search || undefined,
  })
}

const reloadLogs = (page = logFilter.page) => {
  logFilter.page = page
  void store.fetchLogs({
    page: logFilter.page,
    pageSize: logFilter.pageSize,
    action: logFilter.action,
    status: logFilter.status,
    trigger: logFilter.trigger,
    targetKey: logFilter.targetKey,
  })
}

const reloadAll = () => {
  void store.fetchTargets()
  void store.fetchCoverage()
  reloadArchives(archiveFilter.page)
  void store.fetchPlans()
  reloadLogs(logFilter.page)
}

const onArchiveTableChange = (pag: { current?: number; pageSize?: number }) => {
  archiveFilter.pageSize = pag.pageSize ?? 20
  reloadArchives(pag.current ?? 1)
}

const onLogTableChange = (pag: { current?: number; pageSize?: number }) => {
  logFilter.pageSize = pag.pageSize ?? 20
  reloadLogs(pag.current ?? 1)
}

const backfillMissing = async () => {
  const keys = coverageNeedsBackupKeys.value
  if (keys.length === 0) return
  const msg = await store.runBackup({ targetKeys: keys, remark: 'coverage-backfill' })
  if (msg.success && msg.obj) {
    const okN = msg.obj.results.filter((r) => r.status === 'success').length
    const failN = msg.obj.results.length - okN
    push.success({ message: failN === 0 ? t('backups.runDoneAll', { ok: okN }) : t('backups.runDonePartial', { ok: okN, fail: failN }) })
    reloadAll()
  } else {
    push.error({ message: msg.msg || t('failed') })
  }
}

const openUploadModal = () => {
  uploadFile.value = null
  uploadForm.targetKey = 'external'
  uploadForm.remark = ''
  if (uploadInputRef.value) uploadInputRef.value.value = ''
  uploadModalOpen.value = true
}

const onUploadFileChange = (ev: Event) => {
  const input = ev.target as HTMLInputElement
  uploadFile.value = input.files?.[0] ?? null
}

const submitUpload = async () => {
  if (!uploadFile.value) {
    push.warning({ message: t('backups.uploadFileRequired') })
    return
  }
  const fd = new FormData()
  fd.append('file', uploadFile.value)
  fd.append('targetKey', uploadForm.targetKey)
  fd.append('remark', uploadForm.remark.trim())
  const msg = await store.uploadArchive(fd)
  if (msg.success) {
    push.success({ message: t('backups.uploadSuccess') })
    uploadModalOpen.value = false
    reloadAll()
  } else {
    push.error({ message: msg.msg || t('failed') })
  }
}

const toggleLock = async (arc: FleetBackupArchive) => {
  const msg = await store.updateArchive(arc.id, { locked: !arc.locked })
  if (msg.success) {
    push.success({ message: t('backups.saved') })
    selectedArchiveIds.value = selectedArchiveIds.value.filter((id) => id !== arc.id)
    reloadArchives()
  } else {
    push.error({ message: msg.msg || t('failed') })
  }
}

const openRemarkModal = (arc: FleetBackupArchive) => {
  remarkTargetId.value = arc.id
  remarkDraft.value = arc.remark || ''
  remarkModalOpen.value = true
}

const submitRemark = async () => {
  if (!remarkTargetId.value) return
  const msg = await store.updateArchive(remarkTargetId.value, { remark: remarkDraft.value.trim() })
  if (msg.success) {
    push.success({ message: t('backups.saved') })
    remarkModalOpen.value = false
    reloadArchives()
  } else {
    push.error({ message: msg.msg || t('failed') })
  }
}

const confirmBatchDelete = () => {
  const ids = [...selectedArchiveIds.value]
  if (ids.length === 0) return
  Modal.confirm({
    title: t('backups.batchDeleteTitle', { count: ids.length }),
    content: t('backups.batchDeleteDesc'),
    okType: 'danger',
    onOk: async () => {
      const msg = await store.batchDeleteArchives(ids)
      if (msg.success && msg.obj) {
        push.success({
          message: t('backups.batchDeleteResult', {
            deleted: msg.obj.deletedIds.length,
            locked: msg.obj.skippedLockedIds.length,
          }),
        })
        selectedArchiveIds.value = []
        reloadAll()
      } else {
        push.error({ message: msg.msg || t('failed') })
      }
    },
  })
}

const openDetailDrawer = (arc: FleetBackupArchive) => {
  detailArchive.value = arc
  verifyResult.value = null
  detailDrawerOpen.value = true
}

const runVerify = async () => {
  if (!detailArchive.value) return
  verifyLoading.value = true
  try {
    const msg = await store.verifyArchive(detailArchive.value.id)
    if (msg.success && msg.obj) {
      verifyResult.value = msg.obj
    } else {
      push.error({ message: msg.msg || t('failed') })
    }
  } finally {
    verifyLoading.value = false
  }
}

const canRetryLog = (log: FleetBackupLog): boolean => {
  if (log.action !== 'backup' || log.status !== 'failed') return false
  if (log.trigger === 'upload') return false
  const tgt = store.targets.find((x) => x.targetKey === log.targetKey)
  return Boolean(tgt && tgt.backupSupported && tgt.online)
}

const retryFailedLog = async (log: FleetBackupLog) => {
  const msg = await store.runBackup({ targetKeys: [log.targetKey], remark: `retry:${log.runId}` })
  if (msg.success && msg.obj) {
    const okN = msg.obj.results.filter((r) => r.status === 'success').length
    push.success({ message: okN > 0 ? t('backups.runDoneAll', { ok: okN }) : t('failed') })
    reloadAll()
  } else {
    push.error({ message: msg.msg || t('failed') })
  }
}

const submitPruneLogs = async () => {
  const msg = await store.pruneLogs(pruneDays.value)
  if (msg.success && msg.obj) {
    push.success({ message: t('backups.pruneLogsDone', { count: msg.obj.deletedCount }) })
    pruneModalOpen.value = false
    reloadLogs(1)
  } else {
    push.error({ message: msg.msg || t('failed') })
  }
}

const openRunModal = () => {
  runForm.targetKeys = store.targets.filter((x) => x.backupSupported && x.online).map((x) => x.targetKey)
  runForm.includeHistory = false
  runForm.remark = ''
  runModalOpen.value = true
}

const selectAllSupportedForRun = () => {
  runForm.targetKeys = store.targets.filter((x) => x.backupSupported && x.online).map((x) => x.targetKey)
}

const selectAllSupportedForPlan = () => {
  planForm.targetKeys = store.targets.filter((x) => x.backupSupported).map((x) => x.targetKey)
}

const submitRunBackup = async () => {
  if (runForm.targetKeys.length === 0) {
    push.warning({ message: t('backups.selectAtLeastOne') })
    return
  }
  const msg = await store.runBackup({
    targetKeys: runForm.targetKeys,
    includeHistory: runForm.includeHistory,
    remark: runForm.remark,
  })
  if (msg.success && msg.obj) {
    runModalOpen.value = false
    const okN = msg.obj.results.filter((r) => r.status === 'success').length
    const failN = msg.obj.results.length - okN
    if (failN === 0) {
      push.success({ message: t('backups.runDoneAll', { ok: okN }) })
    } else {
      push.warning({ message: t('backups.runDonePartial', { ok: okN, fail: failN }) })
    }
    reloadAll()
  } else {
    push.error({ message: msg.msg || t('failed') })
  }
}

const downloadArchive = (arc: FleetBackupArchive) => {
  window.open(`./api/fleetBackups/archives/${arc.id}/download`, '_blank', 'noopener')
}

const confirmDeleteArchive = (arc: FleetBackupArchive) => {
  Modal.confirm({
    title: t('backups.deleteArchiveTitle'),
    content: t('backups.deleteArchiveDesc', { name: arc.targetName }),
    okType: 'danger',
    onOk: async () => {
      const msg = await store.deleteArchive(arc.id)
      if (msg.success) {
        push.success({ message: t('backups.deleted') })
        reloadAll()
      } else {
        push.error({ message: msg.msg || t('failed') })
      }
    },
  })
}

const openCreatePlanModal = (preselected?: string[]) => {
  editingPlanId.value = null
  planForm.name = ''
  planForm.allTargets = !preselected || preselected.length === 0
  planForm.targetKeys = preselected && preselected.length > 0
    ? [...preselected]
    : store.targets.filter((x) => x.backupSupported).map((x) => x.targetKey)
  planForm.scheduleType = 'daily'
  planForm.timeOfDay = '03:00'
  planForm.weekday = 0
  planForm.intervalHours = 24
  planForm.timezone = Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC'
  planForm.retention = 7
  planForm.enabled = true
  planForm.includeHistory = false
  planModalOpen.value = true
}

const openEditPlanModal = (p: FleetBackupPlan) => {
  editingPlanId.value = p.id
  planForm.name = p.name
  const isAll = Boolean(p.allTargets) || parsePlanTargetKeys(p.targetsJson).includes('*')
  planForm.allTargets = isAll
  planForm.targetKeys = isAll ? [] : parsePlanTargetKeys(p.targetsJson)
  planForm.scheduleType = p.scheduleType
  planForm.timeOfDay = p.timeOfDay || '03:00'
  planForm.weekday = p.weekday ?? 0
  planForm.intervalHours = p.intervalHours || 24
  planForm.timezone = p.timezone || ''
  planForm.retention = p.retention || 7
  planForm.enabled = p.enabled
  planForm.includeHistory = p.includeHistory
  planModalOpen.value = true
}

const submitPlan = async () => {
  if (!planForm.name.trim()) {
    push.warning({ message: t('backups.planNameRequired') })
    return
  }
  if (!planForm.allTargets && planForm.targetKeys.length === 0) {
    push.warning({ message: t('backups.selectAtLeastOne') })
    return
  }
  savingPlan.value = true
  try {
    const payload = {
      name: planForm.name.trim(),
      allTargets: planForm.allTargets,
      targetKeys: planForm.allTargets ? ['*'] : [...planForm.targetKeys],
      scheduleType: planForm.scheduleType,
      timeOfDay: planForm.timeOfDay,
      weekday: planForm.weekday,
      intervalHours: planForm.intervalHours,
      timezone: planForm.timezone.trim(),
      retention: planForm.retention,
      enabled: planForm.enabled,
      includeHistory: planForm.includeHistory,
    }
    const msg = editingPlanId.value
      ? await store.updatePlan(editingPlanId.value, payload)
      : await store.createPlan(payload)
    if (msg.success) {
      push.success({ message: t('backups.saved') })
      planModalOpen.value = false
      void store.fetchCoverage()
    } else {
      push.error({ message: msg.msg || t('failed') })
    }
  } finally {
    savingPlan.value = false
  }
}

const togglePlan = async (p: FleetBackupPlan, enabled: boolean) => {
  const msg = await store.updatePlan(p.id, { enabled })
  if (msg.success) {
    void store.fetchCoverage()
  } else {
    push.error({ message: msg.msg || t('failed') })
  }
}

const doRunPlanNow = async (p: FleetBackupPlan) => {
  const msg = await store.runPlanNow(p.id)
  if (msg.success && msg.obj) {
    const okN = msg.obj.results.filter((r) => r.status === 'success').length
    const failN = msg.obj.results.length - okN
    push.success({ message: failN === 0 ? t('backups.runDoneAll', { ok: okN }) : t('backups.runDonePartial', { ok: okN, fail: failN }) })
    reloadAll()
  } else {
    push.error({ message: msg.msg || t('failed') })
  }
}

const confirmDeletePlan = (p: FleetBackupPlan) => {
  Modal.confirm({
    title: t('backups.deletePlanTitle'),
    content: t('backups.deletePlanDesc', { name: p.name }),
    okType: 'danger',
    onOk: async () => {
      const msg = await store.deletePlan(p.id)
      if (msg.success) {
        push.success({ message: t('backups.deleted') })
        void store.fetchCoverage()
      } else {
        push.error({ message: msg.msg || t('failed') })
      }
    },
  })
}

const openRestoreModal = (arc: FleetBackupArchive) => {
  restoreArchive.value = arc
  const hasOriginal = restorableTargets.value.some((x) => x.targetKey === arc.targetKey)
  restoreTargetKey.value = hasOriginal ? arc.targetKey : (restorableTargets.value[0]?.targetKey || 'local')
  restorePreviewData.value = null
  restoreConfirmedCheck.value = false
  restoreModalOpen.value = true
}

const resetRestorePreview = () => {
  restorePreviewData.value = null
  restoreConfirmedCheck.value = false
}

const doRestorePreview = async () => {
  if (!restoreArchive.value) return
  previewLoading.value = true
  try {
    const msg = await store.restorePreview(restoreArchive.value.id, restoreTargetKey.value)
    if (msg.success && msg.obj) {
      restorePreviewData.value = msg.obj
      restoreConfirmedCheck.value = false
    } else {
      push.error({ message: msg.msg || t('failed') })
    }
  } finally {
    previewLoading.value = false
  }
}

const doRestoreConfirm = async () => {
  if (!restoreArchive.value || !restorePreviewData.value) return
  confirmLoading.value = true
  try {
    const msg = await store.restoreConfirm(restoreArchive.value.id, restorePreviewData.value.previewToken)
    if (msg.success) {
      push.success({ message: msg.obj?.message || t('backups.restoreSuccess') })
      restoreModalOpen.value = false
      reloadLogs(1)
    } else {
      push.error({ message: msg.msg || t('failed') })
    }
  } finally {
    confirmLoading.value = false
  }
}

const copyText = async (text: string) => {
  try {
    await navigator.clipboard.writeText(text)
    push.success({ message: t('backups.copied') })
  } catch {
    push.error({ message: t('failed') })
  }
}

onMounted(async () => {
  await store.fetchTargets()
  void store.fetchCoverage()
  reloadArchives(1)
  void store.fetchPlans()
  reloadLogs(1)
  if (store.openPlanModalOnEnter) {
    const keys = store.consumePreselectedPlanTargets()
    activeTab.value = 'plans'
    openCreatePlanModal(keys)
  }
})
</script>

<style scoped>
.backups-page {
  display: flex;
  flex-direction: column;
  gap: 12px;
  width: 100%;
  min-width: 0;
}

.tabular {
  font-variant-numeric: tabular-nums;
}

.tight-tag {
  margin-inline-end: 0;
  line-height: 20px;
}

.kpi-grid {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: 12px;
  align-items: stretch;
}

.kpi-card {
  height: 100%;
  min-width: 0;
}

.kpi-card :deep(.ant-card-body) {
  height: 100%;
  display: flex;
  flex-direction: column;
  justify-content: space-between;
  gap: 4px;
  padding: 14px 16px;
}

.kpi-title {
  font-size: 13px;
  line-height: 20px;
  opacity: 0.65;
}

.kpi-value {
  font-size: 22px;
  font-weight: 600;
  line-height: 30px;
}

.kpi-value--pair {
  display: inline-flex;
  align-items: center;
  gap: 6px;
}

.pair-sep {
  opacity: 0.4;
  font-weight: 400;
}

.kpi-sub {
  font-size: 12px;
  line-height: 18px;
  opacity: 0.6;
}

.is-success {
  color: #52c41a;
}

.is-danger {
  color: #ff4d4f;
}

.coverage-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
}

.toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px 12px;
  flex-wrap: wrap;
}

.toolbar-left,
.toolbar-right {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}

.toolbar-search {
  width: 210px;
}

.toolbar-select {
  width: 190px;
}

.toolbar-select-sm {
  width: 125px;
}

.toolbar-btn {
  display: inline-flex;
  align-items: center;
  height: 32px;
}

.fleet-table :deep(.ant-table-cell) {
  vertical-align: middle;
}

.target-cell {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
}

.tags-wrap {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px;
}

.remark-cell {
  display: flex;
  align-items: center;
  gap: 4px;
}

.remark-text {
  max-width: 105px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.actions-cell {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  gap: 6px;
  white-space: nowrap;
}

.sha-chip {
  cursor: pointer;
  font-size: 12px;
}

.sub-text {
  font-size: 12px;
  opacity: 0.65;
}

.detail-ellipsis {
  display: inline-block;
  max-width: 180px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  font-size: 12px;
}

.verify-bar {
  margin: 12px 0;
  display: flex;
  justify-content: flex-end;
}

.target-check-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
  max-height: 220px;
  overflow-y: auto;
  padding: 8px 10px;
  border: 1px solid rgba(128, 128, 128, 0.25);
  border-radius: 6px;
}

.preview-meta {
  display: flex;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 8px;
  font-size: 13px;
}

.wizard-actions {
  display: flex;
  justify-content: flex-end;
  gap: 8px;
  margin-top: 8px;
}

@media (max-width: 960px) {
  .kpi-grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}

@media (max-width: 767px) {
  .toolbar {
    flex-direction: column;
    align-items: stretch;
  }

  .toolbar-search,
  .toolbar-select,
  .toolbar-select-sm {
    width: 100%;
  }
}
</style>
