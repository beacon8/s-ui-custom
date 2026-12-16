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
          :disabled="testRunning || testableAllCount === 0"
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
              :disabled="testableSelectedCount === 0"
              @click="startTest('selected')"
            >
              {{ $t('out.testSelected', { n: testableSelectedCount }) }}
            </a-menu-item>
            <a-menu-item
              key="filtered"
              :disabled="testableFilteredCount === 0"
              @click="startTest('filtered')"
            >
              {{ $t('out.testFiltered', { n: testableFilteredCount }) }}
            </a-menu-item>
            <a-menu-item
              key="all"
              :disabled="testableAllCount === 0"
              @click="startTest('all')"
            >
              {{ $t('out.testAll', { n: testableAllCount }) }}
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
        <span class="search-count">{{ total }} / {{ counts.total }}</span>
        <a-button
          size="small"
          :loading="selectAllLoading"
          :disabled="!canSelectAllMatching || selectAllLoading"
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
        :data-source="items"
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
import clientApi from '@/clients/api'
import OutboundVue from '@/layouts/modals/Outbound.vue'
import OutboundBulk from '@/layouts/modals/OutboundBulk.vue'
import OutboundReplaceIp from '@/layouts/modals/OutboundReplaceIp.vue'
import Stats from '@/layouts/modals/Stats.vue'
import Sessions from '@/layouts/modals/Sessions.vue'
import { Outbound } from '@/types/outbounds'
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { i18n } from '@/locales'
import UrlTestTarget from '@/components/UrlTestTarget.vue'
import { useUrlTestTarget } from '@/composables/useUrlTestTarget'
import { parseBatchOutboundSearch } from '@/utils/outboundSearch'
import outboundApi, { type OutboundListRow } from '@/outbounds/api'
import { useOutboundPage } from '@/outbounds/useOutboundPage'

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
const testable = (o: Pick<OutboundListRow, 'type'>) => o.type !== 'block'

const {
  query,
  page,
  limit,
  items,
  total,
  counts,
  loading,
  setFilter,
  setPageSize,
  goToPage,
  refreshPage,
  selection,
  start,
  stop,
} = useOutboundPage()

const searchQuery = ref('')
const batchOpen = ref(false)
const batchDraft = ref('')
// Parsed once when 应用 is clicked; while editing the draft these stay put.
const batchTerms = ref<string[][]>([])
const batchActive = computed(() => batchTerms.value.length > 0)

const activeBatchText = (): string => batchTerms.value.map(row => row.join(' ')).join('\n')

const applyBatch = () => {
  batchTerms.value = parseBatchOutboundSearch(batchDraft.value)
  searchQuery.value = ''
  batchOpen.value = false
  void setFilter({ q: '', batch: activeBatchText() })
}

const clearBatch = () => {
  batchDraft.value = ''
  batchTerms.value = []
  batchOpen.value = false
  void setFilter({ q: searchQuery.value, batch: '' })
}

watch(searchQuery, (q) => {
  if (batchActive.value) return
  void setFilter({ q, batch: '' })
})

const selectedTags = ref<string[]>([])
const selectedRows = ref<Record<string, OutboundListRow>>({})
const replaceModal = ref(false)
const replaceDone = ref(false)
const selectable = (item: Pick<OutboundListRow, 'type'>): boolean => ['socks', 'http'].includes(item.type)

const selectedRow = (tag: string): OutboundListRow | undefined => selectedRows.value[tag]

const dropSelected = (tag: string): void => {
  if (!Object.hasOwn(selectedRows.value, tag)) return
  const next = { ...selectedRows.value }
  delete next[tag]
  selectedRows.value = next
  selectedTags.value = selectedTags.value.filter(item => item !== tag)
}

// Keep only the current page and selected rows. A selected tag returning with
// a different id was deleted and rebuilt; drop the old selection so a later
// action cannot silently hit the new same-name outbound.
watch(items, (list) => {
  const next = { ...selectedRows.value }
  const stale: string[] = []
  for (const item of list) {
    const prev = next[item.tag]
    if (!prev) continue
    if (prev.id !== item.id || !selectable(item)) {
      delete next[item.tag]
      stale.push(item.tag)
    } else {
      next[item.tag] = item
    }
  }
  if (stale.length > 0) {
    selectedRows.value = next
    selectedTags.value = selectedTags.value.filter(tag => !stale.includes(tag))
  }
}, { immediate: true })

// Zero outside batch mode so a disabled button does not advertise a count for
// the full list ("select everything" by accident was the caveat).
const selectableMatchCount = computed(() => {
  if (!batchActive.value) return 0
  return counts.filteredSelectable
})

// Selections from another filter must not disable selecting the new match set:
// only an empty filtered match set blocks this action. Re-selecting already
// selected tags is a harmless snapshot merge.
const canSelectAllMatching = computed(() => {
  return batchActive.value && counts.filteredSelectable > 0
})

const selectAllLoading = ref(false)
const selectAllMatching = async () => {
  if (selectAllLoading.value || !canSelectAllMatching.value) return
  selectAllLoading.value = true
  try {
    const result = await selection('selectable')
    if (!result.ok || !result.items) return
    // Freeze the server's snapshot rows into the local selection; later new
    // matches on the server must not silently join an existing selection.
    const nextRows = { ...selectedRows.value }
    const nextTags = [...selectedTags.value]
    for (const item of result.items) {
      if (!item?.tag || !selectable(item)) continue
      if (!Object.hasOwn(nextRows, item.tag)) nextTags.push(item.tag)
      nextRows[item.tag] = item
    }
    selectedRows.value = nextRows
    selectedTags.value = nextTags
  } finally {
    selectAllLoading.value = false
  }
}

const closeReplace = () => {
  replaceModal.value = false
  if (replaceDone.value) {
    selectedTags.value = []
    selectedRows.value = {}
    replaceDone.value = false
    clearConfigCache()
    void refreshPage()
  }
}

const replaceTargets = computed((): Outbound[] => {
  return selectedTags.value
    .map(tag => selectedRows.value[tag])
    .filter((item): item is OutboundListRow => item !== undefined && selectable(item))
    .map(item => item as unknown as Outbound)
})

// Ant reports the selected keys in table order. Keep the existing order and
// append only newly selected keys, so C -> B -> A is preserved.
const onSelectionChange = (keys: (string | number)[]) => {
  const next = keys.map(String)
  const nextSet = new Set(next)
  const pageByTag = new Map(items.value.map(item => [item.tag, item]))
  const rows = { ...selectedRows.value }
  for (const tag of Object.keys(rows)) {
    if (!nextSet.has(tag)) delete rows[tag]
  }
  for (const tag of next) {
    const pageRow = pageByTag.get(tag)
    if (!pageRow) continue
    const prev = rows[tag]
    if (prev && prev.id !== pageRow.id) {
      // Same-name rebuild: never redirect the old selection onto the new row.
      delete rows[tag]
      continue
    }
    rows[tag] = pageRow
  }
  const finalTags = next.filter(tag => Object.hasOwn(rows, tag))
  selectedRows.value = rows
  const kept = selectedTags.value.filter(tag => finalTags.includes(tag))
  const added = finalTags.filter(tag => !selectedTags.value.includes(tag))
  selectedTags.value = [...kept, ...added]
}

const rowSelection = computed(() => ({
  selectedRowKeys: selectedTags.value,
  preserveSelectedRowKeys: true,
  getCheckboxProps: (item: OutboundListRow) => ({ disabled: !selectable(item) }),
  onChange: onSelectionChange,
}))

const outboundTags = computed((): string[] => {
  const tags = new Set<string>()
  for (const o of Data().outbounds ?? []) if (o?.tag) tags.add(o.tag)
  for (const e of Data().endpoints ?? []) if (e?.tag) tags.add(e.tag)
  return [...tags]
})

const onlines = computed(() => {
  return Data().onlines.outbound?? []
})

const display = (value: unknown): string => {
  if (value === undefined || value === null || value === '') return '—'
  return String(value)
}

const tlsText = (item: OutboundListRow): string => {
  if (!Object.hasOwn(item, 'tls')) return '—'
  return i18n.global.t(item.tls ? 'enable' : 'disable')
}

const paginationConfig = computed(() => {
  if (total.value <= 10) return false
  return {
    current: page.value,
    pageSize: limit.value,
    total: total.value,
    showSizeChanger: true,
    pageSizeOptions: ['10', '25', '50', '100'],
    onChange: (nextPage: number) => { void goToPage(nextPage) },
    onShowSizeChange: (_current: number, size: number) => { void setPageSize(size) },
  }
})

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

const testableAllCount = computed(() => counts.testable)
const testableFilteredCount = computed(() => counts.filteredTestable)
const testableSelectedTags = computed(() => {
  return selectedTags.value.filter((tag) => {
    const row = selectedRow(tag)
    return row !== undefined && testable(row)
  })
})
const testableSelectedCount = computed(() => testableSelectedTags.value.length)

const runTest = async (tags: string[], link?: string) => {
  if (testRunning.value) return
  const unique = [...new Set(tags)].filter(Boolean)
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

const startTest = async (scope: 'selected' | 'filtered' | 'all') => {
  if (testRunning.value) return
  if (scope === 'selected') {
    await runTest(testableSelectedTags.value)
    return
  }
  // all/filtered scopes are resolved by the same bounded selection endpoint
  // instead of reading or filtering a full outbound collection client-side.
  const filter = scope === 'filtered' ? { q: query.q, batch: query.batch } : { q: '', batch: '' }
  const result = await selection('testable', filter)
  if (!result.ok || !result.items) return
  await runTest(result.items.map(item => item.tag))
}

// Retrying failures keeps the address used by the previous round, so a changed
// custom URL does not silently mix two targets in one result set.
const retestFailed = () => {
  if (!testRun.value) return
  void runTest([...lastFailed.value], testRun.value.link)
}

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

// The full outbound list is no longer preloaded. Actions that need tag choices
// or duplicate checks fetch the credential-free options projection on demand,
// scoped to the modal lifetime; dialogs share Data().checkTag/Dial helpers.
let actionOptionsSeq = 0
const clearConfigCache = (): void => {
  Data().outbounds = []
  Data().endpoints = []
}

const loadActionOptions = async (): Promise<void> => {
  const seq = ++actionOptionsSeq
  const rows: Outbound[] = []
  let cursor = ''
  for (let page = 0; page < 2000; page++) {
    const msg = await clientApi.options('outbound', '', [], cursor, 100)
    if (seq !== actionOptionsSeq) return
    if (!msg.success || !msg.obj) break
    const items = Array.isArray(msg.obj.items) ? msg.obj.items : []
    for (const option of items) {
      const tag = String(option?.label ?? '')
      if (!tag) continue
      const id = Number(option?.value)
      rows.push({ id: Number.isFinite(id) ? id : 0, type: '', tag } as Outbound)
    }
    const next = typeof msg.obj.nextCursor === 'string' ? msg.obj.nextCursor : ''
    if (!next) break
    cursor = next
  }
  if (seq !== actionOptionsSeq) return
  Data().outbounds = rows
}

const modal = ref({
  visible: false,
  id: 0,
  data: '',
})
let editSeq = 0

const showModal = async (id: number) => {
  const seq = ++editSeq
  if (id === 0) {
    await loadActionOptions()
    if (seq !== editSeq) return
    modal.value = { visible: true, id: 0, data: '' }
    return
  }
  // The list projection only carries display fields; load full options (with
  // credentials) on demand through the detail endpoint.
  const [, msg] = await Promise.all([loadActionOptions(), outboundApi.detail(id)])
  if (seq !== editSeq) return
  if (!msg.success || !msg.obj) {
    clearConfigCache()
    return
  }
  modal.value = { visible: true, id, data: JSON.stringify(msg.obj) }
}

const closeModal = () => {
  editSeq++
  const wasVisible = modal.value.visible
  modal.value.visible = false
  actionOptionsSeq++
  clearConfigCache()
  if (wasVisible) void refreshPage()
}

const bulkModal = ref({ visible: false })

const showBulkModal = async () => {
  const seq = ++editSeq
  await loadActionOptions()
  if (seq !== editSeq) return
  bulkModal.value.visible = true
}

const closeBulkModal = () => {
  editSeq++
  const wasVisible = bulkModal.value.visible
  bulkModal.value.visible = false
  actionOptionsSeq++
  clearConfigCache()
  if (wasVisible) void refreshPage()
}

const stats = ref({
  visible: false,
  resource: 'outbound',
  tag: '',
})

const delOutbound = async (tag: string) => {
  const ok = await Data().save('outbounds', 'del', tag)
  if (ok) {
    // Save answers with the legacy full collection; keep only bounded page rows.
    clearConfigCache()
    dropSelected(tag)
    await refreshPage()
  }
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
  tag: '',
})

const showSessions = (tag: string) => {
  sessions.value.tag = tag
  sessions.value.visible = true
}
const closeSessions = () => {
  sessions.value.visible = false
}

onMounted(() => {
  clearConfigCache()
  void start()
})
onBeforeUnmount(() => {
  editSeq++
  actionOptionsSeq++
  stop()
  clearConfigCache()
})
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
