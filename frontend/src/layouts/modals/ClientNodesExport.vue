<template>
  <a-modal
    :open="visible"
    :width="1440"
    :title="$t('client.exportTitle')"
    :footer="null"
    @cancel="close"
  >
    <a-spin :spinning="loading">
      <div class="export-shell">
        <div class="export-scroll">
          <div class="export-toolbar">
            <div class="export-toolbar-row">
              <div class="export-toolbar-block export-scope">
                <div class="export-label">
                  {{ $t('client.exportScope') }}
                </div>
                <a-radio-group
                  v-model:value="scope"
                  size="small"
                  :disabled="exporting"
                >
                  <a-radio-button value="selected">
                    {{ $t('client.exportSelected', { count: selectedScopeCount }) }}
                  </a-radio-button>
                  <a-radio-button value="filtered">
                    {{ $t('client.exportFiltered', { count: filteredScopeCount }) }}
                  </a-radio-button>
                </a-radio-group>
              </div>
              <div class="export-toolbar-block export-protocols">
                <div class="export-label">
                  {{ $t('protocol') }}
                </div>
                <a-checkbox-group
                  v-model:value="selectedProtocols"
                  :options="protocolOptions"
                  size="small"
                  :disabled="exporting"
                />
                <div class="export-hint">
                  {{ $t('client.exportAllProtocolsHint') }}
                </div>
              </div>
            </div>

            <div class="export-toolbar-row">
              <div class="export-toolbar-block export-short">
                <div class="export-label">
                  {{ $t('client.exportServiceCode') }}
                </div>
                <a-input
                  v-model:value="serviceCode"
                  size="small"
                  :disabled="exporting"
                  placeholder="JP-01"
                  :aria-label="$t('client.exportServiceCode')"
                  @blur="persistServiceCode"
                  @press-enter="persistServiceCode"
                />
              </div>
              <div class="export-toolbar-block export-host">
                <div class="export-label">
                  {{ $t('client.exportSocksAddress') }}
                </div>
                <a-input
                  v-model:value="socksHost"
                  size="small"
                  :disabled="exporting"
                  :status="socksHostError ? 'error' : undefined"
                  :aria-label="$t('client.exportSocksAddress')"
                />
                <div class="export-hint">
                  {{ $t('client.exportSocksAddressHint') }}
                </div>
                <div
                  v-if="socksHostError"
                  class="export-error"
                >
                  {{ socksHostError }}
                </div>
              </div>
            </div>
          </div>

          <a-alert
            v-if="loadError"
            type="error"
            show-icon
            :message="loadError"
          />
          <a-empty
            v-else-if="!rows.length && !loading"
            :description="$t('client.exportNoNodes')"
          />
          <template v-else>
            <a-alert
              v-if="invalidCount"
              type="warning"
              show-icon
              :message="$t('client.exportInvalidHint', { count: invalidCount })"
              style="margin-bottom: 10px;"
            />

            <div class="export-table-bar">
              <div class="export-table-title">
                {{ $t('client.exportTableTitle') }}
                · {{ $t('client.exportPreviewPage', { page: previewPageNumber, total: scopeCount }) }}
              </div>
              <a-space>
                <a-button
                  size="small"
                  :disabled="!canPreviewPrev"
                  @click="previewPrev"
                >
                  {{ $t('client.exportPrevPage') }}
                </a-button>
                <a-button
                  size="small"
                  :disabled="!canPreviewNext"
                  @click="previewNext"
                >
                  {{ $t('client.exportNextPage') }}
                </a-button>
                <a-button
                  size="small"
                  :disabled="exporting"
                  :loading="scopeLoading"
                  @click="reloadScope"
                >
                  {{ $t('client.exportReloadScope') }}
                </a-button>
                <a-button
                  size="small"
                  @click="relayLibraryVisible = true"
                >
                  {{ $t('client.relayLibraryButton', { count: relayLibrary.length }) }}
                </a-button>
              </a-space>
            </div>

            <div
              v-if="multiSocksClients.length"
              class="export-socks-panel"
            >
              <div class="export-label">
                {{ $t('client.exportSocksChoose') }}
              </div>
              <div class="export-socks-list">
                <div
                  v-for="item in multiSocksClients"
                  :key="item.clientId"
                  class="export-socks-row"
                >
                  <span class="export-socks-name">{{ item.clientName }}</span>
                  <a-select
                    :value="socksChoice[item.clientId]"
                    size="small"
                    :disabled="exporting"
                    class="export-socks-select"
                    :options="socksOptions(item.clientId, item.clientName)"
                    :aria-label="$t('client.exportSocksEntry')"
                    @change="(value: any) => onSocksChoiceChange(item.clientId, Number(value))"
                  />
                  <span class="export-socks-value">{{ socksCellForClient(item.clientId) }}</span>
                </div>
              </div>
            </div>

            <a-table
              v-model:expanded-row-keys="expandedRowKeys"
              :columns="columns"
              :data-source="visibleRows"
              :pagination="false"
              row-key="key"
              size="small"
              :scroll="{ x: 980 }"
              :show-expand-column="false"
              :row-class-name="rowClassName"
            >
              <template #bodyCell="{ column, record }">
                <template v-if="column.key === 'client'">
                  <div class="export-client-name">
                    {{ record.clientName }}
                  </div>
                  <div class="export-client-inbound">
                    {{ record.inboundTag }}
                  </div>
                </template>
                <template v-else-if="column.key === 'protocol'">
                  <a-tag>{{ record.protocol.toUpperCase() }}</a-tag>
                </template>
                <template v-else-if="column.key === 'server'">
                  <a-auto-complete
                    :value="record.server"
                    :disabled="exporting"
                    class="export-server-autocomplete"
                    :options="relayOptions"
                    :filter-option="false"
                    size="small"
                    :status="serverError(record) ? 'error' : undefined"
                    :aria-label="$t('client.exportRelayAddress')"
                    @update:value="(value: string) => updateRowEdit(record.key, { server: value })"
                  />
                  <div
                    v-if="serverError(record)"
                    class="export-error"
                  >
                    {{ serverError(record) }}
                  </div>
                  <div
                    v-else-if="relayRemarkFor(record.server)"
                    class="export-relay-remark"
                  >
                    {{ $t('client.relayRemarkLabel') }}: {{ relayRemarkFor(record.server) }}
                  </div>
                </template>
                <template v-else-if="column.key === 'port'">
                  <a-input-number
                    :value="record.serverPort"
                    size="small"
                    :disabled="exporting"
                    :min="1"
                    :max="65535"
                    :precision="0"
                    style="width: 105px;"
                    :status="portError(record) ? 'error' : undefined"
                    :aria-label="$t('client.exportRelayPort')"
                    @update:value="(value: number | string | null) => updateRowEdit(record.key, { serverPort: Number(value ?? 0) })"
                  />
                  <div
                    v-if="portError(record)"
                    class="export-error"
                  >
                    {{ portError(record) }}
                  </div>
                </template>
                <template v-else-if="column.key === 'landing'">
                  <div class="export-landing">
                    {{ ipText(record) }}
                  </div>
                  <div
                    v-if="landingEntry(record)?.outbound"
                    class="export-muted"
                  >
                    {{ landingEntry(record)?.outbound }}
                  </div>
                </template>
                <template v-else-if="column.key === 'connection'">
                  <div class="export-connection">
                    <a-button
                      type="link"
                      size="small"
                      @click="toggleDetail(record.key)"
                    >
                      {{ isExpanded(record.key) ? $t('client.exportHideDetails') : $t('client.exportViewDetails') }}
                    </a-button>
                    <a-button
                      type="link"
                      size="small"
                      :disabled="!socksCell(record)"
                      @click="copyText(socksCell(record))"
                    >
                      {{ $t('client.exportCopySocks') }}
                    </a-button>
                  </div>
                </template>
              </template>

              <template #expandedRowRender="{ record }">
                <div class="export-detail">
                  <div class="export-detail-item">
                    <span class="export-detail-label">{{ $t('client.exportCredential') }}</span>
                    <code class="export-detail-value">{{ record.credential || '—' }}</code>
                    <a-button
                      type="link"
                      size="small"
                      :disabled="!record.credential"
                      @click="copyText(record.credential)"
                    >
                      {{ $t('client.exportCopy') }}
                    </a-button>
                  </div>
                  <div class="export-detail-item">
                    <span class="export-detail-label">{{ $t('client.exportSocksLink') }}</span>
                    <code class="export-detail-value">{{ socksCell(record) || '—' }}</code>
                    <a-button
                      type="link"
                      size="small"
                      :disabled="!socksCell(record)"
                      @click="copyText(socksCell(record))"
                    >
                      {{ $t('client.exportCopy') }}
                    </a-button>
                  </div>
                  <div class="export-detail-item">
                    <span class="export-detail-label">{{ $t('client.exportFinalLink') }}</span>
                    <code class="export-detail-value">{{ rowLink(record) }}</code>
                    <a-button
                      type="link"
                      size="small"
                      @click="copyText(rowLink(record))"
                    >
                      {{ $t('client.exportCopy') }}
                    </a-button>
                  </div>
                </div>
              </template>
            </a-table>
          </template>
        </div>

        <div class="export-footer">
          <div class="export-summary">
            {{ $t('client.exportSummary', { clients: summaryClients, rows: summaryRows }) }}
          </div>
          <div class="export-actions">
            <a-button
              :disabled="exporting"
              @click="close"
            >
              {{ $t('actions.close') }}
            </a-button>
            <a-button
              :disabled="!canExport || invalidCount > 0 || exporting"
              :loading="exporting"
              @click="downloadHtml"
            >
              {{ $t('client.exportDownload') }}
            </a-button>
            <div class="export-zip-action">
              <span class="export-zip-hint">{{ $t('client.exportZipHint') }}</span>
              <a-button
                type="primary"
                :disabled="!canExport || exporting"
                :loading="exporting"
                @click="downloadZip"
              >
                <template v-if="exporting">
                  {{ $t('client.exportZipVolumeProgress', { volume: exportVolume, rows: exportRows }) }}
                </template>
                <template v-else>
                  {{ $t('client.exportDownloadZip') }}
                </template>
              </a-button>
            </div>
          </div>
        </div>
      </div>
    </a-spin>

    <div
      class="export-offscreen"
      aria-hidden="true"
    >
      <!-- One reusable high-resolution renderer; the ZIP loop points it at each
           link in turn instead of keeping one canvas per row in memory. -->
      <QrcodeVue
        :value="qrRenderValue"
        :size="920"
        render-as="canvas"
        :margin="4"
        level="M"
      />
    </div>
  </a-modal>

  <a-modal
    :open="relayLibraryVisible"
    :width="760"
    :title="$t('client.relayLibraryTitle')"
    :footer="null"
    @cancel="closeRelayLibrary"
  >
    <a-alert
      class="relay-library-hint"
      type="info"
      show-icon
      :message="$t('client.relayLibraryHint')"
    />
    <div class="relay-add-row">
      <a-input
        v-model:value="relayDraftAddress"
        class="relay-add-address"
        :placeholder="$t('client.relayAddressPlaceholder')"
        :aria-label="$t('client.relayAddressLabel')"
        @press-enter="addRelayEntry"
      />
      <a-input
        v-model:value="relayDraftRemark"
        class="relay-add-remark"
        :placeholder="$t('client.relayRemarkPlaceholder')"
        :aria-label="$t('client.relayRemarkLabel')"
        @press-enter="addRelayEntry"
      />
      <a-button
        type="primary"
        :disabled="!relayDraftAddress.trim() || !!relayDraftError"
        @click="addRelayEntry"
      >
        {{ $t('client.relayAdd') }}
      </a-button>
    </div>
    <div
      v-if="relayDraftError"
      class="export-error"
      style="margin-bottom: 8px;"
    >
      {{ relayDraftError }}
    </div>

    <a-empty
      v-if="!relayLibrary.length"
      :description="$t('client.relayEmpty')"
    />
    <div
      v-else
      class="relay-list"
    >
      <div
        v-for="entry in relayLibrary"
        :key="entry.address"
        class="relay-row"
      >
        <div class="relay-main">
          <div class="relay-address">
            {{ entry.address }}
          </div>
          <div class="relay-meta">
            {{ $t('client.relayLastUsed') }}: {{ formatRelayUsed(entry.lastUsedAt) }}
          </div>
        </div>
        <a-input
          v-model:value="entry.remark"
          class="relay-remark-input"
          size="small"
          :placeholder="$t('client.relayRemarkPlaceholder')"
          :aria-label="$t('client.relayRemarkLabel')"
          @blur="persistRelayLibrary"
          @press-enter="persistRelayLibrary"
        />
        <a-button
          danger
          type="text"
          size="small"
          @click="removeRelayEntry(entry.address)"
        >
          {{ $t('client.relayDelete') }}
        </a-button>
      </div>
    </div>

    <div class="relay-footer">
      <a-button @click="closeRelayLibrary">
        {{ $t('actions.close') }}
      </a-button>
    </div>
  </a-modal>
</template>

<script setup lang="ts">
import { computed, nextTick, reactive, ref, watch, onUnmounted } from 'vue'
import QrcodeVue from 'qrcode.vue'
import api from '@/plugins/api'
import clientApi, { buildClientFilter, clientError, isSelectionUnavailable } from '@/clients/api'
import { i18n } from '@/locales'
import { push } from 'notivue'
import type { ClientExportItem, ClientFilter, ClientSelection, Link } from '@/types/clients'
import {
  formatNodeAddress,
  isValidNodePort,
  parseNodeAddress,
  rewriteNodeAddress,
} from '@/utils/nodeExport'
import type { OutboundAddressEntry } from '@/utils/outboundAddress'
import {
  assignPngNames,
  buildExportXlsx,
  formatSocksCell,
  isValidSocksHost,
  nodeCredential,
  normalizeSocksHost,
  outboundIpText,
  parseSocksLink,
  protocolOfUri,
  type ExportRow,
  type ExportSheetRow,
  type SheetHeaders,
  type SocksEntry,
} from '@/utils/clientExport'
import {
  findRelayEntry,
  mergeRelayUsage,
  parseRelayLibrary,
  relayOptionLabel,
  removeRelayAddress,
  upsertRelayAddress,
  type RelayAddressEntry,
} from '@/utils/relayAddresses'
import { type ZipEntry } from '@/utils/zip'
import {
  DEFAULT_EXPORT_VOLUME_LIMITS,
  ExportCancelledError,
  htmlExportVolumes,
  zipExportVolumes,
} from '@/clients/exportVolumes'
import {
  createExportPageState,
  ExportPageValidationError,
  ExportRequestError,
  validateExportPage,
  validateExportPreviewPage,
  type ExportTargetSpec,
} from '@/clients/exportPages'
import { drawQrCard, QR_CARD_HEIGHT, QR_CARD_SCALE, QR_CARD_WIDTH } from '@/utils/qrCard'

interface ExportSelectionInput extends ClientSelection {
  excludeIds?: number[]
}

const props = defineProps<{
  visible: boolean
  selectedIds: number[]
  selection: ExportSelectionInput | null
  filter: ClientFilter
}>()

const emit = defineEmits<{ close: [] }>()

const cancelExport = (): void => {
  // Keep the current run id so its catch/finally can report issued volumes and
  // reset the active state; only reopening/unmounting supersedes the run.
  exportCancelled.value = true
}

const close = (): void => {
  if (exporting.value) cancelExport()
  emit('close')
}

const loading = ref(false)
const exporting = ref(false)
const exportProgress = ref(0)
const exportVolume = ref(0)
const exportRows = ref(0)
const exportCancelled = ref(false)
let exportRunId = 0
const loadError = ref('')
const scope = ref<'selected' | 'filtered'>('selected')
const scopeLoading = ref(false)
const selectedProtocols = ref<string[]>([])
const discoveredProtocols = ref<string[]>([])
const rows = ref<ExportRow[]>([])
const addresses = reactive<Record<string, OutboundAddressEntry>>({})
const socksByClient = reactive<Record<number, SocksEntry[]>>({})
const socksChoice = reactive<Record<number, number>>({})
const socksChoiceSignatures = reactive<Record<number, string>>({})
const rowEdits = reactive<Record<string, { server?: string, serverPort?: number }>>({})
const socksHost = ref('')
const serviceCode = ref('')
const persistedServiceCode = ref('')
const qrRenderValue = ref('')
const expandedRowKeys = ref<string[]>([])
const relayLibrary = ref<RelayAddressEntry[]>([])
const persistedRelayLibrary = ref('[]')
const relayLibraryVisible = ref(false)
const relayDraftAddress = ref('')
const relayDraftRemark = ref('')

const frozenFiltered = ref<ClientSelection | null>(null)
let suppressScopeWatch = false
let scopeEpoch = 0
let previewSeq = 0
let unmounted = false

interface ExportRunContext {
  specs: ExportTargetSpec[]
  protocols: string[]
  socksHost: string
  serviceCode: string
  rowEdits: Record<string, { server?: string, serverPort?: number }>
  socksSignatures: Record<number, string>
}

const cloneTargetSpec = (spec: ExportTargetSpec): ExportTargetSpec => ({
  ...spec,
  target: {
    ...(spec.target.ids ? { ids: [...spec.target.ids] } : {}),
    ...(spec.target.selectionId ? { selectionId: spec.target.selectionId } : {}),
    ...(spec.target.excludeIds ? { excludeIds: [...spec.target.excludeIds] } : {}),
  },
  ...(spec.expectedIds ? { expectedIds: [...spec.expectedIds] } : {}),
})

const createExportRunContext = (): ExportRunContext => ({
  specs: currentSpecs.value.map(cloneTargetSpec),
  protocols: [...selectedProtocols.value],
  socksHost: normalizedSocksHost.value,
  serviceCode: serviceCode.value.trim(),
  rowEdits: JSON.parse(JSON.stringify(rowEdits)) as Record<string, { server?: string, serverPort?: number }>,
  socksSignatures: JSON.parse(JSON.stringify(socksChoiceSignatures)) as Record<number, string>,
})
const currentSpecs = ref<ExportTargetSpec[]>([])
const previewSpecIndex = ref(0)
const previewCursor = ref('')
const previewNextCursor = ref('')
const previewHistory = ref<{ specIndex: number, cursor: string }[]>([])
const previewPageNumber = ref(1)
const previewTotal = ref(0)

const selectedScopeCount = computed(() => {
  if (props.selection) return Math.max(0, props.selection.count - (props.selection.excludeIds?.length ?? 0))
  return props.selectedIds.length
})
const filteredScopeCount = computed(() => frozenFiltered.value?.count ?? 0)
const scopeCount = computed(() => scope.value === 'selected' ? selectedScopeCount.value : filteredScopeCount.value)

const protocolOptions = computed(() => discoveredProtocols.value.map(protocol => ({
  label: protocol.toUpperCase(),
  value: protocol,
})))

// No protocol ticked means all protocols. This avoids silently dropping
// protocols that only exist on later preview pages.
const visibleRows = computed(() => selectedProtocols.value.length
  ? rows.value.filter(row => selectedProtocols.value.includes(row.protocol))
  : rows.value)

const normalizedSocksHost = computed(() => normalizeSocksHost(socksHost.value))

const socksHostError = computed(() => {
  const needsSocks = visibleRows.value.some(row => (socksByClient[row.clientId] ?? []).length > 0)
  if (!needsSocks) return ''
  if (!normalizedSocksHost.value) return i18n.global.t('client.exportSocksInvalid')
  return isValidSocksHost(normalizedSocksHost.value) ? '' : i18n.global.t('client.exportSocksInvalid')
})

const invalidCount = computed(() => visibleRows.value.filter(row => rowError(row)).length)

const canExport = computed(() =>
  scopeCount.value > 0 && invalidCount.value === 0 && !socksHostError.value && !loading.value && !loadError.value && !exporting.value,
)

const canPreviewPrev = computed(() => previewHistory.value.length > 0 && !loading.value && !exporting.value)
const canPreviewNext = computed(() => !loading.value && !exporting.value && (
  previewNextCursor.value !== ''
  || previewSpecIndex.value < currentSpecs.value.length - 1
))

const columns = computed(() => [
  { title: i18n.global.t('client.exportClient'), key: 'client', width: 190 },
  { title: i18n.global.t('protocol'), key: 'protocol', width: 90 },
  { title: i18n.global.t('client.exportRelayAddress'), key: 'server', width: 220 },
  { title: i18n.global.t('client.exportRelayPort'), key: 'port', width: 120 },
  { title: i18n.global.t('client.outboundAddress'), key: 'landing', width: 160 },
  { title: i18n.global.t('client.exportConnection'), key: 'connection', width: 190 },
])

const summaryClients = computed(() => new Set(visibleRows.value.map(row => row.clientId)).size)
const summaryRows = computed(() => visibleRows.value.length)

const firstRowIndexByClient = computed(() => {
  const map = new Map<number, number>()
  visibleRows.value.forEach((row, index) => {
    if (!map.has(row.clientId)) map.set(row.clientId, index)
  })
  return map
})

const rowClassName = (record: ExportRow, index: number): string =>
  index > 0 && firstRowIndexByClient.value.get(record.clientId) === index ? 'export-client-separator' : ''

const isExpanded = (key: string): boolean => expandedRowKeys.value.includes(key)
const toggleDetail = (key: string): void => {
  expandedRowKeys.value = isExpanded(key)
    ? expandedRowKeys.value.filter(item => item !== key)
    : [...expandedRowKeys.value, key]
}

const copyText = async (text: string): Promise<void> => {
  if (!text) return
  try {
    await navigator.clipboard.writeText(text)
    push.success({ title: i18n.global.t('success'), message: i18n.global.t('copyToClipboard') })
  } catch {
    push.error({ title: i18n.global.t('failed'), message: i18n.global.t('copyToClipboard') })
  }
}

const rowLink = (row: ExportRow): string => rewriteNodeAddress(row.uri, row.server, row.serverPort)
const rowError = (row: ExportRow): string => {
  const server = serverError(row)
  if (server) return server
  return portError(row)
}
const serverError = (row: ExportRow): string =>
  String(row.server ?? '').trim() ? '' : i18n.global.t('client.exportRelayRequired')
const portError = (row: ExportRow): string =>
  isValidNodePort(Number(row.serverPort)) ? '' : i18n.global.t('client.exportPortInvalid')
const landingEntry = (row: ExportRow): OutboundAddressEntry | null =>
  ((row as ExportRow & { landing?: OutboundAddressEntry | null }).landing ?? addresses[row.clientName] ?? null)
const ipText = (row: ExportRow): string => outboundIpText(landingEntry(row), {
  direct: i18n.global.t('client.outboundDirect'),
  multi: i18n.global.t('client.outboundMulti'),
  split: i18n.global.t('client.outboundSplit'),
  unbound: i18n.global.t('client.outboundUnbound'),
})

const socksEntries = (clientId: number): SocksEntry[] => socksByClient[clientId] ?? []
const socksChoiceOf = (clientId: number): SocksEntry | undefined => {
  const entries = socksEntries(clientId)
  return entries[socksChoice[clientId] ?? 0]
}
const socksCellForClient = (clientId: number): string => {
  const entry = socksChoiceOf(clientId)
  if (!entry) return ''
  return formatSocksCell(normalizedSocksHost.value, entry)
}
const socksCell = (row: ExportRow): string => socksCellForClient(row.clientId)
const socksOptions = (clientId: number, clientName: string) => socksEntries(clientId).map((entry, index) => ({
  label: `${socksLabel(entry, clientName)} · ${entry.port}`,
  value: index,
}))

const socksLabel = (entry: SocksEntry, clientName: string): string => {
  const prefix = `${clientName}-`
  return clientName && entry.label.startsWith(prefix) ? entry.label.slice(prefix.length) : entry.label
}

const multiSocksClients = computed(() => {
  const seen = new Set<number>()
  const result: Array<{ clientId: number, clientName: string }> = []
  for (const row of visibleRows.value) {
    if (seen.has(row.clientId)) continue
    seen.add(row.clientId)
    if (socksEntries(row.clientId).length > 1) {
      result.push({ clientId: row.clientId, clientName: row.clientName })
    }
  }
  return result
})

const relayOptions = computed(() => relayLibrary.value.map(entry => ({
  value: entry.address,
  label: relayOptionLabel(entry),
})))

const relayDraftError = computed(() => {
  const address = relayDraftAddress.value.trim()
  if (!address) return ''
  return upsertCandidateValid(address) ? '' : i18n.global.t('client.relayInvalid')
})

const upsertCandidateValid = (address: string): boolean =>
  parseRelayLibrary(JSON.stringify([{ address, remark: '', lastUsedAt: 0 }])).length > 0

const relayRemarkFor = (address: string): string => findRelayEntry(relayLibrary.value, address)?.remark ?? ''

const formatRelayUsed = (timestamp: number): string => timestamp
  ? new Date(timestamp).toLocaleString()
  : i18n.global.t('client.relayNeverUsed')

const addRelayEntry = async (): Promise<void> => {
  const address = relayDraftAddress.value.trim()
  if (!upsertCandidateValid(address)) return
  relayLibrary.value = upsertRelayAddress(relayLibrary.value, address, relayDraftRemark.value, Date.now())
  relayDraftAddress.value = ''
  relayDraftRemark.value = ''
  await persistRelayLibrary()
}

const closeRelayLibrary = async (): Promise<void> => {
  await persistRelayLibrary()
  relayLibraryVisible.value = false
}

const removeRelayEntry = async (address: string): Promise<void> => {
  relayLibrary.value = removeRelayAddress(relayLibrary.value, address)
  await persistRelayLibrary()
}

const persistRelayLibrary = async (): Promise<void> => {
  const value = JSON.stringify(relayLibrary.value)
  if (value === persistedRelayLibrary.value) return
  try {
    const res = await api.post<{ success: boolean }>('api/save', {
      object: 'settings',
      action: 'set',
      data: JSON.stringify({ relayAddresses: value }),
    })
    if (res.data?.success) persistedRelayLibrary.value = value
  } catch {
    // Keep the in-memory history for this export; a failed save must not block it.
  }
}

const loadSettings = async (epoch = scopeEpoch): Promise<void> => {
  try {
    const res = await api.get<{ success: boolean, obj: Record<string, string> }>('api/settings', {
      timeout: 8000,
    })
    if (epoch !== scopeEpoch || unmounted) return
    if (res.data?.success && res.data.obj) {
      serviceCode.value = res.data.obj.serviceCode ?? ''
      persistedServiceCode.value = serviceCode.value
      relayLibrary.value = parseRelayLibrary(res.data.obj.relayAddresses)
      persistedRelayLibrary.value = JSON.stringify(relayLibrary.value)
      const domain = normalizeSocksHost(res.data.obj.webDomain ?? '')
      if (domain) socksHost.value = domain
    }
  } catch {
    // Fall back to the browser host below.
  }
  if (epoch !== scopeEpoch || unmounted) return
  if (!socksHost.value || !isValidSocksHost(normalizeSocksHost(socksHost.value))) {
    socksHost.value = normalizeSocksHost(window.location.hostname)
  }
}

const persistServiceCode = async (): Promise<void> => {
  const value = serviceCode.value.trim()
  if (value === persistedServiceCode.value) return
  try {
    const res = await api.post<{ success: boolean }>('api/save', {
      object: 'settings',
      action: 'set',
      data: JSON.stringify({ serviceCode: value }),
    })
    if (res.data?.success) persistedServiceCode.value = value
  } catch {
    // Keep the value for this export; the export itself does not depend on it.
  }
}

const socksSignature = (entry: SocksEntry): string =>
  `${entry.label}|${entry.host}|${entry.port}|${entry.username}|${entry.password}`

const hashLinkUri = (uri: string): string => {
  let hash = 0x811c9dc5
  for (let i = 0; i < uri.length; i++) {
    hash ^= uri.charCodeAt(i)
    hash = Math.imul(hash, 0x01000193)
  }
  return `${(hash >>> 0).toString(16).padStart(8, '0')}-${uri.length}`
}

const updateRowEdit = (key: string, patch: { server?: string, serverPort?: number }): void => {
  if (exporting.value) return
  rowEdits[key] = { ...(rowEdits[key] ?? {}), ...patch }
  const row = rows.value.find(item => item.key === key)
  if (!row) return
  if (patch.server !== undefined) row.server = patch.server
  if (patch.serverPort !== undefined) row.serverPort = patch.serverPort
}

const applyRowEdit = (
  row: ExportRow,
  edits: Record<string, { server?: string, serverPort?: number }> = rowEdits,
): ExportRow => {
  const edit = edits[row.key]
  if (!edit) return row
  return {
    ...row,
    ...(edit.server !== undefined ? { server: edit.server } : {}),
    ...(edit.serverPort !== undefined ? { serverPort: edit.serverPort } : {}),
  }
}

const resolveSocksIndex = (
  clientId: number,
  entries: SocksEntry[],
  signatures: Record<number, string> = socksChoiceSignatures,
): number => {
  const chosen = signatures[clientId]
  if (!chosen) return 0
  const index = entries.findIndex(entry => socksSignature(entry) === chosen)
  if (index >= 0) return index
  // The source link changed and the previously chosen SOCKS node no longer
  // exists: never point the selection at a different node.
  delete signatures[clientId]
  return 0
}

const onSocksChoiceChange = (clientId: number, index: number): void => {
  const entries = socksByClient[clientId] ?? []
  const safeIndex = Number.isInteger(index) && index >= 0 && index < entries.length ? index : 0
  socksChoice[clientId] = safeIndex
  const entry = entries[safeIndex]
  if (entry) socksChoiceSignatures[clientId] = socksSignature(entry)
  else delete socksChoiceSignatures[clientId]
}

const collectSocks = (links: Link[]): SocksEntry[] => {
  const entries: SocksEntry[] = []
  const seen = new Set<string>()
  for (const link of links) {
    if (link.type !== 'local') continue
    const entry = parseSocksLink(link.uri)
    if (!entry) continue
    const signature = `${entry.label}|${entry.host}|${entry.port}|${entry.username}|${entry.password}`
    if (seen.has(signature)) continue
    seen.add(signature)
    entries.push(entry)
  }
  return entries
}

const rememberProtocols = (rowsToScan: ExportRow[]): void => {
  const known = new Set(discoveredProtocols.value)
  for (const row of rowsToScan) known.add(row.protocol)
  discoveredProtocols.value = Array.from(known).sort()
}

const buildRowsFromItems = (
  items: ClientExportItem[],
  preview = false,
  context?: ExportRunContext,
): ExportRow[] => {
  const next: ExportRow[] = []
  const edits = context?.rowEdits ?? rowEdits
  const signatures = context?.socksSignatures ?? socksChoiceSignatures
  if (preview) {
    Object.keys(addresses).forEach(key => { delete addresses[key] })
    Object.keys(socksByClient).forEach(key => { delete socksByClient[Number(key)] })
  }
  for (const item of items) {
    const landing = (item.outboundAddress ?? null) as OutboundAddressEntry | null
    if (preview && landing) addresses[item.name] = landing
    const links = (item.links ?? []).filter(link => link.type === 'local')
    const socks = collectSocks(links)
    const clientId = Number(item.id)
    const socksIndex = resolveSocksIndex(clientId, socks, signatures)
    const resolvedSocks = socks[socksIndex]
    if (preview) {
      socksByClient[clientId] = socks
      socksChoice[clientId] = socksIndex
    }
    const occurrence = new Map<string, number>()
    links.forEach((link) => {
      const protocol = protocolOfUri(link.uri)
      const parsed = parseNodeAddress(link.uri)
      const base = `${clientId}::${hashLinkUri(link.uri)}::${protocol}`
      const count = occurrence.get(base) ?? 0
      occurrence.set(base, count + 1)
      const key = count === 0 ? base : `${base}#${count}`
      const row = applyRowEdit({
        key,
        clientId,
        clientName: item.name,
        inboundTag: link.remark ?? '-',
        protocol,
        uri: link.uri,
        server: parsed?.server ?? '',
        serverPort: parsed?.serverPort ?? 0,
        credential: nodeCredential(link.uri),
      } as ExportRow, edits)
      ;(row as ExportRow & {
        landing?: OutboundAddressEntry | null
        socksEntries?: SocksEntry[]
        resolvedSocks?: SocksEntry
      }).landing = landing
      ;(row as ExportRow & {
        socksEntries?: SocksEntry[]
        resolvedSocks?: SocksEntry
      }).socksEntries = socks
      ;(row as ExportRow & { resolvedSocks?: SocksEntry }).resolvedSocks = resolvedSocks
      next.push(row)
    })
  }
  if (!context) rememberProtocols(next)
  return next
}

const chunkIds = (ids: number[]): number[][] => {
  const out: number[][] = []
  const unique = Array.from(new Set(ids.map(Number).filter(id => Number.isInteger(id) && id > 0)))
  for (let i = 0; i < unique.length; i += 100) out.push(unique.slice(i, i + 100))
  return out
}

const frozenExpired = (selection: ClientSelection): boolean => Date.now() / 1000 >= selection.expiresAt

const selectionErrorText = (msg: Parameters<typeof clientError>[0]): string => {
  const detail = clientError(msg, 'selection')
  if (isSelectionUnavailable(msg)) return detail.message || i18n.global.t('client.selectionExpired')
  return detail.message
}

const isScopeCurrent = (epoch: number): boolean =>
  !unmounted && props.visible && epoch === scopeEpoch

const prepareScope = async (epoch: number): Promise<boolean> => {
  if (!isScopeCurrent(epoch)) return false
  loadError.value = ''
  currentSpecs.value = []
  previewTotal.value = 0
  rows.value = []
  discoveredProtocols.value = []
  selectedProtocols.value = []
  if (scope.value === 'selected') {
    if (props.selection) {
      if (frozenExpired(props.selection)) {
        if (isScopeCurrent(epoch)) loadError.value = i18n.global.t('client.selectionExpired')
        return false
      }
      const excludeIds = [...(props.selection.excludeIds ?? [])]
      if (!isScopeCurrent(epoch)) return false
      currentSpecs.value = [{
        target: { selectionId: props.selection.selectionId, excludeIds },
        expectedTotal: Math.max(0, props.selection.count - excludeIds.length),
        label: props.selection.selectionId,
      }]
      previewTotal.value = currentSpecs.value[0].expectedTotal
      return true
    }
    const chunks = chunkIds(props.selectedIds ?? [])
    if (!chunks.length) {
      if (isScopeCurrent(epoch)) loadError.value = i18n.global.t('client.exportNoNodes')
      return false
    }
    if (!isScopeCurrent(epoch)) return false
    currentSpecs.value = chunks.map(ids => ({
      target: { ids },
      expectedTotal: ids.length,
      expectedIds: [...ids],
      label: `ids:${ids[0]}`,
    }))
    previewTotal.value = chunks.reduce((sum, ids) => sum + ids.length, 0)
    return true
  }
  // Filtered export freezes the whole current filter, never just this page.
  // An expired/failed snapshot requires an explicit reload by the operator.
  if (frozenFiltered.value && frozenExpired(frozenFiltered.value)) {
    if (!isScopeCurrent(epoch)) return false
    frozenFiltered.value = null
    loadError.value = i18n.global.t('client.selectionExpired')
    return false
  }
  if (!frozenFiltered.value) {
    scopeLoading.value = true
    try {
      const msg = await clientApi.selection(buildClientFilter(props.filter))
      if (!isScopeCurrent(epoch)) return false
      if (!msg.success || !msg.obj) {
        loadError.value = selectionErrorText(msg)
        return false
      }
      frozenFiltered.value = msg.obj
    } finally {
      if (epoch === scopeEpoch) scopeLoading.value = false
    }
  }
  if (!isScopeCurrent(epoch)) return false
  const frozen = frozenFiltered.value
  if (!frozen || frozenExpired(frozen)) {
    if (isScopeCurrent(epoch)) {
      if (frozen) frozenFiltered.value = null
      loadError.value = i18n.global.t('client.selectionExpired')
    }
    return false
  }
  currentSpecs.value = [{
    target: { selectionId: frozen.selectionId },
    expectedTotal: frozen.count,
    label: frozen.selectionId,
  }]
  previewTotal.value = frozen.count
  return true
}

const fetchExportPage = async (spec: ExportTargetSpec, cursor: string, limit = 100) => {
  const msg = await clientApi.exportPage({
    target: spec.target,
    ...(cursor ? { cursor } : {}),
    limit,
  })
  if (!msg.success || !msg.obj) {
    const detail = clientError(msg, 'export')
    throw new ExportRequestError(selectionErrorText(msg), detail.code, detail.raw)
  }
  return msg.obj
}

const exportErrorMessage = (error: unknown): string => {
  if (error instanceof ExportPageValidationError) {
    return i18n.global.t('client.exportPageInvalid', { reason: error.message })
  }
  return error instanceof Error ? error.message : String(error)
}

const isSelectionExportError = (error: unknown): boolean => {
  if (error instanceof ExportRequestError) {
    return isSelectionUnavailable({ success: false, msg: error.message, obj: error.raw })
      || error.code.toUpperCase().includes('SELECTION')
  }
  return false
}

const fetchPreview = async (epoch = scopeEpoch): Promise<void> => {
  const requestSeq = ++previewSeq
  const spec = currentSpecs.value[previewSpecIndex.value]
  if (!spec) {
    if (isScopeCurrent(epoch) && requestSeq === previewSeq) {
      rows.value = []
      previewNextCursor.value = ''
    }
    return
  }
  loading.value = true
  loadError.value = ''
  try {
    const data = await fetchExportPage(spec, previewCursor.value, 100)
    if (!isScopeCurrent(epoch) || requestSeq !== previewSeq) return
    const previewCheck = validateExportPreviewPage(spec, data)
    if (!isScopeCurrent(epoch) || requestSeq !== previewSeq) return
    rows.value = buildRowsFromItems(data.items ?? [], true)
    previewNextCursor.value = previewCheck.nextCursor
    if (previewPageNumber.value === 1) previewTotal.value = spec.expectedTotal
  } catch (error) {
    if (!isScopeCurrent(epoch) || requestSeq !== previewSeq) return
    rows.value = []
    previewNextCursor.value = ''
    loadError.value = exportErrorMessage(error)
    if (scope.value === 'filtered' && isSelectionExportError(error)) {
      frozenFiltered.value = null
    }
  } finally {
    if (isScopeCurrent(epoch) && requestSeq === previewSeq) loading.value = false
  }
}

const previewNext = async (): Promise<void> => {
  if (!canPreviewNext.value || loading.value || exporting.value) return
  const epoch = scopeEpoch
  previewHistory.value = [...previewHistory.value, {
    specIndex: previewSpecIndex.value,
    cursor: previewCursor.value,
  }]
  if (previewNextCursor.value) {
    previewCursor.value = previewNextCursor.value
  } else {
    previewSpecIndex.value += 1
    previewCursor.value = ''
  }
  previewPageNumber.value += 1
  await fetchPreview(epoch)
}

const previewPrev = async (): Promise<void> => {
  if (!canPreviewPrev.value || loading.value || exporting.value) return
  const epoch = scopeEpoch
  const history = [...previewHistory.value]
  const prev = history.pop()
  previewHistory.value = history
  if (!prev) return
  previewSpecIndex.value = prev.specIndex
  previewCursor.value = prev.cursor
  previewPageNumber.value = Math.max(1, previewPageNumber.value - 1)
  await fetchPreview(epoch)
}

const resetPreview = (): void => {
  previewSeq++
  previewSpecIndex.value = 0
  previewCursor.value = ''
  previewNextCursor.value = ''
  previewHistory.value = []
  previewPageNumber.value = 1
  previewTotal.value = 0
  rows.value = []
  Object.keys(addresses).forEach(key => { delete addresses[key] })
  Object.keys(socksByClient).forEach(key => { delete socksByClient[Number(key)] })
  Object.keys(socksChoice).forEach(key => { delete socksChoice[Number(key)] })
}

const refresh = async (): Promise<void> => {
  const epoch = ++scopeEpoch
  resetPreview()
  loading.value = true
  scopeLoading.value = false
  loadError.value = ''
  try {
    await loadSettings(epoch)
    if (!isScopeCurrent(epoch)) return
    if (!(await prepareScope(epoch))) return
    if (!isScopeCurrent(epoch)) return
    await fetchPreview(epoch)
  } finally {
    if (isScopeCurrent(epoch)) loading.value = false
  }
}

const reloadScope = async (): Promise<void> => {
  if (exporting.value) return
  const epoch = ++scopeEpoch
  if (scope.value === 'filtered') frozenFiltered.value = null
  resetPreview()
  loading.value = true
  scopeLoading.value = false
  loadError.value = ''
  try {
    if (!(await prepareScope(epoch))) return
    if (!isScopeCurrent(epoch)) return
    await fetchPreview(epoch)
  } finally {
    if (isScopeCurrent(epoch)) loading.value = false
  }
}

watch(() => props.visible, (visible) => {
  if (!visible) {
    scopeEpoch++
    previewSeq++
    cancelExport()
    loading.value = false
    scopeLoading.value = false
    return
  }
  // New modal session: supersede any old scope/preview/export run so its late
  // responses/finally blocks cannot overwrite or clear the new session.
  scopeEpoch++
  previewSeq++
  exportRunId++
  exportCancelled.value = false
  exporting.value = false
  exportProgress.value = 0
  exportRows.value = 0
  exportVolume.value = 0
  Object.keys(rowEdits).forEach(key => { delete rowEdits[key] })
  Object.keys(socksChoiceSignatures).forEach(key => { delete socksChoiceSignatures[Number(key)] })
  suppressScopeWatch = true
  scope.value = (props.selection || (props.selectedIds ?? []).length) ? 'selected' : 'filtered'
  suppressScopeWatch = false
  selectedProtocols.value = []
  discoveredProtocols.value = []
  serviceCode.value = ''
  persistedServiceCode.value = ''
  socksHost.value = ''
  frozenFiltered.value = null
  loadError.value = ''
  loading.value = false
  scopeLoading.value = false
  resetPreview()
  void refresh()
})

watch(scope, () => {
  if (!props.visible || suppressScopeWatch || exporting.value) return
  const epoch = ++scopeEpoch
  resetPreview()
  loading.value = true
  scopeLoading.value = false
  loadError.value = ''
  void (async () => {
    try {
      if (!(await prepareScope(epoch))) return
      if (!isScopeCurrent(epoch)) return
      await fetchPreview(epoch)
    } catch (error) {
      if (isScopeCurrent(epoch)) {
        loadError.value = exportErrorMessage(error)
      }
    } finally {
      if (isScopeCurrent(epoch)) loading.value = false
    }
  })()
}, { flush: 'sync' })

onUnmounted(() => {
  unmounted = true
  scopeEpoch++
  previewSeq++
  exportRunId++
  exportCancelled.value = true
  currentSpecs.value = []
})

const escapeHtml = (value: string): string => value
  .replace(/&/g, '&amp;')
  .replace(/</g, '&lt;')
  .replace(/>/g, '&gt;')
  .replace(/"/g, '&quot;')

const yieldToUi = (): Promise<void> => new Promise(resolve => setTimeout(resolve, 0))

const sheetHeaders = (): SheetHeaders => ({
  name: i18n.global.t('client.name'),
  ip: i18n.global.t('client.exportIp'),
  socks: i18n.global.t('client.exportSocksLink'),
  credential: i18n.global.t('client.exportCredential'),
  nodeLink: i18n.global.t('client.exportNodeLink'),
  linkWithProtocol: protocol => i18n.global.t('client.exportLinkWithProtocol', { protocol: protocol.toUpperCase() }),
})

const rowSocksCell = (row: ExportRow, host = normalizedSocksHost.value): string => {
  const meta = row as ExportRow & { resolvedSocks?: SocksEntry }
  if (Object.hasOwn(row, 'resolvedSocks')) {
    return meta.resolvedSocks ? formatSocksCell(host, meta.resolvedSocks) : ''
  }
  return socksCell(row)
}

const buildSheetRows = (list: ExportRow[], host = normalizedSocksHost.value): ExportSheetRow[] => list.map(row => ({
  clientName: row.clientName,
  ip: ipText(row),
  socks: rowSocksCell(row, host),
  credential: row.credential,
  link: rowLink(row),
}))

const buildZipEntries = (
  volumeRows: ExportRow[],
  pngs: Uint8Array[],
  suffix: string,
  baseName: string,
  host = normalizedSocksHost.value,
): ZipEntry[] => {
  const protocols = Array.from(new Set(volumeRows.map(row => row.protocol)))
  const xlsx = buildExportXlsx(buildSheetRows(volumeRows, host), sheetHeaders(), protocols.length === 1 ? protocols[0] : null)
  const names = assignPngNames(volumeRows)
  const entries: ZipEntry[] = [{ name: `${baseName}${suffix}.xlsx`, data: xlsx }]
  volumeRows.forEach((row, index) => {
    entries.push({ name: `二维码/${names[index]}`, data: pngs[index] })
  })
  return entries
}

// Read the whole export scope (not only the preview page) in bounded pages,
// validating each target cumulatively before any row on that page is handed to
// rendering. Preview pages use separate per-page validation and never feed
// these counters.
async function* iterateScopeRows(
  isCancelled?: () => boolean,
  specs: ExportTargetSpec[] = currentSpecs.value,
  context?: ExportRunContext,
): AsyncGenerator<ExportRow> {
  let yielded = 0
  const checkCancelled = (): void => {
    if (isCancelled?.()) throw new ExportCancelledError()
  }
  for (const spec of specs) {
    const state = createExportPageState(spec)
    let cursor = ''
    do {
      checkCancelled()
      const data = await fetchExportPage(spec, cursor, 100)
      checkCancelled()
      // Validate the full page and terminal target set BEFORE rendering rows.
      const check = validateExportPage(spec, data, state)
      const pageRows = buildRowsFromItems(data.items ?? [], false, context)
      for (const row of pageRows) {
        checkCancelled()
        yielded++
        yield row
      }
      await yieldToUi()
      checkCancelled()
      cursor = check.nextCursor
    } while (cursor !== '')
  }
  if (yielded === 0) throw new Error(i18n.global.t('client.exportNoNodes'))
}

async function* exportRowsForScope(
  isCancelled?: () => boolean,
  protocols: string[] = selectedProtocols.value,
  specs: ExportTargetSpec[] = currentSpecs.value,
  context?: ExportRunContext,
): AsyncGenerator<ExportRow> {
  let yielded = 0
  const checkCancelled = (): void => {
    if (isCancelled?.()) throw new ExportCancelledError()
  }
  const socksHostForRun = context?.socksHost ?? normalizedSocksHost.value
  for await (const row of iterateScopeRows(isCancelled, specs, context)) {
    // Check cancellation even for rows/pages removed by the protocol filter.
    checkCancelled()
    if (protocols.length && !protocols.includes(row.protocol)) continue
    const invalid = rowError(row)
    if (invalid) throw new Error(invalid)
    const socks = (row as ExportRow & { socksEntries?: SocksEntry[] }).socksEntries ?? []
    if (socks.length > 0 && !isValidSocksHost(socksHostForRun)) {
      throw new Error(i18n.global.t('client.exportSocksInvalid'))
    }
    checkCancelled()
    yielded++
    yield row
  }
  checkCancelled()
  if (yielded === 0) throw new Error(i18n.global.t('client.exportNoNodes'))
}

const rememberRelayServers = async (servers: Iterable<string>): Promise<void> => {
  const list = Array.from(servers).filter(Boolean)
  if (!list.length) return
  relayLibrary.value = mergeRelayUsage(relayLibrary.value, list, Date.now())
  await persistRelayLibrary()
}

const buildHtmlDocument = (
  volumeRows: ExportRow[],
  urls: Record<string, string>,
  host = normalizedSocksHost.value,
): string => {
  const order = new Map(volumeRows.map((row, index) => [row.key, index]))
  const groups = new Map<string, ExportRow[]>()
  for (const row of volumeRows) {
    const list = groups.get(row.clientName) ?? []
    list.push(row)
    groups.set(row.clientName, list)
  }
  const sections = Array.from(groups.entries()).map(([clientName, list]) => `
      <section>
        <h2>${escapeHtml(clientName)}</h2>
        <div class="grid">
          ${list.map((row) => {
            const qr = urls[row.key]
            return `<article>
              <div class="client">${escapeHtml(clientName)}</div>
              ${qr ? `<img src="${qr}" alt="${escapeHtml(clientName)}">` : ''}
              <div class="rank">#${order.get(row.key)! + 1} · ${escapeHtml(row.protocol)}</div>
              <div class="addr">${escapeHtml(formatNodeAddress(row.server, row.serverPort))}</div>
              <div class="cred">${escapeHtml(row.credential)}</div>
              <div class="socks">${escapeHtml(rowSocksCell(row, host))}</div>
            </article>`
          }).join('')}
        </div>
      </section>`).join('')
  return `<!doctype html>
<html lang="zh">
<head><meta charset="utf-8"><title>${escapeHtml(i18n.global.t('client.exportTitle'))}</title>
<style>
body{font-family:system-ui,-apple-system,"Segoe UI",sans-serif;margin:24px;color:#1f2329;background:#fff}
h1{font-size:22px;margin:0 0 6px}h2{font-size:16px;margin:24px 0 10px;border-bottom:1px solid #eee;padding-bottom:6px}
.grid{display:grid;grid-template-columns:repeat(auto-fill,minmax(220px,1fr));gap:14px}
article{border:1px solid #e5e7eb;border-radius:10px;padding:12px;text-align:center;break-inside:avoid}
.client{font-weight:600;margin-bottom:8px}.rank{margin-top:8px;color:#555}.addr{font-family:ui-monospace,monospace;margin-top:4px;word-break:break-all}.cred,.socks{font-family:ui-monospace,monospace;font-size:11px;margin-top:4px;word-break:break-all}
img{width:180px;height:180px}
</style></head>
<body><h1>${escapeHtml(i18n.global.t('client.exportTitle'))}</h1>${sections}</body></html>`
}

const downloadHtmlBlob = (bytes: Uint8Array, name: string): void => {
  const body = new Uint8Array(bytes.length)
  body.set(bytes)
  const blob = new Blob([body], { type: 'text/html;charset=utf-8' })
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = name
  a.click()
  // Keep the URL alive briefly so browsers can start the download.
  setTimeout(() => URL.revokeObjectURL(url), 1000)
}

const downloadHtml = async (): Promise<void> => {
  if (exporting.value || !canExport.value || loadError.value) return
  const runId = ++exportRunId
  exportCancelled.value = false
  exporting.value = true
  exportProgress.value = 0
  exportVolume.value = 1
  let volumes = 0
  let processed = 0
  try {
    const baseName = `s-ui-nodes-${exportDate()}`
    const limits = DEFAULT_EXPORT_VOLUME_LIMITS
    const run = createExportRunContext()
    const relayServers = new Set<string>()
    const isCancelled = (): boolean => exportCancelled.value || runId !== exportRunId
    const stream = htmlExportVolumes(exportRowsForScope(isCancelled, run.protocols, run.specs, run), {
      baseName,
      limits,
      renderEntry: async (row) => {
        if (isCancelled()) throw new ExportCancelledError()
        const source = await renderQrSource(row)
        if (isCancelled()) throw new ExportCancelledError()
        return source.toDataURL('image/png')
      },
      buildHtml: (volumeRows, urls) => {
        const urlMap: Record<string, string> = {}
        volumeRows.forEach((row, index) => { urlMap[row.key] = urls[index] })
        return buildHtmlDocument(volumeRows, urlMap, run.socksHost)
      },
      isCancelled,
      onProgress: (progress) => {
        processed = progress.rows
        exportProgress.value = progress.rows
        exportVolume.value = progress.phase === 'volume' ? progress.volumes : progress.volumes + 1
      },
    })
    for await (const volume of stream) {
      if (isCancelled()) throw new ExportCancelledError()
      downloadHtmlBlob(volume.bytes, volume.name)
      volumes++
      exportVolume.value = volumes
      for (const row of volume.rows) relayServers.add(row.server)
      await yieldToUi()
    }
    if (isCancelled()) throw new ExportCancelledError()
    await rememberRelayServers(relayServers)
    push.success({
      title: i18n.global.t('success'),
      message: i18n.global.t('client.exportHtmlDownloadStarted', { volumes, rows: processed }),
    })
  } catch (error) {
    // A superseded run (reopen/unmount/newer run) must never toast or clear
    // the active run's state.
    if (runId !== exportRunId) return
    const cancelled = error instanceof ExportCancelledError
    if (cancelled) {
      push.error({
        title: i18n.global.t('failed'),
        message: volumes > 0
          ? i18n.global.t('client.exportCancelledVolumes', { volumes })
          : i18n.global.t('client.exportCancelled'),
      })
    } else {
      const partial = volumes > 0 ? ` · ${i18n.global.t('client.exportPartialVolumes', { volumes })}` : ''
      push.error({
        title: i18n.global.t('failed'),
        message: `${i18n.global.t('client.exportLoadFailed')}: ${exportErrorMessage(error)}${partial}`,
      })
    }
  } finally {
    if (runId === exportRunId) {
      exporting.value = false
      exportProgress.value = 0
      exportVolume.value = 0
    }
  }
}

const renderQrSource = async (row: ExportRow): Promise<HTMLCanvasElement> => {
  qrRenderValue.value = rowLink(row)
  await nextTick()
  for (let attempt = 0; attempt < 10; attempt++) {
    await new Promise<void>(resolve => requestAnimationFrame(() => resolve()))
    const element = document.querySelector('.export-offscreen canvas')
    if (element instanceof HTMLCanvasElement && element.width > 0) return element
  }
  throw new Error('QR canvas unavailable')
}

const renderQrCanvas = async (row: ExportRow, serviceCodeText = serviceCode.value.trim()): Promise<HTMLCanvasElement> => {
  const source = await renderQrSource(row)
  const canvas = document.createElement('canvas')
  canvas.width = QR_CARD_WIDTH * QR_CARD_SCALE
  canvas.height = QR_CARD_HEIGHT * QR_CARD_SCALE
  const ctx = canvas.getContext('2d')
  if (!ctx) throw new Error('canvas context unavailable')
  ctx.scale(QR_CARD_SCALE, QR_CARD_SCALE)
  drawQrCard(ctx, source, {
    name: row.clientName,
    protocol: row.protocol,
    serviceCode: serviceCodeText,
    port: row.serverPort,
    serviceLabel: i18n.global.t('client.exportServiceCode'),
    portLabel: i18n.global.t('client.exportClientPort'),
  })
  return canvas
}

const canvasToBytes = (canvas: HTMLCanvasElement): Promise<Uint8Array> => new Promise((resolve, reject) => {
  canvas.toBlob((blob) => {
    if (!blob) {
      reject(new Error('PNG encoding failed'))
      return
    }
    blob.arrayBuffer().then(buffer => resolve(new Uint8Array(buffer))).catch(reject)
  }, 'image/png')
})

const exportDate = (): string => {
  const now = new Date()
  const month = String(now.getMonth() + 1).padStart(2, '0')
  const day = String(now.getDate()).padStart(2, '0')
  return `${now.getFullYear()}-${month}-${day}`
}

const downloadBytes = (name: string, bytes: Uint8Array, type: string): void => {
  const body = new Uint8Array(bytes.length)
  body.set(bytes)
  const blob = new Blob([body], { type })
  const url = URL.createObjectURL(blob)
  const a = document.createElement('a')
  a.href = url
  a.download = name
  a.click()
  setTimeout(() => URL.revokeObjectURL(url), 1000)
}

const downloadZip = async (): Promise<void> => {
  if (!canExport.value || exporting.value) return
  const runId = ++exportRunId
  exportCancelled.value = false
  exporting.value = true
  exportProgress.value = 0
  exportRows.value = 0
  exportVolume.value = 1
  let volumes = 0
  let processed = 0
  try {
    const run = createExportRunContext()
    await persistServiceCode()
    const baseName = `s-ui-nodes-${exportDate()}`
    const relayServers = new Set<string>()
    const isCancelled = (): boolean => exportCancelled.value || runId !== exportRunId
    async function* sourceRows(): AsyncGenerator<ExportRow> {
      for await (const row of exportRowsForScope(isCancelled, run.protocols, run.specs, run)) {
        if (isCancelled()) throw new ExportCancelledError()
        relayServers.add(row.server)
        processed++
        exportRows.value = processed
        yield row
      }
      if (isCancelled()) throw new ExportCancelledError()
    }
    const stream = zipExportVolumes(sourceRows(), {
      baseName,
      limits: DEFAULT_EXPORT_VOLUME_LIMITS,
      renderEntry: async (row) => {
        if (isCancelled()) throw new ExportCancelledError()
        const canvas = await renderQrCanvas(row, run.serviceCode)
        if (isCancelled()) throw new ExportCancelledError()
        return canvasToBytes(canvas)
      },
      buildEntries: (volumeRows, pngs, suffix) => buildZipEntries(volumeRows, pngs, suffix, baseName, run.socksHost),
      isCancelled,
      onProgress: (progress) => {
        exportRows.value = progress.rows
        exportProgress.value = progress.rows
        exportVolume.value = progress.phase === 'volume' ? progress.volumes : progress.volumes + 1
      },
    })
    let images = 0
    for await (const volume of stream) {
      if (isCancelled()) throw new ExportCancelledError()
      downloadBytes(volume.name, volume.zip, 'application/zip')
      volumes++
      images += volume.rows.length
      exportVolume.value = volumes
      await yieldToUi()
    }
    if (isCancelled()) throw new ExportCancelledError()
    await rememberRelayServers(relayServers)
    push.success({
      title: i18n.global.t('success'),
      message: i18n.global.t('client.exportZipDownloadStarted', { rows: processed, images, volumes }),
    })
  } catch (error) {
    if (error instanceof ExportCancelledError && runId === exportRunId) {
      push.error({
        title: i18n.global.t('failed'),
        message: volumes > 0
          ? i18n.global.t('client.exportCancelledVolumes', { volumes })
          : i18n.global.t('client.exportCancelled'),
      })
    } else if (runId === exportRunId) {
      const partial = volumes > 0 ? ` · ${i18n.global.t('client.exportPartialVolumes', { volumes })}` : ''
      push.error({
        title: i18n.global.t('failed'),
        message: `${i18n.global.t('client.exportZipFailed')}: ${exportErrorMessage(error)}${partial}`,
      })
    }
  } finally {
    if (runId === exportRunId) {
      exporting.value = false
      exportProgress.value = 0
      exportRows.value = 0
      exportVolume.value = 0
    }
  }
}

</script>

<style scoped>
.export-shell {
  display: flex;
  flex-direction: column;
  max-height: calc(100vh - 180px);
}
.export-scroll {
  min-height: 0;
  overflow: auto;
  padding-right: 4px;
}
.export-toolbar {
  display: flex;
  flex-direction: column;
  gap: 14px;
  margin-bottom: 12px;
}
.export-toolbar-row {
  display: flex;
  flex-wrap: wrap;
  gap: 16px 24px;
  align-items: flex-start;
}
.export-toolbar-block {
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.export-label {
  font-size: 12px;
  color: rgba(0, 0, 0, 0.55);
}
.export-protocols {
  min-width: 260px;
}

/* Ant's checkbox group sets align-self:center for its own row layout. Inside
   this column flex it would centre the whole group and leave a gap under the
   label; pin it to the label's left edge instead. */
.export-protocols :deep(.ant-checkbox-group) {
  align-self: flex-start;
}
.export-short {
  width: 150px;
}
.export-host {
  min-width: 320px;
  max-width: 420px;
}
.export-hint {
  font-size: 11px;
  color: rgba(0, 0, 0, 0.45);
}
.export-error {
  margin-top: 2px;
  color: #ff4d4f;
  font-size: 11px;
  line-height: 1.3;
}
.export-socks-panel {
  margin-bottom: 12px;
  padding: 10px 12px;
  border: 1px solid rgba(0, 0, 0, 0.08);
  border-radius: 8px;
  background: rgba(0, 0, 0, 0.02);
}
.export-socks-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
  margin-top: 8px;
  max-height: 180px;
  overflow: auto;
}
.export-socks-row {
  display: flex;
  align-items: center;
  gap: 12px;
  flex-wrap: wrap;
}
.export-socks-name {
  min-width: 140px;
  font-weight: 600;
}
.export-socks-select {
  min-width: 240px;
}
.export-socks-value {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12px;
  color: rgba(0, 0, 0, 0.65);
  word-break: break-all;
}
.export-mono {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
}
.export-ellipsis {
  display: inline-block;
  max-width: 100%;
  overflow: hidden;
  text-overflow: ellipsis;
  vertical-align: bottom;
  white-space: nowrap;
}
.export-client-name {
  font-weight: 600;
  line-height: 1.3;
}
.export-client-inbound {
  margin-top: 2px;
  color: rgba(0, 0, 0, 0.45);
  font-size: 11px;
  line-height: 1.3;
  word-break: break-all;
}
.export-connection {
  display: flex;
  flex-direction: column;
  align-items: flex-start;
  gap: 2px;
}
.export-connection :deep(.ant-btn) {
  height: auto;
  padding: 0;
}
.export-detail {
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding: 4px 2px 8px;
}
.export-detail-item {
  display: flex;
  align-items: flex-start;
  gap: 10px;
}
.export-detail-label {
  flex: 0 0 110px;
  padding-top: 4px;
  color: rgba(0, 0, 0, 0.55);
  font-size: 12px;
}
.export-detail-value {
  flex: 1 1 auto;
  min-width: 0;
  padding: 4px 8px;
  border-radius: 4px;
  background: rgba(0, 0, 0, 0.03);
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12px;
  line-height: 1.5;
  white-space: pre-wrap;
  word-break: break-all;
  user-select: text;
}
.export-detail-item :deep(.ant-btn) {
  flex: 0 0 auto;
  height: auto;
  padding: 4px;
}
.export-client-separator > td {
  border-top: 1px solid rgba(0, 0, 0, 0.06);
}
.export-table-bar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  margin: 4px 0 10px;
}
.export-table-title {
  font-weight: 600;
}
.export-muted {
  margin-top: 2px;
  font-size: 11px;
  color: rgba(0, 0, 0, 0.45);
}
.export-landing {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
}
.export-server-autocomplete {
  width: 100%;
}
.export-server-autocomplete :deep(.ant-select-selector) {
  width: 100%;
}
.export-relay-remark {
  margin-top: 2px;
  font-size: 11px;
  color: rgba(0, 0, 0, 0.55);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.relay-library-hint {
  margin-bottom: 12px;
}
.relay-add-row {
  display: flex;
  gap: 8px;
  margin-bottom: 12px;
}
.relay-add-address {
  flex: 1 1 320px;
}
.relay-add-remark {
  flex: 1 1 220px;
}
.relay-list {
  max-height: 360px;
  overflow: auto;
  border-top: 1px solid rgba(0, 0, 0, 0.06);
}
.relay-row {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 8px 0;
  border-bottom: 1px solid rgba(0, 0, 0, 0.06);
}
.relay-main {
  flex: 1 1 auto;
  min-width: 180px;
}
.relay-address {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12px;
  word-break: break-all;
}
.relay-meta {
  margin-top: 2px;
  color: rgba(0, 0, 0, 0.45);
  font-size: 11px;
}
.relay-remark-input {
  flex: 0 1 220px;
}
.relay-footer {
  display: flex;
  justify-content: flex-end;
  margin-top: 12px;
}
.export-offscreen {
  position: absolute;
  left: -10000px;
  top: 0;
  width: 1px;
  height: 1px;
  overflow: hidden;
}
.export-footer {
  flex: 0 0 auto;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  margin-top: 12px;
  padding-top: 12px;
  border-top: 1px solid rgba(0, 0, 0, 0.06);
  background: #fff;
}
.export-summary {
  color: rgba(0, 0, 0, 0.55);
  font-size: 12px;
  white-space: nowrap;
}
.export-actions {
  display: flex;
  align-items: center;
  gap: 8px;
}
.export-zip-action {
  display: flex;
  align-items: center;
  gap: 8px;
}
.export-zip-hint {
  color: rgba(0, 0, 0, 0.45);
  font-size: 12px;
  white-space: nowrap;
}
@media (max-width: 767px) {
  .export-footer {
    flex-wrap: wrap;
  }
  .export-actions {
    flex-wrap: wrap;
    justify-content: flex-end;
  }
}
</style>
