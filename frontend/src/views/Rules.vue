<template>
  <a-alert
    v-if="!sectionReady && errorMessage"
    type="error"
    show-icon
    :message="errorMessage"
    style="margin-bottom: 12px;"
  />
  <a-button
    v-if="!sectionReady"
    type="primary"
    :loading="loading"
    @click="loadRouteSection"
  >
    {{ $t('ui.dbAdmin.refresh') }}
  </a-button>
  <RuleVue
    v-if="sectionReady"
    v-model="ruleModal.visible"
    :visible="ruleModal.visible"
    :index="ruleModal.index"
    :data="ruleModal.data"
    :default-outbound="ruleModal.defaultOutbound"
    :rs-tags="rulesetTags"
    @close="closeRuleModal"
    @save="saveRuleModal"
  />
  <RulesetVue
    v-if="sectionReady"
    v-model="rulesetModal.visible"
    :visible="rulesetModal.visible"
    :index="rulesetModal.index"
    :data="rulesetModal.data"
    @close="closeRulesetModal"
    @save="saveRulesetModal"
  />
  <RuleImport
    v-if="sectionReady"
    v-model="importRulesModal.visible"
    :visible="importRulesModal.visible"
    :existing-rules-count="rules.length"
    :existing-rulesets-count="rulesets.length"
    :existing-ruleset-tags="rulesetTags"
    @save="saveImportRule"
    @close="closeImportRule"
  />
  <RulesetImport
    v-if="sectionReady"
    v-model="importRulesetsModal.visible"
    :visible="importRulesetsModal.visible"
    :rs-tags="rulesetTags"
    @save="saveImportRulesets"
    @close="closeImportRulesets"
  />
  <RulesetPreset
    v-if="sectionReady"
    v-model="presetRulesetsModal.visible"
    :visible="presetRulesetsModal.visible"
    :rs-tags="rulesetTags"
    @save="savePresetRulesets"
    @close="presetRulesetsModal.visible = false"
  />
  <div
    v-if="sectionReady"
    class="rules-toolbar"
  >
    <div
      class="rules-tabs"
      role="tablist"
    >
      <button
        type="button"
        role="tab"
        class="rules-tab"
        :class="{ active: activeTab === 'rules' }"
        :aria-selected="activeTab === 'rules'"
        @click="activeTab = 'rules'"
      >
        {{ $t('rule.rulesTab') }} ({{ ruleTotalCount }})
      </button>
      <button
        type="button"
        role="tab"
        class="rules-tab"
        :class="{ active: activeTab === 'rulesets' }"
        :aria-selected="activeTab === 'rulesets'"
        @click="activeTab = 'rulesets'"
      >
        {{ $t('rule.ruleset') }} ({{ rulesets.length }})
      </button>
    </div>
    <div class="rules-actions">
      <a-button
        type="primary"
        :loading="activeTab === 'rules' && newRuleLoading"
        @click="activeTab === 'rules' ? showRuleModal(-1) : showRulesetModal(-1)"
      >
        {{ activeTab === 'rules' ? $t('rule.add') : $t('ruleset.add') }}
      </a-button>
      <a-dropdown
        v-model:open="actionMenu"
        :trigger="['click']"
        placement="bottom"
      >
        <a-button
          :aria-label="$t('a11y.tools')"
          type="text"
          shape="circle"
        >
          <template #icon>
            <AppIcon
              name="tools"
              color="primary"
            />
          </template>
        </a-button>
        <template #overlay>
          <a-menu>
            <a-menu-item
              key="importRule"
              @click="showImportRule(); actionMenu = false"
            >
              <template #icon>
                <AppIcon name="routes" />
              </template>
              {{ $t('rule.import.rulesTitle') }}
            </a-menu-item>
            <a-menu-item
              key="importRulesets"
              @click="showImportRulesets(); actionMenu = false"
            >
              <template #icon>
                <AppIcon name="download-multiple" />
              </template>
              {{ $t('rule.import.title') }}
            </a-menu-item>
            <a-menu-item
              key="presetRulesets"
              @click="showPresetRulesets(); actionMenu = false"
            >
              <template #icon>
                <AppIcon name="star-box-multiple" />
              </template>
              {{ $t('ruleset.preset') }}
            </a-menu-item>
          </a-menu>
        </template>
      </a-dropdown>
      <a-button
        :type="settingsOpen ? 'primary' : 'default'"
        @click="settingsOpen = !settingsOpen"
      >
        <template #icon>
          <AppIcon name="setting" />
        </template>
        {{ $t('basic.routing.settings') }}
      </a-button>
      <a-button
        type="primary"
        :loading="loading"
        :disabled="stateChange || loading"
        @click="saveConfig"
      >
        {{ $t('actions.save') }}
      </a-button>
    </div>
  </div>
  <a-alert
    v-if="sectionReady && errorMessage"
    type="error"
    show-icon
    :message="errorMessage"
    style="margin-bottom: 12px;"
  />
  <a-alert
    v-if="sectionReady && saveNotice"
    :type="applyAlertType"
    show-icon
    :message="saveNotice"
    style="margin-bottom: 12px;"
  />

  <div
    v-if="sectionReady && settingsOpen"
    class="route-settings"
  >
    <a-form layout="vertical">
      <a-row :gutter="[12, 12]">
        <a-col
          :xs="24"
          :sm="12"
          :md="6"
          :lg="4"
        >
          <a-form-item
            :label="$t('basic.routing.defaultOut')"
            style="margin-bottom: 0;"
          >
            <ReferenceSelect
              v-model:value="route.final"
              kind="outbound"
              allow-clear
              style="width: 100%;"
              @change="(v: any) => { if (v === undefined) delete route.final }"
            />
          </a-form-item>
        </a-col>
        <a-col
          :xs="24"
          :sm="12"
          :md="6"
          :lg="4"
        >
          <!-- Which DNS server resolves the domains outbounds dial. sing-box
             guesses when several servers exist and none is named. -->
          <a-form-item
            :label="$t('basic.routing.defaultDns')"
            style="margin-bottom: 0;"
          >
            <ReferenceSelect
              v-model:value="defaultDnsTag"
              kind="dns"
              allow-clear
              style="width: 100%;"
            />
          </a-form-item>
        </a-col>
        <a-col
          :xs="24"
          :sm="12"
          :md="6"
          :lg="4"
        >
          <a-form-item
            :label="$t('basic.routing.defaultIf')"
            style="margin-bottom: 0;"
          >
            <a-input
              v-model:value="route.default_interface"
              allow-clear
              @change="(e: any) => { if (!e.target?.value) delete route.default_interface }"
            />
          </a-form-item>
        </a-col>
        <a-col
          :xs="24"
          :sm="12"
          :md="6"
          :lg="4"
        >
          <a-form-item
            :label="$t('basic.routing.defaultRm')"
            style="margin-bottom: 0;"
          >
            <a-input-number
              v-model:value="routeMark"
              :min="0"
              style="width: 100%;"
            />
          </a-form-item>
        </a-col>
        <a-col
          :xs="24"
          :sm="12"
          :md="6"
          :lg="4"
        >
          <!-- Which shared client downloads the rule-sets that name none. -->
          <a-form-item
            :label="$t('basic.httpClient.title')"
            style="margin-bottom: 0;"
          >
            <ReferenceSelect
              v-model:value="route.default_http_client"
              kind="httpClient"
              allow-clear
              style="width: 100%;"
              @change="(v: any) => { if (v === undefined) delete route.default_http_client }"
            />
          </a-form-item>
        </a-col>
        <a-col
          :xs="24"
          :sm="12"
          :md="6"
          :lg="4"
        >
          <a-form-item
            :label="$t('basic.routing.autoBind')"
            style="margin-bottom: 0;"
          >
            <div class="auto-bind-control">
              <a-switch v-model:checked="route.auto_detect_interface" />
            </div>
          </a-form-item>
        </a-col>
      </a-row>
    </a-form>
  </div>

  <div
    v-if="sectionReady"
    class="rules-search"
  >
    <a-input
      v-model:value="search"
      allow-clear
      :placeholder="activeTab === 'rules' ? $t('rule.managed.searchPlaceholder') : $t('ui.searchPlaceholder')"
      style="width: 280px; max-width: 100%;"
    >
      <template #prefix>
        <AppIcon name="magnify" />
      </template>
    </a-input>
    <span class="rules-search-count">
      {{ activeTab === 'rules' ? filteredRuleCount + ' / ' + ruleTotalCount : filteredRulesetRows.length + ' / ' + rulesetRows.length }}
    </span>
  </div>

  <div
    v-if="sectionReady"
    class="rules-content"
  >
    <template v-if="activeTab === 'rules'">
      <a-alert
        v-if="managedError"
        type="error"
        show-icon
        :message="managedError"
        style="margin-bottom: 8px;"
      />
      <a-table
        :columns="ruleHeaders"
        :data-source="displayedRuleRows"
        :pagination="rulePage"
        :loading="tableLoading || managedLoading"
        @change="onRuleTableChange"
        :scroll="{ x: 'max-content' }"
        :row-key="(record: RuleTableRow) => record.__key"
        :custom-row="ruleRowProps"
        size="small"
      >
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'index'">
            {{ record.__displayIndex + 1 }}
          </template>
          <template v-else-if="column.key === 'type'">
            {{ record.type !== undefined ? $t('rule.logical') + ' (' + record.mode + ')' : $t('rule.simple') }}
          </template>
          <template v-else-if="column.key === 'action'">
            {{ record.action }}
          </template>
          <template v-else-if="column.key === 'outbound'">
            {{ record.outbound ?? '-' }}
          </template>
          <template v-else-if="column.key === 'conditions'">
            <a-tooltip :title="conditionSummary(record)">
              <span class="condition-summary">{{ conditionSummary(record) }}</span>
            </a-tooltip>
          </template>
          <template v-else-if="column.key === 'invert'">
            {{ $t((record.invert ?? false) ? 'yes' : 'no') }}
          </template>
          <template v-else-if="column.key === 'actions'">
            <a-space size="small">
              <a-tooltip :title="$t('actions.edit')">
                <a-button
                  type="text"
                  shape="circle"
                  :aria-label="$t('actions.edit')"
                  @click="editRuleRow(record)"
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
                @confirm="removeRuleRow(record)"
              >
                <a-tooltip :title="$t('actions.del')">
                  <a-button
                    type="text"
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
              <a-tooltip :title="$t('actions.moveUp')">
                <a-button
                  type="text"
                  shape="circle"
                  :aria-label="$t('actions.moveUp')"
                  :disabled="!canMoveRuleRow(record, -1)"
                  @click="moveRuleRow(record, -1)"
                >
                  <template #icon>
                    <AppIcon name="arrow-up" />
                  </template>
                </a-button>
              </a-tooltip>
              <a-tooltip :title="$t('actions.moveDown')">
                <a-button
                  type="text"
                  shape="circle"
                  :aria-label="$t('actions.moveDown')"
                  :disabled="!canMoveRuleRow(record, 1)"
                  @click="moveRuleRow(record, 1)"
                >
                  <template #icon>
                    <AppIcon name="arrow-down" />
                  </template>
                </a-button>
              </a-tooltip>
            </a-space>
          </template>
        </template>
      </a-table>
    </template>
    <template v-else>
      <a-table
        v-if="rulesetRows.length"
        :columns="rulesetHeaders"
        :data-source="filteredRulesetRows"
        :pagination="rulesetPage"
        :loading="tableLoading"
        @change="onRulesetTableChange"
        :scroll="{ x: 'max-content' }"
        row-key="__key"
        size="small"
      >
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'type'">
            {{ $t('ruleset.' + record.type) }}
          </template>
          <template v-else-if="column.key === 'detour'">
            {{ record.http_client?.detour ?? '-' }}
          </template>
          <template v-else-if="column.key === 'interval'">
            {{ record.update_interval ?? '-' }}
          </template>
          <template v-else-if="column.key === 'actions'">
            <a-space size="small">
              <a-tooltip :title="$t('actions.edit')">
                <a-button
                  type="text"
                  shape="circle"
                  :aria-label="$t('actions.edit')"
                  @click="showRulesetModal(record.__index)"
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
                @confirm="delRuleset(record.__index)"
              >
                <a-tooltip :title="$t('actions.del')">
                  <a-button
                    type="text"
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
            </a-space>
          </template>
        </template>
      </a-table>
      <div
        v-else
        class="ruleset-empty"
      >
        <span>{{ $t('ruleset.empty') }}</span>
        <a-button
          type="link"
          size="small"
          @click="showRulesetModal(-1)"
        >
          {{ $t('ruleset.add') }}
        </a-button>
      </div>
    </template>
  </div>
</template>

<script lang="ts" setup>
import { basicsHidden } from '@/basics/useBasicsOptions'
import ReferenceSelect from '@/rules/ReferenceSelect.vue'
import { firstRuleOutbound, useRuleLookup } from '@/rules/lookups'
import { getManagedRouteRules, type ManagedRouteRuleRow } from '@/rules/managed'
import { isPlainObject } from '@/clients/basicsSection'
import { push } from 'notivue'
import { computed, reactive, ref, watch, onBeforeMount, onBeforeUnmount, onMounted, nextTick } from 'vue'
import { useRoute } from 'vue-router'
import RuleVue from '@/layouts/modals/Rule.vue'
import RulesetVue from '@/layouts/modals/Ruleset.vue'
import RulesetImport from '@/layouts/modals/RulesetImport.vue'
import { useListLoading } from '@/composables/useListLoading'
import RulesetPreset from '@/layouts/modals/RulesetPreset.vue'
import RuleImport from '@/layouts/modals/RuleImport.vue'
import { logicalRule, rule, ruleset } from '@/types/rules'
import { FindDiff } from '@/plugins/utils'
import { summarizeRule } from '@/utils/ruleSummary'
import { i18n } from '@/locales'
import {
  cloneConfigSectionValue,
  configSectionApplyAlertType,
  configSectionApplyNotice,
  getConfigSection,
  saveConfigSection,
  type ConfigSectionApply,
} from '@/clients/configSections'

// A routing rule as this page moves it around. The rule modal fills in a whole
// one, but an imported or preset rule carries only the keys it sets, and a
// logical rule carries its own, so nothing here is required.
type RuleEntry = Partial<rule & logicalRule>

// The route block as this page edits it: every field is optional, because the
// template clears them one at a time, and the rules and rule-sets are the
// shapes the modals produce rather than the narrower ones the generated config
// declares.
interface RouteBlock {
  rules?: RuleEntry[]
  rule_set?: ruleset[]
  final?: string
  default_domain_resolver?: string | Record<string, unknown>
  default_interface?: string
  default_http_client?: string
  default_mark?: number
  auto_detect_interface?: boolean
}

// What the rule-import modal hands back: the route block it parsed out of a
// pasted config.
interface ImportedRouteBlock {
  rules?: RuleEntry[]
  rule_set?: ruleset[]
  final?: string
}

const emptyRoute = (): RouteBlock => ({ rules: [], rule_set: [] })
const normalizeRoute = (value: unknown): RouteBlock => {
  const base = cloneConfigSectionValue<RouteBlock>(value, emptyRoute())
  if (!Array.isArray(base.rules)) base.rules = []
  if (!Array.isArray(base.rule_set)) base.rule_set = []
  return base
}

// Keep the versioned route draft separate from the bootstrap and option reads.
const routeDraft = ref<RouteBlock>(emptyRoute())
const savedRoute = ref<RouteBlock>(emptyRoute())
const routeVersion = ref('')
const sectionReady = computed(() => routeVersion.value !== '')
const loading = ref(false)
const errorMessage = ref('')
const saveNotice = ref('')
const applyResult = ref<ConfigSectionApply | undefined>(undefined)
const applyAlertType = computed(() => configSectionApplyAlertType(applyResult.value))
const actionMenu = ref(false)
const activeTab = ref<'rules' | 'rulesets'>('rules')
const settingsOpen = ref(false)
let loadSeq = 0
let alive = true

const validRouteRead = (value: unknown) => value === null || isPlainObject(value)

const loadRouteSection = async () => {
  if (loading.value || !alive || basicsHidden()) return
  const seq = ++loadSeq
  loading.value = true
  errorMessage.value = ''
  try {
    const msg = await getConfigSection<unknown>('route')
    if (!alive || basicsHidden() || seq !== loadSeq) return
    const version = typeof msg.obj?.version === 'string' ? msg.obj.version.trim() : ''
    if (!msg.success || !msg.obj || !version || !validRouteRead(msg.obj.value)) {
      errorMessage.value = msg.msg || i18n.global.t('failed')
      push.error({ title: i18n.global.t('failed'), message: errorMessage.value })
      return
    }
    const loaded = normalizeRoute(msg.obj.value)
    routeDraft.value = cloneConfigSectionValue(loaded, emptyRoute())
    savedRoute.value = cloneConfigSectionValue(loaded, emptyRoute())
    routeVersion.value = version
    managedEdits.value = {}
    managedRemoved.value = {}
    saveNotice.value = ''
    applyResult.value = undefined
  } finally {
    if (seq === loadSeq) loading.value = false
  }
}

const onVisibility = () => {
  if (sectionReady.value) return
  if (basicsHidden()) {
    loadSeq++
    loading.value = false
  } else {
    void loadRouteSection()
  }
}

onBeforeMount(() => {
  document.addEventListener('visibilitychange', onVisibility)
  void loadRouteSection()
})
onBeforeUnmount(() => {
  alive = false
  if (managedSearchTimer) clearTimeout(managedSearchTimer)
  document.removeEventListener('visibilitychange', onVisibility)
})

const route = computed((): RouteBlock => routeDraft.value)
const defaultDnsTag = computed({
  get() {
    const resolver = route.value.default_domain_resolver
    return typeof resolver === 'string' ? resolver : typeof resolver?.server === 'string' ? resolver.server : undefined
  },
  set(tag: string | undefined) {
    const resolver = route.value.default_domain_resolver
    if (!tag) delete route.value.default_domain_resolver
    else route.value.default_domain_resolver = resolver && typeof resolver === 'object' ? { ...resolver, server: tag } : tag
  },
})

const routeMark = computed({
  get() { return route.value.default_mark ?? 0 },
  set(v: number | null) {
    if (!sectionReady.value) return
    if (v && v > 0) route.value.default_mark = v
    else delete route.value.default_mark
  }
})

// Managed rows that have been edited or removed in this draft. Edits stay in
// their binding slot until save; removing/moving a row takes the binding out of
// the generated set in the same save transaction.
const managedEdits = ref<Record<number, RuleEntry>>({})
const managedRemoved = ref<Record<number, boolean>>({})
const managedDirty = computed(() =>
  Object.keys(managedEdits.value).length > 0 || Object.keys(managedRemoved.value).length > 0,
)
const stateChange = computed(() => FindDiff.deepCompare(routeDraft.value, savedRoute.value) || managedDirty.value)

const buildRequestedRoute = (): RouteBlock => {
  const draft = cloneConfigSectionValue(routeDraft.value, emptyRoute())
  const editEntries = Object.entries(managedEdits.value)
  if (editEntries.length > 0) {
    const order = new Map(managedRules.value.map((row, index) => [row.clientId, index]))
    editEntries.sort((a, b) => (order.get(Number(a[0])) ?? Number.MAX_SAFE_INTEGER) - (order.get(Number(b[0])) ?? Number.MAX_SAFE_INTEGER))
    const editedRules = editEntries.map(([, rule]) => JSON.parse(JSON.stringify(rule)) as RuleEntry)
    let insertAt = 0
    while (insertAt < draft.rules!.length) {
      const action = String(draft.rules![insertAt].action ?? '')
      if (action === 'sniff' || action === 'hijack-dns') {
        insertAt++
        continue
      }
      break
    }
    draft.rules!.splice(insertAt, 0, ...editedRules)
  }
  return draft
}

const pendingRemovedBindingIds = (): number[] => {
  const ids = new Set<number>()
  Object.keys(managedEdits.value).forEach(key => ids.add(Number(key)))
  Object.keys(managedRemoved.value).forEach(key => { if (managedRemoved.value[Number(key)]) ids.add(Number(key)) })
  return [...ids]
}

const saveConfig = async () => {
  if (loading.value || !sectionReady.value || !alive || basicsHidden()) return
  loading.value = true
  errorMessage.value = ''
  saveNotice.value = ''
  applyResult.value = undefined
  const draftBeforeSave = cloneConfigSectionValue(routeDraft.value, emptyRoute())
  const requestedDraft = buildRequestedRoute()
  const editsBeforeSave = JSON.stringify(managedEdits.value)
  const removedBeforeSave = JSON.stringify(managedRemoved.value)
  const removedBindingClientIds = pendingRemovedBindingIds()
  try {
    const msg = await saveConfigSection('route', requestedDraft, routeVersion.value, removedBindingClientIds)
    if (!alive) return
    const version = typeof msg.obj?.version === 'string' ? msg.obj.version.trim() : ''
    if (!msg.success || !msg.obj || !version || !validRouteRead(msg.obj.value)) {
      errorMessage.value = msg.msg || i18n.global.t('failed')
      push.error({ title: i18n.global.t('failed'), message: errorMessage.value })
      return
    }
    const saved = normalizeRoute(msg.obj.value)
    const editedDuringSave = !FindDiff.deepCompare(routeDraft.value, draftBeforeSave)
      || JSON.stringify(managedEdits.value) !== editsBeforeSave
      || JSON.stringify(managedRemoved.value) !== removedBeforeSave
    savedRoute.value = cloneConfigSectionValue(saved, emptyRoute())
    if (!editedDuringSave) {
      routeDraft.value = cloneConfigSectionValue(saved, emptyRoute())
      managedEdits.value = {}
      managedRemoved.value = {}
    }
    routeVersion.value = version
    applyResult.value = msg.obj.apply
    saveNotice.value = configSectionApplyNotice(msg.obj.apply, (key: string) => i18n.global.t(key))
    push.success({ title: i18n.global.t('success'), message: saveNotice.value })
    refreshManagedRules()
  } finally {
    loading.value = false
  }
}

const rules = computed((): RuleEntry[] => {
  const data = route.value
  if (!data) return []
  if (!('rules' in data) || !Array.isArray(data.rules)) data.rules = []
  return data.rules
})

const rulesets = computed((): ruleset[] => {
  const data = route.value
  if (!data) return []
  if (!('rule_set' in data) || !Array.isArray(data.rule_set)) data.rule_set = []
  return data.rule_set
})

type RulesetRow = ruleset & { __index: number, __key: string | number }
type RuleRow = RuleEntry & { __index: number, __key: number, __displayIndex?: number }
type ManagedRuleDisplayRow = RuleEntry & {
  __managed: true
  __key: string
  __index: number
  __displayIndex: number
  __clientId: number
  __clientName: string
  __outboundId: number
  __bindingTag: string
}
type RuleTableRow = RuleRow | ManagedRuleDisplayRow

const rulesetRows = computed((): RulesetRow[] => rulesets.value.map((item, index) => ({
  ...item,
  __index: index,
  __key: item.tag ?? index,
})))

const ruleRows = computed((): RuleRow[] => rules.value.map((item, index) => ({
  ...item,
  __index: index,
  __key: index,
})))

const tableLoading = useListLoading(() => ruleRows.value)
const search = ref('')

// Managed rules come from client_egress_bindings and are shown in the shared
// route table. Unedited bindings keep their generated runtime route; editing,
// moving or deleting a row turns that binding into an explicit stored rule (or
// removes the route) in the same save transaction.
const managedRules = ref<ManagedRouteRuleRow[]>([])
const managedTotal = ref(0)
const managedAllTotal = ref(0)
const managedLoading = ref(false)
const managedError = ref('')
const managedSliceStart = ref(0)
let managedSeq = 0
let managedSearchTimer: ReturnType<typeof setTimeout> | undefined

interface ManagedPageCacheEntry {
  items: ManagedRouteRuleRow[]
  total: number
}
const managedCache = new Map<string, ManagedPageCacheEntry>()

const rulePage = reactive({
  current: 1,
  pageSize: 10,
  showSizeChanger: true,
  pageSizeOptions: ['10', '20', '50'],
  total: 0,
})
const managedPage = rulePage
const managedSearch = computed({
  get: () => search.value,
  set: (value: string) => { search.value = value },
})

const manualFilteredRows = computed((): RuleRow[] => {
  const q = search.value.trim().toLowerCase()
  if (!q) return ruleRows.value
  return ruleRows.value.filter(r => JSON.stringify(r).toLowerCase().includes(q))
})

const managedInsertAt = computed(() => {
  let insertAt = 0
  while (insertAt < manualFilteredRows.value.length) {
    const action = String(manualFilteredRows.value[insertAt].action ?? '')
    if (action === 'sniff' || action === 'hijack-dns') {
      insertAt++
      continue
    }
    break
  }
  return insertAt
})

const removedBindingCount = computed(() => Object.keys(managedRemoved.value).filter(key => managedRemoved.value[Number(key)]).length)
const effectiveManagedTotal = computed(() => Math.max(0, managedTotal.value - removedBindingCount.value))
const effectiveManagedAllTotal = computed(() => Math.max(0, managedAllTotal.value - removedBindingCount.value))
const visibleManagedRules = computed(() => managedRules.value.filter(row => !managedRemoved.value[row.clientId]))

const managedRuleEntry = (row: ManagedRouteRuleRow): RuleEntry =>
  managedEdits.value[row.clientId] ?? { auth_user: [row.clientName], action: 'route', outbound: row.outboundTag }

const ruleTotalCount = computed(() => rules.value.length + effectiveManagedAllTotal.value)
const filteredRuleCount = computed(() => manualFilteredRows.value.length + effectiveManagedTotal.value)

const displayedRuleRows = computed((): RuleTableRow[] => {
  const pageSize = rulePage.pageSize
  const start = Math.max(0, rulePage.current - 1) * pageSize
  const end = start + pageSize
  const manual = manualFilteredRows.value
  const insertAt = managedInsertAt.value
  const totalManaged = effectiveManagedTotal.value
  const managed = visibleManagedRules.value
  const managedOffset = managedSliceStart.value
  const rows: RuleTableRow[] = []
  for (let pos = start; pos < end; pos++) {
    if (pos < insertAt) {
      const source = manual[pos]
      if (source) rows.push({ ...source, __displayIndex: pos })
      continue
    }
    if (pos < insertAt + totalManaged) {
      const row = managed[pos - insertAt - managedOffset]
      if (!row) continue
      const rule = managedRuleEntry(row)
      rows.push({
        ...rule,
        __managed: true,
        __key: `managed-${row.clientId}`,
        __index: -1,
        __displayIndex: pos,
        __clientId: row.clientId,
        __clientName: row.clientName,
        __outboundId: row.outboundId,
        __bindingTag: row.outboundTag,
      })
      continue
    }
    const source = manual[pos - totalManaged]
    if (source) rows.push({ ...source, __displayIndex: pos })
  }
  return rows
})
const filteredRuleRows = displayedRuleRows

const loadManagedRules = async () => {
  if (!alive || basicsHidden() || !sectionReady.value) return
  const seq = ++managedSeq
  managedLoading.value = true
  managedError.value = ''
  const q = search.value.trim()
  const tablePageSize = Math.max(1, rulePage.pageSize)
  const serverPageSize = Math.min(100, tablePageSize)
  const cachePrefix = `${q}\u0000${serverPageSize}\u0000`
  const fetchServerPage = async (pageNo: number): Promise<ManagedPageCacheEntry | null> => {
    const key = `${cachePrefix}${pageNo}`
    const cached = managedCache.get(key)
    if (cached) return cached
    const msg = await getManagedRouteRules({ q, page: pageNo, pageSize: serverPageSize })
    if (!alive || basicsHidden() || seq !== managedSeq) return null
    if (!msg.success || !msg.obj || !Array.isArray(msg.obj.items)) {
      managedError.value = msg.msg || i18n.global.t('failed')
      return null
    }
    const entry: ManagedPageCacheEntry = {
      items: msg.obj.items,
      total: typeof msg.obj.total === 'number' ? msg.obj.total : msg.obj.items.length,
    }
    managedCache.set(key, entry)
    if (!q) managedAllTotal.value = entry.total
    return entry
  }
  try {
    const first = await fetchServerPage(1)
    if (seq !== managedSeq) return
    if (!first) {
      managedRules.value = []
      managedTotal.value = 0
      managedSliceStart.value = 0
      rulePage.total = manualFilteredRows.value.length
      return
    }
    const total = first.total
    managedTotal.value = total
    const combinedTotal = manualFilteredRows.value.length + total
    rulePage.total = combinedTotal
    const maxPage = Math.max(1, Math.ceil(combinedTotal / tablePageSize))
    if (rulePage.current > maxPage) {
      rulePage.current = maxPage
      void loadManagedRules()
      return
    }
    const start = (rulePage.current - 1) * tablePageSize
    const end = start + tablePageSize
    const insertAt = managedInsertAt.value
    const sliceStart = Math.max(0, start - insertAt)
    const sliceEnd = Math.min(total, Math.max(sliceStart, end - insertAt))
    managedSliceStart.value = sliceStart
    if (sliceEnd <= sliceStart) {
      managedRules.value = []
      return
    }
    const firstServerPage = Math.floor(sliceStart / serverPageSize) + 1
    const lastServerPage = Math.floor((sliceEnd - 1) / serverPageSize) + 1
    for (let pageNo = firstServerPage; pageNo <= lastServerPage; pageNo++) {
      if (pageNo === 1 && first) continue
      const fetched = await fetchServerPage(pageNo)
      if (seq !== managedSeq) return
      if (!fetched) {
        managedRules.value = []
        return
      }
    }
    const slice: ManagedRouteRuleRow[] = []
    for (let pageNo = firstServerPage; pageNo <= lastServerPage; pageNo++) {
      const entry = managedCache.get(`${cachePrefix}${pageNo}`)
      if (!entry) continue
      for (let i = 0; i < entry.items.length; i++) {
        const index = (pageNo - 1) * serverPageSize + i
        if (index >= sliceStart && index < sliceEnd) slice.push(entry.items[i])
      }
    }
    managedRules.value = slice
  } finally {
    if (seq === managedSeq) managedLoading.value = false
  }
}

const refreshManagedRules = () => {
  if (!alive || basicsHidden()) return
  managedCache.clear()
  void loadManagedRules()
}

const onRuleTableChange = (p: { current?: number, pageSize?: number }) => {
  const nextPageSize = p.pageSize ?? rulePage.pageSize
  if (nextPageSize !== rulePage.pageSize) {
    rulePage.pageSize = nextPageSize
    rulePage.current = 1
    managedCache.clear()
  } else {
    rulePage.current = p.current ?? 1
  }
  void loadManagedRules()
}
const onManagedTableChange = onRuleTableChange

watch(search, () => {
  if (managedSearchTimer) clearTimeout(managedSearchTimer)
  managedSeq++
  managedLoading.value = false
  managedCache.clear()
  managedError.value = ''
  managedTotal.value = 0
  managedRules.value = []
  managedSliceStart.value = 0
  rulePage.total = manualFilteredRows.value.length
  managedSearchTimer = setTimeout(() => {
    managedSearchTimer = undefined
    rulePage.current = 1
    void loadManagedRules()
  }, 250)
})

watch(sectionReady, (ready) => {
  if (ready) void loadManagedRules()
})

const filteredRulesetRows = computed(() => {
  const q = search.value.trim().toLowerCase()
  if (!q) return rulesetRows.value
  return rulesetRows.value.filter(r => JSON.stringify(r).toLowerCase().includes(q))
})

const rulesetPage = reactive({
  current: 1,
  pageSize: 10,
  showSizeChanger: true,
  pageSizeOptions: ['10', '20', '50'],
})

// Deep link from the client "outbound decision" dialog: open the matching
// rule page and highlight the rule by its position in the config.
const routerRoute = useRoute()

onMounted(async () => {
  const raw = routerRoute.query.rule
  const value = Array.isArray(raw) ? raw[0] : raw
  if (value === undefined || value === null || value === '') return
  const index = Number(value)
  if (!Number.isInteger(index) || index < 0) return
  activeTab.value = 'rules'
  rulePage.current = Math.floor(index / rulePage.pageSize) + 1
  await nextTick()
  const row = document.querySelector(`[data-rule-index="${index}"]`) as HTMLElement | null
  if (!row) return
  row.scrollIntoView({ block: 'center' })
  row.style.background = 'rgba(22, 119, 255, 0.12)'
  window.setTimeout(() => { row.style.background = '' }, 2500)
})

const onRulesetTableChange = (p: { current?: number, pageSize?: number }) => {
  rulesetPage.current = p.current ?? 1
  rulesetPage.pageSize = p.pageSize ?? rulesetPage.pageSize
}

watch([search, activeTab], () => {
  rulePage.current = 1
  rulesetPage.current = 1
})

const conditionSummary = (record: RuleTableRow): string =>
  summarizeRule(record as Record<string, unknown>, (key: string) => i18n.global.t(key))

const rulesetHeaders = computed(() => [
  { title: i18n.global.t('objects.tag'), dataIndex: 'tag', key: 'tag' },
  { title: i18n.global.t('type'), key: 'type' },
  { title: i18n.global.t('ruleset.format'), dataIndex: 'format', key: 'format' },
  { title: i18n.global.t('objects.outbound'), key: 'detour' },
  { title: i18n.global.t('ruleset.interval'), key: 'interval' },
  { title: i18n.global.t('actions.operations'), key: 'actions' },
])

const ruleHeaders = computed(() => [
  { title: '#', key: 'index', width: 60 },
  { title: i18n.global.t('type'), key: 'type' },
  { title: i18n.global.t('admin.action'), key: 'action' },
  { title: i18n.global.t('objects.outbound'), key: 'outbound' },
  { title: i18n.global.t('rule.matchConditions'), key: 'conditions', width: 320 },
  { title: i18n.global.t('rule.invert'), key: 'invert' },
  { title: i18n.global.t('actions.operations'), key: 'actions' },
])

const rulesetTags = computed((): string[] => rulesets.value.map(rs => rs.tag))

const ruleModal = ref({ visible: false, index: -1, data: '', defaultOutbound: 'direct' })
const managedEditClientId = ref<number | null>(null)
const ruleLookup = useRuleLookup(() => sectionReady.value && activeTab.value === 'rules')
const newRuleLoading = ruleLookup.lookupLoading
const showRuleModal = (index: number) => {
  if (!sectionReady.value) return
  managedEditClientId.value = null
  const open = (defaultOutbound: string) => {
    ruleModal.value = { visible: true, index, data: index === -1 ? '' : JSON.stringify(rules.value[index]), defaultOutbound }
  }
  if (index === -1) {
    void ruleLookup.runLookup(firstRuleOutbound, tag => open(tag || 'direct'))
  } else {
    ruleLookup.cancelLookup()
    open('direct')
  }
}
const showManagedRuleModal = (record: ManagedRuleDisplayRow) => {
  if (!sectionReady.value) return
  ruleLookup.cancelLookup()
  const row: ManagedRouteRuleRow = {
    clientId: record.__clientId,
    clientName: record.__clientName,
    outboundId: record.__outboundId,
    outboundTag: record.__bindingTag,
    binding: true,
  }
  managedEditClientId.value = record.__clientId
  ruleModal.value = {
    visible: true,
    index: record.__displayIndex,
    data: JSON.stringify(managedRuleEntry(row)),
    defaultOutbound: 'direct',
  }
}
const closeRuleModal = () => {
  ruleModal.value.visible = false
  managedEditClientId.value = null
}
const saveRuleModal = (data:RuleEntry) => {
  if (!sectionReady.value) return
  if (managedEditClientId.value !== null) {
    managedEdits.value = { ...managedEdits.value, [managedEditClientId.value]: data }
    managedEditClientId.value = null
    ruleModal.value.visible = false
    return
  }
  if (ruleModal.value.index == -1) rules.value.push(data)
  else rules.value[ruleModal.value.index] = data
  ruleModal.value.visible = false
}
const delRule = (index: number) => {
  if (!sectionReady.value) return
  rules.value.splice(index, 1)
}
const delManagedRule = (clientId: number) => {
  if (!sectionReady.value) return
  const nextEdits = { ...managedEdits.value }
  delete nextEdits[clientId]
  managedEdits.value = nextEdits
  managedRemoved.value = { ...managedRemoved.value, [clientId]: true }
}
const editRuleRow = (record: RuleTableRow) => {
  if ('__managed' in record && record.__managed) showManagedRuleModal(record)
  else showRuleModal((record as RuleRow).__index)
}
const removeRuleRow = (record: RuleTableRow) => {
  if ('__managed' in record && record.__managed) delManagedRule(record.__clientId)
  else delRule((record as RuleRow).__index)
}

const rulesetModal = ref({ visible: false, index: -1, data: "" })
const showRulesetModal = (index: number) => {
  if (!sectionReady.value) return
  ruleLookup.cancelLookup()
  rulesetModal.value.index = index
  rulesetModal.value.data = index == -1 ? '' : JSON.stringify(rulesets.value[index])
  rulesetModal.value.visible = true
}
const closeRulesetModal = () => { rulesetModal.value.visible = false }
const saveRulesetModal = (data:ruleset) => {
  if (!sectionReady.value) return
  if (rulesetModal.value.index == -1) rulesets.value.push(data)
  else rulesets.value[rulesetModal.value.index] = data
  rulesetModal.value.visible = false
}
const delRuleset = (index: number) => {
  if (!sectionReady.value) return
  rulesets.value.splice(index, 1)
}

// Dragging is mouse-only: HTML5 drag and drop never starts from a touch in
// most mobile browsers, so the buttons are the way to reorder there (#1283).
const moveRule = (index: number, delta: number) => {
  if (!sectionReady.value) return
  const target = index + delta
  if (target < 0 || target >= rules.value.length) return
  const [item] = rules.value.splice(index, 1)
  rules.value.splice(target, 0, item)
}

const moveManagedRule = (record: ManagedRuleDisplayRow, delta: number) => {
  if (!sectionReady.value) return
  const rows = displayedRuleRows.value
  const currentPos = rows.findIndex(row => row.__key === record.__key)
  const neighbor = currentPos >= 0 ? rows[currentPos + delta] : undefined
  if (!neighbor) return
  const row: ManagedRouteRuleRow = {
    clientId: record.__clientId,
    clientName: record.__clientName,
    outboundId: record.__outboundId,
    outboundTag: record.__bindingTag,
    binding: true,
  }
  const rule = JSON.parse(JSON.stringify(managedRuleEntry(row))) as RuleEntry
  let target = managedInsertAt.value
  if (!('__managed' in neighbor && neighbor.__managed)) {
    const manual = neighbor as RuleRow
    target = delta < 0 ? manual.__index : manual.__index + 1
  }
  target = Math.max(0, Math.min(target, rules.value.length))
  const nextEdits = { ...managedEdits.value }
  delete nextEdits[record.__clientId]
  managedEdits.value = nextEdits
  rules.value.splice(target, 0, rule)
  managedRemoved.value = { ...managedRemoved.value, [record.__clientId]: true }
}

const canMoveRuleRow = (record: RuleTableRow, delta: number): boolean => {
  if ('__managed' in record && record.__managed) {
    const rows = displayedRuleRows.value
    const index = rows.findIndex(row => row.__key === record.__key)
    return index >= 0 && index + delta >= 0 && index + delta < rows.length
  }
  const manual = record as RuleRow
  const target = manual.__index + delta
  return target >= 0 && target < rules.value.length
}

const moveRuleRow = (record: RuleTableRow, delta: number) => {
  if ('__managed' in record && record.__managed) moveManagedRule(record, delta)
  else moveRule((record as RuleRow).__index, delta)
}

const draggedItemIndex = ref<number | null>(null)
const onDragStart = (index: number) => { draggedItemIndex.value = index }
const onDrop = (index: number) => {
  if (!sectionReady.value) return
  if (draggedItemIndex.value !== null) {
    const draggedItem = rules.value[draggedItemIndex.value]
    rules.value.splice(draggedItemIndex.value, 1)
    rules.value.splice(index, 0, draggedItem)
    draggedItemIndex.value = null
  }
}

function ruleRowProps(record: RuleTableRow) {
  if ('__managed' in record && record.__managed) {
    return {
      'data-managed-row': record.__key,
      class: 'managed-rule-row',
    }
  }
  const manual = record as RuleRow
  return {
    'data-rule-index': String(manual.__index),
    draggable: true,
    onDragstart: () => onDragStart(manual.__index),
    onDragover: (event: DragEvent) => event.preventDefault(),
    onDrop: () => onDrop(manual.__index),
    style: { cursor: 'move' },
  }
}

const importRulesModal = ref({ visible: false })

function showImportRule() {
  if (!sectionReady.value) return
  ruleLookup.cancelLookup()
  importRulesModal.value.visible = true
}

function closeImportRule() {
  importRulesModal.value.visible = false
}

function saveImportRule(block: ImportedRouteBlock, mode: 'merge' | 'replace', applyFinal: boolean) {
  if (!sectionReady.value) return
  if (mode === 'replace') {
    route.value.rules = block.rules ?? []
    route.value.rule_set = block.rule_set ?? []
  } else {
    const existingTags = new Set(rulesetTags.value)
    if (block.rules) rules.value.push(...block.rules)
    if (block.rule_set) {
      for (const rs of block.rule_set) {
        if (!existingTags.has(rs.tag)) rulesets.value.push(rs)
      }
    }
  }
  if (applyFinal && block.final) route.value.final = block.final
  importRulesModal.value.visible = false
}

const importRulesetsModal = ref({ visible: false })

function showImportRulesets() {
  if (!sectionReady.value) return
  ruleLookup.cancelLookup()
  importRulesetsModal.value.visible = true
}

function closeImportRulesets() {
  importRulesetsModal.value.visible = false
}

function saveImportRulesets(items: ruleset[]) {
  if (!sectionReady.value) return
  rulesets.value.push(...items)
  importRulesetsModal.value.visible = false
}

const presetRulesetsModal = ref({ visible: false })

function showPresetRulesets() {
  ruleLookup.cancelLookup()
  presetRulesetsModal.value.visible = true
}

function savePresetRulesets(items: ruleset[], rule: RuleEntry | null) {
  if (!sectionReady.value) return
  rulesets.value.push(...items)
  if (rule) rules.value.push(rule)
  presetRulesetsModal.value.visible = false
}
</script>


<style scoped>
.rules-search {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 12px;
  margin-bottom: 12px;
}
.rules-search-count {
  color: rgba(0, 0, 0, 0.45);
  font-size: 12px;
}

.rules-toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  margin-bottom: 8px;
}

.rules-tabs {
  display: flex;
  align-items: center;
  gap: 4px;
  min-width: 0;
}

.rules-tab {
  border: 0;
  background: transparent;
  color: inherit;
  font: inherit;
  padding: 6px 10px;
  border-radius: 6px;
  cursor: pointer;
  white-space: nowrap;
}

.rules-tab:hover {
  background: rgba(128, 128, 128, 0.1);
}

.rules-tab.active {
  color: #1677ff;
  background: rgba(22, 119, 255, 0.1);
  font-weight: 600;
}

.rules-actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  margin-left: auto;
}

.route-settings {
  border-top: 1px solid rgba(128, 128, 128, 0.16);
  padding: 10px 0 2px;
  margin-bottom: 8px;
}

.route-settings .ant-form-item {
  margin-bottom: 0;
}

.auto-bind-control {
  display: flex;
  align-items: center;
  min-height: 32px;
}

.rules-content {
  min-width: 0;
}

.ruleset-empty {
  display: flex;
  align-items: center;
  gap: 4px;
  padding: 8px 12px;
  border: 1px solid rgba(128, 128, 128, 0.16);
  border-radius: 6px;
  font-size: 13px;
  opacity: 0.65;
}

.ruleset-empty .ant-btn {
  height: auto;
  padding: 0;
}

@media (max-width: 575px) {
  .rules-toolbar {
    align-items: flex-start;
  }

  .rules-actions {
    width: 100%;
    margin-left: 0;
  }

  .rules-tab {
    padding: 6px 8px;
  }
}
.condition-summary {
  display: inline-block;
  max-width: 320px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  vertical-align: middle;
}
</style>
