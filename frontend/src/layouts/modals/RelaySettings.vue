<template>
  <a-modal
    :open="visible"
    :width="1120"
    :title="$t('relay.title')"
    @cancel="close"
  >
    <a-spin :spinning="loading">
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
                :field-names="{ label: 'label', value: 'value' }"
                style="width:100%"
                @change="loadDefaultInbound"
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
            v-if="defaultRows.length === 0"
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
              :disabled="!defaultRowsValid"
              @click="saveAsPlan"
            >
              {{ $t('relay.savePlanOnly') }}
            </a-button>
            <a-button
              type="primary"
              :loading="saving"
              :disabled="!defaultRowsValid || !defaultInboundId"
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
                :field-names="{ label: 'label', value: 'value' }"
                style="width:100%"
                @change="syncSelectedPlan"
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
              v-if="previewEntries.length === 0"
              class="relay-empty"
            >
              {{ $t('relay.emptyPlan') }}
            </div>
          </div>
          <div class="relay-hint preview-members">
            {{ previewMembers || $t('relay.noBoundMembers') }} {{ $t('relay.sharePreview') }}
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
import { computed, ref, watch } from 'vue'
import { i18n } from '@/locales'
import { push } from 'notivue'
import HttpUtils from '@/plugins/httputil'
import Data from '@/store/modules/data'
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

const props = defineProps<{
  visible: boolean
  groupId: number
  groupName: string
  members: MemberProp[]
}>()
const emit = defineEmits(['close'])

const loading = ref(false)
const saving = ref(false)
const plans = ref<RelayPlan[]>([])
const bindings = ref<RelayBinding[]>([])
const inbounds = ref<{ id: number; tag: string; addrs?: AddrRow[] }[]>([])
const defaultInboundId = ref(0)
const applyInboundId = ref(0)
const defaultRows = ref<AddrRow[]>([])
const applyPlanId = ref(0)

const planEditorVisible = ref(false)
const planEditorId = ref(0)
const planEditorName = ref('')
const planEditorRows = ref<RelayEntry[]>([])
const planEditorUses = ref<RelayUsage[]>([])

const members = computed(() => props.members ?? [])
const memberNames = computed(() => members.value.map(m => m.clientName).join('、'))
const memberClientIds = computed(() => new Set(members.value.map(m => m.clientId)))
const groupClients = computed(() => (Data().clients ?? []).filter(c => memberClientIds.value.has(Number(c.id))))
const boundInboundIds = computed(() => {
  const ids = new Set<number>()
  for (const client of groupClients.value) {
    const raw = client.inbounds
    const list = Array.isArray(raw) ? raw : []
    for (const id of list) ids.add(Number(id))
  }
  return ids
})
const availableInbounds = computed(() => {
  const all = (Data().inbounds ?? []) as unknown as { id: number, tag: string, addrs?: AddrRow[] }[]
  if (boundInboundIds.value.size === 0) return all
  return all.filter(inb => boundInboundIds.value.has(inb.id))
})
const inboundOptions = computed(() => availableInbounds.value.map(inb => ({ label: inb.tag, value: inb.id })))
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
const previewMembers = computed(() => {
  const names = groupClients.value
    .filter(client => Array.isArray(client.inbounds) && client.inbounds.map(Number).includes(applyInboundId.value))
    .map(client => client.name)
  return names.join('、')
})
const canApply = computed(() => previewEntries.value.length > 0 && previewEntries.value.every(entry => !lineError(entry)))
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

watch(() => props.visible, async (open) => {
  if (!open) return
  loading.value = true
  try {
    await Promise.all([loadPlans(), loadBindings()])
    await ensureInboundData()
    const first = availableInbounds.value[0]?.id ?? 0
    defaultInboundId.value = first
    applyInboundId.value = first
    await loadDefaultInbound()
    await loadApplyInbound()
  } finally {
    loading.value = false
  }
})

watch(applyInboundId, () => { void loadApplyInbound() })

async function loadPlans() {
  const msg = await HttpUtils.get<RelayPlan[]>('api/relayPlans')
  if (msg.success) plans.value = msg.obj ?? []
}
async function loadBindings() {
  if (!props.groupId) return
  const msg = await HttpUtils.get<RelayBinding[]>('api/relayBindings', { groupId: props.groupId })
  if (msg.success) bindings.value = msg.obj ?? []
}
async function ensureInboundData() {
  // Data().inbounds is the cheap list; per-inbound reads carry addrs.
  if (!(Data().inbounds ?? []).length) await Data().loadData()
  inbounds.value = (Data().inbounds ?? []) as unknown as { id: number, tag: string, addrs?: AddrRow[] }[]
}
async function loadInbound(id: number): Promise<{ id: number, tag: string, addrs?: AddrRow[] } | null> {
  if (!id) return null
  const loaded = await Data().loadInbounds([id])
  const inbound = loaded[0] as unknown as { id: number, tag: string, addrs?: AddrRow[] } | undefined
  if (!inbound) return null
  inbound.addrs = (inbound.addrs ?? []).map((row, index) => ({
    ...row,
    name: String(row.remark ?? row.name ?? '').trim().replace(/^-/, '') || `${i18n.global.t('relay.lineName')} ${index + 1}`,
    remark: String(row.remark ?? row.name ?? '').trim().replace(/^-/, '') || `${i18n.global.t('relay.lineName')} ${index + 1}`,
    server_port: Number(row.server_port),
  }))
  return inbound
}
async function loadDefaultInbound() {
  const inbound = await loadInbound(defaultInboundId.value)
  defaultRows.value = inbound?.addrs?.map(row => ({ ...row })) ?? []
  if (inbound) defaultRowsByInbound.value[defaultInboundId.value] = defaultRows.value.map(row => ({ ...row }))
}
async function loadApplyInbound() {
  if (applyInboundId.value !== defaultInboundId.value && !defaultRowsByInbound.value[applyInboundId.value]) {
    const inbound = await loadInbound(applyInboundId.value)
    defaultRowsByInbound.value[applyInboundId.value] = inbound?.addrs?.map(row => ({ ...row })) ?? []
  }
  syncSelectedPlan()
}
function syncSelectedPlan() {
  const binding = bindings.value.find(b => b.inboundId === applyInboundId.value)
  applyPlanId.value = binding?.planId ?? 0
}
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
async function saveInboundDefault() {
  if (!defaultInboundId.value || !defaultRowsValid.value) return
  saving.value = true
  try {
    const addrs = defaultRows.value.map(row => ({
      ...row,
      name: undefined,
      remark: String(row.name ?? row.remark ?? '').trim(),
    }))
    const msg = await HttpUtils.post('api/saveInboundRelay', {
      inboundId: defaultInboundId.value,
      addrs: JSON.stringify(addrs),
    })
    if (msg.success) {
      push.success({ title: i18n.global.t('success'), message: i18n.global.t('relay.defaultSaved') })
      defaultRowsByInbound.value[defaultInboundId.value] = defaultRows.value.map(row => ({ ...row }))
    }
  } finally {
    saving.value = false
  }
}
async function saveAsPlan() {
  if (!defaultRowsValid.value) return
  const name = window.prompt(i18n.global.t('relay.planNamePrompt'), i18n.global.t('relay.planNameExample'))
  if (!name?.trim()) return
  const entries = planEntries(defaultRows.value)
  saving.value = true
  try {
    const msg = await HttpUtils.post<RelayPlan>('api/saveRelayPlan', {
      name: name.trim(),
      entries: JSON.stringify(entries),
    })
    if (msg.success) {
      push.success({ title: i18n.global.t('success'), message: i18n.global.t('relay.planSaved') })
      await loadPlans()
      if (msg.obj?.id) applyPlanId.value = msg.obj.id
    }
  } finally {
    saving.value = false
  }
}
function planEntries(rows: (RelayEntry | AddrRow)[]): RelayEntry[] {
  return rows.map(row => ({
    name: String((row as AddrRow).remark ?? row.name ?? '').trim(),
    server: String(row.server ?? '').trim(),
    server_port: Number(row.server_port),
  }))
}
async function applyToGroup() {
  if (!canApply.value) return
  saving.value = true
  try {
    const msg = await HttpUtils.post('api/assignRelayPlan', {
      groupId: props.groupId,
      inboundId: applyInboundId.value,
      planId: applyPlanId.value,
    })
    if (msg.success) {
      push.success({ title: i18n.global.t('success'), message: i18n.global.t('relay.applied') })
      await loadBindings()
    }
  } finally {
    saving.value = false
  }
}
async function unbind() {
  saving.value = true
  try {
    const msg = await HttpUtils.post('api/assignRelayPlan', {
      groupId: props.groupId,
      inboundId: applyInboundId.value,
      planId: 0,
    })
    if (msg.success) {
      push.success({ title: i18n.global.t('success'), message: i18n.global.t('relay.unbound') })
      applyPlanId.value = 0
      await loadBindings()
    }
  } finally {
    saving.value = false
  }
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
async function savePlan() {
  if (!planEditorValid.value) return
  saving.value = true
  try {
    const msg = await HttpUtils.post<RelayPlan>('api/saveRelayPlan', {
      planId: planEditorId.value,
      name: planEditorName.value,
      entries: JSON.stringify(planEditorRows.value),
    })
    if (msg.success) {
      push.success({ title: i18n.global.t('success'), message: i18n.global.t('relay.planUpdated') })
      planEditorVisible.value = false
      await loadPlans()
    }
  } finally {
    saving.value = false
  }
}
async function removePlan() {
  if (!planEditorId.value || planEditorUses.value.length > 0) return
  saving.value = true
  try {
    const msg = await HttpUtils.post('api/deleteRelayPlan', { planId: planEditorId.value })
    if (msg.success) {
      push.success({ title: i18n.global.t('success'), message: i18n.global.t('relay.planDeleted') })
      planEditorVisible.value = false
      applyPlanId.value = 0
      await loadPlans()
    }
  } finally {
    saving.value = false
  }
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
