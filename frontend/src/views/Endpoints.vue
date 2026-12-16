<template>
  <EndpointVue
    :id="modal.id"
    :visible="modal.visible"
    :data="modal.data"
    @close="closeModal"
    @saved="refreshPage"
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
    resource="endpoint"
    tag-pagination
    :tag="sessions.tag"
    @close="closeSessions"
  />
  <QrCode
    v-if="qrcode"
    :visible="qrVisible"
    :data="qrcode"
    @close="closeQrCode"
  />
  <a-row
    :gutter="[12, 12]"
    justify="center"
    align="middle"
    style="margin-bottom: 12px;"
  >
    <a-col>
      <a-button
        type="primary"
        @click="showModal(0)"
      >
        {{ $t('actions.add') }}
      </a-button>
    </a-col>
    <a-col>
      <a-button
        type="default"
        :loading="testingAll"
        :disabled="testingAll || activeChecks > 0 || totalAll === 0"
        @click="checkAllEndpoints"
      >
        <a-space :size="4">
          <span>{{ $t('actions.testAll') || 'Test all' }}</span>
          <AppIcon name="speedometer" />
        </a-space>
      </a-button>
    </a-col>
    <UrlTestTarget />
    <a-col :xs="24" :sm="8">
      <a-input-search
        allow-clear
        :placeholder="$t('endpointPage.search')"
        :aria-label="$t('endpointPage.search')"
        @search="setSearch"
      />
    </a-col>
  </a-row>
  <a-alert v-if="pageError" type="error" :message="pageError" show-icon />
  <a-alert v-if="actionError" type="error" :message="actionError" show-icon />
  <a-spin v-if="loadingPage && endpoints.length === 0" />
  <a-empty v-if="!loadingPage && !pageError && endpoints.length === 0" />
  <a-row :gutter="[12, 12]">
    <a-col
      v-for="item in endpoints"
      :key="item.id"
      :xs="24"
      :sm="8"
      :md="6"
      :lg="4"
    >
      <a-card
        size="small"
        :title="item.tag"
      >
        <div style="font-size: 12px; opacity: 0.65; margin-bottom: 8px;">
          {{ item.type }}
        </div>
        <a-row :gutter="[8, 6]">
          <a-col :span="12">
            {{ $t('in.addr') }}
          </a-col>
          <a-col :span="12">
            {{ item.firstAddress || '-' }}
          </a-col>
          <a-col :span="12">
            {{ $t('in.port') }}
          </a-col>
          <a-col :span="12">
            {{ item.listen_port || '-' }}
          </a-col>
          <a-col :span="12">
            {{ $t('types.wg.peers') }}
          </a-col>
          <a-col :span="12">
            {{ item.peerCount ?? '-' }}
          </a-col>
          <a-col :span="12">
            {{ $t('online') }}
          </a-col>
          <a-col :span="12">
            <a-tooltip
              v-if="item.online"
              :title="$t('sessions.title')"
            >
              <a-tag
                color="green"
                style="cursor: pointer;"
                @click="showSessions(item.tag)"
              >
                {{ $t('online') }}
              </a-tag>
            </a-tooltip>
            <template v-else>
              -
            </template>
          </a-col>
          <a-col :span="12">
            {{ $t('out.delay') }}
          </a-col>
          <a-col :span="12">
            <a-space :size="4">
              <a-spin
                v-if="checkResults.get(item.tag)?.loading"
                size="small"
              />
              <a-tooltip
                v-else
                :title="$t('actions.test')"
              >
                <a-button
                  type="text"
                  shape="circle"
                  size="small"
                  :aria-label="$t('actions.test')"
                  :disabled="testingAll || activeChecks >= testConcurrency"
                  @click="!testingAll && checkEndpoint(item.tag, testLink)"
                >
                  <template #icon>
                    <AppIcon name="speedometer" />
                  </template>
                </a-button>
              </a-tooltip>
              <template v-if="checkResults.get(item.tag)?.loading === false">
                <a-tag
                  v-if="checkResults.get(item.tag)?.success"
                  color="green"
                >
                  {{ checkResults.get(item.tag)?.delay }}{{ $t('date.ms') }}
                </a-tag>
                <a-tooltip
                  v-else
                  :title="checkResults.get(item.tag)?.errorMessage || $t('failed')"
                >
                  <AppIcon
                    name="close-circle"
                    color="error"
                    role="img"
                    :aria-label="checkResults.get(item.tag)?.errorMessage || $t('failed')"
                  />
                </a-tooltip>
              </template>
            </a-space>
          </a-col>
        </a-row>
        <a-divider style="margin: 10px 0 6px;" />
        <a-space :size="4">
          <a-tooltip :title="$t('actions.edit')">
            <a-button
              type="text"
              shape="circle"
              :aria-label="$t('actions.edit')"
              :loading="detailId === item.id && detailAction === 'edit'"
              @click="showModal(item.id)"
            >
              <template #icon>
                <AppIcon name="file-edit" />
              </template>
            </a-button>
          </a-tooltip>
          <a-popconfirm
            :open="deleteId === item.id"
            @update:open="(open: boolean) => setDeleteOpen(item.id, open)"
            :title="$t('confirm')"
            :ok-text="$t('yes')"
            :cancel-text="$t('no')"
            ok-type="danger"
            @confirm="delEndpoint(item)"
          >
            <a-tooltip :title="$t('actions.del')">
              <a-button
                type="text"
                shape="circle"
                danger
                :aria-label="$t('actions.del')"
                :loading="deletingId === item.id"
                :disabled="deletingId !== null"
              >
                <template #icon>
                  <AppIcon name="file-remove" />
                </template>
              </a-button>
            </a-tooltip>
          </a-popconfirm>
          <a-tooltip
            v-if="item.type === 'wireguard' && (item.peerCount ?? 0) > 0"
            :title="$t('a11y.qrCode')"
          >
            <a-button
              type="text"
              shape="circle"
              :aria-label="$t('a11y.qrCode')"
              :loading="detailId === item.id && detailAction === 'qr'"
              @click="showQrCode(item.id)"
            >
              <template #icon>
                <AppIcon name="qrcode" />
              </template>
            </a-button>
          </a-tooltip>
          <a-tooltip
            v-if="Data().enableTraffic"
            :title="$t('stats.graphTitle')"
          >
            <a-button
              type="text"
              shape="circle"
              :aria-label="$t('stats.graphTitle')"
              @click="showStats(item.tag)"
            >
              <template #icon>
                <AppIcon name="chart-line" />
              </template>
            </a-button>
          </a-tooltip>
        </a-space>
      </a-card>
    </a-col>
  </a-row>
  <a-flex justify="space-between" align="center" wrap="wrap" style="margin-top: 12px;">
    <span>{{ total }} / {{ totalAll }}</span>
    <a-pagination
      :current="page"
      :page-size="limit"
      :total="total"
      :page-size-options="['10', '20', '50']"
      show-size-changer
      @change="changePage"
    />
  </a-flex>
</template>

<script lang="ts" setup>
import { nextTick, onBeforeUnmount, onMounted, reactive, ref, shallowReactive } from 'vue'
import { useI18n } from 'vue-i18n'
import Data from '@/store/modules/data'
import HttpUtils from '@/plugins/httputil'
import EndpointVue from '@/layouts/modals/Endpoint.vue'
import Stats from '@/layouts/modals/Stats.vue'
import Sessions from '@/layouts/modals/Sessions.vue'
import QrCode from '@/layouts/modals/WgQrCode.vue'
import UrlTestTarget from '@/components/UrlTestTarget.vue'
import { useUrlTestTarget } from '@/composables/useUrlTestTarget'
import { getEndpointPage, getEndpointDetail, saveEndpoint, type EndpointRow } from '@/endpoints/api'
import type { Endpoint } from '@/types/endpoints'

const { t } = useI18n()
const { link: testLink } = useUrlTestTarget()
const lifetime = new AbortController()
const endpoints = ref<EndpointRow[]>([])
const page = ref(1)
const limit = ref(10)
const total = ref(0)
const totalAll = ref(0)
const loadingPage = ref(false)
const pageError = ref('')
const actionError = ref('')
let query = ''
let pageRequest: AbortController | undefined
let poll: ReturnType<typeof setInterval> | undefined
const isHidden = () => document.hidden || document.visibilityState === 'hidden'

async function refreshPage() {
  if (lifetime.signal.aborted || isHidden()) return
  pageRequest?.abort()
  const request = pageRequest = new AbortController()
  const isCurrent = () => !request.signal.aborted && !isHidden()
  const params = { page: page.value, limit: limit.value, q: query }
  loadingPage.value = true
  pageError.value = ''
  try {
    let reply = await getEndpointPage(params, request.signal)
    if (!isCurrent()) return
    if (reply.success && Array.isArray(reply.obj?.items)) {
      const last = Math.max(1, Math.ceil(reply.obj.total / params.limit))
      if (params.page > last) {
        page.value = last
        reply = await getEndpointPage({ ...params, page: last }, request.signal)
        if (!isCurrent()) return
      }
    }
    if (!reply.success || !Array.isArray(reply.obj?.items)) {
      pageError.value = reply.msg || t('endpointPage.loadFailed')
      return
    }
    endpoints.value = reply.obj.items
    total.value = reply.obj.total
    totalAll.value = reply.obj.totalAll
  } finally {
    if (pageRequest === request) {
      pageRequest = undefined
      loadingPage.value = false
    }
  }
}

function changePage(next: number, size: number) {
  if (size !== 10 && size !== 20 && size !== 50) return
  page.value = size === limit.value ? next : 1
  limit.value = size
  endpoints.value = []
  detailRequest?.abort()
  detailId.value = null
  deleteId.value = null
  void refreshPage()
}

function setSearch(value: string) {
  query = value.trim()
  changePage(1, limit.value)
}

const modal = reactive({ visible: false, id: 0, data: '' })
const qrcode = ref<Endpoint | null>(null)
const qrVisible = ref(false)
function closeQrCode() {
  qrVisible.value = false
  qrcode.value = null
}
const detailId = ref<number | null>(null)
const detailAction = ref<'edit' | 'qr'>('edit')
let detailRequest: AbortController | undefined

async function showDetail(id: number, action: 'edit' | 'qr') {
  if (modal.visible || qrcode.value) return
  detailRequest?.abort()
  const request = detailRequest = new AbortController()
  detailId.value = id
  detailAction.value = action
  actionError.value = ''
  try {
    const reply = await getEndpointDetail(id, request.signal)
    if (request.signal.aborted) return
    if (!reply.success || reply.obj?.id !== id) {
      actionError.value = reply.msg || t('endpointPage.loadFailed')
    } else if (action === 'edit') {
      Object.assign(modal, { id, data: JSON.stringify(reply.obj), visible: true })
    } else if (reply.obj.type === 'wireguard' && Array.isArray(reply.obj.peers) && reply.obj.peers.length) {
      qrcode.value = reply.obj
      await nextTick()
      if (request.signal.aborted) closeQrCode()
      else qrVisible.value = true
    } else {
      actionError.value = t('endpointPage.loadFailed')
    }
  } finally {
    if (!request.signal.aborted) detailId.value = null
  }
}

function showModal(id: number) {
  if (id > 0) return showDetail(id, 'edit')
  if (modal.visible || qrcode.value) return
  detailRequest?.abort()
  detailId.value = null
  actionError.value = ''
  Object.assign(modal, { id: 0, data: '', visible: true })
}

const closeModal = () => Object.assign(modal, { visible: false, id: 0, data: '' })
const showQrCode = (id: number) => showDetail(id, 'qr')
const deleteId = ref<number | null>(null)
const deletingId = ref<number | null>(null)
function setDeleteOpen(id: number, open: boolean) {
  if (open) deleteId.value = id
  else if (deleteId.value === id) deleteId.value = null
}

async function delEndpoint(item: EndpointRow) {
  if (deletingId.value !== null) return
  deletingId.value = item.id
  actionError.value = ''
  try {
    const saved = await saveEndpoint('del', item.tag)
    if (lifetime.signal.aborted) return
    if (saved) {
      if (deleteId.value === item.id) deleteId.value = null
      checkResults.delete(item.tag)
      await refreshPage()
    } else {
      actionError.value = t('endpointPage.saveUnconfirmed')
    }
  } finally {
    deletingId.value = null
  }
}

const stats = reactive({ visible: false, resource: 'endpoint', tag: '' })
const sessions = reactive({ visible: false, tag: '' })
const showStats = (tag: string) => Object.assign(stats, { tag, visible: true })
const showSessions = (tag: string) => Object.assign(sessions, { tag, visible: true })
const closeStats = () => { stats.visible = false }
const closeSessions = () => { sessions.visible = false }

interface CheckReply { OK: boolean; Delay?: number; Error?: string }
interface CheckResult { loading: boolean; success: boolean; delay?: number; errorMessage?: string }
const checkResults = shallowReactive(new Map<string, CheckResult>())
const testConcurrency = 4
const activeChecks = ref(0)
const testingAll = ref(false)

async function checkEndpoint(tag: string, link: string | undefined) {
  if (lifetime.signal.aborted || activeChecks.value >= testConcurrency || checkResults.get(tag)?.loading) return
  activeChecks.value++
  const pending = { loading: true, success: false }
  checkResults.set(tag, pending)
  try {
    const reply = await HttpUtils.get<CheckReply>('api/checkOutbound', { tag, link }, { signal: lifetime.signal })
    if (lifetime.signal.aborted || checkResults.get(tag) !== pending) return
    checkResults.set(tag, {
      loading: false,
      success: reply.success && reply.obj?.OK === true,
      delay: reply.obj?.Delay,
      errorMessage: reply.obj?.Error || reply.msg,
    })
  } finally {
    activeChecks.value--
  }
}

async function checkAllEndpoints() {
  if (testingAll.value || activeChecks.value > 0 || totalAll.value === 0) return
  testingAll.value = true
  actionError.value = ''
  const link = testLink.value
  const seenTags = new Set<string>()
  const seenCursors = new Set<string>()
  let cursor = ''
  try {
    do {
      const reply = await getEndpointPage({ limit: 50, ...(cursor ? { cursor } : {}) }, lifetime.signal)
      if (lifetime.signal.aborted) return
      if (!reply.success || !Array.isArray(reply.obj?.items)) {
        actionError.value = reply.msg || t('endpointPage.loadFailed')
        return
      }
      const tags: string[] = []
      for (const { tag } of reply.obj.items) {
        if (!seenTags.has(tag)) {
          seenTags.add(tag)
          tags.push(tag)
        }
      }
      for (let start = 0; start < tags.length && !lifetime.signal.aborted; start += testConcurrency) {
        await Promise.all(tags.slice(start, start + testConcurrency).map(tag => checkEndpoint(tag, link)))
      }
      cursor = reply.obj.nextCursor
      if (cursor && seenCursors.has(cursor)) {
        actionError.value = t('endpointPage.loadFailed')
        return
      }
      if (cursor) seenCursors.add(cursor)
    } while (cursor && !lifetime.signal.aborted)
  } finally {
    testingAll.value = false
  }
}

function stopPagePolling() {
  clearInterval(poll)
  poll = undefined
  pageRequest?.abort()
  pageRequest = undefined
  loadingPage.value = false
}

function onVisibilityChange() {
  if (isHidden()) {
    stopPagePolling()
    return
  }
  if (poll !== undefined) return
  poll = setInterval(() => {
    if (!loadingPage.value) void refreshPage()
  }, 10000)
  void refreshPage()
}

onMounted(() => {
  document.addEventListener('visibilitychange', onVisibilityChange)
  onVisibilityChange()
})
onBeforeUnmount(() => {
  lifetime.abort()
  stopPagePolling()
  detailRequest?.abort()
  document.removeEventListener('visibilitychange', onVisibilityChange)
})
</script>