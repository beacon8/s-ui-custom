<template>
  <div class="nodes-page">
    <!-- KPI Summary Row -->
    <a-row
      :gutter="[12, 12]"
      class="kpi-row"
    >
      <a-col
        :xs="12"
        :sm="8"
        :md="4"
      >
        <a-card
          size="small"
          :bordered="true"
        >
          <a-statistic
            :title="$t('nodes.kpiTotal')"
            :value="nodesStore.nodes.length"
          />
        </a-card>
      </a-col>
      <a-col
        :xs="12"
        :sm="8"
        :md="4"
      >
        <a-card
          size="small"
          :bordered="true"
        >
          <a-statistic
            :title="$t('nodes.kpiOnline')"
            :value="onlineCount"
            :value-style="{ color: '#52c41a' }"
          />
        </a-card>
      </a-col>
      <a-col
        :xs="12"
        :sm="8"
        :md="4"
      >
        <a-card
          size="small"
          :bordered="true"
        >
          <a-statistic
            :title="$t('nodes.kpiOffline')"
            :value="offlineCount"
            :value-style="{ color: offlineCount > 0 ? '#ff4d4f' : undefined }"
          />
        </a-card>
      </a-col>
      <a-col
        :xs="12"
        :sm="12"
        :md="6"
      >
        <a-card
          size="small"
          :bordered="true"
        >
          <a-statistic
            :title="$t('nodes.kpiBandwidth')"
            :value="`↑ ${formatRate(totalUpBps)}  ↓ ${formatRate(totalDownBps)}`"
            :value-style="{ fontSize: '15px' }"
          />
        </a-card>
      </a-col>
      <a-col
        :xs="24"
        :sm="12"
        :md="6"
      >
        <a-card
          size="small"
          :bordered="true"
        >
          <a-statistic
            :title="$t('nodes.kpiOnlineClients')"
            :value="totalOnlineClients"
          />
        </a-card>
      </a-col>
    </a-row>

    <!-- Local Hub Summary Banner -->
    <a-card
      v-if="nodesStore.local"
      size="small"
      class="local-card"
    >
      <div class="local-summary">
        <a-space
          wrap
          :size="12"
        >
          <a-tag color="blue">
            {{ $t('nodes.localHub') }}
          </a-tag>
          <a-typography-text strong>
            {{ nodesStore.local.hostname || $t('nodes.local') }}
          </a-typography-text>
          <a-typography-text
            v-if="nodesStore.local.egressIpv4 || nodesStore.local.egressIpv6"
            type="secondary"
          >
            {{ nodesStore.local.egressIpv4 || nodesStore.local.egressIpv6 }}
          </a-typography-text>
          <a-typography-text type="secondary">
            CPU {{ nodesStore.local.cpuPercent.toFixed(1) }}%
          </a-typography-text>
          <a-typography-text type="secondary">
            MEM {{ formatMem(nodesStore.local.memUsed, nodesStore.local.memTotal) }}
          </a-typography-text>
          <a-typography-text type="secondary">
            ↑ {{ formatRate(nodesStore.local.netUpBps) }} / ↓ {{ formatRate(nodesStore.local.netDownBps) }}
          </a-typography-text>
          <a-typography-text type="secondary">
            {{ $t('nodes.uptime') }}: {{ formatUptime(nodesStore.local.uptimeSeconds) }}
          </a-typography-text>
          <a-tag :color="nodesStore.local.coreRunning ? 'success' : 'default'">
            sing-box {{ nodesStore.local.coreRunning ? $t('nodes.running') : $t('nodes.stopped') }}
          </a-tag>
        </a-space>
        <a-button
          v-if="nodesStore.isRemote"
          size="small"
          type="primary"
          ghost
          @click="enterNode('local')"
        >
          {{ $t('nodes.returnLocal') }}
        </a-button>
      </div>
    </a-card>

    <!-- Toolbar -->
    <a-card size="small">
      <div class="toolbar">
        <a-space wrap>
          <a-input-search
            v-model:value="search"
            :placeholder="$t('nodes.searchPlaceholder')"
            allow-clear
            style="width: 220px;"
          />
          <a-select
            v-model:value="groupFilter"
            :placeholder="$t('nodes.allGroups')"
            allow-clear
            style="width: 160px;"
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
            @click="refreshNow"
          >
            <template #icon>
              <AppIcon name="refresh" />
            </template>
            {{ $t('nodes.refresh') }}
          </a-button>
        </a-space>
        <a-button
          type="primary"
          @click="openCreateModal"
        >
          <template #icon>
            <AppIcon name="plus" />
          </template>
          {{ $t('nodes.addNode') }}
        </a-button>
      </div>

      <!-- Nodes Table -->
      <a-table
        :columns="columns"
        :data-source="filteredNodes"
        :row-key="(r: ManagedNodeView) => r.id"
        :loading="nodesStore.loading && !nodesStore.loaded"
        :pagination="{ pageSize: 20, hideOnSinglePage: true }"
        :scroll="{ x: 1080 }"
        size="middle"
        style="margin-top: 12px;"
      >
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'name'">
            <div class="node-name-cell">
              <a-space :size="6">
                <span
                  class="status-dot"
                  :class="record.online ? 'online' : 'offline'"
                />
                <a-typography-text strong>
                  {{ record.name }}
                </a-typography-text>
                <a-tag
                  v-if="String(record.id) === nodesStore.activeNodeId"
                  color="processing"
                >
                  {{ $t('nodes.current') }}
                </a-tag>
              </a-space>
              <a-space
                :size="4"
                wrap
                style="margin-top: 4px;"
              >
                <a-tag
                  v-if="record.groupName"
                  color="default"
                >
                  {{ record.groupName }}
                </a-tag>
                <a-tag
                  v-if="record.region"
                  color="geekblue"
                >
                  {{ record.region }}
                </a-tag>
                <a-tag :color="modeTagColor(record)">
                  {{ modeLabel(record) }}
                </a-tag>
                <a-tag
                  v-if="!record.enabled"
                  color="warning"
                >
                  {{ $t('nodes.disabled') }}
                </a-tag>
              </a-space>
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
              <div class="egress-cell">
                <div>{{ primaryEgress(record) || '—' }}</div>
                <div
                  v-if="secondaryEgress(record)"
                  class="sub-text"
                >
                  {{ secondaryEgress(record) }}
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
                  size="small"
                  :stroke-color="barColor(record.snapshot.cpuPercent)"
                  style="flex: 1; margin: 0;"
                />
              </div>
              <div class="metric-row">
                <span class="metric-label">MEM</span>
                <a-progress
                  :percent="memPct(record.snapshot)"
                  size="small"
                  :stroke-color="barColor(memPct(record.snapshot))"
                  style="flex: 1; margin: 0;"
                />
              </div>
              <div class="sub-text">
                {{ formatMem(record.snapshot.memUsed, record.snapshot.memTotal) }}
                <span v-if="record.snapshot.diskTotal > 0">
                  · Disk {{ formatMem(record.snapshot.diskUsed, record.snapshot.diskTotal) }}
                </span>
              </div>
            </div>
            <span v-else>—</span>
          </template>

          <template v-else-if="column.key === 'bandwidth'">
            <div
              v-if="record.snapshot"
              class="bw-cell"
            >
              <div>↑ {{ formatRate(record.snapshot.netUpBps) }}</div>
              <div>↓ {{ formatRate(record.snapshot.netDownBps) }}</div>
              <div class="sub-text">
                Σ ↑{{ formatBytes(record.snapshot.netSentTotal) }} / ↓{{ formatBytes(record.snapshot.netRecvTotal) }}
              </div>
            </div>
            <span v-else>—</span>
          </template>

          <template v-else-if="column.key === 'uptime'">
            <div v-if="record.snapshot">
              <div>{{ formatUptime(record.snapshot.uptimeSeconds) }}</div>
              <a-tag
                v-if="record.capability !== 'monitor'"
                :color="record.snapshot.coreRunning ? 'success' : 'default'"
                style="margin-top: 2px;"
              >
                {{ record.snapshot.coreRunning ? $t('nodes.running') : $t('nodes.stopped') }}
              </a-tag>
              <div
                v-if="record.snapshot.appVersion"
                class="sub-text"
              >
                v{{ record.snapshot.appVersion }}
              </div>
            </div>
            <span
              v-else
              class="sub-text"
            >{{ record.lastSeenAt ? formatTime(record.lastSeenAt) : '—' }}</span>
          </template>

          <template v-else-if="column.key === 'summary'">
            <div v-if="record.capability !== 'monitor' && record.snapshot">
              <div>
                {{ $t('nodes.clientsOnline') }}:
                <strong>{{ record.snapshot.clientsOnline }}</strong> / {{ record.snapshot.clientsTotal }}
              </div>
              <div class="sub-text">
                {{ $t('nodes.outbounds') }}: {{ record.snapshot.outboundsTotal }}
              </div>
            </div>
            <span v-else>—</span>
          </template>

          <template v-else-if="column.key === 'actions'">
            <a-space
              wrap
              :size="4"
            >
              <a-button
                v-if="record.capability !== 'monitor' && record.enabled"
                type="primary"
                size="small"
                :disabled="!record.online"
                @click="enterNode(String(record.id))"
              >
                {{ $t('nodes.manage') }}
              </a-button>
              <a-button
                size="small"
                @click="openHistory(record)"
              >
                {{ $t('nodes.trend') }}
              </a-button>
              <a-dropdown trigger="click">
                <a-button size="small">
                  {{ $t('nodes.more') }}
                </a-button>
                <template #overlay>
                  <a-menu>
                    <a-menu-item @click="openEditModal(record)">
                      {{ $t('nodes.edit') }}
                    </a-menu-item>
                    <a-menu-item @click="doRefreshEgress(record)">
                      {{ $t('nodes.refreshIp') }}
                    </a-menu-item>
                    <a-menu-item
                      v-if="record.connectMode === 'agent'"
                      @click="doRotateSecret(record)"
                    >
                      {{ $t('nodes.rotateSecret') }}
                    </a-menu-item>
                    <a-menu-item
                      v-if="record.connectMode === 'pull'"
                      @click="doTestPull(record)"
                    >
                      {{ $t('nodes.testConnection') }}
                    </a-menu-item>
                    <a-menu-divider />
                    <a-menu-item
                      danger
                      @click="doDelete(record)"
                    >
                      {{ $t('nodes.delete') }}
                    </a-menu-item>
                  </a-menu>
                </template>
              </a-dropdown>
            </a-space>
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

    <!-- One-Time Secret & Install Commands Modal -->
    <a-modal
      v-model:open="secretModalOpen"
      :title="$t('nodes.installTitle')"
      :footer="null"
      :width="680"
    >
      <a-alert
        type="warning"
        show-icon
        :message="$t('nodes.secretOnceWarning')"
        style="margin-bottom: 12px;"
      />
      <div
        v-if="secretResult"
        class="cmd-blocks"
      >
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
import type {
  ManagedNodeView,
  NodeCapability,
  NodeConnectMode,
  NodeMetricPoint,
  NodeMetricsSnapshot,
  NodeSecretResult,
} from '@/types/nodes'

ChartJS.register(CategoryScale, LinearScale, PointElement, LineElement, Tooltip, Legend, Filler)

const { t } = useI18n()
const router = useRouter()
const nodesStore = useNodesStore()

const search = ref('')
const groupFilter = ref<string | undefined>(undefined)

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

const historyOpen = ref(false)
const historyLoading = ref(false)
const historyNode = ref<ManagedNodeView | null>(null)
const historyPoints = ref<NodeMetricPoint[]>([])

let pollTimer: ReturnType<typeof setInterval> | undefined

const onlineCount = computed(() => nodesStore.nodes.filter((n) => n.online).length)
const offlineCount = computed(() => nodesStore.nodes.filter((n) => !n.online).length)
const totalUpBps = computed(() => nodesStore.nodes.reduce((sum, n) => sum + (n.online ? n.snapshot?.netUpBps ?? 0 : 0), 0))
const totalDownBps = computed(() => nodesStore.nodes.reduce((sum, n) => sum + (n.online ? n.snapshot?.netDownBps ?? 0 : 0), 0))
const totalOnlineClients = computed(() => nodesStore.nodes.reduce((sum, n) => sum + (n.online && n.capability !== 'monitor' ? n.snapshot?.clientsOnline ?? 0 : 0), 0))

const filteredNodes = computed(() => {
  const q = search.value.trim().toLowerCase()
  return nodesStore.nodes.filter((n) => {
    if (groupFilter.value && n.groupName !== groupFilter.value) return false
    if (!q) return true
    return [n.name, n.groupName, n.region, n.displayEgressIp, n.snapshot?.egressIpv4, n.snapshot?.egressIpv6, n.remark]
      .some((v) => String(v ?? '').toLowerCase().includes(q))
  })
})

const columns = computed(() => [
  { title: t('nodes.colName'), key: 'name', width: 220 },
  { title: t('nodes.colEgress'), key: 'egress', width: 165 },
  { title: t('nodes.colCpuMem'), key: 'cpuMem', width: 200 },
  { title: t('nodes.colBandwidth'), key: 'bandwidth', width: 165 },
  { title: t('nodes.colUptime'), key: 'uptime', width: 120 },
  { title: t('nodes.colSummary'), key: 'summary', width: 130 },
  { title: t('nodes.colActions'), key: 'actions', width: 185, fixed: 'right' as const },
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

const primaryEgress = (n: ManagedNodeView): string => n.displayEgressIp || n.snapshot?.egressIpv4 || n.snapshot?.egressIpv6 || ''
const secondaryEgress = (n: ManagedNodeView): string => {
  const prim = primaryEgress(n)
  const v6 = n.snapshot?.egressIpv6
  if (v6 && v6 !== prim) return v6
  const v4 = n.snapshot?.egressIpv4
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
  void nodesStore.fetchNodes()
  startPoll()
})

onUnmounted(() => {
  stopPoll()
})
</script>

<style scoped>
.nodes-page {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.local-summary {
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
  gap: 12px;
  flex-wrap: wrap;
}

.status-dot {
  display: inline-block;
  width: 8px;
  height: 8px;
  border-radius: 50%;
}

.status-dot.online {
  background-color: #52c41a;
  box-shadow: 0 0 0 2px rgba(82, 196, 26, 0.2);
}

.status-dot.offline {
  background-color: #bfbfbf;
}

.metric-cell {
  display: flex;
  flex-direction: column;
  gap: 2px;
}

.metric-row {
  display: flex;
  align-items: center;
  gap: 6px;
}

.metric-label {
  font-size: 11px;
  width: 30px;
  opacity: 0.7;
}

.sub-text {
  font-size: 12px;
  opacity: 0.65;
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
</style>
