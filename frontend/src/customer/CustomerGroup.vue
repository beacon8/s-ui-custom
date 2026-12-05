<template>
  <a-config-provider :locale="zhCN">
    <main class="customer-page">
      <header class="group-head">
        <div class="head-copy">
          <h1 class="group-title">
            {{ boot.title }}
          </h1>
          <p class="group-meta">
            {{ boot.members.length }} 个客户端
          </p>
        </div>
        <div class="head-actions">
          <CustomerCopyButton
            type="primary"
            :text="boot.groupSubUrl"
            label="复制整组订阅"
            aria-label="复制整组订阅"
            class="head-copy-button"
          />
          <a-button
            aria-label="查看整组订阅二维码"
            @click="openGroupQr"
          >
            <QrIcon />
            <span>二维码</span>
          </a-button>
          <a-button
            aria-label="导入到 App"
            @click="openImport"
          >
            导入到 App
          </a-button>
        </div>
      </header>

      <section
        class="members"
        aria-labelledby="members-title"
      >
        <h2
          id="members-title"
          class="section-title"
        >
          我的客户端
        </h2>

        <a-table
          v-if="!isMobile"
          class="customer-table"
          :data-source="boot.members"
          :columns="columns"
          :pagination="false"
          row-key="id"
          size="middle"
        >
          <template #bodyCell="{ column, record }">
            <template v-if="column.key === 'client'">
              <div class="client-cell">
                <a-button
                  type="link"
                  class="name-button"
                  :aria-label="'查看 ' + record.name + ' 的线路'"
                  @click="openMember(record)"
                >
                  {{ displayName(record) }}
                </a-button>
                <div
                  v-if="record.customerName"
                  class="client-sub"
                >
                  {{ record.name }}
                </div>
              </div>
            </template>

            <template v-else-if="column.key === 'lines'">
              <span class="line-count">{{ record.lineCount }}</span>
            </template>

            <template v-else-if="column.key === 'expiry'">
              <span :class="['expiry-text', 'expiry-' + expiryOf(record).kind]">
                {{ desktopExpiry(record) }}
              </span>
            </template>

            <template v-else-if="column.key === 'created'">
              <span class="created-text">{{ desktopCreated(record) }}</span>
            </template>

            <template v-else-if="column.key === 'actions'">
              <div class="row-actions">
                <CustomerCopyButton
                  type="text"
                  size="small"
                  :text="record.subUrl"
                  label="复制个人订阅"
                  :aria-label="'复制 ' + displayName(record) + ' 的个人订阅'"
                />
                <a-button
                  type="text"
                  size="small"
                  :aria-label="'查看 ' + record.name + ' 的线路'"
                  @click.stop="openMember(record)"
                >
                  查看线路
                </a-button>
              </div>
            </template>
          </template>
          <template #emptyText>
            <a-empty description="暂无可用客户端" />
          </template>
        </a-table>

        <template v-else>
          <ul
            v-if="boot.members.length"
            class="member-list"
          >
            <li
              v-for="record in boot.members"
              :key="record.id"
              class="member-item"
            >
              <div class="member-top">
                <div class="member-name">
                  {{ displayName(record) }}
                </div>
                <div :class="['member-expiry', 'expiry-' + expiryOf(record).kind]">
                  {{ expiryOf(record).text }}
                </div>
              </div>
              <div class="member-sub">
                {{ memberSubtitle(record) }}
              </div>
              <div class="member-actions">
                <CustomerCopyButton
                  type="text"
                  size="small"
                  :text="record.subUrl"
                  label="复制个人订阅"
                  :aria-label="'复制 ' + displayName(record) + ' 的个人订阅'"
                />
                <a-button
                  type="text"
                  size="small"
                  class="member-lines"
                  :aria-label="'查看 ' + record.name + ' 的线路'"
                  @click="openMember(record)"
                >
                  查看线路 ›
                </a-button>
              </div>
            </li>
          </ul>
          <a-empty
            v-else
            description="暂无可用客户端"
          />
        </template>
      </section>

      <a-modal
        v-if="!isMobile"
        :open="panelOpen"
        :title="panelTitle"
        :footer="null"
        :width="760"
        centered
        @cancel="closePanel"
      >
        <CustomerPanelBody
          :key="panelKey"
          :kind="panelKind"
          :loading="panelLoading"
          :group-sub-url="boot.groupSubUrl"
          :group-qr="boot.groupQr"
          :detail="panelDetail"
          :created-at="panelRecord ? panelRecord.createdAt : 0"
        />
      </a-modal>

      <a-drawer
        v-else
        :open="panelOpen"
        :title="panelTitle"
        placement="bottom"
        height="86%"
        :body-style="{ paddingBottom: '24px' }"
        @close="closePanel"
      >
        <CustomerPanelBody
          :key="panelKey"
          :kind="panelKind"
          :loading="panelLoading"
          :group-sub-url="boot.groupSubUrl"
          :group-qr="boot.groupQr"
          :detail="panelDetail"
          :created-at="panelRecord ? panelRecord.createdAt : 0"
        />
      </a-drawer>

      <a-modal
        v-if="!isMobile"
        :open="importOpen"
        title="导入到 App"
        :footer="null"
        :width="560"
        centered
        @cancel="importOpen = false"
      >
        <CustomerImportPanel
          :group-sub-url="boot.groupSubUrl"
          :ios="boot.ios"
          :android="boot.android"
        />
      </a-modal>

      <a-drawer
        v-else
        :open="importOpen"
        title="导入到 App"
        placement="bottom"
        height="78%"
        :body-style="{ paddingBottom: '24px' }"
        @close="importOpen = false"
      >
        <CustomerImportPanel
          :group-sub-url="boot.groupSubUrl"
          :ios="boot.ios"
          :android="boot.android"
        />
      </a-drawer>
    </main>
  </a-config-provider>
</template>

<script lang="ts" setup>
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { message } from 'ant-design-vue'
import zhCN from 'ant-design-vue/es/locale/zh_CN'
import CustomerCopyButton from './CustomerCopyButton.vue'
import CustomerImportPanel from './CustomerImportPanel.vue'
import CustomerPanelBody from './CustomerPanelBody.vue'
import {
  customerExpiry,
  desktopExpiryText,
  formatDateTime,
  type CustomerExpiry,
} from './format'

interface CustomerApp {
  name: string
  hint: string
  import: string
  hasLink: boolean
  icon: string
}
interface CustomerMember {
  id: number
  clientId: number
  name: string
  customerName: string
  lineCount: number
  createdAt: number
  expiry: number
  expiryText: string
  expiryKind: string
  subUrl: string
  viewUrl: string
}
interface CustomerBoot {
  title: string
  subtitle: string
  groupSubUrl: string
  groupQr: string
  memberBaseUrl: string
  members: CustomerMember[]
  android: CustomerApp[]
  ios: CustomerApp[]
}
interface CustomerLine {
  name: string
  protocol: string
  transport: string
  security: string
  host: string
  port: number
  url: string
  qr: string
}
interface CustomerDetail {
  id: number
  clientName: string
  customerName?: string
  lineCount: number
  expiryText: string
  expiryKind: string
  subUrl: string
  subQr: string
  lines: CustomerLine[]
}

const props = defineProps<{ boot: CustomerBoot }>()
const boot = computed(() => props.boot)
const isMobile = ref(false)
const now = ref(Date.now())
let clock: ReturnType<typeof setInterval> | undefined

const importOpen = ref(false)
const panelOpen = ref(false)
const panelKind = ref<'group' | 'member'>('group')
const panelRecord = ref<CustomerMember | null>(null)
const panelDetail = ref<CustomerDetail | null>(null)
const panelLoading = ref(false)
const panelKey = ref('group')
let requestSeq = 0
let controller: AbortController | null = null

let media: MediaQueryList | null = null
function updateMobile(event?: MediaQueryListEvent) {
  isMobile.value = event ? event.matches : Boolean(media?.matches)
}

onMounted(() => {
  media = window.matchMedia('(max-width: 640px)')
  updateMobile()
  if (media.addEventListener) media.addEventListener('change', updateMobile)
  else media.addListener(updateMobile)
  clock = setInterval(() => {
    now.value = Date.now()
  }, 60_000)
})
onBeforeUnmount(() => {
  if (media) {
    if (media.removeEventListener) media.removeEventListener('change', updateMobile)
    else media.removeListener(updateMobile)
  }
  if (clock) clearInterval(clock)
  controller?.abort()
})

const columns = [
  { title: '客户端名称', key: 'client', width: '30%' },
  { title: '线路数', key: 'lines', width: 90, align: 'center' as const },
  { title: '到期时间', key: 'expiry', width: 180 },
  { title: '创建时间', key: 'created', width: 170 },
  { title: '操作', key: 'actions', width: 200, align: 'right' as const },
]

const panelTitle = computed(() => {
  if (panelKind.value === 'group') return '整组订阅二维码'
  const record = panelRecord.value
  return record ? displayName(record) : '线路二维码'
})

function displayName(record: CustomerMember): string {
  return record.customerName || record.name
}

function expiryOf(record: CustomerMember): CustomerExpiry {
  return customerExpiry(record.expiry, now.value)
}

function desktopExpiry(record: CustomerMember): string {
  return desktopExpiryText(record.expiry, now.value)
}

function desktopCreated(record: CustomerMember): string {
  return record.createdAt > 0 ? formatDateTime(record.createdAt) : '—'
}

function memberSubtitle(record: CustomerMember): string {
  return record.lineCount > 0 ? `${record.lineCount} 条线路` : '暂无线路'
}

function clearPanelRequest() {
  requestSeq += 1
  controller?.abort()
  controller = null
}
function openGroupQr() {
  clearPanelRequest()
  panelKind.value = 'group'
  panelRecord.value = null
  panelDetail.value = null
  panelLoading.value = false
  panelKey.value = 'group-' + Date.now()
  panelOpen.value = true
}
async function openMember(record: CustomerMember) {
  clearPanelRequest()
  panelKind.value = 'member'
  panelRecord.value = record
  panelDetail.value = null
  panelLoading.value = true
  panelKey.value = 'member-' + record.id + '-' + Date.now()
  panelOpen.value = true
  const seq = requestSeq
  controller = new AbortController()
  try {
    const url = boot.value.memberBaseUrl + record.id + window.location.search
    const response = await fetch(url, {
      headers: { Accept: 'application/json' },
      credentials: 'same-origin',
      signal: controller.signal,
    })
    if (!response.ok) throw new Error('request failed')
    const detail = await response.json() as CustomerDetail
    if (seq !== requestSeq) return
    panelDetail.value = detail
  } catch (error) {
    if (seq !== requestSeq) return
    if ((error as Error).name === 'AbortError') return
    message.error('线路加载失败，请稍后重试')
  } finally {
    if (seq === requestSeq) panelLoading.value = false
  }
}
function closePanel() {
  clearPanelRequest()
  panelOpen.value = false
  panelRecord.value = null
  panelDetail.value = null
  panelLoading.value = false
}

function openImport() {
  importOpen.value = true
}
</script>

<script lang="ts">
import { defineComponent, h } from 'vue'

const QrIcon = defineComponent({
  name: 'QrIcon',
  setup: () => () => h('svg', {
    viewBox: '0 0 20 20',
    width: '16',
    height: '16',
    'aria-hidden': 'true',
    focusable: 'false',
  }, [
    h('path', {
      fill: 'currentColor',
      'fill-rule': 'evenodd',
      d: 'M1 1h8v8H1zm2 2v4h4V3zm8-2h8v8h-8zm2 2v4h4V3zM1 11h8v8H1zm2 2v4h4v-4zm8-2h3v3h-3zm5 0h3v5h-3zm-5 5h4v3h-4zm6 1h2v2h-2z',
    }),
  ]),
})
</script>

<style scoped>
.customer-page {
  max-width: 980px;
  min-height: 100vh;
  margin: 0 auto;
  padding: 40px 24px 56px;
  background: #fff;
  color: rgba(0, 0, 0, 0.88);
}
.group-head {
  display: flex;
  align-items: flex-end;
  justify-content: space-between;
  gap: 24px;
  padding-bottom: 20px;
  border-bottom: 1px solid #f0f0f0;
}
.head-copy {
  min-width: 0;
}
.group-title {
  margin: 0 0 6px;
  font-size: 26px;
  font-weight: 600;
  line-height: 1.3;
  overflow-wrap: anywhere;
}
.group-meta {
  margin: 0;
  color: rgba(0, 0, 0, 0.45);
  font-size: 14px;
}
.head-actions {
  display: flex;
  flex: none;
  flex-wrap: wrap;
  gap: 8px;
  justify-content: flex-end;
}
.members {
  margin-top: 28px;
}
.section-title {
  margin: 0 0 12px;
  font-size: 16px;
  font-weight: 600;
}
.customer-table :deep(table) {
  table-layout: fixed;
}
.customer-table :deep(.ant-table-thead > tr > th) {
  background: #fafafa;
  color: rgba(0, 0, 0, 0.65);
  font-weight: 500;
}
.customer-table :deep(.ant-table-cell) {
  overflow-wrap: anywhere;
}
.client-cell {
  min-width: 0;
}
.name-button {
  height: auto;
  padding: 0;
  font-weight: 500;
  text-align: left;
  white-space: normal;
  overflow-wrap: anywhere;
}
.client-sub {
  margin-top: 2px;
  color: rgba(0, 0, 0, 0.45);
  font-size: 12px;
  overflow-wrap: anywhere;
}
.line-count {
  font-variant-numeric: tabular-nums;
}
.expiry-text {
  font-variant-numeric: tabular-nums;
}
.expiry-ok {
  color: rgba(0, 0, 0, 0.88);
}
.expiry-warn {
  color: #b45309;
}
.expiry-danger {
  color: #c62828;
}
.created-text {
  color: rgba(0, 0, 0, 0.45);
  font-size: 13px;
  font-variant-numeric: tabular-nums;
}
.row-actions {
  display: flex;
  justify-content: flex-end;
  gap: 2px;
  white-space: nowrap;
}
.member-list {
  margin: 0;
  padding: 0;
  list-style: none;
}
.member-item {
  padding: 14px 0 12px;
  border-bottom: 1px solid #f0f0f0;
}
.member-item:first-child {
  border-top: 1px solid #f0f0f0;
}
.member-top {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 12px;
}
.member-name {
  min-width: 0;
  font-size: 15px;
  font-weight: 600;
  line-height: 1.4;
  overflow-wrap: anywhere;
}
.member-expiry {
  flex: none;
  padding-top: 1px;
  font-size: 13px;
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
}
.member-sub {
  margin-top: 2px;
  color: rgba(0, 0, 0, 0.45);
  font-size: 12px;
  overflow-wrap: anywhere;
}
.member-actions {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  margin-top: 6px;
}
.member-actions :deep(.ant-btn) {
  height: 36px;
  padding-inline: 2px;
}
.member-lines {
  flex: none;
}
@media (max-width: 640px) {
  .customer-page {
    padding: 20px 16px 36px;
  }
  .group-head {
    display: block;
    padding-bottom: 16px;
  }
  .group-title {
    font-size: 22px;
  }
  .head-actions {
    margin-top: 14px;
    justify-content: flex-start;
  }
  .head-copy-button {
    flex: 1 1 auto;
  }
  .members {
    margin-top: 22px;
  }
  .section-title {
    font-size: 15px;
  }
}
</style>
