<template>
  <div class="nodes-page">
    <!-- KPI Summary Row (5 equal-width, equal-height cards) -->
    <div class="kpi-grid">
      <a-card
        size="small"
        :bordered="true"
        class="kpi-card"
      >
        <div class="kpi-title">
          {{ $t('nodes.kpiTotal') }}
        </div>
        <div class="kpi-value tabular">
          {{ nodesStore.nodes.length + (nodesStore.local ? 1 : 0) }}
          <span class="kpi-inline-sub">
            {{ $t('nodes.primarySecondaryCount', { primary: nodesStore.local ? 1 : 0, secondary: nodesStore.nodes.length }) }}
          </span>
        </div>
      </a-card>

      <a-card
        size="small"
        :bordered="true"
        class="kpi-card"
      >
        <div class="kpi-title">
          {{ $t('nodes.kpiOnline') }}
        </div>
        <div class="kpi-value tabular is-success">
          {{ onlineCount + (nodesStore.local ? 1 : 0) }}
        </div>
      </a-card>

      <a-card
        size="small"
        :bordered="true"
        class="kpi-card"
      >
        <div class="kpi-title">
          {{ $t('nodes.kpiOffline') }}
        </div>
        <div
          class="kpi-value tabular"
          :class="{ 'is-danger': offlineCount > 0 }"
        >
          {{ offlineCount }}
        </div>
      </a-card>

      <a-card
        size="small"
        :bordered="true"
        class="kpi-card kpi-card--bw"
      >
        <div class="kpi-title">
          {{ $t('nodes.kpiBandwidth') }}
        </div>
        <div class="kpi-value kpi-value--bw tabular">
          <span class="bw-pair">↑ {{ formatRate(totalUpBps) }}</span>
          <span class="bw-pair">↓ {{ formatRate(totalDownBps) }}</span>
        </div>
      </a-card>

      <a-card
        size="small"
        :bordered="true"
        class="kpi-card"
      >
        <div class="kpi-title">
          {{ $t('nodes.kpiOnlineClients') }}
        </div>
        <div class="kpi-value tabular">
          {{ totalOnlineClients }}
        </div>
      </a-card>
    </div>

    <!-- Toolbar + Unified Primary/Secondary Table -->
    <a-card
      size="small"
      class="table-card"
    >
      <div class="toolbar">
        <div class="toolbar-left">
          <a-input-search
            v-model:value="search"
            :placeholder="$t('nodes.searchPlaceholder')"
            allow-clear
            class="toolbar-search"
          />
          <a-select
            v-model:value="groupFilter"
            :placeholder="$t('nodes.allGroups')"
            allow-clear
            class="toolbar-select"
          >
            <a-select-option
              v-for="grp in nodesStore.groups"
              :key="grp"
              :value="grp"
            >
              {{ grp }}
            </a-select-option>
          </a-select>
          <a-button
            :loading="nodesStore.loading"
            class="toolbar-btn"
            @click="refreshNow"
          >
            <template #icon>
              <AppIcon name="refresh" />
            </template>
            {{ $t('nodes.refresh') }}
          </a-button>
          <template v-if="selectedKeys.length > 0">
            <a-button
              type="primary"
              ghost
              class="toolbar-btn"
              :loading="backupsStore.running"
              @click="backupSelected"
            >
              <template #icon>
                <AppIcon name="backup-restore" />
              </template>
              {{ $t('nodes.backupSelected', { count: selectedKeys.length }) }}
            </a-button>
            <a-button
              class="toolbar-btn"
              @click="scheduleSelected"
            >
              <template #icon>
                <AppIcon name="calendar" />
              </template>
              {{ $t('nodes.scheduleSelected', { count: selectedKeys.length }) }}
            </a-button>
          </template>
        </div>

        <div class="toolbar-right">
          <a-button
            class="toolbar-btn"
            @click="router.push('/backups')"
          >
            <template #icon>
              <AppIcon name="backup-restore" />
            </template>
            {{ $t('pages.backups') }}
          </a-button>
          <a-button
            type="primary"
            class="toolbar-btn"
            @click="openCreateModal"
          >
            <template #icon>
              <AppIcon name="plus" />
            </template>
            {{ $t('nodes.addNode') }}
          </a-button>
        </div>
      </div>

      <!-- Unified Server Table (Primary pinned on top) -->
      <a-table
        class="nodes-table"
        :columns="columns"
        :data-source="unifiedRows"
        :row-key="(r: UnifiedServerRow) => r.rowKey"
        :row-class-name="(r: UnifiedServerRow) => r.role === 'primary' ? 'row-primary' : ''"
        :row-selection="rowSelection"
        :loading="nodesStore.loading && !nodesStore.loaded"
        :pagination="{ pageSize: 20, hideOnSinglePage: true }"
        :scroll="{ x: 1180 }"
        size="middle"
        style="margin-top: 12px;"
      >
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'name'">
            <div class="node-name-cell">
              <div class="node-name-line">
                <span
                  class="status-dot"
                  :class="record.online ? 'online' : 'offline'"
                />
                <a-typography-text
                  strong
                  class="node-title"
                >
                  {{ record.name }}
                </a-typography-text>
                <a-tag
                  v-if="record.role === 'primary' && !nodesStore.isRemote"
                  color="processing"
                  class="tight-tag"
                >
                  {{ $t('nodes.current') }}
                </a-tag>
                <a-tag
                  v-else-if="record.role === 'secondary' && record.node && String(record.node.id) === nodesStore.activeNodeId"
                  color="processing"
                  class="tight-tag"
                >
                  {{ $t('nodes.current') }}
                </a-tag>
              </div>
              <div class="node-tags-line">
                <a-tag
                  :color="record.role === 'primary' ? 'blue' : 'default'"
                  class="tight-tag"
                >
                  {{ record.role === 'primary' ? $t('nodes.rolePrimary') : $t('nodes.roleSecondary') }}
                </a-tag>
                <a-tag
                  v-if="record.node?.groupName"
                  color="default"
                  class="tight-tag"
                >
                  {{ record.node.groupName }}
                </a-tag>
                <a-tag
                  v-if="record.node?.region"
                  color="geekblue"
                  class="tight-tag"
                >
                  {{ record.node.region }}
                </a-tag>
                <a-tag
                  v-if="record.node"
                  :color="modeTagColor(record.node)"
                  class="tight-tag"
                >
                  {{ modeLabel(record.node) }}
                </a-tag>
                <a-tag
                  v-if="record.node && !record.node.enabled"
                  color="warning"
                  class="tight-tag"
                >
                  {{ $t('nodes.disabled') }}
                </a-tag>
              </div>
            </div>
          </template>

          <template v-else-if="column.key === 'egress'">
            <a-tooltip>
              <template #title>
                <div>{{ $t('nodes.probedV4') }}: {{ record.snapshot?.egressIpv4 || '—' }}</div>
                <div>{{ $t('nodes.probedV6') }}: {{ record.snapshot?.egressIpv6 || '—' }}</div>
                <div v-if="record.snapshot?.localIpv4?.length">
                  {{ $t('nodes.localIps') }}: {{ record.snapshot.localIpv4.join(', ') }}
                </div>
                <div v-if="record.snapshot?.egressUpdatedAt">
                  {{ $t('nodes.updatedAt') }}: {{ formatTime(record.snapshot.egressUpdatedAt) }}
                </div>
              </template>
              <div class="egress-cell tabular">
                <div class="cell-primary">
                  {{ rowPrimaryEgress(record) || '—' }}
                </div>
                <div
                  v-if="rowSecondaryEgress(record)"
                  class="sub-text"
                >
                  {{ rowSecondaryEgress(record) }}
                </div>
              </div>
            </a-tooltip>
          </template>

          <template v-else-if="column.key === 'cpuMem'">
            <div
              v-if="record.snapshot"
              class="metric-cell"
            >
              <div class="metric-row">
                <span class="metric-label">CPU</span>
                <a-progress
                  :percent="roundPct(record.snapshot.cpuPercent)"
                  :show-info="false"
                  size="small"
                  :stroke-color="barColor(record.snapshot.cpuPercent)"
                  class="metric-bar"
                />
                <span class="metric-pct tabular">
                  {{ roundPct(record.snapshot.cpuPercent).toFixed(1) }}%
                </span>
              </div>
              <div class="metric-row">
                <span class="metric-label">MEM</span>
                <a-progress
                  :percent="memPct(record.snapshot)"
                  :show-info="false"
                  size="small"
                  :stroke-color="barColor(memPct(record.snapshot))"
                  class="metric-bar"
                />
                <span class="metric-pct tabular">
                  {{ memPct(record.snapshot).toFixed(1) }}%
                </span>
              </div>
              <div class="sub-text tabular metric-detail">
                {{ formatMem(record.snapshot.memUsed, record.snapshot.memTotal) }}
                <span v-if="record.snapshot.diskTotal > 0">
                  · Disk {{ formatMem(record.snapshot.diskUsed, record.snapshot.diskTotal) }}
                </span>
              </div>
            </div>
            <span
              v-else
              class="sub-text"
            >—</span>
          </template>

          <template v-else-if="column.key === 'bandwidth'">
            <div
              v-if="record.snapshot"
              class="bw-cell tabular"
            >
              <div class="bw-line">
                ↑ {{ formatRate(record.snapshot.netUpBps) }}
              </div>
              <div class="bw-line">
                ↓ {{ formatRate(record.snapshot.netDownBps) }}
              </div>
              <div class="sub-text">
                Σ ↑{{ formatBytes(record.snapshot.netSentTotal) }} / ↓{{ formatBytes(record.snapshot.netRecvTotal) }}
              </div>
            </div>
            <span
              v-else
              class="sub-text"
            >—</span>
          </template>

          <template v-else-if="column.key === 'uptime'">
            <div
              v-if="record.snapshot"
              class="uptime-cell tabular"
            >
              <div class="uptime-row">
                <span class="cell-primary">{{ formatUptime(record.snapshot.uptimeSeconds) }}</span>
              </div>
              <div class="uptime-meta">
                <a-tag
                  v-if="record.capability !== 'monitor'"
                  :color="record.snapshot.coreRunning ? 'success' : 'default'"
                  class="tight-tag"
                >
                  {{ record.snapshot.coreRunning ? $t('nodes.running') : $t('nodes.stopped') }}
                </a-tag>
                <span
                  v-if="record.snapshot.appVersion"
                  class="sub-text"
                >
                  v{{ record.snapshot.appVersion }}
                </span>
              </div>
            </div>
            <span
              v-else
              class="sub-text tabular"
            >{{ record.node?.lastSeenAt ? formatTime(record.node.lastSeenAt) : '—' }}</span>
          </template>

          <template v-else-if="column.key === 'summary'">
            <div
              v-if="record.capability !== 'monitor' && record.snapshot"
              class="summary-cell tabular"
            >
              <div class="cell-primary">
                {{ $t('nodes.clientsOnline') }}:
                <strong>{{ record.snapshot.clientsOnline }}</strong> / {{ record.snapshot.clientsTotal }}
              </div>
              <div class="sub-text">
                {{ $t('nodes.outbounds') }}: {{ record.snapshot.outboundsTotal }}
              </div>
            </div>
            <span
              v-else
              class="sub-text"
            >—</span>
          </template>

          <template v-else-if="column.key === 'actions'">
            <div class="actions-cell">
              <template v-if="record.role === 'primary'">
                <a-button
                  v-if="nodesStore.isRemote"
                  type="primary"
                  size="small"
                  @click="enterNode('local')"
                >
                  {{ $t('nodes.returnLocal') }}
                </a-button>
                <a-button
                  size="small"
                  @click="backupSingle('local')"
                >
                  {{ $t('backups.backupOne') }}
                </a-button>
                <a-button
                  size="small"
                  @click="router.push('/backups')"
                >
                  {{ $t('pages.backups') }}
                </a-button>
              </template>
              <template v-else-if="record.node">
                <a-button
                  v-if="record.node.capability !== 'monitor' && record.node.enabled"
                  type="primary"
                  size="small"
                  :disabled="!record.node.online"
                  @click="enterNode(String(record.node.id))"
                >
                  {{ $t('nodes.manage') }}
                </a-button>
                <a-button
                  size="small"
                  @click="openHistory(record.node)"
                >
                  {{ $t('nodes.trend') }}
                </a-button>
                <a-dropdown trigger="click">
                  <a-button size="small">
                    {{ $t('nodes.more') }}
                  </a-button>
                  <template #overlay>
                    <a-menu>
                      <a-menu-item
                        v-if="record.backupSupported && record.node.online"
                        @click="backupSingle(`node:${record.node.id}`)"
                      >
                        {{ $t('backups.backupOne') }}
                      </a-menu-item>
                      <a-menu-item @click="openEditModal(record.node)">
                        {{ $t('nodes.edit') }}
                      </a-menu-item>
                      <a-menu-item @click="doRefreshEgress(record.node)">
                        {{ $t('nodes.refreshIp') }}
                      </a-menu-item>
                      <a-menu-item
                        v-if="record.node.connectMode === 'agent'"
                        @click="doRotateSecret(record.node)"
                      >
                        {{ $t('nodes.rotateSecret') }}
                      </a-menu-item>
                      <a-menu-item
                        v-if="record.node.connectMode === 'pull'"
                        @click="doTestPull(record.node)"
                      >
                        {{ $t('nodes.testConnection') }}
                      </a-menu-item>
                      <a-menu-divider />
                      <a-menu-item
                        danger
                        @click="doDelete(record.node)"
                      >
                        {{ $t('nodes.delete') }}
                      </a-menu-item>
                    </a-menu>
                  </template>
                </a-dropdown>
              </template>
            </div>
          </template>
        </template>
      </a-table>
    </a-card>

    <!-- Create / Edit Modal -->
    <a-modal
      v-model:open="editModalOpen"
      :title="editingId ? $t('nodes.editNode') : $t('nodes.addNode')"
      :confirm-loading="saving"
      :width="560"
      @ok="submitNode"
    >
      <a-form
        layout="vertical"
        style="margin-top: 12px;"
      >
        <a-row :gutter="12">
          <a-col :span="12">
            <a-form-item
              :label="$t('nodes.fieldName')"
              required
            >
              <a-input v-model:value="form.name" />
            </a-form-item>
          </a-col>
          <a-col :span="12">
            <a-form-item :label="$t('nodes.fieldRegion')">
              <a-input
                v-model:value="form.region"
                placeholder="SG / JP / US"
              />
            </a-form-item>
          </a-col>
        </a-row>

        <a-row :gutter="12">
          <a-col :span="12">
            <a-form-item :label="$t('nodes.fieldGroup')">
              <a-input
                v-model:value="form.groupName"
                :placeholder="$t('nodes.fieldGroupPlaceholder')"
              />
            </a-form-item>
          </a-col>
          <a-col :span="12">
            <a-form-item :label="$t('nodes.fieldDisplayEgress')">
              <a-input
                v-model:value="form.displayEgressIp"
                :placeholder="$t('nodes.fieldDisplayEgressPlaceholder')"
              />
            </a-form-item>
          </a-col>
        </a-row>

        <a-row
          v-if="!editingId"
          :gutter="12"
        >
          <a-col :span="12">
            <a-form-item :label="$t('nodes.fieldConnectMode')">
              <a-select v-model:value="form.connectMode">
                <a-select-option value="agent">
                  {{ $t('nodes.modeAgent') }}
                </a-select-option>
                <a-select-option value="pull">
                  {{ $t('nodes.modePull') }}
                </a-select-option>
              </a-select>
            </a-form-item>
          </a-col>
          <a-col
            v-if="form.connectMode === 'agent'"
            :span="12"
          >
            <a-form-item :label="$t('nodes.fieldCapability')">
              <a-select v-model:value="form.capability">
                <a-select-option value="panel">
                  {{ $t('nodes.capPanel') }}
                </a-select-option>
                <a-select-option value="monitor">
                  {{ $t('nodes.capMonitor') }}
                </a-select-option>
                <a-select-option value="relay">
                  {{ $t('nodes.capRelay') }}
                </a-select-option>
              </a-select>
            </a-form-item>
          </a-col>
        </a-row>

        <template v-if="form.connectMode === 'pull'">
          <a-form-item
            :label="$t('nodes.fieldApiUrl')"
            required
          >
            <a-input
              v-model:value="form.apiUrl"
              placeholder="https://1.2.3.4:2095/app/apiv2"
            />
          </a-form-item>
          <a-form-item
            :label="$t('nodes.fieldApiToken')"
            :required="!editingId"
          >
            <a-input-password
              v-model:value="form.apiToken"
              :placeholder="editingId ? $t('nodes.keepTokenHint') : ''"
            />
          </a-form-item>
          <a-form-item>
            <a-checkbox v-model:checked="form.skipTlsVerify">
              {{ $t('nodes.fieldSkipTls') }}
            </a-checkbox>
          </a-form-item>
        </template>

        <a-form-item :label="$t('nodes.fieldRemark')">
          <a-input v-model:value="form.remark" />
        </a-form-item>

        <a-form-item>
          <a-switch v-model:checked="form.enabled" />
          <span style="margin-left: 8px;">{{ $t('nodes.fieldEnabled') }}</span>
        </a-form-item>
      </a-form>
    </a-modal>

    <!-- One-Time Secret & Install Commands Modal (Tabbed: UI / Panel systemd / Monitor systemd / Advanced) -->
    <a-modal
      v-model:open="secretModalOpen"
      :title="$t('nodes.installTitle')"
      :footer="null"
      :width="720"
    >
      <a-alert
        type="warning"
        show-icon
        :message="$t('nodes.secretOnceWarning')"
        style="margin-bottom: 12px;"
      />
      <a-tabs
        v-if="secretResult"
        size="small"
      >
        <a-tab-pane
          key="ui"
          :tab="$t('nodes.tabPanelUi')"
        >
          <a-typography-paragraph type="secondary">
            {{ $t('nodes.panelUiGuide') }}
          </a-typography-paragraph>
          <div class="cmd-blocks">
            <div class="cmd-item">
              <div class="cmd-label">
                <span>Hub URL</span>
                <a-button
                  size="small"
                  @click="copyText(parsedHubUrlFromEnv)"
                >
                  {{ $t('nodes.copy') }}
                </a-button>
              </div>
              <pre class="cmd-pre">{{ parsedHubUrlFromEnv }}</pre>
            </div>
            <div class="cmd-item">
              <div class="cmd-label">
                <span>Node Key</span>
                <a-button
                  size="small"
                  @click="copyText(secretResult.node.nodeKey)"
                >
                  {{ $t('nodes.copy') }}
                </a-button>
              </div>
              <pre class="cmd-pre">{{ secretResult.node.nodeKey }}</pre>
            </div>
            <div class="cmd-item">
              <div class="cmd-label">
                <span>Node Secret</span>
                <a-button
                  size="small"
                  @click="copyText(secretResult.secret || '')"
                >
                  {{ $t('nodes.copy') }}
                </a-button>
              </div>
              <pre class="cmd-pre">{{ secretResult.secret }}</pre>
            </div>
          </div>
        </a-tab-pane>

        <a-tab-pane
          key="panel-systemd"
          :tab="$t('nodes.tabPanelSystemd')"
        >
          <div class="cmd-item">
            <div class="cmd-label">
              <span>{{ $t('nodes.cmdPanelSystemd') }}</span>
              <a-button
                size="small"
                @click="copyText(secretResult.installCommands?.panelSystemd || '')"
              >
                {{ $t('nodes.copy') }}
              </a-button>
            </div>
            <pre class="cmd-pre">{{ secretResult.installCommands?.panelSystemd }}</pre>
          </div>
        </a-tab-pane>

        <a-tab-pane
          key="monitor-systemd"
          :tab="$t('nodes.tabMonitorSystemd')"
        >
          <div class="cmd-blocks">
            <div class="cmd-item">
              <div class="cmd-label">
                <span>{{ $t('nodes.cmdMonitorSystemd') }}</span>
                <a-button
                  size="small"
                  @click="copyText(secretResult.installCommands?.monitorSystemd || '')"
                >
                  {{ $t('nodes.copy') }}
                </a-button>
              </div>
              <pre class="cmd-pre">{{ secretResult.installCommands?.monitorSystemd }}</pre>
            </div>
            <div class="cmd-item">
              <div class="cmd-label">
                <span>{{ $t('nodes.cmdUninstallAgent') }}</span>
                <a-button
                  size="small"
                  @click="copyText(secretResult.installCommands?.uninstallAgent || '')"
                >
                  {{ $t('nodes.copy') }}
                </a-button>
              </div>
              <pre class="cmd-pre">{{ secretResult.installCommands?.uninstallAgent }}</pre>
            </div>
          </div>
        </a-tab-pane>

        <a-tab-pane
          key="advanced"
          :tab="$t('nodes.tabAdvanced')"
        >
          <div class="cmd-blocks">
            <div class="cmd-item">
              <div class="cmd-label">
                <span>{{ $t('nodes.cmdPanelEnv') }}</span>
                <a-button
                  size="small"
                  @click="copyText(secretResult.installCommands?.panelEnv || '')"
                >
                  {{ $t('nodes.copy') }}
                </a-button>
              </div>
              <pre class="cmd-pre">{{ secretResult.installCommands?.panelEnv }}</pre>
            </div>
            <div class="cmd-item">
              <div class="cmd-label">
                <span>{{ $t('nodes.cmdMonitor') }}</span>
                <a-button
                  size="small"
                  @click="copyText(secretResult.installCommands?.monitor || '')"
                >
                  {{ $t('nodes.copy') }}
                </a-button>
              </div>
              <pre class="cmd-pre">{{ secretResult.installCommands?.monitor }}</pre>
            </div>
            <div class="cmd-item">
              <div class="cmd-label">
                <span>{{ $t('nodes.cmdRelay') }}</span>
                <a-button
                  size="small"
                  @click="copyText(secretResult.installCommands?.relay || '')"
                >
                  {{ $t('nodes.copy') }}
                </a-button>
              </div>
              <pre class="cmd-pre">{{ secretResult.installCommands?.relay }}</pre>
            </div>
          </div>
        </a-tab-pane>
      </a-tabs>
    </a-modal>

    <!-- 1-Hour Trend Drawer -->
    <a-drawer
      v-model:open="historyOpen"
      :title="`${historyNode?.name ?? ''} — ${$t('nodes.trend1h')}`"
      :width="640"
    >
      <a-spin :spinning="historyLoading">
        <a-empty
          v-if="!historyLoading && historyPoints.length === 0"
          :description="$t('nodes.noHistory')"
        />
        <div
          v-else
          class="charts-stack"
        >
          <a-card
            size="small"
            :title="$t('nodes.chartCpuMem')"
          >
            <div class="chart-box">
              <Line
                :data="cpuMemChartData"
                :options="percentChartOptions"
              />
            </div>
          </a-card>
          <a-card
            size="small"
            :title="$t('nodes.chartBandwidth')"
          >
            <div class="chart-box">
              <Line
                :data="bwChartData"
                :options="bwChartOptions"
              />
            </div>
          </a-card>
        </div>
      </a-spin>
    </a-drawer>
  </div>
</template>

<script lang="ts" setup>
import { computed, onMounted, onUnmounted, reactive, ref } from 'vue'
import { useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { Modal } from 'ant-design-vue'
import { push } from 'notivue'
import {
  Chart as ChartJS,
  CategoryScale,
  LinearScale,
  PointElement,
  LineElement,
  Tooltip,
  Legend,
  Filler,
  type ChartOptions,
} from 'chart.js'
import { Line } from 'vue-chartjs'
import useNodesStore from '@/store/modules/nodes'
import useFleetBackupsStore from '@/store/modules/fleetBackups'
import type {
  ManagedNodeView,
  NodeCapability,
  NodeConnectMode,
  NodeMetricPoint,
  NodeMetricsSnapshot,
  NodeRole,
  NodeSecretResult,
} from '@/types/nodes'

ChartJS.register(CategoryScale, LinearScale, PointElement, LineElement, Tooltip, Legend, Filler)

interface UnifiedServerRow {
  rowKey: string // "local" | "node:<id>"
  role: NodeRole
  name: string
  online: boolean
  capability: NodeCapability
  backupSupported: boolean
  snapshot?: NodeMetricsSnapshot
  node?: ManagedNodeView
}

const { t } = useI18n()
const router = useRouter()
const nodesStore = useNodesStore()
const backupsStore = useFleetBackupsStore()

const isCompact = ref(typeof window !== 'undefined' ? window.innerWidth < 768 : false)
const onWindowResize = () => {
  if (typeof window === 'undefined') return
  isCompact.value = window.innerWidth < 768
}

const search = ref('')
const groupFilter = ref<string | undefined>(undefined)
const selectedKeys = ref<string[]>([])

const editModalOpen = ref(false)
const editingId = ref<number | null>(null)
const saving = ref(false)
const form = reactive({
  name: '',
  groupName: '',
  region: '',
  connectMode: 'agent' as NodeConnectMode,
  capability: 'panel' as NodeCapability,
  apiUrl: '',
  apiToken: '',
  skipTlsVerify: false,
  displayEgressIp: '',
  remark: '',
  enabled: true,
})

const secretModalOpen = ref(false)
const secretResult = ref<NodeSecretResult | null>(null)
const parsedHubUrlFromEnv = computed(() => {
  const env = secretResult.value?.installCommands?.panelEnv || ''
  const line = env.split('\n').find((l) => l.startsWith('SUI_HUB_URL='))
  return line ? line.slice('SUI_HUB_URL='.length) : window.location.origin
})

const historyOpen = ref(false)
const historyLoading = ref(false)
const historyNode = ref<ManagedNodeView | null>(null)
const historyPoints = ref<NodeMetricPoint[]>([])

let pollTimer: ReturnType<typeof setInterval> | undefined

const onlineCount = computed(() => nodesStore.nodes.filter((n) => n.online).length)
const offlineCount = computed(() => nodesStore.nodes.filter((n) => !n.online).length)
const totalUpBps = computed(() =>
  (nodesStore.local?.netUpBps ?? 0)
  + nodesStore.nodes.reduce((sum, n) => sum + (n.online ? n.snapshot?.netUpBps ?? 0 : 0), 0)
)
const totalDownBps = computed(() =>
  (nodesStore.local?.netDownBps ?? 0)
  + nodesStore.nodes.reduce((sum, n) => sum + (n.online ? n.snapshot?.netDownBps ?? 0 : 0), 0)
)
const totalOnlineClients = computed(() =>
  (nodesStore.local?.clientsOnline ?? 0)
  + nodesStore.nodes.reduce((sum, n) => sum + (n.online && n.capability !== 'monitor' ? n.snapshot?.clientsOnline ?? 0 : 0), 0)
)

const filteredNodes = computed(() => {
  const q = search.value.trim().toLowerCase()
  return nodesStore.nodes.filter((n) => {
    if (groupFilter.value && n.groupName !== groupFilter.value) return false
    if (!q) return true
    return [n.name, n.groupName, n.region, n.displayEgressIp, n.snapshot?.egressIpv4, n.snapshot?.egressIpv6, n.remark]
      .some((v) => String(v ?? '').toLowerCase().includes(q))
  })
})

const unifiedRows = computed<UnifiedServerRow[]>(() => {
  const rows: UnifiedServerRow[] = []
  const q = search.value.trim().toLowerCase()
  if (nodesStore.local && !groupFilter.value) {
    const localName = nodesStore.local.hostname || t('nodes.local')
    const matchLocal = !q || [localName, t('nodes.rolePrimary'), nodesStore.local.egressIpv4, nodesStore.local.egressIpv6]
      .some((v) => String(v ?? '').toLowerCase().includes(q))
    if (matchLocal) {
      rows.push({
        rowKey: 'local',
        role: 'primary',
        name: localName,
        online: true,
        capability: 'panel',
        backupSupported: true,
        snapshot: nodesStore.local,
      })
    }
  }
  for (const n of filteredNodes.value) {
    rows.push({
      rowKey: `node:${n.id}`,
      role: 'secondary',
      name: n.name,
      online: n.online,
      capability: n.capability,
      backupSupported: n.connectMode === 'pull' || n.capability !== 'monitor',
      snapshot: n.snapshot,
      node: n,
    })
  }
  return rows
})

const rowSelection = computed(() => ({
  selectedRowKeys: selectedKeys.value,
  onChange: (keys: (string | number)[]) => {
    selectedKeys.value = keys.map(String)
  },
  getCheckboxProps: (record: UnifiedServerRow) => ({
    disabled: !record.backupSupported,
    title: record.backupSupported ? '' : t('nodes.monitorNoBackupHint'),
  }),
}))

const columns = computed(() => [
  { title: t('nodes.colName'), key: 'name', width: 250 },
  { title: t('nodes.colEgress'), key: 'egress', width: 155 },
  { title: t('nodes.colCpuMem'), key: 'cpuMem', width: 245 },
  { title: t('nodes.colBandwidth'), key: 'bandwidth', width: 170 },
  { title: t('nodes.colUptime'), key: 'uptime', width: 130 },
  { title: t('nodes.colSummary'), key: 'summary', width: 130 },
  {
    title: t('nodes.colActions'),
    key: 'actions',
    width: 225,
    align: 'right' as const,
    fixed: isCompact.value ? undefined : ('right' as const),
  },
])

const roundPct = (v: number): number => Math.min(100, Math.max(0, Math.round(v * 10) / 10))
const memPct = (s: NodeMetricsSnapshot): number => s.memTotal > 0 ? roundPct((s.memUsed * 100) / s.memTotal) : 0
const barColor = (p: number): string => (p >= 90 ? '#ff4d4f' : p >= 75 ? '#faad14' : '#1677ff')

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

const formatRate = (bps: number): string => `${formatBytes(bps)}/s`
const formatMem = (used: number, total: number): string => `${formatBytes(used)} / ${formatBytes(total)}`

const formatUptime = (sec: number): string => {
  if (!sec || sec <= 0) return '—'
  const d = Math.floor(sec / 86400)
  const h = Math.floor((sec % 86400) / 3600)
  const m = Math.floor((sec % 3600) / 60)
  if (d > 0) return `${d}d ${h}h`
  if (h > 0) return `${h}h ${m}m`
  return `${m}m`
}

const formatTime = (unixSec: number): string => {
  if (!unixSec) return ''
  return new Date(unixSec * 1000).toLocaleString()
}

const rowPrimaryEgress = (r: UnifiedServerRow): string =>
  r.node?.displayEgressIp || r.snapshot?.egressIpv4 || r.snapshot?.egressIpv6 || ''

const rowSecondaryEgress = (r: UnifiedServerRow): string => {
  const prim = rowPrimaryEgress(r)
  const v6 = r.snapshot?.egressIpv6
  if (v6 && v6 !== prim) return v6
  const v4 = r.snapshot?.egressIpv4
  if (v4 && v4 !== prim) return v4
  return ''
}

const modeLabel = (n: ManagedNodeView): string => {
  if (n.connectMode === 'pull') return t('nodes.tagPull')
  if (n.capability === 'monitor') return t('nodes.tagMonitor')
  if (n.capability === 'relay') return t('nodes.tagRelay')
  return t('nodes.tagPanel')
}

const modeTagColor = (n: ManagedNodeView): string => {
  if (n.connectMode === 'pull') return 'purple'
  if (n.capability === 'monitor') return 'cyan'
  return 'blue'
}

const refreshNow = () => {
  void nodesStore.fetchNodes()
}

const enterNode = (id: string) => {
  nodesStore.selectNode(id)
  if (id !== 'local') {
    router.push('/')
  }
}

const backupSingle = async (targetKey: string) => {
  const msg = await backupsStore.runBackup({ targetKeys: [targetKey], remark: 'quick-backup' })
  if (msg.success && msg.obj) {
    const okN = msg.obj.results.filter((r) => r.status === 'success').length
    if (okN > 0) {
      push.success({ message: t('backups.runDoneAll', { ok: okN }) })
    } else {
      push.error({ message: msg.obj.results[0]?.error || t('failed') })
    }
  } else {
    push.error({ message: msg.msg || t('failed') })
  }
}

const backupSelected = async () => {
  if (selectedKeys.value.length === 0) return
  const msg = await backupsStore.runBackup({ targetKeys: [...selectedKeys.value] })
  if (msg.success && msg.obj) {
    const okN = msg.obj.results.filter((r) => r.status === 'success').length
    const failN = msg.obj.results.length - okN
    if (failN === 0) {
      push.success({ message: t('backups.runDoneAll', { ok: okN }) })
    } else {
      push.warning({ message: t('backups.runDonePartial', { ok: okN, fail: failN }) })
    }
    selectedKeys.value = []
  } else {
    push.error({ message: msg.msg || t('failed') })
  }
}

const scheduleSelected = () => {
  if (selectedKeys.value.length === 0) return
  backupsStore.setPreselectedPlanTargets(selectedKeys.value)
  router.push('/backups')
}

const openCreateModal = () => {
  editingId.value = null
  Object.assign(form, {
    name: '',
    groupName: '',
    region: '',
    connectMode: 'agent',
    capability: 'panel',
    apiUrl: '',
    apiToken: '',
    skipTlsVerify: false,
    displayEgressIp: '',
    remark: '',
    enabled: true,
  })
  editModalOpen.value = true
}

const openEditModal = (n: ManagedNodeView) => {
  editingId.value = n.id
  Object.assign(form, {
    name: n.name,
    groupName: n.groupName,
    region: n.region,
    connectMode: n.connectMode,
    capability: n.capability,
    apiUrl: n.apiUrl,
    apiToken: '',
    skipTlsVerify: n.skipTlsVerify,
    displayEgressIp: n.displayEgressIp,
    remark: n.remark,
    enabled: n.enabled,
  })
  editModalOpen.value = true
}

const submitNode = async () => {
  saving.value = true
  try {
    if (editingId.value) {
      const msg = await nodesStore.updateNode(editingId.value, {
        name: form.name,
        groupName: form.groupName,
        region: form.region,
        apiUrl: form.connectMode === 'pull' ? form.apiUrl : undefined,
        apiToken: form.connectMode === 'pull' && form.apiToken ? form.apiToken : undefined,
        skipTlsVerify: form.skipTlsVerify,
        displayEgressIp: form.displayEgressIp,
        remark: form.remark,
        enabled: form.enabled,
      })
      if (msg.success) {
        push.success({ message: t('nodes.saved') })
        editModalOpen.value = false
      } else {
        push.error({ message: msg.msg || t('failed') })
      }
    } else {
      const msg = await nodesStore.createNode({
        name: form.name,
        groupName: form.groupName,
        region: form.region,
        connectMode: form.connectMode,
        capability: form.capability,
        apiUrl: form.connectMode === 'pull' ? form.apiUrl : undefined,
        apiToken: form.connectMode === 'pull' ? form.apiToken : undefined,
        skipTlsVerify: form.skipTlsVerify,
        displayEgressIp: form.displayEgressIp,
        remark: form.remark,
        enabled: form.enabled,
      })
      if (msg.success && msg.obj) {
        editModalOpen.value = false
        if (msg.obj.secret && msg.obj.installCommands) {
          secretResult.value = msg.obj
          secretModalOpen.value = true
        } else {
          push.success({ message: t('nodes.saved') })
        }
      } else {
        push.error({ message: msg.msg || t('failed') })
      }
    }
  } finally {
    saving.value = false
  }
}

const doRotateSecret = (n: ManagedNodeView) => {
  Modal.confirm({
    title: t('nodes.rotateConfirmTitle'),
    content: t('nodes.rotateConfirmDesc', { name: n.name }),
    onOk: async () => {
      const msg = await nodesStore.rotateSecret(n.id)
      if (msg.success && msg.obj) {
        secretResult.value = msg.obj
        secretModalOpen.value = true
      } else {
        push.error({ message: msg.msg || t('failed') })
      }
    },
  })
}

const doRefreshEgress = async (n: ManagedNodeView) => {
  const msg = await nodesStore.refreshEgress(n.id)
  if (msg.success) {
    push.success({ message: t('nodes.refreshIpSent') })
    setTimeout(() => void nodesStore.fetchNodes(), 1800)
  } else {
    push.error({ message: msg.msg || t('failed') })
  }
}

const doTestPull = async (n: ManagedNodeView) => {
  const msg = await nodesStore.testNode(n.id)
  if (msg.success) {
    push.success({ message: t('nodes.testOk') })
  } else {
    push.error({ message: msg.msg || t('failed') })
  }
}

const doDelete = (n: ManagedNodeView) => {
  Modal.confirm({
    title: t('nodes.deleteConfirmTitle'),
    content: t('nodes.deleteConfirmDesc', { name: n.name }),
    okType: 'danger',
    onOk: async () => {
      const msg = await nodesStore.deleteNode(n.id)
      if (msg.success) {
        push.success({ message: t('nodes.deleted') })
      } else {
        push.error({ message: msg.msg || t('failed') })
      }
    },
  })
}

const openHistory = async (n: ManagedNodeView) => {
  historyNode.value = n
  historyOpen.value = true
  historyLoading.value = true
  try {
    historyPoints.value = await nodesStore.fetchHistory(n.id)
  } finally {
    historyLoading.value = false
  }
}

const copyText = async (text: string) => {
  try {
    await navigator.clipboard.writeText(text)
    push.success({ message: t('nodes.copied') })
  } catch {
    push.error({ message: t('failed') })
  }
}

const labels = computed(() =>
  historyPoints.value.map((p) => {
    const d = new Date(p.ts * 1000)
    return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}:${String(d.getSeconds()).padStart(2, '0')}`
  })
)

const cpuMemChartData = computed(() => ({
  labels: labels.value,
  datasets: [
    {
      label: 'CPU %',
      data: historyPoints.value.map((p) => roundPct(p.cpu)),
      borderColor: '#1677ff',
      backgroundColor: 'rgba(22, 119, 255, 0.12)',
      tension: 0.25,
      fill: true,
      pointRadius: 0,
    },
    {
      label: 'MEM %',
      data: historyPoints.value.map((p) => roundPct(p.mem)),
      borderColor: '#52c41a',
      backgroundColor: 'rgba(82, 196, 26, 0.12)',
      tension: 0.25,
      fill: true,
      pointRadius: 0,
    },
  ],
}))

const bwChartData = computed(() => ({
  labels: labels.value,
  datasets: [
    {
      label: '↑ Up (KB/s)',
      data: historyPoints.value.map((p) => Math.round((p.upBps / 1024) * 10) / 10),
      borderColor: '#fa8c16',
      tension: 0.25,
      pointRadius: 0,
    },
    {
      label: '↓ Down (KB/s)',
      data: historyPoints.value.map((p) => Math.round((p.downBps / 1024) * 10) / 10),
      borderColor: '#722ed1',
      tension: 0.25,
      pointRadius: 0,
    },
  ],
}))

const percentChartOptions: ChartOptions<'line'> = {
  responsive: true,
  maintainAspectRatio: false,
  interaction: { mode: 'index', intersect: false },
  scales: { y: { min: 0, max: 100 } },
}

const bwChartOptions: ChartOptions<'line'> = {
  responsive: true,
  maintainAspectRatio: false,
  interaction: { mode: 'index', intersect: false },
  scales: { y: { min: 0 } },
}

const startPoll = () => {
  if (pollTimer) return
  pollTimer = setInterval(() => {
    if (typeof document !== 'undefined' && document.hidden) return
    void nodesStore.fetchNodes()
  }, 5000)
}

const stopPoll = () => {
  if (pollTimer) {
    clearInterval(pollTimer)
    pollTimer = undefined
  }
}

onMounted(() => {
  if (typeof window !== 'undefined') {
    window.addEventListener('resize', onWindowResize)
  }
  void nodesStore.fetchNodes()
  startPoll()
})

onUnmounted(() => {
  if (typeof window !== 'undefined') {
    window.removeEventListener('resize', onWindowResize)
  }
  stopPoll()
})
</script>

<style scoped>
.nodes-page {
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

/* 1. KPI Grid: 5 equal-width, equal-height cards flush with content below */
.kpi-grid {
  display: grid;
  grid-template-columns: repeat(5, minmax(0, 1fr));
  gap: 12px;
  align-items: stretch;
  width: 100%;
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
  gap: 6px;
  padding: 14px 16px;
}

.kpi-title {
  font-size: 13px;
  line-height: 20px;
  opacity: 0.65;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.kpi-value {
  font-size: 22px;
  font-weight: 600;
  line-height: 30px;
  min-height: 30px;
  display: flex;
  align-items: baseline;
  flex-wrap: wrap;
  gap: 4px 8px;
}

.kpi-inline-sub {
  font-size: 12px;
  font-weight: 400;
  opacity: 0.65;
  white-space: nowrap;
}

.kpi-value.is-success {
  color: #52c41a;
}

.kpi-value.is-danger {
  color: #ff4d4f;
}

.kpi-value--bw {
  font-size: 15px;
  font-weight: 600;
  line-height: 22px;
  align-items: center;
  gap: 2px 10px;
}

.bw-pair {
  white-space: nowrap;
}

/* 2. Toolbar */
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
  min-width: 0;
}

.toolbar-search {
  width: 220px;
}

.toolbar-select {
  width: 150px;
}

.toolbar-btn {
  display: inline-flex;
  align-items: center;
  height: 32px;
}

/* 3. Unified Table with Primary row highlight */
.table-card {
  width: 100%;
  min-width: 0;
}

.nodes-table :deep(.ant-table-cell) {
  vertical-align: middle;
}

.nodes-table :deep(.row-primary > td) {
  background-color: rgba(22, 119, 255, 0.05) !important;
}

.node-name-cell {
  display: flex;
  flex-direction: column;
  gap: 6px;
  min-width: 0;
}

.node-name-line {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}

.node-title {
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
  line-height: 22px;
}

.node-tags-line {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px;
}

.status-dot {
  display: inline-block;
  width: 8px;
  height: 8px;
  border-radius: 50%;
  flex-shrink: 0;
}

.status-dot.online {
  background-color: #52c41a;
  box-shadow: 0 0 0 2px rgba(82, 196, 26, 0.2);
}

.status-dot.offline {
  background-color: #bfbfbf;
}

.cell-primary {
  line-height: 20px;
  white-space: nowrap;
}

.egress-cell {
  display: flex;
  flex-direction: column;
  gap: 2px;
}

.metric-cell {
  display: flex;
  flex-direction: column;
  gap: 4px;
  padding-right: 16px;
}

.metric-row {
  display: grid;
  grid-template-columns: 34px minmax(88px, 1fr) 52px;
  align-items: center;
  gap: 8px;
}

.metric-label {
  font-size: 11px;
  line-height: 16px;
  opacity: 0.7;
  white-space: nowrap;
}

.metric-bar {
  margin: 0;
  line-height: 1;
}

.metric-bar :deep(.ant-progress-outer) {
  display: flex;
  align-items: center;
}

.metric-pct {
  font-size: 12px;
  line-height: 16px;
  text-align: right;
  white-space: nowrap;
}

.metric-detail {
  line-height: 18px;
}

.bw-cell {
  display: flex;
  flex-direction: column;
  gap: 2px;
  padding-left: 4px;
}

.bw-line {
  line-height: 20px;
  white-space: nowrap;
}

.uptime-cell {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.uptime-meta {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
}

.summary-cell {
  display: flex;
  flex-direction: column;
  gap: 2px;
}

.actions-cell {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  gap: 6px;
  white-space: nowrap;
}

.sub-text {
  font-size: 12px;
  line-height: 18px;
  opacity: 0.65;
  white-space: nowrap;
}

.cmd-blocks {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.cmd-label {
  display: flex;
  align-items: center;
  justify-content: space-between;
  font-weight: 600;
  margin-bottom: 4px;
}

.cmd-pre {
  margin: 0;
  padding: 10px 12px;
  background: rgba(128, 128, 128, 0.1);
  border-radius: 6px;
  font-size: 12px;
  white-space: pre-wrap;
  word-break: break-all;
}

.charts-stack {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.chart-box {
  height: 220px;
}

@media (max-width: 1200px) {
  .kpi-grid {
    grid-template-columns: repeat(3, minmax(0, 1fr));
  }
}

@media (max-width: 767px) {
  .kpi-grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 8px;
  }

  .kpi-card--bw {
    grid-column: span 2;
  }

  .kpi-card :deep(.ant-card-body) {
    padding: 12px;
  }

  .kpi-value {
    font-size: 20px;
    line-height: 26px;
    min-height: 26px;
  }

  .toolbar {
    flex-direction: column;
    align-items: stretch;
  }

  .toolbar-left,
  .toolbar-right {
    width: 100%;
  }

  .toolbar-search,
  .toolbar-select {
    width: 100%;
  }

  .toolbar-btn {
    justify-content: center;
  }
}
</style>
