<template>
  <a-modal
    :open="visible"
    :width="640"
    :footer="null"
    @cancel="$emit('close')"
  >
    <template #title>
      <a-flex
        justify="space-between"
        align="center"
        style="padding-inline-end: 24px;"
      >
        <span>{{ titleText }}</span>
        <a-tooltip :title="$t('actions.update')">
          <a-button
            type="text"
            shape="circle"
            :disabled="loading"
            :aria-label="$t('actions.update')"
            @click="reload"
          >
            <template #icon>
              <AppIcon
                name="refresh"
                :spin="loading"
              />
            </template>
          </a-button>
        </a-tooltip>
      </a-flex>
    </template>

    <a-alert
      v-if="ipState === 'unauthorized'"
      :message="$t('client.ipUnauthorized')"
      type="error"
      show-icon
    />
    <a-alert
      v-else-if="ipState === 'unavailable'"
      :message="$t('client.ipUnavailable')"
      type="error"
      show-icon
    />
    <a-alert
      v-else-if="ipState === 'empty'"
      :message="$t('client.ipEmpty')"
      type="info"
      show-icon
    />
    <a-table
      v-else
      :columns="headers"
      :data-source="entries"
      :loading="loading"
      :pagination="false"
      row-key="ip"
      size="small"
      :scroll="{ x: 'max-content' }"
    >
      <template #bodyCell="{ column, record }">
        <template v-if="column.key === 'ip'">
          <span style="font-variant-numeric: tabular-nums;">{{ record.ip }}</span>
        </template>
        <template v-else-if="column.key === 'since'">
          <a-tooltip :title="dateText(record.since)">
            <span>{{ dateText(record.since) }}</span>
          </a-tooltip>
        </template>
      </template>
    </a-table>
    <div
      v-if="isStableMode && ipState === 'ready'"
      class="ip-pagination"
    >
      <span>{{ $t('client.totalItems', { total: count }) }}</span>
      <a-space>
        <a-button
          size="small"
          :disabled="loading || pageCursors.length <= 1"
          @click="loadPrevious"
        >
          {{ $t('client.exportPrevPage') }}
        </a-button>
        <a-button
          size="small"
          :disabled="loading || nextCursor === ''"
          @click="loadNext"
        >
          {{ $t('client.exportNextPage') }}
        </a-button>
      </a-space>
    </div>
    <div
      v-if="ipState === 'ready' || ipState === 'empty'"
      class="ip-list-hint"
    >
      {{ $t('client.ipListHint', { limit: limitText }) }}
    </div>
  </a-modal>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { i18n } from '@/locales'
import HttpUtils from '@/plugins/httputil'
import clientApi from '@/clients/api'
import type { ClientIPItem, ClientIPPage } from '@/types/clients'

interface LegacyIpSummary {
  count?: number
  limit: number
  ips: ClientIPItem[]
}

type IPState = 'idle' | 'loading' | 'ready' | 'empty' | 'unauthorized' | 'unavailable'

const IP_PAGE_LIMIT = 50

const props = defineProps<{
  visible: boolean
  user?: string
  // Presence (including null) selects stable client-ID mode; an old caller
  // omitting the prop keeps the original api/userIps path and never gets
  // redirected to a guessed name.
  clientId?: number | null
}>()
defineEmits(['close'])

const isStableMode = computed(() => props.clientId !== undefined)
const stableClientId = computed((): number | null => {
  const id = props.clientId
  return typeof id === 'number' && Number.isSafeInteger(id) && id > 0 ? id : null
})

const entries = ref<ClientIPItem[]>([])
const limit = ref(0)
const count = ref(0)
const nextCursor = ref('')
const pageCursors = ref<Array<string | undefined>>([undefined])
const loading = ref(false)
const ipState = ref<IPState>('idle')

let requestToken = 0
let loadGeneration = 0
let unmounted = false

const titleText = computed(() => i18n.global.t('client.ipListTitle') + (props.user ? ' · ' + props.user : ''))
const limitText = computed(() => limit.value > 0 ? String(limit.value) : '∞')

const headers = computed(() => [
  { title: i18n.global.t('client.ips'), dataIndex: 'ip', key: 'ip' },
  { title: i18n.global.t('client.ipSessions'), dataIndex: 'sessions', key: 'sessions' },
  { title: i18n.global.t('client.ipSince'), dataIndex: 'since', key: 'since' },
])

const dateText = (since: number): string => since > 0 ? new Date(since * 1000).toLocaleString() : '-'

const isPositiveSafeInteger = (value: unknown): value is number =>
  typeof value === 'number' && Number.isSafeInteger(value) && value > 0

const isValidIPPage = (page: unknown, expectedClientId: number): page is ClientIPPage => {
  if (!page || typeof page !== 'object' || Array.isArray(page)) return false
  const record = page as Record<string, unknown>
  if (!isPositiveSafeInteger(record.clientId) || record.clientId !== expectedClientId) return false
  if (typeof record.count !== 'number' || !Number.isSafeInteger(record.count) || record.count < 0) return false
  if (typeof record.limit !== 'number' || !Number.isSafeInteger(record.limit) || record.limit < 0) return false
  if (!Array.isArray(record.ips)) return false
  if (record.ips.length > record.count) return false
  if (typeof record.nextCursor !== 'string') return false
  if (record.ips.length === 0 && record.nextCursor !== '') return false
  if (typeof record.sampledAt !== 'number' || !Number.isFinite(record.sampledAt) || record.sampledAt < 0) return false
  const seen = new Set<string>()
  for (const raw of record.ips) {
    if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return false
    const item = raw as Record<string, unknown>
    if (typeof item.ip !== 'string' || item.ip === '') return false
    if (seen.has(item.ip)) return false
    seen.add(item.ip)
    if (typeof item.sessions !== 'number' || !Number.isSafeInteger(item.sessions) || item.sessions < 0) return false
    if (typeof item.since !== 'number' || !Number.isFinite(item.since) || !Number.isInteger(item.since) || item.since < 0) return false
  }
  return true
}

const clearPage = () => {
  entries.value = []
  limit.value = 0
  count.value = 0
  nextCursor.value = ''
  pageCursors.value = [undefined]
}

const failState = (state: 'unauthorized' | 'unavailable') => {
  clearPage()
  ipState.value = state
  loading.value = false
}

const isCurrentStable = (token: number, generation: number, clientId: number): boolean =>
  !unmounted
  && props.visible
  && isStableMode.value
  && token === requestToken
  && generation === loadGeneration
  && stableClientId.value === clientId

const loadStablePage = async (cursor: string | undefined, cursors: Array<string | undefined>): Promise<void> => {
  const clientId = stableClientId.value
  if (clientId === null) {
    failState('unavailable')
    return
  }
  const generation = loadGeneration
  const token = ++requestToken
  loading.value = true
  ipState.value = 'loading'
  try {
    const outcome = await clientApi.clientIps(clientId, {
      limit: IP_PAGE_LIMIT,
      ...(cursor !== undefined ? { cursor } : {}),
    })
    if (!isCurrentStable(token, generation, clientId)) return
    if (!outcome.ok) {
      failState(outcome.code === 'UNAUTHORIZED' ? 'unauthorized' : 'unavailable')
      return
    }
    if (!isValidIPPage(outcome.page, clientId)) {
      failState('unavailable')
      return
    }
    entries.value = outcome.page.ips
    count.value = outcome.page.count
    limit.value = outcome.page.limit
    nextCursor.value = outcome.page.nextCursor
    pageCursors.value = cursors
    ipState.value = outcome.page.ips.length === 0 ? 'empty' : 'ready'
    loading.value = false
  } catch {
    if (!isCurrentStable(token, generation, clientId)) return
    failState('unavailable')
  } finally {
    if (token === requestToken && generation === loadGeneration && loading.value) loading.value = false
  }
}

const isCurrentLegacy = (token: number, generation: number): boolean =>
  !unmounted
  && props.visible
  && !isStableMode.value
  && token === requestToken
  && generation === loadGeneration

const loadLegacy = async (): Promise<void> => {
  const generation = loadGeneration
  const token = ++requestToken
  loading.value = true
  ipState.value = 'loading'
  try {
    const msg = await HttpUtils.get<LegacyIpSummary>('api/userIps', { user: props.user ?? '' })
    if (!isCurrentLegacy(token, generation)) return
    if (msg.success && msg.obj) {
      entries.value = Array.isArray(msg.obj.ips) ? msg.obj.ips : []
      limit.value = typeof msg.obj.limit === 'number' && msg.obj.limit >= 0 ? msg.obj.limit : 0
      count.value = typeof msg.obj.count === 'number' && msg.obj.count >= 0 ? msg.obj.count : entries.value.length
      nextCursor.value = ''
      pageCursors.value = [undefined]
      ipState.value = entries.value.length === 0 ? 'empty' : 'ready'
      loading.value = false
      return
    }
    const unauthorized = msg.status === 401 || msg.status === 403 || msg.msg === 'Invalid login'
    failState(unauthorized ? 'unauthorized' : 'unavailable')
  } catch {
    if (!isCurrentLegacy(token, generation)) return
    failState('unavailable')
  } finally {
    if (token === requestToken && generation === loadGeneration && loading.value) loading.value = false
  }
}

const openStable = () => {
  loadGeneration++
  clearPage()
  loading.value = false
  ipState.value = 'idle'
  if (stableClientId.value === null) {
    ipState.value = 'unavailable'
    return
  }
  void loadStablePage(undefined, [undefined])
}

const openLegacy = () => {
  loadGeneration++
  clearPage()
  loading.value = false
  ipState.value = 'idle'
  void loadLegacy()
}

const closeState = () => {
  loadGeneration++
  requestToken++
  clearPage()
  loading.value = false
  ipState.value = 'idle'
}

const reload = () => {
  if (loading.value || unmounted) return
  if (isStableMode.value) {
    if (!props.visible) return
    openStable()
    return
  }
  if (!props.visible) return
  openLegacy()
}

const loadNext = () => {
  if (!isStableMode.value || loading.value || ipState.value !== 'ready' || nextCursor.value === '') return
  const cursor = nextCursor.value
  void loadStablePage(cursor, [...pageCursors.value, cursor])
}

const loadPrevious = () => {
  if (!isStableMode.value || loading.value || ipState.value !== 'ready' || pageCursors.value.length <= 1) return
  const cursors = pageCursors.value.slice(0, -1)
  void loadStablePage(cursors[cursors.length - 1], cursors)
}

watch(
  [() => props.visible, () => props.clientId],
  ([visible, clientId], previous) => {
    const previousVisible = previous?.[0] ?? false
    const previousClientId = previous?.[1]
    if (!visible) {
      if (previousVisible) closeState()
      return
    }
    if (isStableMode.value) {
      if (!previousVisible || clientId !== previousClientId || ipState.value === 'idle') openStable()
      return
    }
    if (!previousVisible) openLegacy()
  },
  { immediate: true },
)

onBeforeUnmount(() => {
  unmounted = true
  loadGeneration++
  requestToken++
})
</script>

<style scoped>
.ip-pagination {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  margin-top: 10px;
  color: rgba(0, 0, 0, 0.65);
  font-size: 12px;
}
.ip-list-hint {
  margin-top: 12px;
  opacity: 0.65;
  font-size: 12px;
}
</style>
