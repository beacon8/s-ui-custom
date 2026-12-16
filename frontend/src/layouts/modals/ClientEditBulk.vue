<template>
  <a-modal
    :open="visible"
    :width="800"
    :title="$t('actions.editbulk')"
    @cancel="closeModal"
  >
    <a-card
      size="small"
      :title="$t('actions.action')"
      style="margin-bottom: 16px;"
    >
      <a-form layout="vertical">
        <a-row
          :gutter="[12, 12]"
          style="margin-bottom: 12px;"
        >
          <a-col
            :xs="24"
            :sm="12"
            :md="8"
          >
            <a-form-item
              :label="$t('actions.action')"
              style="margin-bottom: 0;"
            >
              <a-select
                v-model:value="actionMode"
                :options="actionModes"
                :field-names="{ label: 'title', value: 'value' }"
                style="width: 100%"
                @change="onActionChange"
              />
            </a-form-item>
          </a-col>
        </a-row>
        <ClientRebind
          v-if="actionMode === 'rebind_outbounds'"
          :model-value="rebindText"
          :parse-error="rebindParseMessage"
          :target-error="rebindTargetMessage"
          :precheck="rebindPrecheck"
          :error="rebindError"
          :apply-state="rebindApplyState"
          :loading="rebindLoading"
          :done="done"
          @update:model-value="onRebindTextInput"
        />
        <a-row
          v-if="actionMode === 'change_limits' || actionMode === 'renew'"
          :gutter="[12, 12]"
          align="middle"
        >
          <a-col
            :xs="24"
            :sm="12"
            :md="8"
          >
            <a-form-item
              :label="$t('bulk.addDays')"
              style="margin-bottom: 0;"
            >
              <a-input-number
                v-model:value="editData.addDays"
                :addon-after="$t('date.d')"
                style="width: 100%"
              />
            </a-form-item>
          </a-col>
          <a-col
            :xs="24"
            :sm="12"
            :md="8"
          >
            <a-form-item
              :label="$t('bulk.addVolume')"
              style="margin-bottom: 0;"
            >
              <a-input-number
                v-model:value="editData.addVolume"
                :addon-after="$t('stats.GB')"
                style="width: 100%"
              />
            </a-form-item>
          </a-col>
          <a-col
            v-if="actionMode === 'change_limits'"
            :xs="24"
            :sm="12"
            :md="8"
          >
            <a-form-item
              :label="$t('bulk.enableState')"
              style="margin-bottom: 0;"
            >
              <a-select
                v-model:value="editData.enableMode"
                :options="enableModes"
                :field-names="{ label: 'title', value: 'value' }"
                style="width: 100%"
              />
            </a-form-item>
          </a-col>
        </a-row>

        <template v-if="actionMode === 'change_limits'">
          <a-row
            :gutter="[12, 12]"
            style="margin-top: 12px;"
          >
            <a-col
              :xs="24"
              :sm="12"
            >
              <a-form-item
                :label="$t('client.maxConns')"
                style="margin-bottom: 0;"
              >
                <a-input-number
                  v-model:value="editData.maxConns"
                  :min="0"
                  :precision="0"
                  placeholder="—"
                  style="width: 100%"
                />
              </a-form-item>
            </a-col>
            <a-col
              :xs="24"
              :sm="12"
            >
              <a-form-item
                :label="$t('client.ipLimit')"
                style="margin-bottom: 0;"
              >
                <a-input-number
                  v-model:value="editData.ipLimit"
                  :min="0"
                  :precision="0"
                  placeholder="—"
                  style="width: 100%"
                />
              </a-form-item>
            </a-col>
          </a-row>
          <a-row
            :gutter="[12, 12]"
            style="margin-top: 12px;"
          >
            <a-col
              :xs="24"
              :sm="12"
            >
              <a-form-item
                :label="$t('client.upRate')"
                style="margin-bottom: 0;"
              >
                <a-input-number
                  v-model:value="editData.upMbps"
                  :min="0"
                  :max="17179"
                  :step="1"
                  :precision="0"
                  addon-after="Mbps"
                  placeholder="—"
                  style="width: 100%"
                />
              </a-form-item>
            </a-col>
            <a-col
              :xs="24"
              :sm="12"
            >
              <a-form-item
                :label="$t('client.downRate')"
                style="margin-bottom: 0;"
              >
                <a-input-number
                  v-model:value="editData.downMbps"
                  :min="0"
                  :max="17179"
                  :step="1"
                  :precision="0"
                  addon-after="Mbps"
                  placeholder="—"
                  style="width: 100%"
                />
              </a-form-item>
            </a-col>
          </a-row>
          <div class="bulk-limits-hint">
            {{ $t('bulk.limitsHint') }}
          </div>

          <!-- 动态下载限速：保持 / 启用并统一设置 / 关闭 -->
          <div class="bulk-dynamic">
            <a-form-item
              :label="$t('client.dynamicDown')"
              style="margin-bottom: 0;"
            >
              <a-select
                v-model:value="editData.dynamicMode"
                :options="dynamicModes"
                :field-names="{ label: 'title', value: 'value' }"
                style="width: 100%"
                @change="onDynamicModeChange"
              />
            </a-form-item>

            <template v-if="editData.dynamicMode === 'enable'">
              <div class="dynamic-grid">
                <a-form-item :label="$t('client.dynamicThreshold')">
                  <a-input-number
                    v-model:value="editData.dynamicThreshold"
                    :min="1"
                    :max="RATE_MAX"
                    :step="1"
                    :precision="0"
                    addon-after="Mbps"
                    style="width: 100%"
                  />
                </a-form-item>
                <a-form-item :label="$t('client.dynamicTriggerSeconds')">
                  <div class="duration-field">
                    <a-input-number
                      v-model:value="editData.dynamicTriggerValue"
                      :min="0"
                      :step="1"
                      :precision="2"
                      style="flex: 1; min-width: 0;"
                    />
                    <a-select
                      v-model:value="editData.dynamicTriggerUnit"
                      :options="durationUnits"
                      style="width: 104px; flex: none;"
                    />
                  </div>
                </a-form-item>
                <a-form-item :label="$t('client.dynamicLimit')">
                  <a-input-number
                    v-model:value="editData.dynamicLimit"
                    :min="1"
                    :max="RATE_MAX"
                    :step="1"
                    :precision="0"
                    addon-after="Mbps"
                    style="width: 100%"
                  />
                </a-form-item>
                <a-form-item :label="$t('client.dynamicLimitSeconds')">
                  <div class="duration-field">
                    <a-input-number
                      v-model:value="editData.dynamicLimitValue"
                      :min="0"
                      :step="1"
                      :precision="2"
                      style="flex: 1; min-width: 0;"
                    />
                    <a-select
                      v-model:value="editData.dynamicLimitUnit"
                      :options="durationUnits"
                      style="width: 104px; flex: none;"
                    />
                  </div>
                </a-form-item>
              </div>
              <div
                v-if="dynamicError"
                class="dynamic-error"
                role="alert"
              >
                {{ dynamicError }}
              </div>
              <div
                v-else
                class="bulk-limits-hint"
              >
                {{ dynamicPreview }}
              </div>
            </template>
          </div>
        </template>

        <a-row
          v-if="actionMode === 'add_inbounds' || actionMode === 'remove_inbounds'"
          :gutter="[12, 12]"
        >
          <a-col
            :xs="24"
            :sm="16"
          >
            <a-form-item
              :label="$t('client.inboundTags')"
              style="margin-bottom: 0;"
            >
              <a-select
                v-model:value="inboundTagsSelection"
                :options="inboundSelectOptions"
                :field-names="{ label: 'title', value: 'value' }"
                mode="multiple"
                show-search
                :filter-option="false"
                :loading="inboundRemote.loading"
                @search="onInboundSearch"
                @popup-scroll="onInboundPopupScroll"
                style="width: 100%"
              />
            </a-form-item>
          </a-col>
        </a-row>
      </a-form>
    </a-card>

    <a-card
      size="small"
      :title="$t('client.bulkTargetCount', { count: targetCount })"
    >
      <p class="bulk-risk-hint">
        {{ $t('client.riskHint') }}
      </p>
      <a-form layout="vertical">
        <a-form-item
          :label="$t('actions.action')"
          style="margin-bottom: 12px;"
        >
          <a-select
            v-model:value="targetMode"
            :options="targetModes"
            :field-names="{ label: 'title', value: 'value' }"
            style="width: 100%"
            @change="onTargetModeChange"
          />
        </a-form-item>
        <a-form-item
          v-if="targetMode === 'ids'"
          :label="$t('client.bulkIds')"
          style="margin-bottom: 12px;"
        >
          <a-select
            v-model:value="selectedClientIds"
            mode="multiple"
            show-search
            :filter-option="false"
            :options="clientSelectOptions"
            :loading="clientSearchLoading"
            style="width: 100%"
            @search="searchClients"
            @popup-scroll="onClientPopupScroll"
            @change="onTargetIdsChange"
          />
        </a-form-item>
        <a-form-item
          v-if="targetMode === 'groups'"
          :label="$t('client.bulkGroups')"
          style="margin-bottom: 12px;"
        >
          <a-select
            v-model:value="selectedGroups"
            mode="multiple"
            show-search
            :filter-option="false"
            :options="groupSelectOptions"
            :loading="groupRemote.loading"
            style="width: 100%"
            @search="onGroupSearch"
            @dropdown-visible-change="onGroupDropdown"
            @popup-scroll="onGroupPopupScroll"
            @change="onGroupsChange"
          />
        </a-form-item>
        <template v-if="targetMode === 'snapshot' || targetMode === 'all' || targetMode === 'groups'">
          <a-alert
            v-if="snapshotError"
            type="warning"
            show-icon
            :message="snapshotError"
            style="margin-bottom: 10px;"
          />
          <p v-else-if="activeSnapshot">
            {{ $t('client.snapshotSelected', { count: activeSnapshot.count }) }}
            <template v-if="excludeIdsLocal.length">
              · {{ $t('client.excludedCount', { count: excludeIdsLocal.length }) }}
            </template>
          </p>
          <a-form-item
            :label="$t('client.excludeClients')"
            :extra="$t('client.excludeHint')"
            style="margin-bottom: 12px;"
          >
            <a-select
              v-model:value="excludeIdsLocal"
              mode="multiple"
              show-search
              :filter-option="false"
              :options="clientSelectOptions"
              :loading="clientSearchLoading"
              style="width: 100%"
              @search="searchClients"
              @popup-scroll="onClientPopupScroll"
              @change="onExcludeChange"
            />
          </a-form-item>
          <a-button
            size="small"
            :loading="snapshotLoading"
            @click="freezeTargetSnapshot"
          >
            {{ $t('client.selectAllFiltered', { count: activeSnapshot?.count ?? 0 }) }}
          </a-button>
        </template>
      </a-form>
      <a-alert
        v-if="errorMessage"
        type="error"
        show-icon
        :message="errorMessage"
        style="margin-top: 10px;"
      />
      <a-alert
        v-if="applyState"
        type="info"
        show-icon
        :message="applyState"
        style="margin-top: 10px;"
      />
    </a-card>

    <template #footer>
      <a-button
        type="default"
        @click="closeModal"
      >
        {{ $t('actions.close') }}
      </a-button>
      <a-button
        v-if="!done && actionMode === 'rebind_outbounds'"
        type="primary"
        :danger="!!rebindPrecheck"
        :loading="rebindLoading"
        :disabled="rebindPrimaryDisabled"
        @click="onRebindPrimary"
      >
        {{ rebindPrimaryLabel }}
      </a-button>
      <a-button
        v-else-if="!done"
        type="primary"
        :loading="loading"
        :disabled="loading || !canSave"
        @click="saveChanges"
      >
        <template v-if="targetCount">{{ $t('client.bulkTargetCount', { count: targetCount }) }}</template>
        <template v-else>{{ $t('actions.save') }}</template>
      </a-button>
    </template>
  </a-modal>
</template>

<script lang="ts">
import { i18n } from '@/locales'
import { push } from 'notivue'
import clientApi, { IdempotencyGuard, buildClientFilter, clientError, isSelectionUnavailable, isUnknownOutcome, newIdempotencyKey, stableStringify } from '@/clients/api'
import { useRemoteOptions } from '@/clients/useRemoteOptions'
import { buildRebindRequest, isValidRebindCommitResult, isValidRebindDryRunResult, parseRebindPairs, validateRebindMapping } from '@/clients/rebind'
import type { RebindDryRunResult, RebindPair, RebindParseResult, RebindTargetValidation } from '@/clients/rebind'
import type { ClientFilter, ClientSelection, ClientTarget } from '@/types/clients'
import ClientRebind from './ClientRebind.vue'

// Mirrors the single-client rate limit and validation in Client.vue.
const RATE_MAX = 17179
const DYNAMIC_SECONDS_MAX = 2592000

export default {
  components: {
    ClientRebind,
  },
  props: {
    visible: { type: Boolean, required: true },
    selectedIds: { type: Array as () => number[], default: () => [] },
    filter: { type: Object as () => ClientFilter, default: () => ({}) },
    snapshot: { type: Object as () => ClientSelection | null, default: null },
    excludeIds: { type: Array as () => number[], default: () => [] },
  },
  emits: ['close', 'done', 'update:excludeIds', 'update:snapshot', 'selection-invalid'],
  data() {
    return {
      loading: false,
      RATE_MAX,
      DYNAMIC_SECONDS_MAX,
      actionMode: 'change_limits',
      actionModes: [
        { title: i18n.global.t('bulk.changeLimits'), value: 'change_limits' },
        { title: i18n.global.t('client.bulkRenew'), value: 'renew' },
        { title: i18n.global.t('client.bulkResetUsage'), value: 'reset_usage' },
        { title: i18n.global.t('bulk.addInbounds'), value: 'add_inbounds' },
        { title: i18n.global.t('bulk.removeInbounds'), value: 'remove_inbounds' },
        { title: i18n.global.t('actions.delbulk'), value: 'delete_bulk' },
        { title: i18n.global.t('rebind.mode'), value: 'rebind_outbounds' },
      ],
      enableModes: [
        { title: i18n.global.t('bulk.keepState'), value: 'keep' },
        { title: i18n.global.t('enable'), value: 'enable' },
        { title: i18n.global.t('disable'), value: 'disable' },
      ],
      dynamicModes: [
        { title: i18n.global.t('bulk.dynamicKeep'), value: 'keep' },
        { title: i18n.global.t('bulk.dynamicEnable'), value: 'enable' },
        { title: i18n.global.t('bulk.dynamicDisable'), value: 'disable' },
      ],
      editData: {
        enableMode: 'keep',
        addDays: 0,
        addVolume: 0,
        maxConns: null as number | null,
        ipLimit: null as number | null,
        upMbps: null as number | null,
        downMbps: null as number | null,
        dynamicMode: 'keep',
        dynamicThreshold: 0 as number | null,
        dynamicTriggerValue: 1 as number | null,
        dynamicTriggerUnit: 'minutes' as 'minutes' | 'hours',
        dynamicLimit: 0 as number | null,
        dynamicLimitValue: 10 as number | null,
        dynamicLimitUnit: 'minutes' as 'minutes' | 'hours',
        inboundTags: [] as number[],
      },
      targetMode: 'none',
      selectedClientIds: [] as number[],
      selectedGroups: [] as string[],
      excludeIdsLocal: [] as number[],
      localSnapshot: null as ClientSelection | null,
      localSnapshotMode: '',
      localSnapshotGroupsKey: '',
      groupsFrozenKey: '',
      snapshotSeq: 0,
      snapshotLoading: false,
      snapshotError: '',
      closedByUser: false,
      pendingReplay: null as null | { key: string, fingerprint: string, selectionId: string, excludeIds: number[] },
      groupRemote: useRemoteOptions('group'),
      clientSearchOptions: [] as { value: number, label: string }[],
      clientSearchLoading: false,
      clientSearchLoadingMore: false,
      clientSearchNextCursor: '',
      clientSearchCursor: '',
      lastClientQuery: '',
      knownClients: {} as Record<number, string>,
      inboundRemote: useRemoteOptions('inbound'),
      idemGuard: new IdempotencyGuard(),
      errorMessage: '',
      applyState: '',
      done: false,
      rebindText: '',
      rebindPrecheck: null as RebindDryRunResult | null,
      rebindPrecheckFingerprint: '',
      rebindPrecheckKey: '',
      rebindConfirmKey: '',
      rebindPendingConfirm: null as null | {
        key: string
        fingerprint: string
        selectionId: string
        excludeIds: number[]
      },
      rebindError: '',
      rebindApplyState: '',
      rebindLoading: false,
      rebindSeq: 0,
      rebindPrecheckGuard: new IdempotencyGuard(),
      searchTimer: null as ReturnType<typeof setTimeout> | null,
    }
  },
  computed: {
    inboundTagsSelection: {
      get(): number[] { return [...(this.editData.inboundTags ?? [])] },
      set(v: number[]) {
        const next = (v ?? []).map(Number).filter(id => Number.isInteger(id) && id > 0)
        const current = this.editData.inboundTags ?? []
        const nextSet = new Set(next)
        const kept = current.filter(id => nextSet.has(id))
        const added = next.filter(id => !current.includes(id))
        this.editData.inboundTags = [...kept, ...added]
      },
    },
    inboundSelectOptions(): { title: string, value: number }[] {
      return this.inboundRemote.options.map((o: { value: number | string, label: string }) => ({ title: o.label, value: Number(o.value) }))
    },
    targetModes(): { title: string, value: string }[] {
      const modes: { title: string, value: string }[] = []
      if ((this.selectedIds ?? []).length) {
        modes.push({ title: i18n.global.t('bulk.selectedScope', { n: this.selectedIds.length }), value: 'selected' })
      }
      modes.push(
        { title: i18n.global.t('client.bulkIds'), value: 'ids' },
        { title: i18n.global.t('client.bulkGroups'), value: 'groups' },
        { title: i18n.global.t('client.bulkSnapshot'), value: 'snapshot' },
        { title: i18n.global.t('client.bulkAll'), value: 'all' },
      )
      return modes
    },
    groupSelectOptions(): { label: string, value: string }[] {
      const map = new Map<string, string>()
      map.set('', i18n.global.t('none'))
      for (const option of this.groupRemote.options) {
        map.set(String(option.value), option.label)
      }
      for (const value of this.selectedGroups ?? []) {
        if (!map.has(value)) map.set(value, value === '' ? i18n.global.t('none') : value)
      }
      return Array.from(map.entries()).map(([value, label]) => ({ value, label }))
    },
    clientSelectOptions(): { value: number, label: string }[] {
      const map = new Map<number, string>()
      for (const id of [...this.selectedClientIds, ...this.excludeIdsLocal, ...(this.selectedIds ?? [])]) {
        map.set(Number(id), this.knownClients[Number(id)] ?? `#${id}`)
      }
      for (const option of this.clientSearchOptions) map.set(Number(option.value), option.label)
      return Array.from(map.entries()).map(([value, label]) => ({ value, label }))
    },
    activeSnapshot(): ClientSelection | null {
      if (this.targetMode === 'snapshot') {
        if (this.localSnapshot && this.localSnapshotMode === 'snapshot') return this.localSnapshot
        return this.snapshot as ClientSelection | null
      }
      if (this.targetMode === 'all') {
        return this.localSnapshotMode === 'all' ? this.localSnapshot : null
      }
      if (this.targetMode === 'groups') {
        if (this.localSnapshotMode !== 'groups' || !this.localSnapshot) return null
        return this.localSnapshotGroupsKey === this.groupsKey() ? this.localSnapshot : null
      }
      return null
    },
    targetCount(): number {
      if (this.targetMode === 'selected') return (this.selectedIds ?? []).length
      if (this.targetMode === 'ids') return this.selectedClientIds.length
      if (this.targetMode === 'groups' && !(this.selectedGroups ?? []).length) return 0
      const snapshot = this.activeSnapshot
      if (!snapshot) return 0
      if (this.isSnapshotExpired(snapshot) && !this.pendingReplayMatchesTarget()) return 0
      return Math.max(0, snapshot.count - this.excludeIdsLocal.length)
    },
    durationUnits(): { title: string, value: string }[] {
      return [
        { title: this.$t('client.dynamicMinutes'), value: 'minutes' },
        { title: this.$t('client.dynamicHours'), value: 'hours' },
      ]
    },
    dynamicTriggerSeconds(): number {
      return this.unitToSeconds(this.editData.dynamicTriggerValue, this.editData.dynamicTriggerUnit)
    },
    dynamicLimitSeconds(): number {
      return this.unitToSeconds(this.editData.dynamicLimitValue, this.editData.dynamicLimitUnit)
    },
    dynamicPreview(): string {
      return this.$t('client.dynamicPreview', {
        trigger: this.formatDuration(this.editData.dynamicTriggerValue, this.editData.dynamicTriggerUnit),
        threshold: Number(this.editData.dynamicThreshold ?? 0),
        limit: Number(this.editData.dynamicLimit ?? 0),
        limitDuration: this.formatDuration(this.editData.dynamicLimitValue, this.editData.dynamicLimitUnit),
      })
    },
    dynamicError(): string {
      if (this.editData.dynamicMode !== 'enable') return ''
      for (const field of [
        { label: this.$t('client.dynamicThreshold'), value: Number(this.editData.dynamicThreshold ?? 0) },
        { label: this.$t('client.dynamicLimit'), value: Number(this.editData.dynamicLimit ?? 0) },
      ]) {
        if (!Number.isInteger(field.value) || field.value <= 0) {
          return this.$t('client.dynamicPositive', { field: field.label })
        }
        if (field.value > RATE_MAX) {
          return this.$t('client.dynamicOutOfRange', { field: field.label, max: RATE_MAX, unit: 'Mbps' })
        }
      }
      for (const field of [
        { label: this.$t('client.dynamicTriggerSeconds'), seconds: this.dynamicTriggerSeconds, unit: this.editData.dynamicTriggerUnit },
        { label: this.$t('client.dynamicLimitSeconds'), seconds: this.dynamicLimitSeconds, unit: this.editData.dynamicLimitUnit },
      ]) {
        if (!Number.isFinite(field.seconds) || field.seconds < 1) {
          return this.$t('client.dynamicPositive', { field: field.label })
        }
        if (field.seconds > DYNAMIC_SECONDS_MAX) {
          const max = field.unit === 'hours' ? 720 : 43200
          return this.$t('client.dynamicOutOfRange', { field: field.label, max, unit: this.durationUnitLabel(field.unit) })
        }
      }
      if (Number(this.editData.dynamicLimit) >= Number(this.editData.dynamicThreshold)) {
        return this.$t('client.dynamicOrder')
      }
      return ''
    },
    canSave(): boolean {
      if (this.targetMode === 'groups') {
        if (!(this.selectedGroups ?? []).length) return false
      } else if (this.targetCount === 0) return false
      if (this.actionMode === 'change_limits') {
        return Number(this.editData.addDays ?? 0) !== 0
          || Number(this.editData.addVolume ?? 0) !== 0
          || this.editData.enableMode !== 'keep'
          || this.hasLimitInput
          || this.editData.dynamicMode !== 'keep'
      }
      if (this.actionMode === 'renew') {
        return Number(this.editData.addDays ?? 0) !== 0 || Number(this.editData.addVolume ?? 0) !== 0
      }
      if (this.actionMode === 'reset_usage' || this.actionMode === 'delete_bulk') return true
      return this.editData.inboundTags.length > 0
    },
    rebindParsed(): RebindParseResult {
      return parseRebindPairs(this.rebindText)
    },
    rebindParseMessage(): string {
      if (!String(this.rebindText ?? '').trim()) return ''
      const parsed = this.rebindParsed
      return parsed.ok ? '' : this.rebindParseErrorText(parsed)
    },
    rebindTargetMessage(): string {
      const parsed = this.rebindParsed
      if (!parsed.ok) return ''
      if (this.targetMode === 'groups' && !this.activeSnapshot) {
        return this.selectedGroups.length ? '' : this.$t('rebind.errors.noTarget')
      }
      const resolved = this.resolveTarget()
      if (!resolved) return this.$t('rebind.errors.noTarget')
      if (resolved.snapshot && this.isSnapshotExpired(resolved.snapshot)) {
        return this.$t('rebind.errors.selectionExpired')
      }
      return this.rebindMappingIssue(parsed.pairs, resolved)
    },
    rebindPrecheckReady(): boolean {
      return !this.rebindLoading && !this.done && this.rebindParsed.ok && this.rebindTargetMessage === ''
    },
    rebindPrimaryDisabled(): boolean {
      if (this.rebindLoading || this.done) return true
      if (this.rebindPrecheck) return false
      return !this.rebindPrecheckReady
    },
    rebindPrimaryLabel(): string {
      if (this.rebindPrecheck) {
        return this.rebindPendingConfirm
          ? this.$t('rebind.retryConfirmButton')
          : this.$t('rebind.confirmButton')
      }
      return this.$t('rebind.precheckButton')
    },
    hasLimitInput(): boolean {
      return [this.editData.maxConns, this.editData.ipLimit, this.editData.upMbps, this.editData.downMbps]
        .some(v => v !== null && v !== undefined)
    },
  },
  watch: {
    visible(newVal) {
      if (newVal) {
        this.snapshotSeq++
        this.closedByUser = false
        this.actionMode = 'change_limits'
        this.loading = false
        this.errorMessage = ''
        this.applyState = ''
        this.done = false
        this.idemGuard.reset()
        this.rebindSeq++
        this.rebindText = ''
        this.rebindPrecheck = null
        this.rebindPrecheckFingerprint = ''
        this.rebindPrecheckKey = ''
        this.rebindConfirmKey = ''
        this.rebindPendingConfirm = null
        this.rebindError = ''
        this.rebindApplyState = ''
        this.rebindLoading = false
        this.rebindPrecheckGuard.reset()
        this.localSnapshot = null
        this.localSnapshotMode = ''
        this.localSnapshotGroupsKey = ''
        this.groupsFrozenKey = ''
        this.snapshotError = ''
        this.snapshotLoading = false
        this.pendingReplay = null
        this.clientSearchOptions = []
        this.clientSearchNextCursor = ''
        this.clientSearchCursor = ''
        this.lastClientQuery = ''
        this.clientSearchLoading = false
        this.clientSearchLoadingMore = false
        this.selectedClientIds = []
        this.selectedGroups = []
        this.excludeIdsLocal = [...(this.excludeIds ?? [])]
        this.editData = {
          enableMode: 'keep',
          addDays: 0,
          addVolume: 0,
          maxConns: null,
          ipLimit: null,
          upMbps: null,
          downMbps: null,
          dynamicMode: 'keep',
          dynamicThreshold: 0,
          dynamicTriggerValue: 1,
          dynamicTriggerUnit: 'minutes',
          dynamicLimit: 0,
          dynamicLimitValue: 10,
          dynamicLimitUnit: 'minutes',
          inboundTags: [],
        }
        if ((this.selectedIds ?? []).length) this.targetMode = 'selected'
        else if (this.snapshot) this.targetMode = 'snapshot'
        else this.targetMode = 'none'
        if (this.targetMode === 'snapshot' && this.snapshot && this.isSnapshotExpired(this.snapshot as ClientSelection)) {
          this.snapshotError = this.$t('client.selectionExpired')
        }
      } else {
        this.closedByUser = true
        this.snapshotSeq++
        this.snapshotLoading = false
        this.rebindSeq++
        this.rebindLoading = false
        this.rebindPrecheckGuard.reset()
      }
    },
    rebindText() {
      this.invalidateRebind()
    },
  },
  methods: {
    isSnapshotExpired(snapshot: ClientSelection | null): boolean {
      return !!snapshot && Date.now() / 1000 >= snapshot.expiresAt
    },
    pendingReplayMatchesTarget(): boolean {
      const snapshot = this.activeSnapshot
      const replay = this.pendingReplay
      if (!snapshot || !replay) return false
      if (replay.selectionId !== snapshot.selectionId) return false
      return JSON.stringify(replay.excludeIds ?? []) === JSON.stringify(this.excludeIdsLocal ?? [])
    },
    onRebindTextInput(value: string) {
      this.rebindText = value
      this.invalidateRebind()
    },
    invalidateRebind() {
      this.rebindSeq++
      this.rebindLoading = false
      this.rebindPrecheck = null
      this.rebindPrecheckFingerprint = ''
      this.rebindPrecheckKey = ''
      this.rebindConfirmKey = ''
      this.rebindPendingConfirm = null
      this.rebindError = ''
      this.rebindApplyState = ''
      this.done = false
      this.rebindPrecheckGuard.reset()
    },
    rebindParseErrorText(result: Extract<RebindParseResult, { ok: false }>): string {
      switch (result.code) {
        case 'empty':
          return this.$t('rebind.errors.empty')
        case 'columns':
          return this.$t('rebind.errors.columns', { line: result.line })
        case 'clientId':
          return this.$t('rebind.errors.clientId', { line: result.line })
        case 'expected':
          return this.$t('rebind.errors.expected', { line: result.line })
        case 'outbound':
          return this.$t('rebind.errors.outbound', { line: result.line })
        case 'duplicateClient':
          return this.$t('rebind.errors.duplicateClient', { line: result.line, id: result.id })
        case 'duplicateOutbound':
          return this.$t('rebind.errors.duplicateOutbound', { line: result.line, id: result.id })
        default:
          return this.$t('rebind.errors.precheckFailed')
      }
    },
    rebindTargetErrorText(result: Extract<RebindTargetValidation, { ok: false }>): string {
      switch (result.code) {
        case 'noTarget':
          return this.$t('rebind.errors.noTarget')
        case 'targetCountMismatch':
          return this.$t('rebind.errors.targetCountMismatch', { pairs: result.pairs, target: result.target })
        case 'targetIdsMismatch':
          return this.$t('rebind.errors.targetIdsMismatch')
        default:
          return this.$t('rebind.errors.precheckFailed')
      }
    },
    rebindMappingIssue(pairs: RebindPair[], resolved: { target: Record<string, unknown>, snapshot?: ClientSelection }): string {
      const explicitIds = Array.isArray(resolved.target.ids)
        ? (resolved.target.ids as unknown[]).map(Number).filter(id => Number.isSafeInteger(id) && id > 0)
        : []
      const validation = validateRebindMapping(pairs, {
        mode: resolved.snapshot ? 'snapshot' : this.targetMode,
        explicitIds,
        targetCount: resolved.snapshot ? this.targetCount : explicitIds.length,
      })
      return validation.ok ? '' : this.rebindTargetErrorText(validation)
    },
    async onRebindPrimary() {
      if (this.rebindLoading || this.done) return
      if (this.rebindPrecheck) {
        await this.confirmRebind()
        return
      }
      await this.precheckRebind()
    },
    async precheckRebind() {
      if (this.rebindLoading || this.done) return
      if (this.targetMode === 'groups' && !this.activeSnapshot) {
        if (!this.selectedGroups.length) {
          this.rebindError = this.$t('rebind.errors.noTarget')
          return
        }
        this.rebindLoading = true
        const frozen = await this.freezeTargetSnapshot()
        if (!this.visible || this.closedByUser) return
        this.rebindLoading = false
        if (!frozen || this.snapshotError || !this.activeSnapshot) {
          this.rebindError = this.snapshotError || this.$t('rebind.errors.selectionExpired')
          return
        }
      }
      const parsed = parseRebindPairs(this.rebindText)
      if (!parsed.ok) {
        this.rebindError = this.rebindParseErrorText(parsed)
        return
      }
      const resolved = this.resolveTarget()
      if (!resolved) {
        this.rebindError = this.$t('rebind.errors.noTarget')
        return
      }
      if (resolved.snapshot && this.isSnapshotExpired(resolved.snapshot)) {
        this.rebindError = this.$t('rebind.errors.selectionExpired')
        return
      }
      const mappingIssue = this.rebindMappingIssue(parsed.pairs, resolved)
      if (mappingIssue) {
        this.rebindError = mappingIssue
        return
      }
      const request = buildRebindRequest(resolved.target as ClientTarget, parsed.pairs, true)
      const key = this.rebindPrecheckGuard.keyFor(request)
      const seq = ++this.rebindSeq
      this.rebindLoading = true
      this.rebindPrecheck = null
      this.rebindPrecheckFingerprint = ''
      this.rebindPrecheckKey = ''
      this.rebindConfirmKey = ''
      this.rebindPendingConfirm = null
      this.rebindError = ''
      this.rebindApplyState = ''
      try {
        const msg = await clientApi.batch(request, key)
        if (seq !== this.rebindSeq || !this.visible || this.closedByUser) return
        if (!msg.success || !msg.obj) {
          const detail = clientError(msg, this.$t('rebind.errors.precheckFailed'))
          if (isSelectionUnavailable(msg)) {
            this.pendingReplay = null
            if (resolved.snapshot) {
              this.localSnapshot = null
              this.localSnapshotMode = ''
              this.snapshotError = this.$t('client.selectionExpired')
              this.$emit('selection-invalid')
            }
            this.invalidateRebind()
            this.rebindError = detail.message || this.$t('rebind.errors.selectionExpired')
          } else if (isUnknownOutcome(msg)) {
            this.rebindError = `${detail.message} ${this.$t('rebind.errors.unknownOutcome')}`.trim()
          } else {
            this.rebindError = detail.message
          }
          push.error({ title: this.$t('failed'), message: this.rebindError })
          return
        }
        if (!isValidRebindDryRunResult(msg.obj)) {
          this.rebindError = this.$t('rebind.errors.invalidPrecheck')
          push.error({ title: this.$t('failed'), message: this.rebindError })
          return
        }
        const confirmKey = newIdempotencyKey()
        this.rebindPrecheck = { matched: msg.obj.matched, changed: msg.obj.changed, dryRun: true }
        this.rebindPrecheckFingerprint = stableStringify({ target: resolved.target, pairs: parsed.pairs })
        this.rebindPrecheckKey = key
        this.rebindConfirmKey = confirmKey === key ? newIdempotencyKey() : confirmKey
        this.rebindPendingConfirm = null
      } catch {
        if (seq === this.rebindSeq && this.visible && !this.closedByUser) {
          this.rebindError = this.$t('rebind.errors.precheckFailed')
          push.error({ title: this.$t('failed'), message: this.rebindError })
        }
      } finally {
        if (seq === this.rebindSeq) this.rebindLoading = false
      }
    },
    async confirmRebind() {
      if (this.rebindLoading || this.done) return
      if (!this.rebindPrecheck) {
        this.rebindError = this.$t('rebind.errors.precheckRequired')
        return
      }
      const parsed = parseRebindPairs(this.rebindText)
      if (!parsed.ok) {
        this.invalidateRebind()
        this.rebindError = this.rebindParseErrorText(parsed)
        return
      }
      const resolved = this.resolveTarget()
      if (!resolved) {
        this.invalidateRebind()
        this.rebindError = this.$t('rebind.errors.noTarget')
        return
      }
      const fingerprint = stableStringify({ target: resolved.target, pairs: parsed.pairs })
      if (fingerprint !== this.rebindPrecheckFingerprint) {
        this.invalidateRebind()
        this.rebindError = this.$t('rebind.errors.precheckRequired')
        return
      }
      const mappingIssue = this.rebindMappingIssue(parsed.pairs, resolved)
      if (mappingIssue) {
        this.invalidateRebind()
        this.rebindError = mappingIssue
        return
      }
      if (resolved.snapshot && this.isSnapshotExpired(resolved.snapshot)) {
        const replay = this.rebindPendingConfirm
        const allowed = !!replay
          && replay.fingerprint === fingerprint
          && replay.selectionId === resolved.snapshot.selectionId
          && JSON.stringify(replay.excludeIds) === JSON.stringify(this.excludeIdsLocal ?? [])
        if (!allowed) {
          this.pendingReplay = null
          this.localSnapshot = null
          this.localSnapshotMode = ''
          this.snapshotError = this.$t('client.selectionExpired')
          this.$emit('selection-invalid')
          this.invalidateRebind()
          this.rebindError = this.$t('rebind.errors.selectionExpired')
          push.error({ title: this.$t('failed'), message: this.rebindError })
          return
        }
      }
      const request = buildRebindRequest(resolved.target as ClientTarget, parsed.pairs, false)
      const key = this.rebindPendingConfirm ? this.rebindPendingConfirm.key : this.rebindConfirmKey
      if (!key) {
        this.invalidateRebind()
        this.rebindError = this.$t('rebind.errors.precheckRequired')
        return
      }
      const seq = ++this.rebindSeq
      this.rebindLoading = true
      this.rebindError = ''
      this.rebindApplyState = ''
      try {
        const msg = await clientApi.batch(request, key)
        if (seq !== this.rebindSeq || !this.visible || this.closedByUser) return
        if (!msg.success || !msg.obj) {
          const detail = clientError(msg, this.$t('rebind.errors.confirmFailed'))
          if (isSelectionUnavailable(msg)) {
            this.pendingReplay = null
            if (resolved.snapshot) {
              this.localSnapshot = null
              this.localSnapshotMode = ''
              this.snapshotError = this.$t('client.selectionExpired')
              this.$emit('selection-invalid')
            }
            this.invalidateRebind()
            this.rebindError = detail.message || this.$t('rebind.errors.selectionExpired')
            push.error({ title: this.$t('failed'), message: this.rebindError })
            return
          }
          if (isUnknownOutcome(msg)) {
            this.rebindPendingConfirm = {
              key,
              fingerprint,
              selectionId: resolved.snapshot?.selectionId ?? '',
              excludeIds: [...(this.excludeIdsLocal ?? [])],
            }
            this.rebindError = `${detail.message} ${this.$t('rebind.errors.unknownOutcome')}`.trim()
            push.error({ title: this.$t('failed'), message: this.rebindError })
            return
          }
          this.invalidateRebind()
          this.rebindError = detail.message
          push.error({ title: this.$t('failed'), message: this.rebindError })
          return
        }
        if (!isValidRebindCommitResult(msg.obj)) {
          this.rebindPendingConfirm = {
            key,
            fingerprint,
            selectionId: resolved.snapshot?.selectionId ?? '',
            excludeIds: [...(this.excludeIdsLocal ?? [])],
          }
          this.rebindError = `${this.$t('rebind.errors.invalidResult')} ${this.$t('rebind.errors.unknownOutcome')}`
          push.error({ title: this.$t('failed'), message: this.rebindError })
          return
        }
        const result = msg.obj
        this.rebindPendingConfirm = null
        this.rebindPrecheckGuard.reset()
        if (result.apply.state === 'failed') {
          this.rebindApplyState = this.$t('client.applyFailed')
          this.rebindError = result.apply.error || this.$t('client.applyFailed')
          this.done = true
          push.error({ title: this.$t('failed'), message: this.rebindError })
          this.$emit('done', { action: 'rebindOutbounds', result })
          return
        }
        if (result.apply.state === 'pending') {
          this.rebindApplyState = this.$t('client.applyPending')
          this.done = true
          push.success({ title: this.$t('success'), message: this.$t('client.applyPendingSaved') })
          this.$emit('done', { action: 'rebindOutbounds', result })
          return
        }
        this.rebindApplyState = this.$t(result.apply.state === 'applied' ? 'client.applyApplied' : 'client.applyNotRequired')
        this.done = true
        push.success({ title: this.$t('success'), message: this.$t('rebind.applied') })
        this.$emit('done', { action: 'rebindOutbounds', result })
      } catch {
        if (seq === this.rebindSeq && this.visible && !this.closedByUser) {
          this.rebindError = this.$t('rebind.errors.confirmFailed')
          push.error({ title: this.$t('failed'), message: this.rebindError })
        }
      } finally {
        if (seq === this.rebindSeq) this.rebindLoading = false
      }
    },
    onInboundSearch(q: string) { this.inboundRemote.search(q) },
    onGroupSearch(q: string) { this.groupRemote.search(q) },
    onInboundPopupScroll(event: { target?: { scrollTop?: number, scrollHeight?: number, clientHeight?: number }, currentTarget?: { scrollTop?: number, scrollHeight?: number, clientHeight?: number } }) {
      const el = event?.target ?? event?.currentTarget
      if (!el || !this.inboundRemote.hasMore) return
      if ((el.scrollTop ?? 0) + (el.clientHeight ?? 0) >= (el.scrollHeight ?? 0) - 24) {
        void this.inboundRemote.loadMore()
      }
    },
    onGroupPopupScroll(event: { target?: { scrollTop?: number, scrollHeight?: number, clientHeight?: number }, currentTarget?: { scrollTop?: number, scrollHeight?: number, clientHeight?: number } }) {
      const el = event?.target ?? event?.currentTarget
      if (!el || !this.groupRemote.hasMore) return
      if ((el.scrollTop ?? 0) + (el.clientHeight ?? 0) >= (el.scrollHeight ?? 0) - 24) {
        void this.groupRemote.loadMore()
      }
    },
    onGroupDropdown(open: boolean) {
      if (open && !this.groupRemote.options.length) void this.groupRemote.searchNow('')
    },
    groupsKey(): string {
      return JSON.stringify(this.selectedGroups ?? [])
    },
    onGroupsChange(values: (string | number)[]) {
      if (this.actionMode === 'rebind_outbounds') this.invalidateRebind()
      this.pendingReplay = null
      this.snapshotSeq++
      this.snapshotLoading = false
      this.localSnapshot = null
      this.localSnapshotMode = ''
      this.localSnapshotGroupsKey = ''
      this.groupsFrozenKey = ''
      this.snapshotError = ''
      this.errorMessage = ''
      this.applyState = ''
      this.done = false
      this.selectedGroups = (values ?? []).map(String)
    },
    durationUnitLabel(unit: 'minutes' | 'hours', value?: number): string {
      const singular = Number(value) === 1
      if (singular) return unit === 'hours' ? this.$t('client.dynamicHour') : this.$t('client.dynamicMinute')
      return unit === 'hours' ? this.$t('client.dynamicHours') : this.$t('client.dynamicMinutes')
    },
    unitSeconds(unit: 'minutes' | 'hours'): number {
      return unit === 'hours' ? 3600 : 60
    },
    unitToSeconds(value: number | null, unit: 'minutes' | 'hours'): number {
      if (value === null || value === undefined) return 0
      return Math.round(Number(value) * this.unitSeconds(unit))
    },
    formatDuration(value: number | null, unit: 'minutes' | 'hours'): string {
      const n = Number(Number(value ?? 0).toFixed(2))
      return `${n} ${this.durationUnitLabel(unit, n)}`
    },
    onActionChange() {
      this.editData.inboundTags = []
      this.errorMessage = ''
      this.applyState = ''
      this.done = false
      this.invalidateRebind()
      if ((this.actionMode === 'add_inbounds' || this.actionMode === 'remove_inbounds')
        && !this.inboundRemote.options.length) {
        void this.inboundRemote.searchNow('')
      }
    },
    onDynamicModeChange() {
      if (this.editData.dynamicMode === 'enable' && !(Number(this.editData.dynamicThreshold ?? 0) > 0)) {
        this.editData.dynamicThreshold = 100
        this.editData.dynamicTriggerValue = 1
        this.editData.dynamicTriggerUnit = 'minutes'
        this.editData.dynamicLimit = 30
        this.editData.dynamicLimitValue = 10
        this.editData.dynamicLimitUnit = 'minutes'
      }
    },
    onTargetModeChange() {
      if (this.actionMode === 'rebind_outbounds') this.invalidateRebind()
      this.pendingReplay = null
      this.snapshotSeq++
      this.snapshotLoading = false
      this.errorMessage = ''
      this.applyState = ''
      this.done = false
      this.snapshotError = ''
      this.localSnapshot = null
      this.localSnapshotMode = ''
      this.localSnapshotGroupsKey = ''
      this.groupsFrozenKey = ''
      if (this.targetMode === 'groups') {
        if (!this.groupRemote.options.length) void this.groupRemote.searchNow('')
        return
      }
      if (this.targetMode === 'snapshot' || this.targetMode === 'all') {
        if (this.targetMode === 'snapshot' && this.snapshot) {
          if (this.isSnapshotExpired(this.snapshot as ClientSelection)) {
            this.snapshotError = this.$t('client.selectionExpired')
          }
          return
        }
        void this.freezeTargetSnapshot()
      }
    },
    onTargetIdsChange(values: (number | string)[]) {
      if (this.actionMode === 'rebind_outbounds') this.invalidateRebind()
      this.selectedClientIds = values.map(Number).filter(id => Number.isInteger(id) && id > 0)
    },
    onExcludeChange(values: (number | string)[]) {
      if (this.actionMode === 'rebind_outbounds') this.invalidateRebind()
      this.pendingReplay = null
      this.excludeIdsLocal = values.map(Number).filter(id => Number.isInteger(id) && id > 0)
      if (this.targetMode === 'snapshot' && this.snapshot) {
        this.$emit('update:excludeIds', [...this.excludeIdsLocal])
      }
    },
    async freezeTargetSnapshot(): Promise<boolean> {
      const seq = ++this.snapshotSeq
      const mode = this.targetMode
      const groupsKey = this.groupsKey()
      this.snapshotLoading = true
      this.snapshotError = ''
      try {
        if (mode === 'groups' && !this.selectedGroups.length) {
          this.snapshotError = i18n.global.t('bulk.missingTarget')
          this.localSnapshot = null
          return false
        }
        const filterInput = mode === 'all'
          ? {}
          : mode === 'groups'
            ? { groups: [...this.selectedGroups] }
            : (this.filter as ClientFilter)
        let built: Record<string, unknown>
        try {
          built = buildClientFilter(filterInput as ClientFilter)
        } catch (error) {
          if (seq === this.snapshotSeq) {
            this.snapshotError = error instanceof Error ? error.message : String(error)
            this.localSnapshot = null
          }
          return false
        }
        const msg = await clientApi.selection(built)
        const stale = seq !== this.snapshotSeq
          || !this.$props.visible
          || this.closedByUser
          || this.targetMode !== mode
          || (mode === 'groups' && this.groupsKey() !== groupsKey)
        if (stale) return false
        if (!msg.success || !msg.obj) {
          const detail = clientError(msg, 'selection')
          this.snapshotError = detail.message
          this.localSnapshot = null
          this.localSnapshotMode = ''
          return false
        }
        this.localSnapshot = msg.obj
        this.localSnapshotMode = mode
        this.localSnapshotGroupsKey = mode === 'groups' ? groupsKey : ''
        this.groupsFrozenKey = mode === 'groups' ? groupsKey : ''
        this.excludeIdsLocal = []
        if (mode === 'snapshot') {
          this.$emit('update:snapshot', msg.obj)
        }
        if (this.actionMode === 'rebind_outbounds') this.invalidateRebind()
        return true
      } finally {
        if (seq === this.snapshotSeq) this.snapshotLoading = false
      }
    },
    onClientPopupScroll(event: { target?: { scrollTop?: number, scrollHeight?: number, clientHeight?: number }, currentTarget?: { scrollTop?: number, scrollHeight?: number, clientHeight?: number } }) {
      const el = event?.target ?? event?.currentTarget
      if (!el || !this.clientSearchNextCursor) return
      if ((el.scrollTop ?? 0) + (el.clientHeight ?? 0) >= (el.scrollHeight ?? 0) - 24) {
        void this.loadMoreClients()
      }
    },
    async loadMoreClients() {
      if (this.clientSearchLoading || this.clientSearchLoadingMore || !this.clientSearchNextCursor) return
      this.clientSearchLoadingMore = true
      try {
        const msg = await clientApi.page({
          limit: 50,
          q: this.lastClientQuery,
          cursor: this.clientSearchNextCursor,
        })
        if (!msg.success || !msg.obj) return
        const seen = new Set(this.clientSearchOptions.map(option => option.value))
        for (const row of msg.obj.items ?? []) {
          this.knownClients[row.id] = row.name
          if (seen.has(row.id)) continue
          seen.add(row.id)
          this.clientSearchOptions.push({ value: row.id, label: row.name })
        }
        this.clientSearchNextCursor = msg.obj.nextCursor ?? ''
      } finally {
        this.clientSearchLoadingMore = false
      }
    },
    searchClients(q: string) {
      if (this.searchTimer !== null) clearTimeout(this.searchTimer)
      this.searchTimer = setTimeout(async () => {
        this.searchTimer = null
        this.lastClientQuery = q
        this.clientSearchLoading = true
        this.clientSearchNextCursor = ''
        try {
          const msg = await clientApi.page({ limit: 50, q })
          if (!msg.success || !msg.obj) return
          this.clientSearchOptions = (msg.obj.items ?? []).map(row => {
            this.knownClients[row.id] = row.name
            return { value: row.id, label: row.name }
          })
          this.clientSearchNextCursor = msg.obj.nextCursor ?? ''
        } finally {
          this.clientSearchLoading = false
        }
      }, 250)
    },
    closeModal() {
      this.closedByUser = true
      this.snapshotSeq++
      this.snapshotLoading = false
      this.rebindSeq++
      this.rebindLoading = false
      this.rebindPrecheckGuard.reset()
      this.$emit('close')
    },
    validateLimits(): string | null {
      const fields = [
        { label: this.$t('client.maxConns'), value: this.editData.maxConns, max: null as number | null },
        { label: this.$t('client.ipLimit'), value: this.editData.ipLimit, max: null as number | null },
        { label: this.$t('client.upRate'), value: this.editData.upMbps, max: RATE_MAX },
        { label: this.$t('client.downRate'), value: this.editData.downMbps, max: RATE_MAX },
      ]
      for (const field of fields) {
        if (field.value === null || field.value === undefined) continue
        const value = Number(field.value)
        if (!Number.isFinite(value) || value < 0) {
          return this.$t('bulk.invalidField', { field: field.label })
        }
        if (field.max !== null && value > field.max) {
          return this.$t('bulk.rateOutOfRange', { field: field.label, max: field.max })
        }
      }
      return null
    },
    buildPatchParams(): Record<string, unknown> {
      const patch: Record<string, unknown> = {}
      if (this.editData.enableMode !== 'keep') patch.enable = this.editData.enableMode === 'enable'
      if (this.editData.maxConns !== null && this.editData.maxConns !== undefined) patch.maxConns = Math.floor(Number(this.editData.maxConns))
      if (this.editData.ipLimit !== null && this.editData.ipLimit !== undefined) patch.ipLimit = Math.floor(Number(this.editData.ipLimit))
      if (this.editData.upMbps !== null && this.editData.upMbps !== undefined) patch.upMbps = Math.floor(Number(this.editData.upMbps))
      if (this.editData.downMbps !== null && this.editData.downMbps !== undefined) patch.downMbps = Math.floor(Number(this.editData.downMbps))
      if (this.editData.dynamicMode === 'enable') {
        patch.dynamicDownEnabled = true
        patch.dynamicDownThresholdMbps = Math.floor(Number(this.editData.dynamicThreshold))
        patch.dynamicDownTriggerSeconds = this.dynamicTriggerSeconds
        patch.dynamicDownLimitMbps = Math.floor(Number(this.editData.dynamicLimit))
        patch.dynamicDownLimitSeconds = this.dynamicLimitSeconds
      } else if (this.editData.dynamicMode === 'disable') {
        patch.dynamicDownEnabled = false
      }
      return patch
    },
    resolveTarget(): { target: Record<string, unknown>, snapshot?: ClientSelection } | null {
      if (this.targetMode === 'selected') {
        const ids = [...(this.selectedIds ?? [])]
        return ids.length ? { target: { ids } } : null
      }
      if (this.targetMode === 'ids') {
        const ids = [...this.selectedClientIds]
        return ids.length ? { target: { ids } } : null
      }
      if (this.targetMode === 'snapshot' || this.targetMode === 'all' || this.targetMode === 'groups') {
        const snapshot = this.activeSnapshot
        if (!snapshot) return null
        return { target: { selectionId: snapshot.selectionId, excludeIds: [...this.excludeIdsLocal] }, snapshot }
      }
      return null
    },
    async saveChanges() {
      if (this.loading || !this.canSave || this.done) return
      const invalid = this.validateLimits()
      if (invalid) {
        push.error({ title: this.$t('failed'), message: invalid })
        return
      }
      if (this.dynamicError) {
        push.error({ title: this.$t('failed'), message: this.dynamicError })
        return
      }
      if (this.targetMode === 'groups' && !this.activeSnapshot && this.selectedGroups.length > 0) {
        await this.freezeTargetSnapshot()
        if (this.snapshotError || !this.activeSnapshot) {
          push.error({ title: this.$t('failed'), message: this.snapshotError || i18n.global.t('client.selectionExpired') })
          return
        }
      }
      const resolved = this.resolveTarget()
      if (!resolved) {
        if (this.targetMode === 'snapshot' || this.targetMode === 'all' || this.targetMode === 'groups') {
          this.snapshotError = this.$t('client.selectionExpired')
          this.localSnapshot = null
          this.$emit('selection-invalid')
          push.error({ title: this.$t('failed'), message: this.snapshotError })
        } else {
          push.error({ title: this.$t('failed'), message: i18n.global.t('bulk.missingTarget') })
        }
        return
      }
      let action: 'patch' | 'renew' | 'resetUsage' | 'delete'
      let params: Record<string, unknown> = {}
      if (this.actionMode === 'change_limits') {
        const patch = this.buildPatchParams()
        const addDays = Number(this.editData.addDays ?? 0)
        const addVolume = Number(this.editData.addVolume ?? 0)
        if (addDays !== 0 || addVolume !== 0) {
          action = 'renew'
          if (addDays !== 0) params.addDays = addDays
          if (addVolume !== 0) params.addVolume = addVolume
          if (Object.keys(patch).length) params.patch = patch
        } else {
          action = 'patch'
          params = patch
        }
      } else if (this.actionMode === 'renew') {
        const addDays = Number(this.editData.addDays ?? 0)
        const addVolume = Number(this.editData.addVolume ?? 0)
        if (addDays === 0 && addVolume === 0) {
          push.error({ title: this.$t('failed'), message: this.$t('bulk.invalidField', { field: this.$t('bulk.addDays') }) })
          return
        }
        action = 'renew'
        if (addDays !== 0) params.addDays = addDays
        if (addVolume !== 0) params.addVolume = addVolume
      } else if (this.actionMode === 'reset_usage') {
        action = 'resetUsage'
      } else if (this.actionMode === 'delete_bulk') {
        action = 'delete'
      } else if (this.actionMode === 'add_inbounds') {
        if (!this.editData.inboundTags.length) return
        action = 'patch'
        params = { addInbounds: [...this.editData.inboundTags] }
      } else {
        if (!this.editData.inboundTags.length) return
        action = 'patch'
        params = { removeInbounds: [...this.editData.inboundTags] }
      }
      const request = { target: resolved.target, action, params }
      const key = this.idemGuard.keyFor(request)
      const fingerprint = stableStringify(request)
      if (resolved.snapshot && this.isSnapshotExpired(resolved.snapshot)) {
        const replay = this.pendingReplay
        const allowed = !!replay
          && replay.key === key
          && replay.fingerprint === fingerprint
          && replay.selectionId === resolved.snapshot.selectionId
          && JSON.stringify(replay.excludeIds) === JSON.stringify(this.excludeIdsLocal)
        if (!allowed) {
          this.pendingReplay = null
          this.localSnapshot = null
          this.localSnapshotMode = ''
          this.snapshotError = this.$t('client.selectionExpired')
          this.$emit('selection-invalid')
          push.error({ title: this.$t('failed'), message: this.snapshotError })
          return
        }
      }
      this.loading = true
      this.errorMessage = ''
      this.applyState = ''
      try {
        const msg = await clientApi.batch(request as Parameters<typeof clientApi.batch>[0], key)
        if (!msg.success || !msg.obj) {
          const detail = clientError(msg, 'failed')
          this.errorMessage = detail.message
          if (isSelectionUnavailable(msg)) {
            this.pendingReplay = null
            this.localSnapshot = null
            this.localSnapshotMode = ''
            this.snapshotError = this.$t('client.selectionExpired')
            this.$emit('selection-invalid')
          } else if (resolved.snapshot && isUnknownOutcome(msg)) {
            this.pendingReplay = {
              key,
              fingerprint,
              selectionId: resolved.snapshot.selectionId,
              excludeIds: [...this.excludeIdsLocal],
            }
          } else {
            this.pendingReplay = null
          }
          push.error({ title: this.$t('failed'), message: detail.message })
          return
        }
        this.pendingReplay = null
        const apply = msg.obj.apply
        if (apply?.state === 'failed') {
          this.applyState = this.$t('client.applyFailed')
          this.errorMessage = apply.error || this.$t('client.applyFailed')
          this.done = true
          push.error({ title: this.$t('failed'), message: this.errorMessage })
        } else if (apply?.state === 'pending') {
          this.applyState = this.$t('client.applyPending')
          this.done = true
          push.success({ title: this.$t('success'), message: this.$t('client.applyPendingSaved') })
        } else {
          this.applyState = this.$t(apply?.state === 'applied' ? 'client.applyApplied' : 'client.applyNotRequired')
          this.done = true
          push.success({ title: this.$t('success'), message: this.$t('actions.editbulk') })
        }
        this.idemGuard.reset()
        this.$emit('done', { action, result: msg.obj })
      } finally {
        this.loading = false
      }
    },
  },
  beforeUnmount() {
    this.closedByUser = true
    this.snapshotSeq++
    this.rebindSeq++
    this.groupRemote.cancel()
    this.inboundRemote.cancel()
    if (this.searchTimer !== null) clearTimeout(this.searchTimer)
  },
}
</script>

<style scoped>
.bulk-risk-hint {
  margin: 0 0 10px;
  color: rgba(0, 0, 0, 0.65);
  font-size: 12px;
}
.bulk-limits-hint {
  margin-top: 8px;
  font-size: 12px;
  line-height: 18px;
  opacity: 0.65;
}

.bulk-dynamic {
  margin-top: 16px;
  padding-top: 16px;
  border-top: 1px solid rgba(128, 128, 128, 0.15);
}

.dynamic-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 12px;
  margin-top: 12px;
}

.duration-field {
  display: flex;
  gap: 8px;
  align-items: center;
}

.dynamic-error {
  margin-top: 8px;
  font-size: 12px;
  line-height: 18px;
  color: #ff4d4f;
}

@media (max-width: 575px) {
  .dynamic-grid {
    grid-template-columns: minmax(0, 1fr);
  }
}
</style>
