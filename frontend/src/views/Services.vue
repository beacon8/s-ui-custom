<template>
  <ServiceVue
    v-if="modal"
    :id="modal.id"
    :visible="true"
    :data="modal.data"
    @close="modal = null"
    @saved="onSaved"
  />
  <div class="services-toolbar">
    <a-input
      :value="search"
      @update:value="filter"
      allow-clear
      :placeholder="$t('ui.searchPlaceholder')"
      style="width: 260px; max-width: 100%;"
    >
      <template #prefix>
        <AppIcon name="magnify" />
      </template>
    </a-input>
    <span class="services-count">{{ total }} / {{ totalAll }}</span>
    <a-button
      type="primary"
      @click="showModal(0)"
    >
      {{ $t('actions.add') }}
    </a-button>
  </div>
  <a-alert v-if="error" type="error" :message="error" show-icon />
  <a-spin v-if="loading" />
  <a-row :gutter="[12, 12]">
    <a-col
      v-for="item in items"
      :key="item.id"
      :xs="24"
      :sm="8"
      :md="6"
      :lg="4"
    >
      <a-card
        size="small"
        hoverable
        :title="item.tag"
      >
        <div style="margin-bottom: 8px; opacity: 0.65; font-size: 12px;">
          {{ item.type }}
        </div>
        <a-row :gutter="[8, 6]">
          <a-col :span="12">
            {{ $t('in.addr') }}
          </a-col>
          <a-col :span="12">
            {{ item.listen }}
          </a-col>
          <a-col :span="12">
            {{ $t('in.port') }}
          </a-col>
          <a-col :span="12">
            {{ item.listen_port ?? '-' }}
          </a-col>
          <a-col :span="12">
            {{ $t('objects.tls') }}
          </a-col>
          <a-col :span="12">
            {{ (item.tls_id ?? 0) > 0 ? $t('enable') : $t('disable') }}
          </a-col>
        </a-row>
        <a-divider style="margin: 8px 0;" />
        <a-space size="small">
          <a-tooltip :title="$t('actions.edit')">
            <a-button
              type="text"
              shape="circle"
              :aria-label="$t('actions.edit')"
              :loading="detailID === item.id"
              @click="showModal(item.id)"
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
            @confirm="delSrv(item)"
          >
            <a-tooltip :title="$t('actions.del')">
              <a-button
                type="text"
                danger
                shape="circle"
                :aria-label="$t('actions.del')"
                :loading="deleting.has(item.id)"
              >
                <template #icon>
                  <AppIcon name="file-remove" />
                </template>
              </a-button>
            </a-tooltip>
          </a-popconfirm>
        </a-space>
      </a-card>
    </a-col>
  </a-row>
  <a-pagination
    class="services-pagination"
    :current="page"
    :page-size="limit"
    :total="total"
    :page-size-options="['10', '20', '50']"
    show-size-changer
    @change="changePage"
  />
</template>

<script lang="ts" setup>
import { onBeforeUnmount, onMounted, reactive, ref } from 'vue'
import { i18n } from '@/locales'
import ServiceVue from '@/layouts/modals/Service.vue'
import { readService, readServices, saveService, type ServiceRow } from '@/components/services/api'

const items = ref<ServiceRow[]>([])
const total = ref(0)
const totalAll = ref(0)
const page = ref(1)
const limit = ref(20)
const search = ref('')
const loading = ref(false)
const error = ref('')
const deleting = reactive(new Set<number>())
const detailID = ref(0)
const modal = ref<{ id: number; data: string } | null>(null)
const cursors = new Map<number, string>()
let active = false
let pageRequest = 0
let detailRequest = 0
let searchTimer: ReturnType<typeof setTimeout> | undefined
let poll: ReturnType<typeof setInterval> | undefined
const hidden = () => document.hidden || document.visibilityState === 'hidden'
const canRead = () => active && !hidden()

function cancelDetail() {
  ++detailRequest
  detailID.value = 0
}

async function refresh(replace = false, cursor = '') {
  if (!canRead() || (!replace && (loading.value || searchTimer !== undefined))) return
  const token = ++pageRequest
  const requestedPage = page.value
  loading.value = true
  error.value = ''
  try {
    const result = await readServices(requestedPage, limit.value, search.value.trim(), cursor)
    if (token !== pageRequest || !canRead()) return
    if (!result.success || !Array.isArray(result.obj?.items)) {
      error.value = result.msg || i18n.global.t('servicePage.loadError')
      return
    }
    const { items: rows, total: matched, totalAll: all, nextCursor } = result.obj
    total.value = matched
    totalAll.value = all
    const lastPage = Math.max(1, Math.ceil(matched / limit.value))
    if (!rows.length && requestedPage > lastPage) {
      page.value = lastPage
      cursors.delete(lastPage)
      await refresh(true)
      return
    }
    if (!rows.length && cursor) {
      await refresh(true)
      return
    }
    items.value = rows
    if (nextCursor) cursors.set(requestedPage + 1, nextCursor)
    else cursors.delete(requestedPage + 1)
  } finally {
    if (token === pageRequest) loading.value = false
  }
}

function filter(value: string) {
  search.value = value
  clearTimeout(searchTimer)
  ++pageRequest
  cancelDetail()
  cursors.clear()
  page.value = 1
  items.value = []
  total.value = 0
  loading.value = false
  searchTimer = setTimeout(() => {
    searchTimer = undefined
    void refresh(true)
  }, 250)
}

function changePage(next: number, size: number) {
  cancelDetail()
  clearTimeout(searchTimer)
  searchTimer = undefined
  const cursor = size === limit.value && next === page.value + 1 ? cursors.get(next) : undefined
  if (size !== limit.value) {
    cursors.clear()
    limit.value = size
    page.value = 1
  } else page.value = next
  items.value = []
  void refresh(true, cursor)
}

async function showModal(id: number) {
  if (!canRead() || modal.value) return
  cancelDetail()
  if (!id) {
    modal.value = { id, data: '' }
    return
  }
  const token = detailRequest
  detailID.value = id
  error.value = ''
  try {
    const result = await readService(id)
    if (token !== detailRequest || !canRead()) return
    if (result.success && result.obj?.id === id) {
      modal.value = { id, data: JSON.stringify(result.obj) }
    } else error.value = result.msg || i18n.global.t('servicePage.detailError')
  } finally {
    if (token === detailRequest) detailID.value = 0
  }
}

function onSaved() {
  modal.value = null
  cursors.clear()
  void refresh(true)
}

async function delSrv(item: ServiceRow) {
  if (deleting.has(item.id)) return
  if (detailID.value === item.id) cancelDetail()
  deleting.add(item.id)
  try {
    if (await saveService('del', item.tag)) {
      cursors.clear()
      await refresh(true)
    }
  } finally {
    deleting.delete(item.id)
  }
}

function onVisibility() {
  if (hidden()) {
    ++pageRequest
    loading.value = false
    cancelDetail()
  } else void refresh(true)
}

onMounted(() => {
  active = true
  void refresh()
  poll = setInterval(() => { void refresh() }, 10_000)
  document.addEventListener('visibilitychange', onVisibility)
})
onBeforeUnmount(() => {
  active = false
  ++pageRequest
  cancelDetail()
  clearInterval(poll)
  clearTimeout(searchTimer)
  document.removeEventListener('visibilitychange', onVisibility)
})
</script>

<style scoped>
.services-toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 12px;
  margin-bottom: 12px;
}
.services-pagination {
  margin-top: 12px;
}
.services-count {
  color: rgba(0, 0, 0, 0.45);
  font-size: 12px;
}
</style>
