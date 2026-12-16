<template>
  <a-modal
    :open="visible"
    :width="1120"
    :title="$t('relay.title')"
    @cancel="close"
  >
    <a-spin :spinning="loading">
      <a-alert v-if="loadError || optionsError" type="error" show-icon :message="$t('failed')">
        <template #action>
          <a-button size="small" @click="loadError ? openGroup() : loadOptions()">
            {{ $t('ui.dbAdmin.refresh') }}
          </a-button>
        </template>
      </a-alert>
      <div class="relay-layout">
        <a-card
          class="relay-card"
          :title="$t('relay.inboundDefaults')"
          size="small"
        >
          <a-form layout="vertical">
            <a-form-item :label="$t('relay.inbound')">
              <a-select
                v-model:value="defaultInboundId"
                :options="inboundOptions"
                :filter-option="false"
                :loading="optionsLoading || defaultLoading"
                :disabled="!ready || saving"
                show-search
                style="width:100%"
                @search="searchInbounds"
                @popup-scroll="moreInbounds"
                @dropdown-visible-change="resetInboundSearch"
                @change="loadDefaultInbound"
              />
            </a-form-item>
          </a-form>
          <a-alert v-if="defaultError" type="error" show-icon :message="$t('failed')">
            <template #action>
              <a-button size="small" @click="loadDefaultInbound">
                {{ $t('ui.dbAdmin.refresh') }}
              </a-button>
            </template>
          </a-alert>

          <div class="relay-table-head">
            <span>{{ $t('relay.lineName') }}</span>
            <span>{{ $t('relay.address') }}</span>
            <span>{{ $t('relay.port') }}</span>
            <span />
          </div>
          <div
            v-for="(row, index) in defaultRows"
            :key="`default-${index}`"
            class="relay-table-row"
            :class="{ invalid: lineError(row) }"
          >
            <a-input
              v-model:value="row.remark"
              :placeholder="$t('relay.lineNamePlaceholder')"
            />
            <a-input
              v-model:value="row.server"
              :placeholder="$t('relay.addressPlaceholder')"
            />
            <a-input-number
              v-model:value="row.server_port"
              :min="1"
              :max="65535"
              style="width:100%"
            />
            <a-space :size="0">
              <a-button
                type="text"
                size="small"
                :disabled="index === 0"
                :aria-label="$t('relay.moveUp')"
                @click="move(defaultRows, index, -1)"
              >↑</a-button>
              <a-button
                type="text"
                size="small"
                :disabled="index === defaultRows.length - 1"
                :aria-label="$t('relay.moveDown')"
                @click="move(defaultRows, index, 1)"
              >↓</a-button>
              <a-button
                type="text"
                danger
                size="small"
                :aria-label="$t('actions.del')"
                @click="defaultRows.splice(index, 1)"
              >
                <AppIcon
                  name="delete"
                  color="error"
                />
              </a-button>
            </a-space>
          </div>
          <div
            v-if="ready && defaultInboundId && !defaultLoading && !defaultError && defaultRows.length === 0"
            class="relay-empty"
          >
            {{ $t('relay.inheritDefaultHint') }}
          </div>
          <div
            v-if="!defaultRowsValid"
            class="relay-error"
          >
            {{ $t('relay.fixLines') }}
          </div>

          <a-button
            type="dashed"
            block
            class="relay-add"
            :disabled="!ready || saving || defaultLoading || defaultError || !defaultInboundId"
            @click="addDefaultRow"
          >
            <template #icon>
              <AppIcon name="plus" />
            </template>
            {{ $t('relay.addLine') }}
          </a-button>

          <div class="relay-actions">
            <a-button
              :loading="saving"
              :disabled="!ready || defaultLoading || defaultError || !defaultRowsValid"
              @click="saveAsPlan"
            >
              {{ $t('relay.savePlanOnly') }}
            </a-button>
            <a-button
              type="primary"
              :loading="saving"
              :disabled="!ready || defaultLoading || defaultError || !defaultRowsValid || !defaultInboundId"
              @click="saveInboundDefault"
            >
              {{ $t('relay.saveInboundDefault') }}
            </a-button>
          </div>
          <div class="relay-hint">
            {{ $t('relay.defaultHint') }}
          </div>
        </a-card>

        <a-card
          class="relay-card"
          :title="$t('relay.groupPlan')"
          size="small"
        >
          <div class="group-summary">
            <div class="group-name">{{ groupName }}</div>
            <div class="relay-hint">
              {{ $t('relay.members') }}：{{ memberNames || '—' }}
            </div>
          </div>

          <a-form layout="vertical">
            <a-form-item :label="$t('relay.applyToInbound')">
              <a-select
                v-model:value="applyInboundId"
                :options="inboundOptions"
                :filter-option="false"
                :loading="optionsLoading || applyLoading"
                :disabled="!ready || saving"
                show-search
                style="width:100%"
                @search="searchInbounds"
                @popup-scroll="moreInbounds"
                @dropdown-visible-change="resetInboundSearch"
                @change="chooseApplyInbound"
              />
            </a-form-item>
            <a-form-item :label="$t('relay.plan')">
              <a-space
                style="width:100%"
                align="start"
              >
                <a-select
                  v-model:value="applyPlanId"
                  :options="planOptions"
                  :disabled="!ready || saving"
                  :field-names="{ label: 'label', value: 'value' }"
                  style="flex:1 1 auto;min-width:0"
                />
                <a-button
                  v-if="applyPlanId > 0"
                  size="small"
                  @click="openPlanEditor(applyPlanId)"
                >
                  {{ $t('relay.editPlan') }}
                </a-button>
              </a-space>
            </a-form-item>
          </a-form>

          <div class="preview-title">
            {{ $t('relay.preview') }}
          </div>
          <div class="preview-list">
            <div
              v-for="(entry, index) in previewEntries"
              :key="`preview-${index}`"
              class="preview-row"
            >
              <span class="preview-name">{{ entry.name }}</span>
              <code>{{ formatEndpoint(entry.server, entry.server_port) }}</code>
            </div>
            <div
              v-if="applyInboundId && !applyLoading && !applyError && previewEntries.length === 0"
              class="relay-empty"
            >
              {{ $t('relay.emptyPlan') }}
            </div>
          </div>
          <a-alert v-if="applyError" type="error" show-icon :message="$t('failed')">
            <template #action>
              <a-button size="small" @click="loadApplyInbound">
                {{ $t('ui.dbAdmin.refresh') }}
              </a-button>
            </template>
          </a-alert>
          <div v-if="applyInboundId && !applyLoading && !applyError" class="relay-hint preview-members">
            {{ previewMemberNames.join('、') || $t('relay.noBoundMembers') }} {{ $t('relay.sharePreview') }}
            <a-button
              v-if="nextMemberAfter"
              size="small"
              type="link"
              :loading="previewMoreLoading"
              @click="loadMorePreviewMembers"
            >
              {{ $t('relay.loadMoreMembers') }}
            </a-button>
            <div v-if="previewMoreError" class="relay-error" role="alert">{{ $t('failed') }}</div>
          </div>
          <div
            v-if="applyPlanId > 0 && selectedPlanUses.length"
            class="used-by"
          >
            <div class="used-by-title">
              {{ $t('relay.usedBy') }}
            </div>
            <div
              v-for="usage in selectedPlanUses"
              :key="`${usage.groupId}-${usage.inboundId}`"
            >
              {{ usage.groupName || `#${usage.groupId}` }} · {{ usage.inboundTag || `#${usage.inboundId}` }}
            </div>
          </div>

          <div class="relay-actions">
            <a-button
              :loading="saving"
              :disabled="!applyInboundId || !canApply"
              @click="applyToGroup"
            >
              {{ $t('relay.applyToGroup', { name: groupName }) }}
            </a-button>
            <a-button
              v-if="currentBinding"
              :loading="saving"
              :disabled="!ready || applyLoading || applyError"
              @click="unbind"
            >
              {{ $t('relay.unbind') }}
            </a-button>
          </div>
          <div class="relay-hint">
            {{ $t('relay.otherInbounds') }}
          </div>
        </a-card>
      </div>
    </a-spin>

    <a-modal
      v-model:open="planEditorVisible"
      :title="planEditorId ? $t('relay.editPlan') : $t('relay.newPlan')"
      :width="720"
      @ok="savePlan"
    >
      <a-alert
        v-if="planEditorUses.length"
        type="warning"
        show-icon
        :message="$t('relay.sharedPlanWarning')"
        style="margin-bottom:12px"
      >
        <template #description>
          <div
            v-for="usage in planEditorUses"
            :key="`${usage.groupId}-${usage.inboundId}`"
          >
            {{ usage.groupName || `#${usage.groupId}` }} · {{ usage.inboundTag || `#${usage.inboundId}` }}
          </div>
        </template>
      </a-alert>
      <a-form layout="vertical">
        <a-form-item :label="$t('relay.planName')">
          <a-input
            v-model:value="planEditorName"
            :maxlength="80"
          />
        </a-form-item>
      </a-form>
      <div class="relay-table-head">
        <span>{{ $t('relay.lineName') }}</span>
        <span>{{ $t('relay.address') }}</span>
        <span>{{ $t('relay.port') }}</span>
        <span />
      </div>
      <div
        v-for="(row, index) in planEditorRows"
        :key="`plan-${index}`"
        class="relay-table-row"
        :class="{ invalid: lineError(row) }"
      >
        <a-input v-model:value="row.name" />
        <a-input v-model:value="row.server" />
        <a-input-number
          v-model:value="row.server_port"
          :min="1"
          :max="65535"
          style="width:100%"
        />
        <a-space :size="0">
          <a-button
            type="text"
            size="small"
            :disabled="index === 0"
            @click="move(planEditorRows, index, -1)"
          >↑</a-button>
          <a-button
            type="text"
            size="small"
            :disabled="index === planEditorRows.length - 1"
            @click="move(planEditorRows, index, 1)"
          >↓</a-button>
          <a-button
            type="text"
            danger
            size="small"
            @click="planEditorRows.splice(index, 1)"
          >
            <AppIcon
              name="delete"
              color="error"
            />
          </a-button>
        </a-space>
      </div>
      <a-button
        type="dashed"
        block
        class="relay-add"
        @click="addPlanRow"
      >
        <template #icon>
          <AppIcon name="plus" />
        </template>
        {{ $t('relay.addLine') }}
      </a-button>
      <div
        v-if="!planEditorValid"
        class="relay-error"
      >
        {{ $t('relay.fixLines') }}
      </div>
      <template #footer>
        <a-button
          v-if="planEditorId"
          danger
          :disabled="planEditorUses.length > 0"
          @click="removePlan"
        >
          {{ $t('actions.del') }}
        </a-button>
        <a-button @click="planEditorVisible = false">
          {{ $t('actions.close') }}
        </a-button>
        <a-button
          type="primary"
          :loading="saving"
          :disabled="!planEditorValid"
          @click="savePlan"
        >
          {{ $t('actions.save') }}
        </a-button>
      </template>
    </a-modal>
  </a-modal>
</template>

<script lang="ts" setup>
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import { i18n } from '@/locales'
import { push } from 'notivue'
import HttpUtils from '@/plugins/httputil'
import AppIcon from '@/components/AppIcon.vue'

interface RelayEntry {
  name: string
  server: string
  server_port: number
}
interface AddrRow extends RelayEntry {
  remark: string
  tls?: unknown
  [key: string]: unknown
}
interface RelayUsage {
  groupId: number
  groupName: string
  inboundId: number
  inboundTag: string
}
interface RelayPlan {
  id: number
  name: string
  entries: RelayEntry[]
  updatedAt: number
  usedBy: RelayUsage[]
}
interface RelayBinding {
  groupId: number
  inboundId: number
  planId: number
  planName: string
}
interface MemberProp {
  id: number
  clientId: number
  clientName: string
}
interface InboundOption {
  id: number
  tag: string
}
interface InboundOptionsReply {
  items: InboundOption[]
  nextAfter?: number
  memberNames?: string[]
  nextMemberAfter?: number
}

const props = defineProps<{
  visible: boolean
  groupId: number
  groupName: string
  members: MemberProp[]
}>()
const emit = defineEmits(['close'])

const loading = ref(false)
const saving = ref(false)
const ready = ref(false)
const loadError = ref(false)
const defaultLoading = ref(false)
const defaultError = ref(false)
const applyLoading = ref(false)
const applyError = ref(false)
const plans = ref<RelayPlan[]>([])
const bindings = ref<RelayBinding[]>([])
const optionRows = ref<InboundOption[]>([])
const optionQuery = ref('')
const nextAfter = ref(0)
const optionsLoading = ref(false)
const optionsError = ref(false)
const defaultOption = ref<InboundOption>()
const applyOption = ref<InboundOption>()
const defaultInboundId = ref(0)
const applyInboundId = ref(0)
const defaultRows = ref<AddrRow[]>([])
const applyPlanId = ref(0)
const previewMemberNames = ref<string[]>([])
const nextMemberAfter = ref(0)
const previewMoreLoading = ref(false)
const previewMoreError = ref(false)
let groupEpoch = 0
let optionsSeq = 0
let defaultSeq = 0
let applySeq = 0
let searchTimer: ReturnType<typeof setTimeout> | undefined
const inboundReads = new Map<number, Promise<AddrRow[] | null>>()

const planEditorVisible = ref(false)
const planEditorId = ref(0)
const planEditorName = ref('')
const planEditorRows = ref<RelayEntry[]>([])
const planEditorUses = ref<RelayUsage[]>([])

const memberNames = computed(() => (props.members ?? []).map(m => m.clientName).join('、'))
const inboundOptions = computed(() => {
  const rows = new Map(optionRows.value.map(row => [row.id, row]))
  for (const selected of [defaultOption.value, applyOption.value]) {
    if (selected && !rows.has(selected.id)) rows.set(selected.id, selected)
  }
  return [...rows.values()].map(row => ({ label: row.tag, value: row.id }))
})
const planOptions = computed(() => [
  { label: i18n.global.t('relay.inheritInbound'), value: 0 },
  ...plans.value.map(plan => ({ label: plan.name, value: plan.id })),
])
const currentBinding = computed(() => bindings.value.find(b => b.inboundId === applyInboundId.value))
const selectedPlan = computed(() => plans.value.find(p => p.id === applyPlanId.value))
const selectedPlanUses = computed(() => selectedPlan.value?.usedBy ?? [])
const previewEntries = computed<RelayEntry[]>(() => {
  if (applyPlanId.value > 0) return selectedPlan.value?.entries ?? []
  return defaultRowsForApply.value.map(row => ({
    name: nameOf(row),
    server: row.server,
    server_port: Number(row.server_port),
  }))
})
const canApply = computed(() => ready.value && !applyLoading.value && !applyError.value &&
  (applyPlanId.value > 0 || applyInboundId.value !== defaultInboundId.value || (!defaultLoading.value && !defaultError.value)) &&
  previewEntries.value.length > 0 && previewEntries.value.every(entry => !lineError(entry)))
const defaultRowsValid = computed(() => defaultRows.value.every(row => !lineError(row)))

// The right-hand preview must show the selected plan, or the inbound default
// when "inherit" is chosen. Keep a separate cached copy for the apply target.
const defaultRowsByInbound = ref<Record<number, AddrRow[]>>({})
const defaultRowsForApply = computed<AddrRow[]>(() => {
  if (applyInboundId.value === defaultInboundId.value) return defaultRows.value
  return defaultRowsByInbound.value[applyInboundId.value] ?? []
})

function nameOf(row: RelayEntry): string {
  const addr = row as AddrRow
  return String(addr.remark || row.name || '').trim() || i18n.global.t('relay.unnamed')
}
function formatEndpoint(server: string, port: number): string {
  const host = String(server ?? '').trim()
  const formatted = host.includes(':') && !host.startsWith('[') ? `[${host}]` : host
  return `${formatted}:${port}`
}
function lineError(row: RelayEntry): string {
  const name = String((row as AddrRow).remark || row.name || '').trim()
  if (!name) return 'name'
  const server = String(row.server ?? '').trim()
  if (!server || /\s/.test(server) || /[/?#@]/.test(server)) return 'server'
  const bare = server.replace(/^\[|\]$/g, '')
  const ipv6 = bare.includes(':') && /^[0-9a-fA-F:.]+$/.test(bare) && (bare.match(/:/g)?.length ?? 0) >= 2
  const domain = /^(?=.{1,253}$)([a-zA-Z0-9_](?:[a-zA-Z0-9_-]{0,61}[a-zA-Z0-9_])?\.)*[a-zA-Z0-9_](?:[a-zA-Z0-9_-]{0,61}[a-zA-Z0-9_])?$/
  if (!ipv6 && bare !== 'localhost' && !domain.test(bare)) return 'server'
  const port = Number(row.server_port)
  if (!Number.isInteger(port) || port < 1 || port > 65535) return 'port'
  return ''
}
function move<T>(rows: T[], index: number, delta: number) {
  const target = index + delta
  if (target < 0 || target >= rows.length) return
  ;[rows[index], rows[target]] = [rows[target], rows[index]]
}

function active(epoch: number) {
  return epoch === groupEpoch && props.visible
}

async function openGroup() {
  const epoch = ++groupEpoch
  clearTimeout(searchTimer)
  ready.value = false
  loadError.value = false
  loading.value = props.visible && props.groupId > 0
  saving.value = false
  plans.value = []
  bindings.value = []
  optionRows.value = []
  optionQuery.value = ''
  nextAfter.value = 0
  optionsLoading.value = false
  optionsError.value = false
  defaultOption.value = undefined
  applyOption.value = undefined
  defaultInboundId.value = 0
  applyInboundId.value = 0
  defaultRows.value = []
  defaultRowsByInbound.value = {}
  inboundReads.clear()
  defaultLoading.value = false
  defaultError.value = false
  applyLoading.value = false
  applyError.value = false
  applyPlanId.value = 0
  resetMemberPreview()
  planEditorVisible.value = false
  if (!loading.value) return
  try {
    const results = await Promise.all([loadPlans(epoch), loadBindings(epoch), loadOptions()])
    if (!active(epoch)) return
    if (results.some(ok => !ok)) {
      loadError.value = true
      return
    }
    const first = optionRows.value[0]
    ready.value = true
    if (!first) return
    defaultInboundId.value = first.id
    applyInboundId.value = first.id
    await Promise.all([loadDefaultInbound(), chooseApplyInbound()])
  } finally {
    if (active(epoch)) loading.value = false
  }
}

async function loadPlans(epoch: number) {
  const msg = await HttpUtils.get<RelayPlan[]>('api/relayPlans')
  if (!active(epoch) || !msg.success) return false
  plans.value = msg.obj ?? []
  return true
}

async function loadBindings(epoch: number) {
  const msg = await HttpUtils.get<RelayBinding[]>('api/relayBindings', { groupId: props.groupId })
  if (!active(epoch) || !msg.success) return false
  bindings.value = msg.obj ?? []
  return true
}

async function loadOptions(after = 0) {
  const epoch = groupEpoch
  const seq = ++optionsSeq
  optionsLoading.value = true
  optionsError.value = false
  const msg = await HttpUtils.get<InboundOptionsReply>('api/relayInboundOptions', {
    groupId: props.groupId,
    q: optionQuery.value,
    after,
  })
  if (!active(epoch) || seq !== optionsSeq) return false
  optionsLoading.value = false
  if (!msg.success || !Array.isArray(msg.obj?.items)) {
    optionsError.value = true
    return false
  }
  optionRows.value = after ? [...optionRows.value, ...msg.obj.items] : msg.obj.items
  nextAfter.value = msg.obj.nextAfter ?? 0
  return true
}

function searchInbounds(q: string) {
  const query = q.trim()
  if (!ready.value || query === optionQuery.value) return
  clearTimeout(searchTimer)
  optionsSeq++
  optionQuery.value = query
  optionRows.value = []
  nextAfter.value = 0
  optionsLoading.value = true
  optionsError.value = false
  searchTimer = setTimeout(() => { void loadOptions() }, 180)
}

function resetInboundSearch(open: boolean) {
  if (open) searchInbounds('')
}

function moreInbounds(event: Event) {
  const el = event.target as HTMLElement | null
  if (!el || optionsLoading.value || !nextAfter.value) return
  if (el.scrollHeight - el.scrollTop - el.clientHeight <= 24) void loadOptions(nextAfter.value)
}

function loadInbound(id: number) {
  const pending = inboundReads.get(id)
  if (pending) return pending
  const request = fetchInbound(id).finally(() => {
    if (inboundReads.get(id) === request) inboundReads.delete(id)
  })
  inboundReads.set(id, request)
  return request
}

async function fetchInbound(id: number): Promise<AddrRow[] | null> {
  const msg = await HttpUtils.get<{ inbounds: { id: number; addrs?: AddrRow[] }[] }>('api/inbounds', { id })
  const inbound = msg.success ? msg.obj?.inbounds?.find(row => row.id === id) : undefined
  if (!inbound) return null
  return (inbound.addrs ?? []).map((row, index) => {
    const name = String(row.remark ?? row.name ?? '').trim().replace(/^-/, '') || `${i18n.global.t('relay.lineName')} ${index + 1}`
    return { ...row, name, remark: name, server_port: Number(row.server_port) }
  })
}

async function loadDefaultInbound() {
  const epoch = groupEpoch
  const seq = ++defaultSeq
  const id = defaultInboundId.value
  defaultOption.value = optionRows.value.find(row => row.id === id) ?? defaultOption.value
  defaultLoading.value = true
  defaultError.value = false
  defaultRows.value = []
  const rows = await loadInbound(id)
  if (!active(epoch) || defaultSeq !== seq) return
  defaultLoading.value = false
  if (!rows) {
    defaultError.value = true
    return
  }
  defaultRows.value = rows
  defaultRowsByInbound.value[id] = rows.map(row => ({ ...row }))
}

function chooseApplyInbound() {
  applyPlanId.value = currentBinding.value?.planId ?? 0
  return loadApplyInbound()
}

function resetMemberPreview() {
  previewMemberNames.value = []
  nextMemberAfter.value = 0
  previewMoreLoading.value = false
  previewMoreError.value = false
}

async function readMemberPreview(inboundId: number, memberAfter?: number) {
  const msg = await HttpUtils.get<InboundOptionsReply>('api/relayInboundOptions', {
    groupId: props.groupId,
    inboundId,
    memberAfter,
  })
  const option = msg.success ? msg.obj?.items?.find(row => row.id === inboundId) : undefined
  if (!option) return null
  return { option, names: msg.obj.memberNames ?? [], nextAfter: msg.obj.nextMemberAfter ?? 0 }
}

async function loadApplyInbound() {
  const epoch = groupEpoch
  const seq = ++applySeq
  const id = applyInboundId.value
  applyOption.value = optionRows.value.find(row => row.id === id) ?? applyOption.value
  applyLoading.value = true
  applyError.value = false
  resetMemberPreview()
  const needsDetails = !defaultRowsByInbound.value[id]
  const [page, rows] = await Promise.all([
    readMemberPreview(id),
    needsDetails ? loadInbound(id) : Promise.resolve(null),
  ])
  if (!active(epoch) || applySeq !== seq) return
  applyLoading.value = false
  if (!page || (needsDetails && !rows)) {
    applyError.value = true
    return
  }
  applyOption.value = page.option
  if (rows) defaultRowsByInbound.value[id] = rows
  previewMemberNames.value = page.names
  nextMemberAfter.value = page.nextAfter
}

async function loadMorePreviewMembers() {
  const after = nextMemberAfter.value
  if (!after || previewMoreLoading.value) return
  const epoch = groupEpoch
  const seq = applySeq
  previewMoreLoading.value = true
  previewMoreError.value = false
  const page = await readMemberPreview(applyInboundId.value, after)
  if (!active(epoch) || applySeq !== seq) return
  previewMoreLoading.value = false
  if (!page) {
    previewMoreError.value = true
    return
  }
  previewMemberNames.value.push(...page.names)
  nextMemberAfter.value = page.nextAfter
}

watch(() => [props.visible, props.groupId] as const, openGroup, { immediate: true, flush: 'sync' })
onBeforeUnmount(() => {
  groupEpoch++
  clearTimeout(searchTimer)
})
function addDefaultRow() {
  defaultRows.value.push({
    name: '',
    remark: '',
    server: '',
    server_port: 20001,
  })
  defaultRowsByInbound.value[defaultInboundId.value] = defaultRows.value
}
function addPlanRow() {
  planEditorRows.value.push({ name: '', server: '', server_port: 20001 })
}
async function withSaving(action: (epoch: number) => Promise<void>) {
  if (!ready.value || saving.value) return
  const epoch = groupEpoch
  saving.value = true
  try {
    await action(epoch)
  } finally {
    if (active(epoch)) saving.value = false
  }
}

function saveInboundDefault() {
  const id = defaultInboundId.value
  if (!id || defaultLoading.value || defaultError.value || !defaultRowsValid.value) return
  return withSaving(async (epoch) => {
    const addrs = defaultRows.value.map(row => ({
      ...row,
      name: undefined,
      remark: String(row.name ?? row.remark ?? '').trim(),
    }))
    const msg = await HttpUtils.post('api/saveInboundRelay', { inboundId: id, addrs: JSON.stringify(addrs) })
    if (!active(epoch) || !msg.success) return
    push.success({ title: i18n.global.t('success'), message: i18n.global.t('relay.defaultSaved') })
    defaultRowsByInbound.value[id] = defaultRows.value.map(row => ({ ...row }))
  })
}

function saveAsPlan() {
  if (!ready.value || saving.value || defaultLoading.value || defaultError.value || !defaultRowsValid.value) return
  const name = window.prompt(i18n.global.t('relay.planNamePrompt'), i18n.global.t('relay.planNameExample'))
  if (!name?.trim()) return
  const entries = planEntries(defaultRows.value)
  return withSaving(async (epoch) => {
    const msg = await HttpUtils.post<RelayPlan>('api/saveRelayPlan', {
      name: name.trim(),
      entries: JSON.stringify(entries),
    })
    if (!active(epoch) || !msg.success) return
    push.success({ title: i18n.global.t('success'), message: i18n.global.t('relay.planSaved') })
    if (await loadPlans(epoch) && msg.obj?.id) applyPlanId.value = msg.obj.id
  })
}

function planEntries(rows: (RelayEntry | AddrRow)[]): RelayEntry[] {
  return rows.map(row => ({
    name: String((row as AddrRow).remark ?? row.name ?? '').trim(),
    server: String(row.server ?? '').trim(),
    server_port: Number(row.server_port),
  }))
}

function applyToGroup() {
  if (!canApply.value) return
  return assignPlan(applyPlanId.value, 'relay.applied')
}

function unbind() {
  if (!currentBinding.value || applyLoading.value || applyError.value) return
  return assignPlan(0, 'relay.unbound')
}

function assignPlan(planId: number, notice: string) {
  return withSaving(async (epoch) => {
    const msg = await HttpUtils.post('api/assignRelayPlan', {
      groupId: props.groupId,
      inboundId: applyInboundId.value,
      planId,
    })
    if (!active(epoch) || !msg.success) return
    push.success({ title: i18n.global.t('success'), message: i18n.global.t(notice) })
    applyPlanId.value = planId
    await loadBindings(epoch)
  })
}

function openPlanEditor(id: number) {
  const plan = plans.value.find(p => p.id === id)
  if (!plan) return
  planEditorId.value = plan.id
  planEditorName.value = plan.name
  planEditorRows.value = plan.entries.map(entry => ({ ...entry }))
  planEditorUses.value = plan.usedBy ?? []
  planEditorVisible.value = true
}

function savePlan() {
  if (!planEditorValid.value) return
  return withSaving(async (epoch) => {
    const msg = await HttpUtils.post<RelayPlan>('api/saveRelayPlan', {
      planId: planEditorId.value,
      name: planEditorName.value,
      entries: JSON.stringify(planEditorRows.value),
    })
    if (!active(epoch) || !msg.success) return
    push.success({ title: i18n.global.t('success'), message: i18n.global.t('relay.planUpdated') })
    planEditorVisible.value = false
    await loadPlans(epoch)
  })
}

function removePlan() {
  if (!planEditorId.value || planEditorUses.value.length > 0) return
  return withSaving(async (epoch) => {
    const msg = await HttpUtils.post('api/deleteRelayPlan', { planId: planEditorId.value })
    if (!active(epoch) || !msg.success) return
    push.success({ title: i18n.global.t('success'), message: i18n.global.t('relay.planDeleted') })
    planEditorVisible.value = false
    applyPlanId.value = 0
    await loadPlans(epoch)
  })
}
const planEditorValid = computed(() =>
  planEditorName.value.trim() !== '' &&
  planEditorRows.value.length > 0 &&
  planEditorRows.value.every(row => !lineError(row)),
)
function close() {
  emit('close')
}
</script>

<style scoped>
.relay-layout {
  display: grid;
  grid-template-columns: minmax(0, 1.15fr) minmax(0, 0.85fr);
  gap: 16px;
}
.relay-card :deep(.ant-card-head-title) {
  font-size: 16px;
}
.relay-table-head,
.relay-table-row {
  display: grid;
  grid-template-columns: minmax(120px, 1.05fr) minmax(150px, 1.3fr) 100px 92px;
  gap: 8px;
  align-items: start;
}
.relay-table-head {
  padding: 6px 8px;
  background: #f5f7fa;
  border-radius: 8px;
  font-size: 12px;
  color: rgba(0, 0, 0, 0.55);
  margin-bottom: 8px;
}
.relay-table-row {
  padding: 4px 0;
}
.relay-table-row.invalid :deep(.ant-input),
.relay-table-row.invalid :deep(.ant-input-number) {
  border-color: #ff4d4f;
}
.relay-empty {
  color: rgba(0, 0, 0, 0.45);
  font-size: 12px;
  padding: 10px 0;
}
.relay-error {
  color: #ff4d4f;
  font-size: 12px;
  margin-top: 6px;
}
.relay-add {
  margin-top: 10px;
}
.relay-actions {
  display: flex;
  flex-wrap: wrap;
  justify-content: flex-end;
  gap: 8px;
  margin-top: 16px;
}
.relay-hint {
  margin-top: 8px;
  color: rgba(0, 0, 0, 0.45);
  font-size: 12px;
  line-height: 1.55;
}
.group-summary {
  border-left: 4px solid #1677ff;
  background: #eef4ff;
  border-radius: 10px;
  padding: 12px 14px;
  margin-bottom: 14px;
}
.group-name {
  font-size: 20px;
  font-weight: 650;
}
.preview-title {
  background: #f5f7fa;
  border-radius: 8px;
  padding: 8px 10px;
  font-weight: 600;
  margin-bottom: 8px;
}
.preview-list {
  border: 1px solid #e8ebf0;
  border-radius: 8px;
  overflow: hidden;
}
.preview-row {
  display: flex;
  gap: 12px;
  align-items: baseline;
  padding: 8px 10px;
}
.preview-row + .preview-row {
  border-top: 1px solid #e8ebf0;
}
.preview-name {
  flex: 1 1 auto;
  min-width: 0;
  word-break: break-all;
}
.preview-row code {
  flex: 0 0 auto;
  word-break: break-all;
}
.used-by {
  margin-top: 12px;
  padding: 10px 12px;
  border-radius: 8px;
  background: #fff7e6;
  font-size: 12px;
}
.used-by-title {
  font-weight: 600;
  margin-bottom: 4px;
}
@media (max-width: 900px) {
  .relay-layout {
    grid-template-columns: 1fr;
  }
}
@media (max-width: 600px) {
  .relay-table-head {
    display: none;
  }
  .relay-table-row {
    grid-template-columns: 1fr;
    border: 1px solid #e8ebf0;
    border-radius: 8px;
    padding: 8px;
    margin-bottom: 8px;
  }
}
</style>
