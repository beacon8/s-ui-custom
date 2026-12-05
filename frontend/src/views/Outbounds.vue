<template>
  <OutboundVue
    :id="modal.id"
    v-model="modal.visible"
    :visible="modal.visible"
    :data="modal.data"
    :tags="outboundTags"
    @close="closeModal"
  />
  <OutboundReplaceIp
    :visible="replaceModal"
    :targets="replaceTargets"
    @close="closeReplace"
    @done="replaceDone = true"
  />
  <OutboundBulk
    v-model="bulkModal.visible"
    :visible="bulkModal.visible"
    :outbound-tags="outboundTags"
    @close="closeBulkModal"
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
    resource="outbound"
    :tag="sessions.tag"
    @close="closeSessions"
  />
  <a-row
    :gutter="[12, 12]"
    justify="start"
    align="middle"
    style="margin-bottom: 12px;"
  >
    <a-col flex="none">
      <a-button
        type="primary"
        @click="showModal(0)"
      >
        {{ $t('actions.add') }}
      </a-button>
    </a-col>
    <a-col flex="none">
      <a-button
        type="primary"
        @click="showBulkModal"
      >
        {{ $t('actions.addbulk') }}
      </a-button>
    </a-col>
    <a-col flex="none">
      <a-button
        danger
        :disabled="selectedTags.length === 0"
        @click="replaceModal = true"
      >
        {{ $t('outboundReplace.button') }}<template v-if="selectedTags.length"> ({{ selectedTags.length }})</template>
      </a-button>
    </a-col>
    <a-col flex="none">
      <a-dropdown :trigger="['click']">
        <a-button
          type="default"
          :loading="testRunning"
          :disabled="testRunning || testableAll.length === 0"
        >
          <template #icon>
            <AppIcon name="speedometer" />
          </template>
          {{ $t('out.testScope') }}
        </a-button>
        <template #overlay>
          <a-menu>
            <a-menu-item
              key="selected"
              :disabled="testableSelected.length === 0"
              @click="startTest('selected')"
            >
              {{ $t('out.testSelected', { n: testableSelected.length }) }}
            </a-menu-item>
            <a-menu-item
              key="filtered"
              :disabled="testableFiltered.length === 0"
              @click="startTest('filtered')"
            >
              {{ $t('out.testFiltered', { n: testableFiltered.length }) }}
            </a-menu-item>
            <a-menu-item
              key="all"
              :disabled="testableAll.length === 0"
              @click="startTest('all')"
            >
              {{ $t('out.testAll', { n: testableAll.length }) }}
            </a-menu-item>
          </a-menu>
        </template>
      </a-dropdown>
    </a-col>
    <a-col
      v-if="testRun"
      flex="none"
      class="outbound-test-status"
    >
      <span>{{ $t('out.testProgress', { done: testRun.done, total: testRun.total, failed: testRun.failed }) }}</span>
      <a-button
        v-if="!testRunning && lastFailed.length > 0"
        size="small"
        @click="retestFailed"
      >
        {{ $t('out.testFailedRetry', { n: lastFailed.length }) }}
      </a-button>
    </a-col>
    <UrlTestTarget />
  </a-row>
  <a-row
    :gutter="[12, 12]"
    align="middle"
    style="margin-bottom: 12px;"
  >
    <a-col
      :xs="24"
      :sm="16"
      :md="14"
      :lg="11"
    >
      <div class="outbound-search-row">
        <a-input
          v-model:value="searchQuery"
          allow-clear
          :disabled="batchActive"
          :placeholder="$t('out.searchPlaceholder')"
          class="outbound-search-input"
        >
          <template #prefix>
            <AppIcon name="magnify" />
          </template>
        </a-input>
        <a-popover
          v-model:open="batchOpen"
          trigger="click"
          placement="bottomLeft"
        >
          <template #content>
            <div class="batch-search">
              <a-textarea
                v-model:value="batchDraft"
                :rows="5"
                :placeholder="$t('out.batchPlaceholder')"
              />
              <div class="batch-hint">
                {{ $t('out.batchHint') }}
              </div>
              <div class="batch-actions">
                <a-button
                  size="small"
                  @click="clearBatch"
                >
                  {{ $t('actions.clear') }}
                </a-button>
                <a-button
                  size="small"
                  type="primary"
                  @click="applyBatch"
                >
                  {{ $t('actions.apply') }}
                </a-button>
              </div>
            </div>
          </template>
          <a-button :type="batchActive ? 'primary' : 'default'">
            <template #icon>
              <AppIcon name="filter-menu-outline" />
            </template>
            {{ $t('out.batchSearch') }}
            <a-tag
              v-if="batchActive"
              color="blue"
              style="margin-left: 6px;"
            >
              {{ batchTerms.length }}
            </a-tag>
          </a-button>
        </a-popover>
      </div>
    </a-col>
    <a-col
      :xs="24"
      :sm="8"
      :md="10"
      :lg="7"
    >
      <div class="outbound-count-row">
        <span class="search-count">{{ filteredOutbounds.length }} / {{ outbounds.length }}</span>
        <a-button
          size="small"
          :disabled="!canSelectAllMatching"
          @click="selectAllMatching"
        >
          {{ $t('out.selectAllMatching', { n: selectableMatchCount }) }}
        </a-button>
      </div>
    </a-col>
  </a-row>
  <a-row :gutter="[12, 12]">
    <a-col :span="24">
      <a-table
        :columns="headers"
        :data-source="filteredOutbounds"
        :pagination="paginationConfig"
        :row-selection="rowSelection"
        :scroll="{ x: 'max-content' }"
        :loading="loading"
        row-key="tag"
        size="small"
      >
        <template #emptyText>
          <a-empty :description="$t('ui.noDataHint')" />
        </template>
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'tag'">
            {{ display(record.tag) }}
          </template>
          <template v-else-if="column.key === 'type'">
            {{ display(record.type) }}
          </template>
          <template v-else-if="column.key === 'server'">
            {{ display(record.server) }}
          </template>
          <template v-else-if="column.key === 'server_port'">
            {{ display(record.server_port) }}
          </template>
          <template v-else-if="column.key === 'tls'">
            {{ tlsText(record) }}
          </template>
          <template v-else-if="column.key === 'online'">
            <a-tooltip
              v-if="onlines.includes(record.tag)"
              :title="$t('sessions.title')"
            >
              <a-tag
                color="green"
                style="cursor: pointer; margin: 0;"
                @click="showSessions(record.tag)"
              >
                {{ $t('online') }}
              </a-tag>
            </a-tooltip>
            <span v-else>—</span>
          </template>
          <template v-else-if="column.key === 'delay'">
            <a-spin
              v-if="checkResults[record.tag]?.loading"
              size="small"
            />
            <template v-else-if="checkResults[record.tag]">
              <a-tag
                v-if="checkResults[record.tag].success"
                color="green"
                style="margin: 0;"
              >
                {{ checkResults[record.tag].data?.Delay + $t('date.ms') }}
              </a-tag>
              <a-tooltip
                v-else
                :title="checkResults[record.tag].errorMessage || $t('failed')"
              >
                <AppIcon
                  name="close-circle"
                  color="error"
                  role="img"
                  :aria-hidden="false"
                  :aria-label="checkResults[record.tag].errorMessage || $t('failed')"
                />
              </a-tooltip>
            </template>
            <span v-else>—</span>
          </template>
          <template v-else-if="column.key === 'actions'">
            <a-space size="small">
              <a-tooltip :title="$t('sessions.title')">
                <a-button
                  type="text"
                  size="small"
                  shape="circle"
                  :aria-label="$t('sessions.title')"
                  @click="showSessions(record.tag)"
                >
                  <template #icon>
                    <AppIcon name="account-multiple" />
                  </template>
                </a-button>
              </a-tooltip>
              <a-tooltip :title="$t('actions.test')">
                <a-button
                  type="text"
                  size="small"
                  shape="circle"
                  :loading="Boolean(checkResults[record.tag]?.loading)"
                  :aria-label="$t('actions.test')"
                  @click="checkOutbound(record.tag)"
                >
                  <template #icon>
                    <AppIcon name="speedometer" />
                  </template>
                </a-button>
              </a-tooltip>
              <a-tooltip :title="$t('actions.edit')">
                <a-button
                  type="text"
                  size="small"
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
                ok-type="danger"
                @confirm="delOutbound(record.tag)"
              >
                <a-tooltip :title="$t('actions.del')">
                  <a-button
                    type="text"
                    size="small"
                    danger
                    shape="circle"
                    :aria-label="$t('actions.del')"
                  >
                    <template #icon>
                      <AppIcon name="file-remove" />
                    </template>
                  </a-button>
                </a-tooltip>
              </a-popconfirm>
              <a-tooltip
                v-if="Data().enableTraffic"
                :title="$t('stats.graphTitle')"
              >
                <a-button
                  type="text"
                  size="small"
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
    </a-col>
  </a-row>
</template>

<script lang="ts" setup>
import Data from '@/store/modules/data'
import HttpUtils from '@/plugins/httputil'
import OutboundVue from '@/layouts/modals/Outbound.vue'
import OutboundBulk from '@/layouts/modals/OutboundBulk.vue'
import OutboundReplaceIp from '@/layouts/modals/OutboundReplaceIp.vue'
import Stats from '@/layouts/modals/Stats.vue'
import Sessions from '@/layouts/modals/Sessions.vue'
import { Outbound } from '@/types/outbounds'
import { computed, ref, watch } from 'vue'
import { i18n } from '@/locales'
import UrlTestTarget from '@/components/UrlTestTarget.vue'
import { useUrlTestTarget } from '@/composables/useUrlTestTarget'
import { clampPage as clampPageValue } from '@/utils/pagination'
import { useListLoading } from '@/composables/useListLoading'
import { matchesOutboundBatchSearch, matchesOutboundSearch, parseBatchOutboundSearch } from '@/utils/outboundSearch'

// What api/checkOutbound answers with.
interface CheckReply {
  OK: boolean
  Delay?: number
  Error?: string
}

interface CheckResult {
  loading?: boolean
  success: boolean
  data?: CheckReply | null
  errorMessage?: string
}

const checkResults = ref<Record<string, CheckResult>>({})
const { link: testLink } = useUrlTestTarget()

const checkOutbound = async (tag: string, link: string = testLink.value ?? ''): Promise<boolean> => {
  checkResults.value = { ...checkResults.value, [tag]: { loading: true, success: false } }
  const msg = await HttpUtils.get<CheckReply>('api/checkOutbound', { tag, link })
  const success = Boolean(msg.success && msg.obj?.OK)
  const errorMessage = success ? undefined : (msg.obj?.Error ?? msg.msg ?? '')
  checkResults.value = {
    ...checkResults.value,
    [tag]: { loading: false, success, data: msg.obj ?? null, errorMessage }
  }
  return success
}

// Testing dials the outbound itself, so it is independent from the socks/http
// restriction the replace-IP action needs.
const testable = (o: Outbound) => o.type !== 'block'

interface TestRun {
  done: number
  total: number
  failed: number
  link: string
}

const testRunning = ref(false)
const testRun = ref<TestRun | null>(null)
const lastFailed = ref<string[]>([])
const TEST_CONCURRENCY = 3

const testableAll = computed(() => outbounds.value.filter(testable))
const testableSelected = computed(() => outbounds.value.filter(o => testable(o) && selectedTags.value.includes(o.tag)))
const testableFiltered = computed(() => filteredOutbounds.value.filter(testable))

const runTest = async (tags: string[], link?: string) => {
  if (testRunning.value) return
  const unique = [...new Set(tags)].filter(tag => outbounds.value.some(o => o.tag === tag && testable(o)))
  if (unique.length === 0) return
  const target = link ?? testLink.value ?? ''
  testRunning.value = true
  lastFailed.value = []
  testRun.value = { done: 0, total: unique.length, failed: 0, link: target }
  const failed: string[] = []
  let index = 0
  let done = 0
  const worker = async () => {
    while (index < unique.length) {
      const tag = unique[index++]
      const ok = await checkOutbound(tag, target)
      done++
      if (!ok) failed.push(tag)
      testRun.value = { done, total: unique.length, failed: failed.length, link: target }
    }
  }
  try {
    await Promise.all(Array.from({ length: Math.min(TEST_CONCURRENCY, unique.length) }, worker))
  } finally {
    testRunning.value = false
    lastFailed.value = failed
  }
}

const startTest = (scope: 'selected' | 'filtered' | 'all') => {
  const list = scope === 'selected' ? testableSelected.value
    : scope === 'filtered' ? testableFiltered.value
      : testableAll.value
  void runTest(list.map(o => o.tag))
}

// Retrying failures keeps the address used by the previous round, so a changed
// custom URL does not silently mix two targets in one result set.
const retestFailed = () => {
  if (!testRun.value) return
  void runTest([...lastFailed.value], testRun.value.link)
}

const outbounds = computed((): Outbound[] => {
  return <Outbound[]> Data().outbounds
})

// Defined after `outbounds`: useListLoading reads the source once at setup.
const loading = useListLoading(() => outbounds.value)

const searchQuery = ref('')
const batchOpen = ref(false)
const batchDraft = ref('')
// Parsed once when 应用 is clicked; while editing the draft these stay put.
const batchTerms = ref<string[][]>([])
const batchActive = computed(() => batchTerms.value.length > 0)

const applyBatch = () => {
  batchTerms.value = parseBatchOutboundSearch(batchDraft.value)
  searchQuery.value = ''
  currentPage.value = 1
  batchOpen.value = false
}

const clearBatch = () => {
  batchDraft.value = ''
  batchTerms.value = []
  currentPage.value = 1
  batchOpen.value = false
}

const filteredOutbounds = computed((): Outbound[] => {
  if (batchActive.value) {
    return outbounds.value.filter((item) => matchesOutboundBatchSearch(item, batchTerms.value))
  }
  return outbounds.value.filter((item) => matchesOutboundSearch(item, searchQuery.value))
})

const selectedTags = ref<string[]>([])
const replaceModal = ref(false)
const replaceDone = ref(false)
const selectable = (item: Outbound): boolean => ['socks', 'http'].includes(item.type)

// Zero outside batch mode so a disabled button does not advertise a count for
// the full list ("select everything" by accident was the caveat).
const selectableMatchCount = computed(() => {
  if (!batchActive.value) return 0
  return filteredOutbounds.value.filter(selectable).length
})

// Only an applied batch query may select across pages. Clearing the search
// restores the full list, and this must not become "select every outbound".
const canSelectAllMatching = computed(() => {
  if (!batchActive.value) return false
  return filteredOutbounds.value.some((item) => selectable(item) && !selectedTags.value.includes(item.tag))
})

const selectAllMatching = () => {
  const existing = new Set(selectedTags.value)
  const additions = filteredOutbounds.value
    .filter((item) => selectable(item) && !existing.has(item.tag))
    .map((item) => item.tag)
  selectedTags.value = [...selectedTags.value, ...additions]
}
const closeReplace = () => {
  replaceModal.value = false
  if (replaceDone.value) {
    selectedTags.value = []
    replaceDone.value = false
  }
}

const replaceTargets = computed((): Outbound[] => {
  return selectedTags.value
    .map(tag => outbounds.value.find(item => item.tag === tag))
    .filter((item): item is Outbound => item !== undefined && selectable(item))
})

// Ant reports the selected keys in table order. Keep the existing order and
// append only newly selected keys, so C -> B -> A is preserved.
const onSelectionChange = (keys: (string | number)[]) => {
  const next = keys.map(String)
  const nextSet = new Set(next)
  const kept = selectedTags.value.filter(tag => nextSet.has(tag))
  const added = next.filter(tag => !selectedTags.value.includes(tag))
  selectedTags.value = [...kept, ...added]
}

const rowSelection = computed(() => ({
  selectedRowKeys: selectedTags.value,
  preserveSelectedRowKeys: true,
  getCheckboxProps: (item: Outbound) => ({ disabled: !selectable(item) }),
  onChange: onSelectionChange,
}))

watch(outbounds, (list) => {
  selectedTags.value = selectedTags.value.filter(tag => {
    const item = list.find(outbound => outbound.tag === tag)
    return item !== undefined && selectable(item)
  })
})

const outboundTags = computed((): string[] => {
  return [...(Data().outbounds?.map((o:Outbound) => o.tag) ?? []), ...(Data().endpoints?.map(e => e.tag) ?? [])]
})

const onlines = computed(() => {
  return Data().onlines.outbound?? []
})

const display = (value: unknown): string => {
  if (value === undefined || value === null || value === '') return '—'
  return String(value)
}

const tlsText = (item: Outbound): string => {
  if (!Object.hasOwn(item, 'tls')) return '—'
  return i18n.global.t(item.tls?.enabled ? 'enable' : 'disable')
}

// The same localStorage setting as Clients.vue: changing the page size on
// either page is intentionally shared.
const itemPerPage = ref(localStorage.getItem('items-per-page') || '10')
const pageSize = computed(() => {
  const n = Number(itemPerPage.value)
  return n > 0 ? n : 10
})
const currentPage = ref(1)

const setItemPerPage = (items: number) => {
  itemPerPage.value = items.toString()
  localStorage.setItem('items-per-page', items.toString())
}

const clampPage = () => {
  currentPage.value = clampPageValue(currentPage.value, filteredOutbounds.value.length, pageSize.value)
}

watch([() => filteredOutbounds.value.length, pageSize], clampPage, { immediate: true })
watch(searchQuery, () => {
  currentPage.value = 1
})

const paginationConfig = computed(() => {
  if (filteredOutbounds.value.length <= 10) return false
  return {
    current: currentPage.value,
    pageSize: pageSize.value,
    total: filteredOutbounds.value.length,
    showSizeChanger: true,
    pageSizeOptions: ['10', '25', '50', '100'],
    onChange: (page: number) => {
      currentPage.value = page
    },
    onShowSizeChange: (current: number, size: number) => {
      setItemPerPage(size)
      currentPage.value = current
      clampPage()
    }
  }
})

const headers = [
  { title: i18n.global.t('out.name'), dataIndex: 'tag', key: 'tag' },
  { title: i18n.global.t('type'), dataIndex: 'type', key: 'type' },
  { title: i18n.global.t('out.addr'), dataIndex: 'server', key: 'server' },
  { title: i18n.global.t('out.port'), dataIndex: 'server_port', key: 'server_port' },
  { title: i18n.global.t('objects.tls'), key: 'tls' },
  { title: i18n.global.t('online'), key: 'online' },
  { title: i18n.global.t('out.delay'), key: 'delay' },
  { title: i18n.global.t('actions.action'), key: 'actions' },
]

const modal = ref({
  visible: false,
  id: 0,
  data: "",
})

const showModal = (id: number) => {
  modal.value.id = id
  modal.value.data = id == 0 ? '' : JSON.stringify(outbounds.value.findLast(o => o.id == id))
  modal.value.visible = true
}

const closeModal = () => {
  modal.value.visible = false
}

const bulkModal = ref({ visible: false })

const showBulkModal = () => {
  bulkModal.value.visible = true
}

const closeBulkModal = () => {
  bulkModal.value.visible = false
}

const stats = ref({
  visible: false,
  resource: "outbound",
  tag: "",
})

const delOutbound = async (tag: string) => {
  const ok = await Data().save("outbounds", "del", tag)
  if (ok) clampPage()
}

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
.outbound-test-status {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  font-size: 12px;
  opacity: 0.85;
}

.outbound-search-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
}

.outbound-search-input {
  flex: 1;
  min-width: 180px;
}

.outbound-count-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 12px;
}

.batch-search {
  width: 320px;
  max-width: 80vw;
}

.batch-hint {
  margin: 8px 0;
  color: rgba(0, 0, 0, 0.45);
  font-size: 12px;
  line-height: 1.5;
}

.batch-actions {
  display: flex;
  justify-content: flex-end;
  gap: 8px;
}

.search-count {
  font-size: 12px;
  opacity: 0.6;
}
</style>
