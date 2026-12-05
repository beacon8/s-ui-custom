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
        <a-row
          v-if="actionMode === 'change_limits'"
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
                v-model:value="editData.inboundTags"
                :options="inboundTags"
                :field-names="{ label: 'title', value: 'value' }"
                mode="multiple"
                style="width: 100%"
              />
            </a-form-item>
          </a-col>
        </a-row>
      </a-form>
    </a-card>

    <!-- Section two: Clients (like init users in Inbound modal) -->
    <Users
      :clients="clients"
      :data="selectedClients"
      show-preselected
      :preselected-count="preselectedCount"
    />

    <template #footer>
      <a-button
        type="default"
        @click="closeModal"
      >
        {{ $t('actions.close') }}
      </a-button>
      <a-button
        type="primary"
        :loading="loading"
        :disabled="loading || !canSave"
        @click="saveChanges"
      >
        <template v-if="isPreselected">{{ $t('bulk.saveSelected', { n: targetCount }) }}</template>
        <template v-else>{{ $t('actions.save') }}</template>
      </a-button>
    </template>
  </a-modal>
</template>

<script lang="ts">
import Users from '@/components/Users.vue'
import { i18n } from '@/locales'
import { push } from 'notivue'
import Data from '@/store/modules/data';
import { Client } from '@/types/clients';
import type { PropType } from 'vue'

// An inbound the clients can be attached to, as the parent lists them.
interface InboundTag {
  title: string
  value: number
}

// Mirrors the single-client rate limit and validation in Client.vue.
const RATE_MAX = 17179
const DYNAMIC_SECONDS_MAX = 2592000

export default {
  components: { Users },
  props: {
    visible: { type: Boolean, required: true },
    clients: { type: Array as PropType<Client[]>, required: true },
    inboundTags: { type: Array as PropType<InboundTag[]>, required: true },
    // Client ids ticked in the table, including other pages.
    selectedIds: { type: Array as PropType<number[]>, default: () => [] },
  },
  emits: ['close'],
  data() {
    return {
      loading: false,
      RATE_MAX,
      DYNAMIC_SECONDS_MAX,
      actionMode: 'change_limits',
      actionModes: [
        { title: i18n.global.t('bulk.changeLimits'), value: 'change_limits' },
        { title: i18n.global.t('bulk.addInbounds'), value: 'add_inbounds' },
        { title: i18n.global.t('bulk.removeInbounds'), value: 'remove_inbounds' },
        { title: i18n.global.t('actions.delbulk'), value: 'delete_bulk' },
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
      selectedClients: {
        model: 'none',
        // Group names when picking by group, client ids when picking clients.
        values: [] as (string | number)[],
      },
    }
  },
  computed: {
    preselectedIdSet(): Set<number> {
      return new Set(this.selectedIds ?? [])
    },
    preselectedClients(): Client[] {
      return this.clients.filter((c: Client) => c.id != undefined && this.preselectedIdSet.has(c.id))
    },
    preselectedCount(): number {
      return this.preselectedClients.length
    },
    isPreselected(): boolean {
      return this.selectedClients.model === 'preselected'
    },
    hasLimitInput(): boolean {
      return [this.editData.maxConns, this.editData.ipLimit, this.editData.upMbps, this.editData.downMbps]
        .some(v => v !== null && v !== undefined)
    },
    targetCount(): number {
      return this.isPreselected ? this.preselectedCount : this.getTargetClients().length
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
      if (this.targetCount === 0) return false
      if (this.actionMode === 'change_limits') {
        return Number(this.editData.addDays ?? 0) !== 0
          || Number(this.editData.addVolume ?? 0) !== 0
          || this.editData.enableMode !== 'keep'
          || this.hasLimitInput
          || this.editData.dynamicMode !== 'keep'
      }
      if (this.actionMode === 'delete_bulk') return true
      return this.editData.inboundTags.length > 0
    },
  },
  watch: {
    visible(newVal) {
      if (newVal) {
        this.actionMode = 'change_limits'
        this.loading = false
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
        // Ticked users are the obvious target: no need to re-pick them.
        this.selectedClients = {
          model: this.preselectedCount > 0 ? 'preselected' : 'none',
          values: [],
        }
      }
    },
  },
  methods: {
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
    },
    onDynamicModeChange() {
      // Prefill a valid rule the first time "enable" is chosen. Switching back
      // to keep still omits the policy from the request.
      if (this.editData.dynamicMode === 'enable' && !(Number(this.editData.dynamicThreshold ?? 0) > 0)) {
        this.editData.dynamicThreshold = 100
        this.editData.dynamicTriggerValue = 1
        this.editData.dynamicTriggerUnit = 'minutes'
        this.editData.dynamicLimit = 30
        this.editData.dynamicLimitValue = 10
        this.editData.dynamicLimitUnit = 'minutes'
      }
    },
    closeModal() {
      this.$emit('close')
    },
    getTargetClients(): Client[] {
      const clients = this.clients ?? []
      switch (this.selectedClients.model) {
        case 'all':
          return clients
        case 'preselected':
          return this.preselectedClients
        case 'group':
          return clients
            .filter(c => this.selectedClients.values.includes(c.group))
        case 'client':
          return clients.filter(c => c.id != undefined && this.selectedClients.values.includes(c.id))
        default:
          return []
      }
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
    async saveChanges() {
      if (this.loading || !this.canSave) return
      const invalid = this.validateLimits()
      if (invalid) {
        push.error({ title: this.$t('failed'), message: invalid })
        return
      }
      if (this.dynamicError) {
        push.error({ title: this.$t('failed'), message: this.dynamicError })
        return
      }
      this.loading = true
      try {
        // Deep copies. getTargetClients returns the store's own objects, so the
        // edits below were applied to the live list the moment they were typed:
        // a cancelled dialog, or a save that failed, left the table showing
        // values that were never written.
        const targetClients: Client[] = JSON.parse(JSON.stringify(this.getTargetClients()))
        if (this.isPreselected) {
          // The table may have refreshed while the dialog was open; never let
          // a stale tick list turn into a partial or empty update.
          const missing = (this.selectedIds ?? []).filter(id => !this.clients.some(c => c.id === id))
          if (missing.length > 0 || targetClients.length === 0) {
            push.error({ title: this.$t('failed'), message: this.$t('bulk.missingTarget') })
            return
          }
        }
        switch (this.actionMode) {
          case 'change_limits': {
            // Only the fields the administrator filled in are sent. The server
            // merges them inside its transaction, so a renewal or rename saved
            // by another window meanwhile is not overwritten.
            const ids = targetClients
              .map((c: Client) => c.id)
              .filter((id): id is number => id != undefined)
            const payload: Record<string, unknown> = { ids }
            if (Number(this.editData.addDays ?? 0) !== 0) payload.addDays = Number(this.editData.addDays)
            if (Number(this.editData.addVolume ?? 0) !== 0) payload.addVolume = Number(this.editData.addVolume)
            if (this.editData.maxConns !== null && this.editData.maxConns !== undefined) payload.maxConns = Math.floor(Number(this.editData.maxConns))
            if (this.editData.ipLimit !== null && this.editData.ipLimit !== undefined) payload.ipLimit = Math.floor(Number(this.editData.ipLimit))
            if (this.editData.upMbps !== null && this.editData.upMbps !== undefined) payload.upMbps = Math.floor(Number(this.editData.upMbps))
            if (this.editData.downMbps !== null && this.editData.downMbps !== undefined) payload.downMbps = Math.floor(Number(this.editData.downMbps))
            if (this.editData.enableMode !== 'keep') payload.enable = this.editData.enableMode === 'enable'
            // Keep omits the whole policy; enable sends the complete rule;
            // disable is an explicit release so the running cap is dropped.
            if (this.editData.dynamicMode === 'enable') {
              payload.dynamicDown = {
                enabled: true,
                thresholdMbps: Math.floor(Number(this.editData.dynamicThreshold)),
                triggerSeconds: this.dynamicTriggerSeconds,
                limitMbps: Math.floor(Number(this.editData.dynamicLimit)),
                limitSeconds: this.dynamicLimitSeconds,
              }
            } else if (this.editData.dynamicMode === 'disable') {
              payload.dynamicDown = { enabled: false }
            }
            const success = await Data().save('clients', 'editbulk', payload)
            if (success) this.closeModal()
            return
          }
          case 'add_inbounds':
            targetClients.forEach((c: Client) => {
              this.editData.inboundTags.forEach((t: number) => {
                if (!c.inbounds.includes(t)) {
                  c.inbounds.push(t)
                }
              })
              c.inbounds = c.inbounds.sort()
            })
            break
          case 'remove_inbounds':
            targetClients.forEach((c: Client) => {
              c.inbounds = c.inbounds.filter((i: number) => !this.editData.inboundTags.includes(i))
            })
            break
          case 'delete_bulk': {
            const success = await Data().save("clients", "delbulk", targetClients.map((c: Client) => c.id))
            if (success) this.closeModal()
            return
          }
        }
        const success = await Data().save("clients", 'editbulk', targetClients)
        if (success) this.closeModal()
      } finally {
        this.loading = false
      }
    },
  },
}
</script>

<style scoped>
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
