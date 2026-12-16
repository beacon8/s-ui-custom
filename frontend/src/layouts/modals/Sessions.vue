<template>
  <a-modal
    :open="visible"
    :width="750"
    :footer="null"
    @cancel="$emit('close')"
  >
    <template #title>
      <a-flex
        justify="space-between"
        align="center"
        style="padding-inline-end: 24px;"
      >
        <div>
          <div>{{ $t('sessions.title') }}</div>
          <div style="font-size: 12px; font-weight: normal; opacity: 0.65;">
            {{ $t('objects.' + resource) + " : " + tag }}
          </div>
        </div>
        <a-space>
          <a-space size="small">
            <a-switch
              v-model:checked="autoRefresh"
              size="small"
            />
            <span style="font-size: 13px; font-weight: normal;">{{ $t('stats.autoRefresh') }}</span>
          </a-space>
          <a-tooltip :title="$t('actions.update')">
            <a-button
              type="text"
              shape="circle"
              :disabled="closingSessionId !== null"
              :aria-label="$t('actions.update')"
              @click="loadData"
            >
              <template #icon>
                <AppIcon
                  name="refresh"
                  :spin="loading"
                />
              </template>
            </a-button>
          </a-tooltip>
        </a-space>
      </a-flex>
    </template>

    <div style="max-height: 65vh; overflow-y: auto;">
      <a-flex v-if="isTagPageMode && tagSort" align="center" wrap="wrap" gap="small" style="margin-bottom: 8px;">
        <span v-if="tagSampledAt !== null">{{ $t('sessions.snapshotAt', { time: formattedTagSample }) }}</span>
        <a-button size="small" :disabled="loading" @click="loadData">{{ $t('sessions.resample') }}</a-button>
        <a-button size="small" @click="changeTagSort(undefined)">{{ $t('sessions.liveOrder') }}</a-button>
      </a-flex>
      <a-alert
        v-if="closeNotice !== ''"
        :message="closeNoticeMessage"
        type="warning"
        show-icon
        style="margin-bottom: 8px;"
      />
      <a-alert
        v-if="stableUnavailable"
        :message="tagFailureMessage"
        type="error"
        show-icon
      >
        <template v-if="isTagPageMode && !tagSort" #action>
          <a-button size="small" @click="loadData">{{ $t('actions.update') }}</a-button>
        </template>
      </a-alert>
      <a-alert
        v-else-if="showEmpty"
        :message="$t('sessions.empty')"
        type="info"
        show-icon
      />
      <a-table
        v-else
        :data-source="sessions"
        :columns="headers"
        :loading="loading"
        :pagination="tablePagination"
        size="small"
        row-key="id"
        :scroll="{ x: 'max-content' }"
        @change="onTableChange"
      >
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'user'">
            <a-tooltip :title="record.user">
              <span class="session-truncate session-tag">{{ record.user }}</span>
            </a-tooltip>
          </template>
          <template v-else-if="column.key === 'inbound'">
            <a-tooltip :title="record.inbound">
              <span class="session-truncate session-tag">{{ record.inbound }}</span>
            </a-tooltip>
          </template>
          <template v-else-if="column.key === 'source'">
            <a-tooltip>
              <template #title>
                {{ record.client || record.source }}
                <template v-if="record.client && record.client != record.source">
                  <br>{{ $t('sessions.via', { source: record.source }) }}
                </template>
              </template>
              <span class="session-truncate session-addr">{{ record.client || record.source }}</span>
            </a-tooltip>
            <span
              v-if="record.client && record.client != record.source"
              class="session-via"
            >{{ $t('sessions.via', { source: record.source }) }}</span>
          </template>
          <template v-else-if="column.key === 'destination'">
            <a-tooltip>
              <template #title>
                <template v-if="record.domain && record.domain != record.destination.split(':')[0]">
                  {{ record.domain }}<br>
                </template>
                {{ record.destination }}<br>
                {{ record.network }}
              </template>
              <span class="session-truncate session-addr">{{ record.domain || record.destination }}</span>
            </a-tooltip>
          </template>
          <template v-else-if="column.key === 'outbound'">
            <a-tooltip
              v-if="isTagPageMode && resource !== 'outbound' && record.ruleMatched === true"
              :title="$t('sessions.ruleMatched')"
            >
              <span class="session-truncate session-tag">{{ record.outbound }}</span>
            </a-tooltip>
            <a-tooltip
              v-else-if="!isTagPageMode && record.rule"
              :title="$t('objects.rule') + ': ' + record.rule"
            >
              <span class="session-truncate session-tag">{{ record.outbound }}</span>
            </a-tooltip>
            <span
              v-else
              class="session-truncate session-tag"
            >{{ record.outbound }}</span>
          </template>
          <template v-else-if="column.key === 'up'">
            <a-tooltip>
              <template #title>
                {{ $t('stats.upload') }}: {{ fmt(record.up) }}<br>
                {{ $t('stats.download') }}: {{ fmt(record.down) }}<br>
                {{ $t('sessions.duration') }}: {{ duration(record.createdAt) }}
              </template>
              <span>{{ fmt(record.up + record.down) }}</span>
            </a-tooltip>
          </template>
          <template v-else-if="column.key === 'actions'">
            <a-popconfirm
              v-if="canCloseSessionRow(record)"
              :title="closeConfirmTitle(record)"
              :ok-text="$t('yes')"
              :cancel-text="$t('no')"
              :disabled="closingSessionId !== null"
              @confirm="closeSession(record)"
            >
              <a-button
                size="small"
                danger
                :loading="closingSessionId === record.id"
                :disabled="closingSessionId !== null"
                :aria-label="$t('actions.closeSessions')"
              >
                {{ $t('sessions.closeAll') }}
              </a-button>
            </a-popconfirm>
            <a-tooltip
              v-else
              :title="closeUnavailableMessage"
            >
              <span :title="closeUnavailableMessage">
                <a-button
                  size="small"
                  danger
                  disabled
                  :aria-label="closeUnavailableMessage"
                >
                  {{ $t('sessions.closeAll') }}
                </a-button>
              </span>
            </a-tooltip>
          </template>
        </template>
      </a-table>
      <div
        v-if="stablePaginationVisible"
        class="session-pagination"
      >
        <span>{{ $t('client.totalItems', { total: stableTotal }) }}<template v-if="isTagPageMode"> · {{ tagOrderLabel }}</template></span>
        <a-space>
          <a-button
            size="small"
            :disabled="loading || closingSessionId !== null || stablePageNumber <= 1"
            @click="loadPreviousStable"
          >
            {{ $t('client.exportPrevPage') }}
          </a-button>
          <a-button
            size="small"
            :disabled="loading || closingSessionId !== null || stableNextCursor === ''"
            @click="loadNextStable"
          >
            {{ $t('client.exportNextPage') }}
          </a-button>
        </a-space>
      </div>
    </div>

    <template v-if="resource == 'user' && !isTagPageMode">
      <a-divider style="margin: 12px 0;" />
      <a-flex
        justify="start"
        align="center"
        gap="small"
      >
        <template v-if="isStableMode">
          <a-tooltip :title="$t('client.runtimeUnavailable')">
            <span :title="$t('client.runtimeUnavailable')">
              <a-button
                danger
                disabled
                :aria-label="$t('client.runtimeUnavailable')"
              >
                <template #icon>
                  <AppIcon name="close-network" />
                </template>
                {{ $t('sessions.closeAll') }}
              </a-button>
            </span>
          </a-tooltip>
        </template>
        <a-button
          v-else
          danger
          :loading="closing"
          :disabled="sessions.length == 0"
          @click="closeSessions"
        >
          <template #icon>
            <AppIcon name="close-network" />
          </template>
          {{ $t('sessions.closeAll') }}
        </a-button>
      </a-flex>
    </template>
  </a-modal>
</template>

<script lang="ts" setup>
import HttpUtils from '@/plugins/httputil'
import clientApi, { clientError, isCanonicalSessionId, isClientSessionRef } from '@/clients/api'
import { HumanReadable } from '@/plugins/utils'
import { i18n } from '@/locales'
import { push } from 'notivue'
import type { ClientSessionCloseResult, ClientSessionInfo, ClientSessionsPage } from '@/types/clients'
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'

// One live connection as api/sessions or clients/:id/sessions reports it.
interface Session extends ClientSessionInfo {
  id: string
  destination: string
  createdAt: number
  up: number
  down: number
  ruleMatched?: boolean
}

type TagSort = 'usageAsc' | 'usageDesc'

const SESSION_PAGE_LIMIT = 50
const OPTIONAL_STRING_FIELDS = [
  'inbound', 'user', 'outbound', 'network', 'source', 'client', 'domain', 'rule',
] as const

const props = defineProps<{
  visible: boolean
  resource: string
  tag: string
  // Present only for the client list's stable-ID session mode. Old entries
  // (inbound/outbound/endpoint or callers without clientId) stay legacy.
  clientId?: number | null
  tagPagination?: boolean
}>()
defineEmits(['close'])

const isStableMode = computed(() => props.clientId !== undefined)
const isTagPageMode = computed(() => props.tagPagination === true && !isStableMode.value)
const isPagedMode = computed(() => isStableMode.value || isTagPageMode.value)
const tagSort = ref<TagSort>()
const tagSampledAt = ref<number | null>(null)
const tagSortFailure = ref<'' | 'SORT_LIMIT' | 'SORT_BUSY'>('')
const tagOrderLabel = computed(() => i18n.global.t(tagSort.value === 'usageAsc'
  ? 'sessions.usageAscending' : tagSort.value === 'usageDesc' ? 'sessions.usageDescending' : 'sessions.registrationOrder'))
const formattedTagSample = computed(() => tagSampledAt.value === null ? '' : new Date(tagSampledAt.value).toLocaleString(document.documentElement.lang || undefined))
const stableClientId = computed((): number | null => {
  const id = props.clientId
  return typeof id === 'number' && Number.isSafeInteger(id) && id > 0 ? id : null
})

const loading = ref(false)
const closing = ref(false)
const sessions = ref(<Session[]>[])
const closingSessionId = ref<string | null>(null)
const closeNotice = ref<'' | 'stale' | 'failed'>('')
let closeRequestSerial = 0
const autoRefresh = ref(localStorage.getItem('sessionsAutoRefresh') === 'true')
let intervalId: ReturnType<typeof setInterval> | 0 = 0

// The cursor stack and page state are shared by both bounded read modes.
type StableState = 'idle' | 'loading' | 'ready' | 'unavailable'
const stableState = ref<StableState>('idle')
const stableTotal = ref(0)
const stableNextCursor = ref('')
const stablePageCursors = ref<Array<string | undefined>>([undefined])
const stablePageNumber = computed(() => stablePageCursors.value.length)
const stableUnavailable = computed(() => isPagedMode.value && stableState.value === 'unavailable')
const stablePaginationVisible = computed(() => isPagedMode.value && stableState.value === 'ready')
const tagCursorInvalid = ref(false)
const tagFailureMessage = computed(() => i18n.global.t(tagSortFailure.value === 'SORT_LIMIT' ? 'sessions.sortLimit'
  : tagSortFailure.value === 'SORT_BUSY' ? 'sessions.sortBusy'
    : tagCursorInvalid.value ? 'client.runtimeSnapshotStale' : 'client.runtimeUnavailable'))
const showEmpty = computed(() => {
  if (isPagedMode.value) return stableState.value === 'ready' && sessions.value.length === 0
  return !loading.value && sessions.value.length === 0
})
const tablePagination = computed(() => {
  if (isPagedMode.value) return false as const
  return sessions.value.length > 10 ? { pageSize: 10, showSizeChanger: false } : false as const
})

type TagTarget = { resource: 'inbound' | 'outbound' | 'endpoint'; tag: string }
type PageTarget = { clientId: number } | TagTarget
interface PageIntent {
  target: PageTarget
  cursor?: string
  sort?: TagSort
  sampledAt?: number
  pageCursors: Array<string | undefined>
}

type TagSessionsPage = Omit<ClientSessionsPage, 'clientId' | 'items'> & { items: Session[] }
// The first sorted page has no continuation cursor of its own. Keep it so
// Previous from page two can return without starting another sample.
let tagFirstSortedPage: TagSessionsPage | undefined

const pageTarget = computed<PageTarget | null>(() => {
  if (isStableMode.value) return stableClientId.value === null ? null : { clientId: stableClientId.value }
  const { resource, tag } = props
  if (!isTagPageMode.value || tag === '' || (resource !== 'inbound' && resource !== 'outbound' && resource !== 'endpoint')) return null
  return { resource, tag }
})

const ownsPage = (target: PageTarget) => {
  const current = pageTarget.value
  if (!current) return false
  if ('clientId' in target) return 'clientId' in current && target.clientId === current.clientId
  return 'resource' in current && target.resource === current.resource && target.tag === current.tag
}

let stableUnmounted = false
let stableGeneration = 0
let stableInFlight = false
let stablePending: PageIntent | null = null
let activePageIntent: PageIntent | null = null
let tagPaused = false
let stableRequestToken = 0

const stableDocumentHidden = (): boolean =>
  typeof document !== 'undefined' && document.visibilityState === 'hidden'

const isPositiveSafeInteger = (value: unknown): value is number =>
  typeof value === 'number' && Number.isSafeInteger(value) && value > 0

const hasSessionDisplayFields = (item: Record<string, unknown>): item is Record<string, unknown> & { id: string } =>
  typeof item.id === 'string' && /^[0-9]+$/.test(item.id)
  && typeof item.destination === 'string'
  && typeof item.createdAt === 'number' && Number.isFinite(item.createdAt)
  && typeof item.up === 'number' && Number.isFinite(item.up) && item.up >= 0
  && typeof item.down === 'number' && Number.isFinite(item.down) && item.down >= 0
  && OPTIONAL_STRING_FIELDS.every(field => item[field] === undefined || typeof item[field] === 'string')

const TAG_SESSION_FIELDS = new Set<string>([
  ...OPTIONAL_STRING_FIELDS.filter(field => field !== 'rule'), 'id', 'destination', 'createdAt', 'up', 'down', 'tagSide', 'ruleMatched',
])

const isValidTagSessionsPage = (page: unknown, target: TagTarget, intent: PageIntent): page is TagSessionsPage => {
  if (!page || typeof page !== 'object' || Array.isArray(page) || Object.keys(page).length !== 4) return false
  const { items, total, nextCursor, sampledAt } = page as Record<string, unknown>
  if (!Array.isArray(items) || items.length > SESSION_PAGE_LIMIT) return false
  if (typeof total !== 'number' || !Number.isSafeInteger(total) || total < items.length) return false
  if (typeof nextCursor !== 'string' || (items.length === 0 && nextCursor !== '')) return false
  if (typeof sampledAt !== 'number' || !Number.isSafeInteger(sampledAt) || sampledAt < 0 || sampledAt > 8_640_000_000_000_000) return false
  if (intent.sort && intent.cursor !== undefined && sampledAt !== intent.sampledAt) return false
  const seen = new Set<string>()
  let previous: bigint | undefined
  for (const item of items) {
    if (!item || typeof item !== 'object' || Array.isArray(item) || !hasSessionDisplayFields(item)) return false
    if (!isCanonicalSessionId(item.id) || Object.keys(item).some(key => !TAG_SESSION_FIELDS.has(key))) return false
    if (typeof item.ruleMatched !== 'boolean' || seen.has(item.id)) return false
    const side = item.tagSide
    if (side !== 'inbound' && side !== 'outbound' && side !== 'both') return false
    if (target.resource !== 'endpoint' && side !== 'both' && side !== target.resource) return false
    seen.add(item.id)
    if (!intent.sort) {
      const id = BigInt(item.id)
      if (previous !== undefined && id >= previous) return false
      previous = id
    }
  }
  return true
}

// Strict response validation: exact requested clientId on the envelope and on
// every item, decimal string session IDs preserved as strings (no Number()
// conversion), valid display field types, and no duplicate session identities.
const isValidStableSessionsPage = (page: unknown, expectedClientId: number): page is ClientSessionsPage => {
  if (!page || typeof page !== 'object' || Array.isArray(page)) return false
  const record = page as Record<string, unknown>
  if (!isPositiveSafeInteger(record.clientId) || record.clientId !== expectedClientId) return false
  if (!Array.isArray(record.items)) return false
  if (typeof record.total !== 'number' || !Number.isSafeInteger(record.total) || record.total < 0) return false
  if (record.items.length > record.total) return false
  if (typeof record.nextCursor !== 'string') return false
  if (typeof record.sampledAt !== 'number' || !Number.isFinite(record.sampledAt)) return false
  const seenIds = new Set<string>()
  for (const raw of record.items) {
    if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return false
    const item = raw as Record<string, unknown>
    if (!isPositiveSafeInteger(item.clientId) || item.clientId !== expectedClientId) return false
    if (!hasSessionDisplayFields(item)) return false
    if (seenIds.has(item.id)) return false
    seenIds.add(item.id)
  }
  return true
}

const headers = computed(() => {
  // The resource the list was opened from is already in the subtitle, so its
  // column is dropped and the client takes that place. Stable-ID pages are
  // server-paginated and are never advertised as globally sortable locally.
  const columns = [
    { title: i18n.global.t('sessions.source'), dataIndex: 'source', key: 'source' },
    { title: i18n.global.t('sessions.destination'), dataIndex: 'destination', key: 'destination' },
    {
      title: i18n.global.t('stats.usage'),
      dataIndex: 'up',
      key: 'up',
      width: 90,
      ...(isTagPageMode.value ? {
        sorter: true,
        sortOrder: tagSort.value === 'usageAsc' ? 'ascend' : tagSort.value === 'usageDesc' ? 'descend' : null,
        sortDirections: ['ascend', 'descend', 'ascend'],
        showSorterTooltip: false,
      } : isPagedMode.value ? {} : { sorter: (a: Session, b: Session) => (a.up + a.down) - (b.up + b.down) }),
    },
  ]
  const inbound = { title: i18n.global.t('objects.inbound'), dataIndex: 'inbound', key: 'inbound' }
  const outbound = { title: i18n.global.t('objects.outbound'), dataIndex: 'outbound', key: 'outbound' }
  const client = { title: i18n.global.t('objects.client'), dataIndex: 'user', key: 'user' }
  let result: Array<Record<string, unknown>>
  switch (props.resource) {
    case 'inbound':
      result = [client, ...columns.slice(0, 2), outbound, columns[2]]
      break
    case 'outbound':
      result = [client, ...columns.slice(0, 2), inbound, columns[2]]
      break
    case 'endpoint':
      // An endpoint can be on either side of a connection, so both tags stay:
      // they are what tells the two cases apart.
      result = [client, inbound, ...columns.slice(0, 2), outbound, columns[2]]
      break
    default:
      result = [inbound, ...columns.slice(0, 2), outbound, columns[2]]
  }
  if (isStableMode.value) {
    result = [...result, { title: i18n.global.t('actions.action'), key: 'actions', width: 110 }]
  }
  return result
})

const isValidCloseResult = (result: unknown, clientId: number, sessionId: string): result is ClientSessionCloseResult => {
  if (!result || typeof result !== 'object' || Array.isArray(result)) return false
  const record = result as Record<string, unknown>
  return isPositiveSafeInteger(record.clientId)
    && record.clientId === clientId
    && typeof record.id === 'string'
    && record.id === sessionId
    && record.closed === true
}

const canCloseSessionRow = (record: Session): boolean => {
  if (!isStableMode.value || stableState.value !== 'ready' || loading.value || stableInFlight) return false
  if (closeNotice.value !== '') return false
  const clientId = stableClientId.value
  if (clientId === null) return false
  if (record.clientId !== undefined && record.clientId !== clientId) return false
  return isCanonicalSessionId(record.id) && isClientSessionRef(record.sessionRef)
}

const closeConfirmTitle = (record: Session): string => {
  const who = record.user || record.client || record.source || ''
  return `${i18n.global.t('confirm')} #${record.id} ${who} → ${record.destination}`
}

const closeNoticeMessage = computed(() => {
  if (closeNotice.value === 'stale') return i18n.global.t('sessions.closeStale')
  if (closeNotice.value === 'failed') return i18n.global.t('sessions.closeFailed')
  return ''
})

const closeUnavailableMessage = computed(() => {
  if (closeNoticeMessage.value !== '') return closeNoticeMessage.value
  return i18n.global.t('client.runtimeUnavailable')
})

const resetCloseState = () => {
  closeRequestSerial++
  closingSessionId.value = null
  closeNotice.value = ''
}

// A changed or reopened legacy context can queue one replacement read while
// the previous request finishes. Poll ticks and manual refreshes coalesce.
let legacyGeneration = 0
let legacyInFlight = false
let legacyPending = false
let legacyPaused = false

const legacyDocumentHidden = () =>
  typeof document !== 'undefined' && (document.hidden || stableDocumentHidden())
const canLoadLegacy = () => props.visible && !isPagedMode.value && !stableUnmounted && !legacyDocumentHidden()
const ownsLegacyContext = (generation: number, resource: string, tag: string) =>
  canLoadLegacy() && generation === legacyGeneration && resource === props.resource && tag === props.tag

const legacyLoadData = async () => {
  if (legacyInFlight || !canLoadLegacy()) return
  const { resource, tag } = props
  const generation = legacyGeneration
  legacyInFlight = true
  legacyPending = false
  loading.value = true
  try {
    const msg = await HttpUtils.get<Session[]>('api/sessions', { resource, tag })
    if (ownsLegacyContext(generation, resource, tag)) sessions.value = msg.success ? (msg.obj ?? []) : []
  } finally {
    legacyInFlight = false
    if (legacyPending && canLoadLegacy()) void legacyLoadData()
    else if (ownsLegacyContext(generation, resource, tag)) loading.value = false
  }
}

const requestLegacyLoad = () => {
  legacyPending = true
  if (canLoadLegacy()) {
    loading.value = true
    void legacyLoadData()
  }
}

const failStable = (invalidCursor = false, sortFailure: typeof tagSortFailure.value = '') => {
  tagCursorInvalid.value = invalidCursor
  tagSortFailure.value = sortFailure
  tagFirstSortedPage = undefined
  tagSampledAt.value = null
  resetCloseState()
  sessions.value = []
  stableTotal.value = 0
  stableNextCursor.value = ''
  stablePageCursors.value = [undefined]
  stableState.value = 'unavailable'
  loading.value = false
  stablePending = null
  stopAutoRefresh()
}

const applyStablePage = (intent: PageIntent, page: TagSessionsPage) => {
  sessions.value = page.items
  tagCursorInvalid.value = false
  tagSortFailure.value = ''
  if (intent.sort && intent.cursor === undefined) tagFirstSortedPage = page
  tagSampledAt.value = intent.sort ? page.sampledAt : null
  closeNotice.value = ''
  stableTotal.value = page.total
  stableNextCursor.value = page.nextCursor
  stablePageCursors.value = intent.pageCursors
  stableState.value = 'ready'
  loading.value = false
  if (isTagPageMode.value && (tagSort.value || stablePageNumber.value > 1)) stopAutoRefresh()
  else if (autoRefresh.value && props.visible && !stableUnmounted && !pagedDocumentHidden()) startAutoRefresh()
}

const pagedDocumentHidden = () => isTagPageMode.value ? legacyDocumentHidden() : stableDocumentHidden()

const isCurrentStableRequest = (token: number, generation: number, intent: PageIntent): boolean =>
  !stableUnmounted
  && props.visible
  && !pagedDocumentHidden()
  && token === stableRequestToken
  && generation === stableGeneration
  && ownsPage(intent.target)
  && ('clientId' in intent.target || intent.sort === tagSort.value)

const pumpStable = async (): Promise<void> => {
  if (stableInFlight || !stablePending) return
  if (stableUnmounted || !props.visible || !isPagedMode.value || (isTagPageMode.value && pagedDocumentHidden())) return
  const intent = stablePending
  stablePending = null
  const { target } = intent
  if (!ownsPage(target)) {
    finishStaleLoading()
    return
  }
  stableInFlight = true
  activePageIntent = intent
  const generation = stableGeneration
  const token = ++stableRequestToken
  loading.value = true
  stableState.value = 'loading'
  const params = { limit: SESSION_PAGE_LIMIT, ...(intent.cursor !== undefined ? { cursor: intent.cursor } : {}) }
  try {
    if ('clientId' in target) {
      const msg = await clientApi.clientSessions(target.clientId, params)
      if (!isCurrentStableRequest(token, generation, intent)) return
      if (!msg.success || !isValidStableSessionsPage(msg.obj, target.clientId)) {
        failStable()
        return
      }
      applyStablePage(intent, {
        ...msg.obj,
        items: msg.obj.items.map(item => ({ ...item, sessionRef: isClientSessionRef(item.sessionRef) ? item.sessionRef : undefined })),
      })
    } else {
      const msg = await HttpUtils.get<unknown>('api/sessions/page', {
        view: 'tag', ...target, ...params, ...(intent.sort ? { sort: intent.sort } : {}),
      })
      if (!isCurrentStableRequest(token, generation, intent)) return
      if (!msg.success || !isValidTagSessionsPage(msg.obj, target, intent)) {
        const code = clientError(msg).code
        const sortFailure = intent.sort && (code === 'SORT_LIMIT' || code === 'SORT_BUSY') ? code : ''
        failStable(code === 'INVALID_CURSOR', sortFailure)
        return
      }
      applyStablePage(intent, msg.obj)
    }
  } catch {
    if (!isCurrentStableRequest(token, generation, intent)) return
    failStable()
  } finally {
    stableInFlight = false
    activePageIntent = null
    if (stablePending && props.visible && isPagedMode.value && !stableUnmounted && !pagedDocumentHidden()) {
      void pumpStable()
    } else if (token === stableRequestToken && isPagedMode.value && !isTagPageMode.value) {
      loading.value = false
      if (isStableMode.value && stableState.value === 'loading') {
        if (stableUnmounted || !props.visible) stableState.value = 'idle'
        else {
          stableState.value = 'unavailable'
          stopAutoRefresh()
        }
      }
    }
  }
}
function finishStaleLoading(): void {
  loading.value = false
  if (isPagedMode.value && stableState.value === 'loading') {
    stableState.value = stableUnmounted || !props.visible ? 'idle' : 'unavailable'
  }
}

const requestStableFirstPage = (clearNow: boolean): void => {
  if (!props.visible || stableUnmounted) return
  stableGeneration++
  stablePending = null
  const target = pageTarget.value
  if (target === null) {
    failStable()
    return
  }
  if (clearNow) {
    sessions.value = []
    stableTotal.value = 0
    stableNextCursor.value = ''
    stablePageCursors.value = [undefined]
  }
  tagCursorInvalid.value = false
  tagSortFailure.value = ''
  tagFirstSortedPage = undefined
  tagSampledAt.value = null
  loading.value = true
  stableState.value = 'loading'
  stablePending = { target, pageCursors: [undefined], ...tagSortIntent(target) }
  void pumpStable()
}

const tagSortIntent = (target: PageTarget, cursor?: string): Pick<PageIntent, 'sort' | 'sampledAt'> => {
  if ('clientId' in target || !tagSort.value) return {}
  return { sort: tagSort.value, ...(cursor !== undefined && tagSampledAt.value !== null ? { sampledAt: tagSampledAt.value } : {}) }
}

const changeTagSort = (sort: TagSort | undefined) => {
  if (!isTagPageMode.value || tagSort.value === sort) return
  tagSort.value = sort
  stopAutoRefresh()
  requestStableFirstPage(true)
}

type TableSort = { columnKey?: string | number; order?: 'ascend' | 'descend' | null }
const onTableChange = (_pagination: unknown, _filters: unknown, sorter: TableSort | TableSort[]) => {
  if (!isTagPageMode.value || Array.isArray(sorter) || sorter.columnKey !== 'up') return
  if (sorter.order === 'ascend') changeTagSort('usageAsc')
  if (sorter.order === 'descend') changeTagSort('usageDesc')
}

const loadNextStable = (): void => {
  if (!isPagedMode.value || stableUnmounted || stableInFlight || loading.value || closingSessionId.value !== null) return
  if (stableState.value !== 'ready' || stableNextCursor.value === '') return
  const target = pageTarget.value
  if (!target) return
  const cursor = stableNextCursor.value
  stableGeneration++
  stablePending = {
    target,
    cursor,
    pageCursors: [...stablePageCursors.value, cursor],
    ...tagSortIntent(target, cursor),
  }
  loading.value = true
  stableState.value = 'loading'
  void pumpStable()
}

const loadPreviousStable = (): void => {
  if (!isPagedMode.value || stableUnmounted || stableInFlight || loading.value || closingSessionId.value !== null) return
  if (stableState.value !== 'ready' || stablePageCursors.value.length <= 1) return
  const target = pageTarget.value
  if (!target) return
  const targetCursors = stablePageCursors.value.slice(0, -1)
  const cursor = targetCursors[targetCursors.length - 1]
  stableGeneration++
  const intent = { target, cursor, pageCursors: targetCursors, ...tagSortIntent(target, cursor) }
  if (intent.sort && cursor === undefined && tagFirstSortedPage) {
    applyStablePage(intent, tagFirstSortedPage)
    return
  }
  stablePending = intent
  loading.value = true
  stableState.value = 'loading'
  void pumpStable()
}

const loadData = async () => {
  if (isPagedMode.value) {
    if (closingSessionId.value !== null || (isTagPageMode.value && (loading.value || pagedDocumentHidden()))) return
    const target = pageTarget.value
    if (isTagPageMode.value && !tagSort.value && target && stableState.value === 'ready' && stablePageNumber.value > 1) {
      const pageCursors = stablePageCursors.value
      stableGeneration++
      stablePending = { target, pageCursors, cursor: pageCursors.at(-1) }
      void pumpStable()
      return
    }
    requestStableFirstPage(false)
    return
  }
  await legacyLoadData()
}

const closeSession = async (record: Session): Promise<void> => {
  if (!canCloseSessionRow(record) || closingSessionId.value !== null) return
  const clientId = stableClientId.value
  if (clientId === null) return
  const current = sessions.value.find(item => item.id === record.id)
  if (!current || current.sessionRef !== record.sessionRef || !canCloseSessionRow(current)) return
  const sessionId = current.id
  const sessionRef = current.sessionRef
  if (!isCanonicalSessionId(sessionId) || !isClientSessionRef(sessionRef)) return
  const generation = stableGeneration
  const serial = ++closeRequestSerial
  closingSessionId.value = sessionId
  closeNotice.value = ''
  try {
    const outcome = await clientApi.closeClientSession(clientId, sessionId, sessionRef)
    const sameContext = !stableUnmounted
      && props.visible
      && isStableMode.value
      && !stableDocumentHidden()
      && stableClientId.value === clientId
      && stableGeneration === generation
      && serial === closeRequestSerial
    if (!sameContext) return
    if (outcome.ok) {
      if (!isValidCloseResult(outcome.result, clientId, sessionId)) {
        closeNotice.value = 'failed'
        return
      }
      push.success({ title: i18n.global.t('success'), message: i18n.global.t('sessions.closeAll') })
      closeNotice.value = ''
      requestStableFirstPage(false)
      return
    }
    if (outcome.code === 'SESSION_STALE') {
      closeNotice.value = 'stale'
      stopAutoRefresh()
      return
    }
    closeNotice.value = 'failed'
  } catch {
    if (!stableUnmounted && props.visible && isStableMode.value && !stableDocumentHidden()
      && stableClientId.value === clientId && stableGeneration === generation && serial === closeRequestSerial) {
      closeNotice.value = 'failed'
    }
  } finally {
    if (serial === closeRequestSerial && closingSessionId.value === sessionId) {
      closingSessionId.value = null
    }
  }
}

const closeSessions = async () => {
  // Stable-ID mode never falls back to the name-based close endpoint.
  if (!canLoadLegacy() || props.resource !== 'user' || closing.value) return
  const { resource, tag } = props
  const generation = legacyGeneration
  closing.value = true
  const msg = await HttpUtils.post('api/closeSessions', { u: tag })
  if (!ownsLegacyContext(generation, resource, tag)) return
  closing.value = false
  if (msg.success) {
    ++legacyGeneration
    legacyPending = false
    sessions.value = []
    loading.value = false
  }
}

const fmt = (v: number) => HumanReadable.sizeFormat(v)

const duration = (createdAt: number) => {
  const seconds = Math.max(0, Math.floor(Date.now() / 1000) - createdAt)
  if (seconds < 60) return i18n.global.n(seconds) + i18n.global.t('date.s')
  if (seconds < 3600) return i18n.global.n(Math.floor(seconds / 60)) + i18n.global.t('date.m')
  return i18n.global.n(Math.floor(seconds / 3600)) + i18n.global.t('date.h')
}

const autoRefreshTick = () => {
  if (!props.visible || stableUnmounted) return
  if (!isPagedMode.value) {
    void legacyLoadData()
    return
  }
  if (pagedDocumentHidden() || stableState.value !== 'ready' || (isTagPageMode.value && tagSort.value)) return
  // Deep pages are never auto-refreshed by cursor (no drift/jump back to page 1).
  if (stablePageCursors.value.length !== 1) return
  if (stableInFlight || loading.value || closingSessionId.value !== null || closeNotice.value !== '') return
  requestStableFirstPage(false)
}

const startAutoRefresh = () => {
  if (!intervalId) intervalId = setInterval(autoRefreshTick, 5000)
}
const stopAutoRefresh = () => {
  if (intervalId) {
    clearInterval(intervalId)
    intervalId = 0
  }
}

const openStable = () => {
  tagSort.value = undefined
  tagPaused = isTagPageMode.value && pagedDocumentHidden()
  tagCursorInvalid.value = false
  closing.value = false
  resetCloseState()
  stableGeneration++
  stablePending = null
  stopAutoRefresh()
  sessions.value = []
  stableTotal.value = 0
  stableNextCursor.value = ''
  stablePageCursors.value = [undefined]
  stableState.value = 'idle'
  loading.value = false
  requestStableFirstPage(true)
  if (autoRefresh.value && !tagPaused) startAutoRefresh()
}

const closeStable = () => {
  tagCursorInvalid.value = false
  tagSortFailure.value = ''
  tagFirstSortedPage = undefined
  tagSampledAt.value = null
  resetCloseState()
  stableGeneration++
  stablePending = null
  stopAutoRefresh()
  sessions.value = []
  stableTotal.value = 0
  stableNextCursor.value = ''
  stablePageCursors.value = [undefined]
  stableState.value = 'idle'
  loading.value = false
}

const closeLegacy = () => {
  ++legacyGeneration
  legacyPending = false
  legacyPaused = false
  sessions.value = []
  loading.value = false
  closing.value = false
  stopAutoRefresh()
}

const openLegacy = () => {
  closeLegacy()
  legacyPaused = legacyDocumentHidden()
  requestLegacyLoad()
  if (autoRefresh.value && !legacyPaused) startAutoRefresh()
}

const onLegacyVisibilityChange = () => {
  if (!props.visible) return
  const hidden = legacyDocumentHidden()
  if (legacyPaused === hidden) return
  legacyPaused = hidden
  if (hidden) {
    ++legacyGeneration
    legacyPending ||= loading.value
    loading.value = false
    closing.value = false
    stopAutoRefresh()
  } else {
    if (autoRefresh.value || legacyPending) requestLegacyLoad()
    if (autoRefresh.value) startAutoRefresh()
  }
}

const onDocumentVisibilityChange = () => {
  if (stableUnmounted) return
  if (isTagPageMode.value) {
    if (!props.visible) return
    const hidden = pagedDocumentHidden()
    if (tagPaused === hidden) return
    tagPaused = hidden
    if (hidden) {
      stopAutoRefresh()
      ++stableGeneration
      if (stableState.value === 'loading' && !stablePending && activePageIntent && ownsPage(activePageIntent.target)) {
        stablePending = activePageIntent
      }
      loading.value = false
    } else if (stablePending) {
      loading.value = true
      void pumpStable()
    } else if (autoRefresh.value && !tagSort.value && stableState.value === 'ready' && stablePageNumber.value === 1) {
      startAutoRefresh()
    }
    return
  }
  if (!isStableMode.value) {
    onLegacyVisibilityChange()
    return
  }
  if (stableDocumentHidden()) {
    stopAutoRefresh()
    resetCloseState()
    stableGeneration++
    stablePending = null
  } else if (props.visible) {
    if (autoRefresh.value && stableState.value === 'ready' && stablePageCursors.value.length === 1) {
      startAutoRefresh()
    }
  }
}

watch([() => props.visible, () => props.clientId, () => props.resource, () => props.tag, () => props.tagPagination],
  ([visible, clientId, resource, tag], [prevVisible, prevClientId, prevResource, prevTag, prevTagPagination]) => {
    if (isStableMode.value) {
      if (visible && (!prevVisible || clientId !== prevClientId)) openStable()
      else if (!visible && prevVisible) closeStable()
      return
    }
    const changed = resource !== prevResource || tag !== prevTag || prevClientId !== undefined
    if (isTagPageMode.value) {
      if (visible && (!prevVisible || changed || !prevTagPagination)) openStable()
      else if (!visible && prevVisible) closeStable()
      return
    }
    if (visible && (!prevVisible || changed || prevTagPagination)) openLegacy()
    else if (!visible && prevVisible) closeLegacy()
  },
)

watch(autoRefresh, (v) => {
  localStorage.setItem('sessionsAutoRefresh', v ? 'true' : 'false')
  const canPollTag = !isTagPageMode.value || (!tagSort.value && stableState.value === 'ready' && stablePageNumber.value === 1)
  if (v && props.visible && canPollTag && (isStableMode.value || !legacyDocumentHidden())) startAutoRefresh()
  else stopAutoRefresh()
})

onMounted(() => {
  if (typeof document !== 'undefined') document.addEventListener('visibilitychange', onDocumentVisibilityChange)
  if (!props.visible || isStableMode.value) return
  if (isTagPageMode.value) openStable()
  else openLegacy()
})

onBeforeUnmount(() => {
  stableUnmounted = true
  resetCloseState()
  stableGeneration++
  stablePending = null
  if (typeof document !== 'undefined') document.removeEventListener('visibilitychange', onDocumentVisibilityChange)
  stopAutoRefresh()
})
</script>

<style scoped>
/* Addresses and tags are cut to keep the row from growing; the full value is
   one hover away. */
.session-truncate {
  display: inline-block;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  vertical-align: middle;
}
.session-addr {
  max-width: 130px;
}
.session-tag {
  max-width: 90px;
}
/* Second line under the client address: where the connection actually came
   from when a relay supplied the real client address. */
.session-via {
  display: block;
  max-width: 130px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  font-size: 11px;
  line-height: 1.2;
  opacity: 0.65;
}
.session-pagination {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  margin-top: 10px;
  color: rgba(0, 0, 0, 0.65);
  font-size: 12px;
}
</style>
