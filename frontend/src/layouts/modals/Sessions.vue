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
      <a-alert
        v-if="closeNotice !== ''"
        :message="closeNoticeMessage"
        type="warning"
        show-icon
        style="margin-bottom: 8px;"
      />
      <a-alert
        v-if="stableUnavailable"
        :message="$t('client.runtimeUnavailable')"
        type="error"
        show-icon
      />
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
              v-if="record.rule"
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
        <span>{{ $t('client.totalItems', { total: stableTotal }) }}</span>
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

    <template v-if="resource == 'user'">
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
import clientApi, { isCanonicalSessionId, isClientSessionRef } from '@/clients/api'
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
}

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
}>()
defineEmits(['close'])

const isStableMode = computed(() => props.clientId !== undefined)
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

// Stable-ID mode state. Only the current page is kept; cursor strings form a
// small history stack for previous/next, never a full all-pages cache.
type StableState = 'idle' | 'loading' | 'ready' | 'unavailable'
const stableState = ref<StableState>('idle')
const stableTotal = ref(0)
const stableNextCursor = ref('')
const stablePageCursors = ref<Array<string | undefined>>([undefined])
const stablePageNumber = computed(() => stablePageCursors.value.length)
const stableUnavailable = computed(() => isStableMode.value && stableState.value === 'unavailable')
const stablePaginationVisible = computed(() => isStableMode.value && stableState.value === 'ready')
const showEmpty = computed(() => {
  if (isStableMode.value) return stableState.value === 'ready' && sessions.value.length === 0
  return !loading.value && sessions.value.length === 0
})
const tablePagination = computed(() => {
  if (isStableMode.value) return false as const
  return sessions.value.length > 10 ? { pageSize: 10, showSizeChanger: false } : false as const
})

interface StableIntent {
  clientId: number
  cursor?: string
  pageCursors: Array<string | undefined>
}

let stableUnmounted = false
let stableGeneration = 0
let stableInFlight = false
let stablePending: StableIntent | null = null
let stableRequestToken = 0

const stableDocumentHidden = (): boolean =>
  typeof document !== 'undefined' && document.visibilityState === 'hidden'

const isPositiveSafeInteger = (value: unknown): value is number =>
  typeof value === 'number' && Number.isSafeInteger(value) && value > 0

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
    if (typeof item.id !== 'string' || !/^[0-9]+$/.test(item.id)) return false
    if (seenIds.has(item.id)) return false
    seenIds.add(item.id)
    if (typeof item.destination !== 'string') return false
    if (typeof item.createdAt !== 'number' || !Number.isFinite(item.createdAt)) return false
    if (typeof item.up !== 'number' || !Number.isFinite(item.up) || item.up < 0) return false
    if (typeof item.down !== 'number' || !Number.isFinite(item.down) || item.down < 0) return false
    for (const field of OPTIONAL_STRING_FIELDS) {
      if (Object.hasOwn(item, field) && item[field] !== undefined && typeof item[field] !== 'string') return false
    }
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
      ...(isStableMode.value
        ? {}
        : { sorter: (a: Session, b: Session) => (a.up + a.down) - (b.up + b.down) }),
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
const canLoadLegacy = () => props.visible && !isStableMode.value && !stableUnmounted && !legacyDocumentHidden()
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

const failStable = () => {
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

const applyStablePage = (intent: StableIntent, page: ClientSessionsPage) => {
  sessions.value = page.items.map(item => ({
    ...item,
    sessionRef: isClientSessionRef(item.sessionRef) ? item.sessionRef : undefined,
  })) as Session[]
  closeNotice.value = ''
  stableTotal.value = page.total
  stableNextCursor.value = page.nextCursor
  stablePageCursors.value = intent.pageCursors
  stableState.value = 'ready'
  loading.value = false
  if (autoRefresh.value && props.visible && !stableUnmounted && !stableDocumentHidden()) startAutoRefresh()
}

const isCurrentStableRequest = (token: number, generation: number, clientId: number): boolean =>
  !stableUnmounted
  && props.visible
  && isStableMode.value
  && !stableDocumentHidden()
  && token === stableRequestToken
  && generation === stableGeneration
  && stableClientId.value === clientId

const pumpStable = async (): Promise<void> => {
  if (stableInFlight || !stablePending) return
  if (stableUnmounted || !props.visible || !isStableMode.value) return
  const intent = stablePending
  stablePending = null
  const clientId = stableClientId.value
  if (clientId === null || intent.clientId !== clientId) {
    finishStaleLoading()
    return
  }
  stableInFlight = true
  const generation = stableGeneration
  const token = ++stableRequestToken
  loading.value = true
  stableState.value = 'loading'
  try {
    const msg = await clientApi.clientSessions(intent.clientId, {
      limit: SESSION_PAGE_LIMIT,
      ...(intent.cursor !== undefined ? { cursor: intent.cursor } : {}),
    })
    if (!isCurrentStableRequest(token, generation, intent.clientId)) return
    if (!msg.success || !isValidStableSessionsPage(msg.obj, intent.clientId)) {
      failStable()
      return
    }
    applyStablePage(intent, msg.obj)
  } catch {
    if (!isCurrentStableRequest(token, generation, intent.clientId)) return
    failStable()
  } finally {
    stableInFlight = false
    if (stablePending && props.visible && isStableMode.value && !stableUnmounted && !stableDocumentHidden()) {
      void pumpStable()
    } else if (token === stableRequestToken) {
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
  if (isStableMode.value && stableState.value === 'loading') {
    stableState.value = stableUnmounted || !props.visible ? 'idle' : 'unavailable'
  }
}

const requestStableFirstPage = (clearNow: boolean): void => {
  if (!props.visible || stableUnmounted) return
  stableGeneration++
  stablePending = null
  const clientId = stableClientId.value
  if (clientId === null) {
    sessions.value = []
    stableTotal.value = 0
    stableNextCursor.value = ''
    stablePageCursors.value = [undefined]
    stableState.value = 'unavailable'
    loading.value = false
    stopAutoRefresh()
    return
  }
  if (clearNow) {
    sessions.value = []
    stableTotal.value = 0
    stableNextCursor.value = ''
    stablePageCursors.value = [undefined]
  }
  loading.value = true
  stableState.value = 'loading'
  stablePending = { clientId, cursor: undefined, pageCursors: [undefined] }
  void pumpStable()
}

const loadNextStable = (): void => {
  if (!isStableMode.value || stableUnmounted || stableInFlight || loading.value || closingSessionId.value !== null) return
  if (stableState.value !== 'ready' || stableNextCursor.value === '') return
  const clientId = stableClientId.value
  if (clientId === null) return
  const cursor = stableNextCursor.value
  stableGeneration++
  stablePending = {
    clientId,
    cursor,
    pageCursors: [...stablePageCursors.value, cursor],
  }
  loading.value = true
  stableState.value = 'loading'
  void pumpStable()
}

const loadPreviousStable = (): void => {
  if (!isStableMode.value || stableUnmounted || stableInFlight || loading.value || closingSessionId.value !== null) return
  if (stableState.value !== 'ready' || stablePageCursors.value.length <= 1) return
  const clientId = stableClientId.value
  if (clientId === null) return
  const targetCursors = stablePageCursors.value.slice(0, -1)
  const cursor = targetCursors[targetCursors.length - 1]
  stableGeneration++
  stablePending = {
    clientId,
    ...(cursor !== undefined ? { cursor } : {}),
    pageCursors: targetCursors,
  }
  loading.value = true
  stableState.value = 'loading'
  void pumpStable()
}

const loadData = async () => {
  if (isStableMode.value) {
    if (closingSessionId.value !== null) return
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
  if (!isStableMode.value) {
    void legacyLoadData()
    return
  }
  if (stableDocumentHidden() || stableState.value !== 'ready') return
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
  if (autoRefresh.value) startAutoRefresh()
}

const closeStable = () => {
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

watch([() => props.visible, () => props.clientId, () => props.resource, () => props.tag], ([visible, clientId, resource, tag], [prevVisible, prevClientId, prevResource, prevTag]) => {
  if (isStableMode.value) {
    if (visible && (!prevVisible || clientId !== prevClientId)) openStable()
    else if (!visible && prevVisible) closeStable()
    return
  }
  if (visible && (!prevVisible || prevClientId !== undefined || resource !== prevResource || tag !== prevTag)) openLegacy()
  else if (!visible && prevVisible) closeLegacy()
})

watch(autoRefresh, (v) => {
  localStorage.setItem('sessionsAutoRefresh', v ? 'true' : 'false')
  if (v && props.visible && (isStableMode.value || !legacyDocumentHidden())) startAutoRefresh()
  else stopAutoRefresh()
})

onMounted(() => {
  if (typeof document !== 'undefined') document.addEventListener('visibilitychange', onDocumentVisibilityChange)
  if (props.visible && !isStableMode.value) openLegacy()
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
