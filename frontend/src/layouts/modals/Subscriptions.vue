<template>
  <a-modal
    :open="visible"
    :width="860"
    :title="$t('subscriptions.title')"
    @cancel="emit('close')"
  >
    <template v-if="!detail">
      <div class="subscriptions-toolbar">
        <a-input
          v-model:value="searchQuery"
          allow-clear
          class="subscriptions-search-input"
          :placeholder="$t('subscriptions.searchPlaceholder')"
        />
        <a-select
          v-model:value="statusFilter"
          class="subscriptions-status"
          :options="statusOptions"
          :field-names="{ label: 'title', value: 'value' }"
        />
      </div>

      <template v-if="searchActive">
        <a-table
          :data-source="searchRows"
          :columns="searchColumns"
          :pagination="false"
          row-key="memberId"
          size="small"
          :scroll="{ x: 'max-content' }"
          :loading="searching"
        >
          <template #bodyCell="{ column, record }">
            <template v-if="column.key === 'status'">
              <a-tag :color="statusMeta(record.status).color">
                {{ $t(statusMeta(record.status).key) }}
              </a-tag>
            </template>
            <template v-else-if="column.key === 'actions'">
              <a-button
                type="link"
                size="small"
                @click="locateMember(record)"
              >
                {{ $t('subscriptions.locate') }}
              </a-button>
            </template>
          </template>
        </a-table>
        <div
          v-if="searchTotal > 0"
          class="subscriptions-pager"
        >
          <a-pagination
            v-model:current="searchPage"
            :total="searchTotal"
            :page-size="searchPageSize"
            show-size-changer
            :page-size-options="['10', '20', '50']"
            size="small"
            @change="onSearchPageChange"
            @show-size-change="onSearchPageChange"
          />
        </div>
        <a-empty
          v-if="!searching && searchTotal === 0"
          :description="$t('subscriptions.noResult')"
        />
      </template>

      <a-table
        v-else
        :data-source="groups"
        :columns="groupColumns"
        :pagination="groupPage"
        row-key="id"
        size="small"
        :scroll="{ x: 'max-content' }"
        @change="onGroupPageChange"
      >
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'status'">
            <a-tag :color="record.revoked ? 'red' : 'green'">
              {{ record.revoked ? $t('subscriptions.revoked') : $t('subscriptions.active') }}
            </a-tag>
          </template>
          <template v-else-if="column.key === 'actions'">
            <a-button
              type="link"
              size="small"
              @click="openGroup(record.id)"
            >
              {{ $t('subscriptions.open') }}
            </a-button>
          </template>
        </template>
      </a-table>
    </template>

    <template v-else>
      <a-space style="margin-bottom: 12px;">
        <a-button
          size="small"
          @click="detail = null"
        >
          {{ $t('subscriptions.back') }}
        </a-button>
        <a-tag>{{ detail.name }}</a-tag>
        <code>{{ detail.subscriptionId }}</code>
        <a-tag
          v-if="detail.revoked"
          color="red"
        >
          {{ $t('subscriptions.statusGroupRevoked') }}
        </a-tag>
        <a-button
          size="small"
          @click="editCustomerName('group', detail.id, detail.customerName)"
        >
          {{ $t('subscriptions.customerName') }}
        </a-button>
        <a-button
          size="small"
          @click="renameGroup"
        >
          {{ $t('subscriptions.rename') }}
        </a-button>
        <a-button
          size="small"
          type="primary"
          ghost
          @click="relayVisible = true"
        >
          {{ $t('relay.entry') }}
        </a-button>
        <a-button
          size="small"
          danger
          @click="revoke('group', detail.id, !detail.revoked)"
        >
          {{ detail.revoked ? $t('subscriptions.unrevoke') : $t('subscriptions.revoke') }}
        </a-button>
      </a-space>
      <a-space
        v-if="detail.link"
        style="margin-bottom: 12px;"
      >
        <a-button
          size="small"
          @click="copy(detail.link)"
        >
          {{ $t('subscriptions.copyGroup') }}
        </a-button>
        <a-button
          v-if="detail.viewLink"
          size="small"
          @click="copy(detail.viewLink)"
        >
          {{ $t('subscriptions.copyView') }}
        </a-button>
        <a-button
          size="small"
          @click="rotate('group', detail.id)"
        >
          {{ $t('subscriptions.rotate') }}
        </a-button>
      </a-space>
      <a-table
        :data-source="detail.members"
        :columns="memberColumns"
        :pagination="memberPage"
        :custom-row="memberRowProps"
        row-key="id"
        size="small"
        :scroll="{ x: 'max-content' }"
        @change="onMemberPageChange"
      >
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'status'">
            <a-tag :color="statusMeta(memberStatus(record)).color">
              {{ $t(statusMeta(memberStatus(record)).key) }}
            </a-tag>
          </template>
          <template v-else-if="column.key === 'actions'">
            <a-space :size="2">
              <a-button
                v-if="record.link"
                type="link"
                size="small"
                @click="copy(record.link)"
              >
                {{ $t('subscriptions.copy') }}
              </a-button>
              <a-button
                v-if="record.viewLink"
                type="link"
                size="small"
                @click="copy(record.viewLink)"
              >
                {{ $t('subscriptions.copyView') }}
              </a-button>
              <a-button
                type="link"
                size="small"
                @click="editCustomerName('member', record.id, record.customerName)"
              >
                {{ $t('subscriptions.customerName') }}
              </a-button>
              <a-button
                type="link"
                size="small"
                @click="rotate('member', record.id)"
              >
                {{ $t('subscriptions.rotate') }}
              </a-button>
              <a-button
                type="link"
                size="small"
                @click="revoke('member', record.id, !record.revoked)"
              >
                {{ record.revoked ? $t('subscriptions.unrevoke') : $t('subscriptions.revoke') }}
              </a-button>
              <a-popconfirm
                :title="$t('confirm')"
                @confirm="removeMember(record.id)"
              >
                <a-button
                  type="link"
                  danger
                  size="small"
                >
                  {{ $t('actions.del') }}
                </a-button>
              </a-popconfirm>
            </a-space>
          </template>
        </template>
      </a-table>
    </template>
    <RelaySettings
      v-if="detail"
      :visible="relayVisible"
      :group-id="detail.id"
      :group-name="detail.name"
      :members="detail.members ?? []"
      @close="relayVisible = false"
    />
  </a-modal>
</template>

<script lang="ts" setup>
import HttpUtils from '@/plugins/httputil'
import RelaySettings from '@/layouts/modals/RelaySettings.vue'
import { i18n } from '@/locales'
import { push } from 'notivue'
import { computed, nextTick, reactive, ref, watch } from 'vue'

interface GroupRow {
  id: number
  subscriptionId: string
  name: string
  customerName?: string
  batchId?: string
  revoked: boolean
  memberCount: number
  link?: string
  viewLink?: string
  members?: MemberRow[]
}
interface MemberRow {
  id: number
  subscriptionId: string
  clientId: number
  clientName: string
  customerName?: string
  enabled: boolean
  revoked: boolean
  link?: string
  viewLink?: string
}
interface MemberSearchRow {
  memberId: number
  subscriptionId: string
  clientId: number
  clientName: string
  groupId: number
  groupName: string
  groupSubscriptionId: string
  enabled: boolean
  memberRevoked: boolean
  groupRevoked: boolean
  status: 'active' | 'group_revoked' | 'member_revoked' | 'user_disabled'
}

const props = defineProps<{ visible: boolean }>()
const emit = defineEmits(['close'])
const groups = ref<GroupRow[]>([])
const detail = ref<GroupRow | null>(null)
const relayVisible = ref(false)

const searchQuery = ref('')
const statusFilter = ref('all')
const searching = ref(false)
const searchRows = ref<MemberSearchRow[]>([])
const searchTotal = ref(0)
const searchPage = ref(1)
const searchPageSize = ref(10)

const groupPage = reactive({
  current: 1,
  pageSize: 10,
  showSizeChanger: true,
  pageSizeOptions: ['10', '20', '50'],
})
const memberPage = reactive({
  current: 1,
  pageSize: 10,
  showSizeChanger: true,
  pageSizeOptions: ['10', '20', '50'],
})

const statusOptions = computed(() => [
  { title: i18n.global.t('subscriptions.filterAll'), value: 'all' },
  { title: i18n.global.t('subscriptions.active'), value: 'active' },
  { title: i18n.global.t('subscriptions.statusGroupRevoked'), value: 'group_revoked' },
  { title: i18n.global.t('subscriptions.statusMemberRevoked'), value: 'member_revoked' },
  { title: i18n.global.t('subscriptions.statusUserDisabled'), value: 'user_disabled' },
])

const searchActive = computed(() => searchQuery.value.trim() !== '' || statusFilter.value !== 'all')

const groupColumns = [
  { title: i18n.global.t('subscriptions.name'), dataIndex: 'name', key: 'name', width: 200 },
  { title: i18n.global.t('subscriptions.id'), dataIndex: 'subscriptionId', key: 'subscriptionId', width: 300 },
  { title: i18n.global.t('subscriptions.members'), dataIndex: 'memberCount', key: 'memberCount', width: 90, align: 'center' },
  { title: i18n.global.t('subscriptions.status'), key: 'status', width: 120, align: 'center' },
  { title: i18n.global.t('actions.action'), key: 'actions', width: 100, align: 'center' },
]
const memberColumns = computed(() => [
  { title: i18n.global.t('client.name'), dataIndex: 'clientName', key: 'clientName', width: 200 },
  { title: i18n.global.t('subscriptions.id'), dataIndex: 'subscriptionId', key: 'subscriptionId', width: 260 },
  { title: i18n.global.t('subscriptions.customerName'), dataIndex: 'customerName', key: 'customerName', width: 160 },
  { title: i18n.global.t('subscriptions.status'), key: 'status', width: 140, align: 'center' },
  { title: i18n.global.t('actions.action'), key: 'actions', width: 360, align: 'right' },
])
const searchColumns = computed(() => [
  { title: i18n.global.t('client.name'), dataIndex: 'clientName', key: 'clientName', width: 200 },
  { title: i18n.global.t('subscriptions.name'), dataIndex: 'groupName', key: 'groupName', width: 200 },
  { title: i18n.global.t('subscriptions.id'), dataIndex: 'subscriptionId', key: 'subscriptionId', width: 240 },
  { title: i18n.global.t('subscriptions.status'), key: 'status', width: 150, align: 'center' },
  { title: i18n.global.t('actions.action'), key: 'actions', width: 110, align: 'center' },
])

const statusMeta = (status: string) => {
  switch (status) {
    case 'group_revoked': return { color: 'red', key: 'subscriptions.statusGroupRevoked' }
    case 'member_revoked': return { color: 'red', key: 'subscriptions.statusMemberRevoked' }
    case 'user_disabled': return { color: 'orange', key: 'subscriptions.statusUserDisabled' }
    default: return { color: 'green', key: 'subscriptions.active' }
  }
}

const memberStatus = (member: MemberRow): string => {
  if (detail.value?.revoked) return 'group_revoked'
  if (member.revoked) return 'member_revoked'
  if (!member.enabled) return 'user_disabled'
  return 'active'
}

watch(() => props.visible, (v) => { if (v) loadGroups() })

let searchTimer: ReturnType<typeof setTimeout> | null = null
watch([searchQuery, statusFilter], () => {
  if (!searchActive.value) {
    searchRows.value = []
    searchTotal.value = 0
    return
  }
  if (searchTimer) clearTimeout(searchTimer)
  searchTimer = setTimeout(() => {
    searchPage.value = 1
    groupPage.current = 1
    void runSearch()
  }, 250)
})

async function loadGroups() {
  detail.value = null
  const msg = await HttpUtils.get<GroupRow[]>('api/subscriptionGroups')
  if (msg.success) groups.value = msg.obj ?? []
}

async function runSearch() {
  if (!searchActive.value) return
  searching.value = true
  try {
    const msg = await HttpUtils.get<{ items: MemberSearchRow[], total: number }>('api/searchSubscriptionMembers', {
      q: searchQuery.value.trim(),
      status: statusFilter.value,
      page: searchPage.value,
      pageSize: searchPageSize.value,
    })
    if (msg.success) {
      searchRows.value = msg.obj?.items ?? []
      searchTotal.value = msg.obj?.total ?? 0
    }
  } finally {
    searching.value = false
  }
}

function onSearchPageChange() {
  void runSearch()
}

async function openGroup(id: number) {
  const msg = await HttpUtils.get<GroupRow>('api/subscriptionGroup', { groupId: id })
  if (msg.success) {
    detail.value = msg.obj
    memberPage.current = 1
  }
}

async function locateMember(row: MemberSearchRow) {
  await openGroup(row.groupId)
  const members = detail.value?.members ?? []
  const index = members.findIndex(m => m.id === row.memberId)
  if (index < 0) return
  memberPage.current = Math.floor(index / memberPage.pageSize) + 1
  await nextTick()
  const el = document.querySelector(`[data-member-id="${row.memberId}"]`) as HTMLElement | null
  if (!el) return
  el.scrollIntoView({ block: 'center' })
  el.style.background = 'rgba(22, 119, 255, 0.12)'
  window.setTimeout(() => { el.style.background = '' }, 2500)
}

function onGroupPageChange(p: { current?: number, pageSize?: number }) {
  groupPage.current = p.current ?? 1
  groupPage.pageSize = p.pageSize ?? groupPage.pageSize
}

function onMemberPageChange(p: { current?: number, pageSize?: number }) {
  memberPage.current = p.current ?? 1
  memberPage.pageSize = p.pageSize ?? memberPage.pageSize
}

function memberRowProps(record: MemberRow) {
  return { 'data-member-id': String(record.id) }
}

async function refreshAfterChange() {
  // loadGroups clears the open detail for the initial list; keep the group the
  // administrator is currently operating on and reopen it with fresh status.
  const current = detail.value?.id ?? null
  await loadGroups()
  if (searchActive.value) await runSearch()
  if (current) await openGroup(current)
}

async function copy(text: string) {
  try {
    await navigator.clipboard.writeText(text)
    push.success({ title: i18n.global.t('success'), message: i18n.global.t('copyToClipboard') })
  } catch {
    push.error({ title: i18n.global.t('failed'), message: i18n.global.t('copyToClipboard') })
  }
}

async function rotate(kind: 'group' | 'member', id: number) {
  const msg = await HttpUtils.post<{ link: string }>('api/rotateSubscription', { kind, id })
  if (msg.success) {
    push.success({ title: i18n.global.t('success'), message: i18n.global.t('subscriptions.rotated') })
    if (msg.obj?.link) await copy(msg.obj.link)
    if (detail.value) await openGroup(detail.value.id)
    if (searchActive.value) await runSearch()
  }
}

async function revoke(kind: 'group' | 'member', id: number, revoke: boolean) {
  const msg = await HttpUtils.post('api/revokeSubscription', { kind, id, revoke })
  if (msg.success) await refreshAfterChange()
}

async function removeMember(memberId: number) {
  const msg = await HttpUtils.post('api/removeSubscriptionMember', { memberId })
  if (msg.success) await refreshAfterChange()
}

async function editCustomerName(kind: 'group' | 'member', id: number, current?: string) {
  const next = window.prompt(i18n.global.t('subscriptions.customerNamePrompt'), current ?? '')
  if (next === null) return
  const msg = await HttpUtils.post('api/setSubscriptionCustomerName', {
    kind,
    id,
    customerName: next.trim(),
  })
  if (msg.success) await refreshAfterChange()
}

async function renameGroup() {
  const name = detail.value?.name ?? ''
  const next = window.prompt(i18n.global.t('subscriptions.renamePrompt'), name)
  if (!next || next.trim() === '' || !detail.value) return
  const msg = await HttpUtils.post<GroupRow>('api/renameSubscriptionGroup', { groupId: detail.value.id, name: next.trim() })
  if (msg.success) {
    detail.value = msg.obj
    await loadGroups()
    if (detail.value) await openGroup(detail.value.id)
    if (searchActive.value) await runSearch()
  }
}
</script>

<style scoped>
.subscriptions-toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 12px;
  margin-bottom: 12px;
}

.subscriptions-search-input {
  flex: 1 1 260px;
  min-width: 220px;
  max-width: 380px;
}

.subscriptions-status {
  flex: 0 0 180px;
}

@media (max-width: 575px) {
  .subscriptions-search-input,
  .subscriptions-status {
    flex: 1 1 100%;
    max-width: none;
  }
}
.subscriptions-pager {
  display: flex;
  justify-content: flex-end;
  margin-top: 8px;
}
</style>
