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
                >
                  <a-radio-button value="selected">
                    {{ $t('client.exportSelected', { count: selectedClients.length }) }}
                  </a-radio-button>
                  <a-radio-button value="filtered">
                    {{ $t('client.exportFiltered', { count: filteredClients.length }) }}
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
                />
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
              </div>
              <a-button
                size="small"
                @click="relayLibraryVisible = true"
              >
                {{ $t('client.relayLibraryButton', { count: relayLibrary.length }) }}
              </a-button>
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
                    v-model:value="socksChoice[item.clientId]"
                    size="small"
                    class="export-socks-select"
                    :options="socksOptions(item.clientId, item.clientName)"
                    :aria-label="$t('client.exportSocksEntry')"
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
                    v-model:value="record.server"
                    class="export-server-autocomplete"
                    :options="relayOptions"
                    :filter-option="false"
                    size="small"
                    :status="serverError(record) ? 'error' : undefined"
                    :aria-label="$t('client.exportRelayAddress')"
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
                    v-model:value="record.serverPort"
                    size="small"
                    :min="1"
                    :max="65535"
                    :precision="0"
                    style="width: 105px;"
                    :status="portError(record) ? 'error' : undefined"
                    :aria-label="$t('client.exportRelayPort')"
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
              :disabled="!visibleRows.length || invalidCount > 0 || exporting"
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
                <template v-if="exporting && exportTotal">
                  {{ $t('client.exportZipPreparing', { current: exportProgress, total: exportTotal }) }}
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
import { computed, nextTick, reactive, ref, watch } from 'vue'
import QrcodeVue from 'qrcode.vue'
import api from '@/plugins/api'
import { i18n } from '@/locales'
import { push } from 'notivue'
import type { Client } from '@/types/clients'
import {
  formatNodeAddress,
  isValidNodePort,
  parseNodeAddress,
  rewriteNodeAddress,
} from '@/utils/nodeExport'
import type { OutboundAddressEntry, OutboundAddressResponse } from '@/utils/outboundAddress'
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
import { createZip, type ZipEntry } from '@/utils/zip'
import { drawQrCard, QR_CARD_HEIGHT, QR_CARD_SCALE, QR_CARD_WIDTH } from '@/utils/qrCard'

const props = defineProps<{
  visible: boolean
  clients: Client[]
  filteredClients: Client[]
}>()

const emit = defineEmits<{ close: [] }>()

const loading = ref(false)
const exporting = ref(false)
const exportProgress = ref(0)
const exportTotal = ref(0)
const loadError = ref('')
const scope = ref<'selected' | 'filtered'>('selected')
const selectedProtocols = ref<string[]>([])
const rows = ref<ExportRow[]>([])
const details = reactive<Record<number, Client>>({})
const addresses = reactive<Record<string, OutboundAddressEntry>>({})
const socksByClient = reactive<Record<number, SocksEntry[]>>({})
const socksChoice = reactive<Record<number, number>>({})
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

const selectedClients = computed(() => props.clients)
const filteredClients = computed(() => props.filteredClients)

const protocolOptions = computed(() => {
  const protocols = Array.from(new Set(rows.value.map(row => row.protocol))).sort()
  return protocols.map(protocol => ({ label: protocol.toUpperCase(), value: protocol }))
})

const visibleRows = computed(() => rows.value.filter(row => selectedProtocols.value.includes(row.protocol)))

const normalizedSocksHost = computed(() => normalizeSocksHost(socksHost.value))

const socksHostError = computed(() => {
  const needsSocks = visibleRows.value.some(row => (socksByClient[row.clientId] ?? []).length > 0)
  if (!needsSocks) return ''
  if (!normalizedSocksHost.value) return i18n.global.t('client.exportSocksInvalid')
  return isValidSocksHost(normalizedSocksHost.value) ? '' : i18n.global.t('client.exportSocksInvalid')
})

const invalidCount = computed(() => visibleRows.value.filter(row => rowError(row)).length)

const canExport = computed(() =>
  visibleRows.value.length > 0 && invalidCount.value === 0 && !socksHostError.value,
)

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
const landingEntry = (row: ExportRow): OutboundAddressEntry | null => addresses[row.clientName] ?? null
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

// The link remark can carry the client remark as a prefix when the panel's
// subRemarkPrefix setting is on; the selector only needs the inbound label.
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

const rememberRelayAddresses = async (): Promise<void> => {
  const addresses = visibleRows.value.map(row => row.server)
  relayLibrary.value = mergeRelayUsage(relayLibrary.value, addresses, Date.now())
  await persistRelayLibrary()
}

const close = () => emit('close')

const loadDetails = async (): Promise<void> => {
  const ids = Array.from(new Set([...props.clients, ...props.filteredClients]
    .map(client => Number(client.id))
    .filter(id => Number.isInteger(id) && id > 0)))
  if (!ids.length) return
  const res = await api.get<{ success: boolean, obj: { clients: Client[] } }>('api/clients', {
    params: { id: ids.join(',') },
    timeout: 10000,
  })
  if (!res.data?.success || !res.data.obj?.clients) {
    throw new Error(i18n.global.t('client.exportLoadFailed'))
  }
  for (const client of res.data.obj.clients) {
    if (client.id) details[client.id] = client
  }
}

const loadAddresses = async (): Promise<void> => {
  const names = Array.from(new Set(visibleRows.value.map(row => row.clientName)))
  if (!names.length) return
  try {
    const res = await api.get<{ success: boolean, obj: OutboundAddressResponse }>('api/outboundAddresses', {
      params: { users: JSON.stringify(names) },
      timeout: 5000,
    })
    if (!res.data?.success || !res.data.obj?.users) return
    for (const name of names) {
      if (res.data.obj.users[name]) addresses[name] = res.data.obj.users[name]
    }
  } catch {
    // The outbound address is informative only; export still works without it.
  }
}

const loadSettings = async (): Promise<void> => {
  try {
    const res = await api.get<{ success: boolean, obj: Record<string, string> }>('api/settings', {
      timeout: 8000,
    })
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

const collectSocks = (client: Client): SocksEntry[] => {
  const entries: SocksEntry[] = []
  const seen = new Set<string>()
  for (const link of client.links ?? []) {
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

const buildRows = (): void => {
  const source = scope.value === 'selected' ? props.clients : props.filteredClients
  const next: ExportRow[] = []
  for (const client of source) {
    const detail = client.id ? details[client.id] : undefined
    if (!detail) continue
    const links = (detail.links ?? []).filter(link => link.type === 'local')
    links.forEach((link, index) => {
      const protocol = protocolOfUri(link.uri)
      const parsed = parseNodeAddress(link.uri)
      next.push({
        key: `${client.id}::${index}::${protocol}`,
        clientId: Number(client.id),
        clientName: client.name,
        inboundTag: link.remark ?? '-',
        protocol,
        uri: link.uri,
        server: parsed?.server ?? '',
        serverPort: parsed?.serverPort ?? 0,
        credential: nodeCredential(link.uri),
      })
    })
    const socks = collectSocks(detail)
    socksByClient[Number(client.id)] = socks
    if (socksChoice[Number(client.id)] === undefined) {
      socksChoice[Number(client.id)] = 0
    } else if (socksChoice[Number(client.id)] >= socks.length) {
      socksChoice[Number(client.id)] = 0
    }
  }
  rows.value = next
  const available = Array.from(new Set(next.map(row => row.protocol)))
  selectedProtocols.value = selectedProtocols.value.length
    ? selectedProtocols.value.filter(protocol => available.includes(protocol))
    : available
}

const refresh = async (): Promise<void> => {
  loading.value = true
  loadError.value = ''
  try {
    await Promise.all([loadSettings(), loadDetails()])
    buildRows()
    await loadAddresses()
  } catch (error) {
    loadError.value = error instanceof Error ? error.message : String(error)
    rows.value = []
  } finally {
    loading.value = false
  }
}

watch(() => props.visible, (visible) => {
  if (!visible) return
  scope.value = props.clients.length ? 'selected' : 'filtered'
  selectedProtocols.value = []
  rows.value = []
  loadError.value = ''
  serviceCode.value = ''
  persistedServiceCode.value = ''
  socksHost.value = ''
  void refresh()
})

watch(scope, () => {
  if (!props.visible) return
  buildRows()
  void loadAddresses()
})

const escapeHtml = (value: string): string => value
  .replace(/&/g, '&amp;')
  .replace(/</g, '&lt;')
  .replace(/>/g, '&gt;')
  .replace(/"/g, '&quot;')

const qrDataUrls = async (): Promise<Record<string, string>> => {
  const result: Record<string, string> = {}
  for (const row of visibleRows.value) {
    const source = await renderQrSource(row)
    result[row.key] = source.toDataURL('image/png')
    await yieldToUi()
  }
  return result
}

const downloadHtml = async (): Promise<void> => {
  if (!visibleRows.value.length || invalidCount.value > 0) return
  exporting.value = true
  try {
    await rememberRelayAddresses()
    const urls = await qrDataUrls()
    const order = new Map(visibleRows.value.map((row, index) => [row.key, index]))
    const groups = new Map<string, typeof visibleRows.value>()
    for (const row of visibleRows.value) {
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
              <div class="socks">${escapeHtml(socksCell(row))}</div>
            </article>`
          }).join('')}
        </div>
      </section>`).join('')
    const html = `<!doctype html>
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
    const blob = new Blob([html], { type: 'text/html;charset=utf-8' })
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    a.href = url
    a.download = `s-ui-nodes-${exportDate()}.html`
    a.click()
    URL.revokeObjectURL(url)
    push.success({ title: i18n.global.t('success'), message: i18n.global.t('client.exportDone') })
  } finally {
    exporting.value = false
  }
}

const yieldToUi = (): Promise<void> => new Promise(resolve => setTimeout(resolve, 0))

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

const renderQrCanvas = async (row: ExportRow): Promise<HTMLCanvasElement> => {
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
    serviceCode: serviceCode.value.trim(),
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
  exporting.value = true
  exportProgress.value = 0
  exportTotal.value = visibleRows.value.length
  try {
    await persistServiceCode()
    await rememberRelayAddresses()
    const list = visibleRows.value
    const protocols = Array.from(new Set(list.map(row => row.protocol)))
    const headers: SheetHeaders = {
      name: i18n.global.t('client.name'),
      ip: i18n.global.t('client.exportIp'),
      socks: i18n.global.t('client.exportSocksLink'),
      credential: i18n.global.t('client.exportCredential'),
      nodeLink: i18n.global.t('client.exportNodeLink'),
      linkWithProtocol: protocol => i18n.global.t('client.exportLinkWithProtocol', { protocol: protocol.toUpperCase() }),
    }
    const sheetRows: ExportSheetRow[] = list.map(row => ({
      clientName: row.clientName,
      ip: ipText(row),
      socks: socksCell(row),
      credential: row.credential,
      link: rowLink(row),
    }))
    const xlsx = buildExportXlsx(sheetRows, headers, protocols.length === 1 ? protocols[0] : null)
    const names = assignPngNames(list)
    const entries: ZipEntry[] = [{
      name: `s-ui-nodes-${exportDate()}.xlsx`,
      data: xlsx,
    }]
    for (let index = 0; index < list.length; index++) {
      const qr = await renderQrCanvas(list[index])
      const png = await canvasToBytes(qr)
      exportProgress.value = index + 1
      entries.push({ name: `二维码/${names[index]}`, data: png })
      await yieldToUi()
    }
    const zip = createZip(entries)
    downloadBytes(`s-ui-nodes-${exportDate()}.zip`, zip, 'application/zip')
    push.success({
      title: i18n.global.t('success'),
      message: i18n.global.t('client.exportZipDone', { rows: list.length, images: list.length }),
    })
  } catch (error) {
    push.error({
      title: i18n.global.t('failed'),
      message: `${i18n.global.t('client.exportZipFailed')}: ${error instanceof Error ? error.message : String(error)}`,
    })
  } finally {
    exporting.value = false
    exportTotal.value = 0
    exportProgress.value = 0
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
