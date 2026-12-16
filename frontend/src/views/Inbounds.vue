<template>
  <InboundVue 
    :id="modal.id"
    v-model="modal.visible"
    :visible="modal.visible"
    @close="closeModal"
    @saved="loadPage()"
  />
  <InboundMembers
    :inbound="memberInbound"
    :paused="hidden"
    :maintenance="data.maintenance"
    @close="memberInbound = null"
  />
  <Stats
    v-model="stats.visible"
    :visible="stats.visible"
    :resource="stats.resource"
    :tag="stats.tag"
    @close="closeStats"
  />
  <Sessions
    v-model="sessions.visible"
    :visible="sessions.visible"
    resource="inbound"
    tag-pagination
    :tag="sessions.tag"
    @close="closeSessions"
  />
  <ListToolbar
    v-model="search"
    :count="`${total} / ${totalAll}`"
  >
    <template #filters>
      <a-select
        v-model:value="typeFilter"
        allow-clear
        :options="typeOptions"
        :placeholder="$t('ui.allTypes')"
        style="width: 150px;"
      />
      <a-select
        v-model:value="stateFilter"
        :options="stateOptions"
        style="width: 130px;"
      />
      <a-select
        v-model:value="order"
        :options="orderOptions"
        :aria-label="$t('in.listOrder')"
        style="width: 150px;"
      />
    </template>
    <template #actions>
      <a-button
        type="primary"
        @click="showModal(0)"
      >
        {{ $t('actions.add') }}
      </a-button>
    </template>
  </ListToolbar>
  <a-alert v-if="writeError" type="error" show-icon :message="writeError" />
  <a-alert
    v-else-if="writeApply"
    :type="configSectionApplyAlertType(writeApply)"
    show-icon
    :message="configSectionApplyNotice(writeApply, translate)"
  />
  <a-alert v-if="loadError" type="error" show-icon :message="loadError">
    <template #action>
      <a-button size="small" @click="loadPage">{{ $t('ui.dbAdmin.refresh') }}</a-button>
    </template>
  </a-alert>
  <a-table
    :data-source="items"
    :columns="columns"
    :pagination="{ ...pagination, total }"
    :loading="loading"
    row-key="id"
    size="middle"
    :row-class-name="rowClassName"
    :scroll="{ x: 'max-content' }"
    @change="onTableChange"
  >
    <template #emptyText>
      <a-empty v-if="!loadError" :description="$t('ui.noDataHint')">
        <a-button
          type="primary"
          @click="showModal(0)"
        >
          {{ $t('ui.addFirst') }}
        </a-button>
      </a-empty>
    </template>
    <template #bodyCell="{ column, record }">
      <template v-if="column.key === 'enable'">
        <a-switch
          :checked="record.enable !== false"
          :loading="toggling[record.id]"
          :disabled="toggling[record.id]"
          :aria-label="$t('enable')"
          size="small"
          @change="(val: any) => toggleEnable(record, !!val)"
        />
      </template>
      <template v-else-if="column.key === 'tag'">
        <a-space :size="6">
          <span class="inbound-tag">{{ record.tag }}</span>
          <a-tag
            v-if="record.enable === false"
            color="default"
          >
            {{ $t('disable') }}
          </a-tag>
        </a-space>
      </template>
      <template v-else-if="column.key === 'tls'">
        <a-tag :color="record.tls_id > 0 ? 'green' : 'default'" :title="record.tlsName">
          {{ record.tls_id > 0 ? $t('enable') : $t('disable') }}
        </a-tag>
      </template>
      <template v-else-if="column.key === 'proxy'">
        <a-tooltip
          v-if="proxyMode(record) !== 'off'"
          :title="proxyProtocolHint(record)"
        >
          <a-tag :color="proxyMode(record) === 'auto' ? 'green' : 'blue'">
            {{ proxyProtocolLabel(record) }}
          </a-tag>
        </a-tooltip>
        <a-tag
          v-else
          color="default"
        >
          {{ proxyProtocolLabel(record) }}
        </a-tag>
      </template>
      <template v-else-if="column.key === 'users'">
        <a-button
          v-if="record.userCount > 0"
          type="link"
          size="small"
          :aria-label="`${$t('pages.clients')} · ${record.tag}`"
          @click="memberInbound = { id: record.id, tag: record.tag }"
        >
          {{ record.userCount }}
        </a-button>
        <span v-else>{{ record.userCount ?? '-' }}</span>
      </template>
      <template v-else-if="column.key === 'online'">
        <a-tooltip
          v-if="record.online && !data.maintenance"
          :title="$t('sessions.title')"
        >
          <a-tag
            color="green"
            style="cursor: pointer;"
            @click="showSessions(record.tag)"
          >
            {{ $t('online') }}
          </a-tag>
        </a-tooltip>
        <span v-else>-</span>
      </template>
      <template v-else-if="column.key === 'actions'">
        <a-space :size="2">
          <a-tooltip :title="$t('actions.edit')">
            <a-button
              type="text"
              shape="circle"
              :aria-label="$t('actions.edit')"
              @click="showModal(record.id)"
            >
              <template #icon>
                <AppIcon name="file-edit" />
              </template>
            </a-button>
          </a-tooltip>
          <a-popconfirm
            :title="$t('confirm')"
            :ok-text="$t('yes')"
            :cancel-text="$t('no')"
            :disabled="deleting.has(record.id)"
            ok-type="danger"
            @confirm="delInbound(record.id)"
          >
            <a-tooltip :title="$t('actions.del')">
              <a-button
                type="text"
                shape="circle"
                danger
                :loading="deleting.has(record.id)"
                :aria-label="$t('actions.del')"
              >
                <template #icon>
                  <AppIcon name="file-remove" />
                </template>
              </a-button>
            </a-tooltip>
          </a-popconfirm>
          <a-tooltip :title="$t('actions.clone')">
            <a-button
              type="text"
              shape="circle"
              :aria-label="$t('actions.clone')"
              :loading="cloneLoading"
              @click="clone(record.id)"
            >
              <template #icon>
                <AppIcon name="content-duplicate" />
              </template>
            </a-button>
          </a-tooltip>
          <a-tooltip
            v-if="data.enableTraffic"
            :title="$t('stats.graphTitle')"
          >
            <a-button
              type="text"
              shape="circle"
              :aria-label="$t('stats.graphTitle')"
              @click="showStats(record.tag)"
            >
              <template #icon>
                <AppIcon name="chart-line" />
              </template>
            </a-button>
          </a-tooltip>
        </a-space>
      </template>
    </template>
  </a-table>
</template>

<script lang="ts" setup>
import Data from '@/store/modules/data'
import InboundVue from '@/layouts/modals/Inbound.vue'
import Stats from '@/layouts/modals/Stats.vue'
import Sessions from '@/layouts/modals/Sessions.vue'
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from 'vue'
import { i18n } from '@/locales'
import { createInbound, type Inbound } from '@/types/inbounds'
import { proxyProtocolMode } from '@/utils/proxyProtocol'
import { configSectionApplyAlertType, configSectionApplyNotice, type ConfigSectionApply } from '@/clients/configSections'
import RandomUtil from '@/plugins/randomUtil'
import ListToolbar from '@/components/ListToolbar.vue'
import InboundMembers from '@/inbounds/InboundMembers.vue'
import { readInboundDetail, readInboundPage, saveInbound, type InboundListRow, type InboundSaveAction } from '@/inbounds/api'

const data = Data()

const columns = computed(() => [
  { title: i18n.global.t('enable'), key: 'enable', width: 70 },
  { title: i18n.global.t('objects.tag'), dataIndex: 'tag', key: 'tag', width: 180 },
  { title: i18n.global.t('type'), dataIndex: 'type', key: 'type', width: 130 },
  { title: i18n.global.t('in.addr'), dataIndex: 'listen', key: 'listen', width: 150 },
  { title: i18n.global.t('in.port'), dataIndex: 'listen_port', key: 'port', width: 90 },
  { title: i18n.global.t('objects.tls'), key: 'tls', width: 90 },
  { title: i18n.global.t('in.proxyProtocol'), key: 'proxy', width: 130 },
  { title: i18n.global.t('pages.clients'), key: 'users', width: 90 },
  { title: i18n.global.t('online'), key: 'online', width: 90 },
  { title: i18n.global.t('actions.operations'), key: 'actions', width: 170 },
])

const translate = (key: string) => i18n.global.t(key)
const writeError = ref('')
const writeApply = ref<ConfigSectionApply>()
const deleting = reactive(new Set<number>())

const items = ref<InboundListRow[]>([])
const total = ref(0)
const totalAll = ref(0)
const types = ref<string[]>([])
const loading = ref(false)
const loadError = ref('')
const memberInbound = ref<Pick<InboundListRow, 'id' | 'tag'> | null>(null)
const search = ref('')
const typeFilter = ref<string>()
const stateFilter = ref<'all' | 'on' | 'off'>('all')
const order = ref<'asc' | 'desc'>('asc')
const isHidden = () => document.hidden || document.visibilityState === 'hidden'
const hidden = ref(isHidden())
let pending: AbortController | undefined
let searchTimer: ReturnType<typeof setTimeout> | undefined
let pollTimer: ReturnType<typeof setInterval> | undefined
let alive = true

const typeOptions = computed(() => types.value.map(t => ({ label: t, value: t })))

const stateOptions = computed(() => [
  { label: i18n.global.t('ui.allStates'), value: 'all' },
  { label: i18n.global.t('ui.enabled'), value: 'on' },
  { label: i18n.global.t('ui.disabled'), value: 'off' },
])

const orderOptions = computed(() => [
  { label: i18n.global.t('in.listOrderAscending'), value: 'asc' },
  { label: i18n.global.t('in.listOrderDescending'), value: 'desc' },
])

const pagination = reactive({
  current: 1,
  pageSize: 10,
  showSizeChanger: true,
  pageSizeOptions: ['10', '20', '50'],
  showTotal: (total: number) => `${total}`,
})

function abortRead() {
  pending?.abort()
  pending = undefined
  loading.value = false
}

function stopSearch() {
  clearTimeout(searchTimer)
  searchTimer = undefined
}

async function loadPage() {
  stopSearch()
  abortRead()
  if (!alive || hidden.value || isHidden()) return
  const read = new AbortController()
  pending = read
  loading.value = true
  loadError.value = ''
  try {
    for (let attempt = 0; attempt < 2; attempt++) {
      const msg = await readInboundPage({
        page: pagination.current,
        limit: pagination.pageSize,
        q: search.value.trim() || undefined,
        type: typeFilter.value,
        state: stateFilter.value,
        order: order.value,
      }, read.signal)
      if (read.signal.aborted || isHidden()) return
      const result = msg.obj
      if (!msg.success || !Array.isArray(result?.items) || !Array.isArray(result.types) ||
          !Number.isSafeInteger(result.total) || !Number.isSafeInteger(result.totalAll)) {
        loadError.value = msg.msg || i18n.global.t('failed')
        return
      }
      total.value = result.total
      totalAll.value = result.totalAll
      types.value = result.types
      const lastPage = Math.max(1, Math.ceil(total.value / pagination.pageSize))
      if (pagination.current > lastPage) {
        items.value = []
        pagination.current = lastPage
        if (total.value > 0) continue
      }
      items.value = result.items
      return
    }
    loadError.value = i18n.global.t('failed')
  } finally {
    if (pending === read) {
      pending = undefined
      loading.value = false
    }
  }
}

const onTableChange = (p: { current?: number, pageSize?: number }) => {
  const limit = p.pageSize ?? pagination.pageSize
  if (![10, 20, 50].includes(limit)) return
  const page = limit === pagination.pageSize ? p.current ?? 1 : 1
  if (pagination.current === page && pagination.pageSize === limit) return
  pagination.current = page
  pagination.pageSize = limit
  memberInbound.value = null
  items.value = []
  void loadPage()
}

watch([search, typeFilter, stateFilter, order], ([q], [previousQ]) => {
  abortRead()
  stopSearch()
  pagination.current = 1
  memberInbound.value = null
  items.value = []
  total.value = 0
  loadError.value = ''
  if (q !== previousQ) searchTimer = setTimeout(() => { void loadPage() }, 200)
  else void loadPage()
}, { flush: 'sync' })

watch(() => data.maintenance, () => {
  items.value = items.value.map(item => ({ ...item, online: false }))
  void loadPage()
}, { flush: 'sync' })

function onVisibilityChange() {
  hidden.value = isHidden()
  if (hidden.value) {
    stopSearch()
    abortRead()
    return
  }
  void loadPage()
}

onMounted(() => {
  document.addEventListener('visibilitychange', onVisibilityChange)
  onVisibilityChange()
  pollTimer = setInterval(() => {
    if (!pending && searchTimer === undefined && !hidden.value) void loadPage()
  }, 10000)
})
onBeforeUnmount(() => {
  alive = false
  abortRead()
  stopSearch()
  clearInterval(pollTimer)
  document.removeEventListener('visibilitychange', onVisibilityChange)
})

const modal = ref({
  visible: false,
  id: 0,
})

const showModal = (id: number) => {
  modal.value.id = id
  modal.value.visible = true
}
const closeModal = () => {
  modal.value.visible = false
}

const rowClassName = (record: InboundListRow) => record.enable === false ? 'inbound-disabled' : ''

const proxyMode = (item: InboundListRow) => proxyProtocolMode(item.proxyProtocol && {
  enabled: false, trustedCidrs: [], headerTimeout: 0, ...item.proxyProtocol,
})

const proxyProtocolLabel = (item: InboundListRow) => {
  switch (proxyMode(item)) {
    case 'auto':
      return i18n.global.t('in.proxyProtocolModeAuto')
    case 'strict':
      return i18n.global.t('in.proxyProtocolModeStrict')
    default:
      return i18n.global.t('in.proxyProtocolModeOff')
  }
}

const proxyProtocolHint = (item: InboundListRow) => {
  const trusted = item.proxyProtocol?.trustedCidrs ?? []
  return trusted.length > 0 ? trusted.join(', ') : i18n.global.t('in.proxyProtocolEmpty')
}

async function loadForWrite(id: number) {
  writeError.value = ''
  writeApply.value = undefined
  const msg = await readInboundDetail(id)
  if (!alive) return
  const row = msg.success && Array.isArray(msg.obj?.inbounds) ? msg.obj.inbounds.find(inbound => inbound.id === id) : undefined
  if (!row) writeError.value = msg.msg || translate('failed')
  return row
}

async function persistInbound(action: InboundSaveAction, payload: Inbound | string) {
  writeError.value = ''
  writeApply.value = undefined
  const msg = await saveInbound(action, payload)
  if (!alive) return false
  const apply = msg.obj?.apply
  if (!msg.success || msg.obj?.saved !== true || !apply || !['applied', 'pending', 'failed', 'notRequired'].includes(apply.state)) {
    writeError.value = msg.msg || translate('failed')
    return false
  }
  writeApply.value = apply
  return true
}

const delInbound = async (id: number) => {
  const tag = items.value.find(item => item.id === id)?.tag
  if (!tag || deleting.has(id)) return
  deleting.add(id)
  try {
    if (!await persistInbound('del', tag)) return
    if (memberInbound.value?.id === id) memberInbound.value = null
    await loadPage()
  } finally {
    deleting.delete(id)
  }
}

const toggling = ref<Record<number, boolean>>({})

const toggleEnable = async (item: InboundListRow, enable: boolean) => {
  const id = item.id
  if (item.enable === enable || toggling.value[id]) return
  toggling.value[id] = true
  try {
    const full = await loadForWrite(id)
    if (full && await persistInbound('edit', { ...full, enable })) await loadPage()
  } finally {
    delete toggling.value[id]
  }
}

const cloneLoading = ref(false)

const clone = async (id: number) => {
  if (cloneLoading.value) return
  cloneLoading.value = true
  try {
    const inbound = await loadForWrite(id)
    if (!inbound) return
    const copy = createInbound(inbound.type, {
      ...inbound,
      id: 0,
      tag: `${inbound.type}-${RandomUtil.randomSeq(8)}`,
      listen_port: RandomUtil.randomIntRange(10000, 60000),
    })
    if (await persistInbound('new', copy)) await loadPage()
  } finally {
    cloneLoading.value = false
  }
}

const stats = ref({
  visible: false,
  resource: "inbound",
  tag: "",
})

const showStats = (tag: string) => {
  stats.value.tag = tag
  stats.value.visible = true
}
const closeStats = () => {
  stats.value.visible = false
}

const sessions = ref({
  visible: false,
  tag: "",
})

const showSessions = (tag: string) => {
  sessions.value.tag = tag
  sessions.value.visible = true
}
const closeSessions = () => {
  sessions.value.visible = false
}
</script>
<style scoped>
.inbound-tag {
  font-weight: 500;
}

:deep(.inbound-disabled) {
  opacity: 0.55;
}
</style>
