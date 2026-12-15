<template>
  <a-modal
    :open="visible"
    :width="800"
    :title="$t('actions.addbulk')"
    @cancel="closeModal"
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
            :label="$t('count')"
            style="margin-bottom: 0;"
          >
            <a-input-number
              v-model:value="count"
              :min="1"
              :max="100"
              style="width: 100%"
            />
          </a-form-item>
        </a-col>
      </a-row>
      <a-row
        :gutter="[12, 12]"
        style="margin-bottom: 12px;"
      >
        <a-col
          :xs="24"
          :sm="16"
        >
          <a-form-item
            :label="$t('client.name')"
            style="margin-bottom: 0;"
          >
            <a-select
              v-model:value="namePattern"
              mode="tags"
              style="width: 100%"
            >
              <a-select-option
                v-for="p in patterns"
                :key="p.value"
                :value="p.value"
              >
                {{ p.title }}
              </a-select-option>
            </a-select>
          </a-form-item>
        </a-col>
      </a-row>
      <a-row
        :gutter="[12, 12]"
        style="margin-bottom: 12px;"
      >
        <a-col
          :xs="24"
          :sm="16"
        >
          <a-form-item
            :label="$t('client.desc')"
            style="margin-bottom: 0;"
          >
            <a-select
              v-model:value="descPattern"
              mode="tags"
              style="width: 100%"
            >
              <a-select-option
                v-for="p in patterns"
                :key="p.value"
                :value="p.value"
              >
                {{ p.title }}
              </a-select-option>
            </a-select>
          </a-form-item>
        </a-col>
      </a-row>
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
            :label="$t('client.group')"
            style="margin-bottom: 0;"
          >
            <a-auto-complete
              v-model:value="bulkData.group"
              :options="groupSelectOptions"
              @search="onGroupSearch"
              @popup-scroll="onGroupPopupScroll"
              style="width: 100%"
              allow-clear
            />
          </a-form-item>
        </a-col>
        <a-col
          :xs="24"
          :sm="12"
          :md="8"
        >
          <a-form-item
            :label="$t('stats.volume')"
            style="margin-bottom: 0;"
          >
            <a-input-number
              v-model:value="bulkData.Volume"
              :min="0"
              addon-after="GiB"
              style="width: 100%"
            />
          </a-form-item>
        </a-col>
        <a-col
          v-if="!(bulkData.delayStart && !bulkData.autoReset)"
          :xs="24"
          :sm="12"
          :md="8"
        >
          <DatePick
            :expiry="bulkData.expiry"
            :placeholder="$t('unlimited')"
            @submit="setDate"
          />
        </a-col>
      </a-row>
      <a-row
        :gutter="[12, 12]"
        align="middle"
        style="margin-bottom: 12px;"
      >
        <a-col
          :xs="24"
          :sm="12"
          :md="8"
        >
          <a-space>
            <a-switch v-model:checked="bulkData.delayStart" />
            <span>{{ $t('client.delayStart') }}</span>
          </a-space>
        </a-col>
        <a-col
          :xs="24"
          :sm="12"
          :md="8"
        >
          <a-space>
            <a-switch v-model:checked="bulkData.autoReset" />
            <span>{{ $t('client.autoReset') }}</span>
          </a-space>
        </a-col>
        <a-col
          v-if="bulkData.autoReset || bulkData.delayStart"
          :xs="24"
          :sm="12"
          :md="8"
        >
          <a-form-item
            :label="$t('client.resetDays')"
            style="margin-bottom: 0;"
          >
            <a-input-number
              v-model:value="bulkData.resetDays"
              :min="1"
              style="width: 100%"
            />
          </a-form-item>
        </a-col>
      </a-row>
      <a-row :gutter="[12, 12]">
        <a-col :span="24">
          <a-form-item
            :label="$t('client.inboundTags')"
            style="margin-bottom: 0;"
          >
            <a-flex
              gap="small"
              align="center"
            >
              <a-select
                v-model:value="clientInbounds"
                :options="inboundSelectOptions"
                :field-names="{ label: 'title', value: 'value' }"
                show-search
                :filter-option="false"
                :loading="inboundRemote.loading"
                @search="onInboundSearch"
                mode="multiple"
                style="width: 100%"
              />
              <a-tooltip :title="$t('all')">
                <a-button
                  :aria-label="$t('all')"
                  type="text"
                  @click="setAllInbounds"
                >
                  <template #icon>
                    <AppIcon name="set-all" />
                  </template>
                </a-button>
              </a-tooltip>
            </a-flex>
          </a-form-item>
        </a-col>
      </a-row>
    </a-form>
    <a-alert
      v-if="errorMessage"
      type="error"
      show-icon
      :message="errorMessage"
      style="margin-top: 8px;"
    />
    <a-alert
      v-if="applyState"
      type="info"
      show-icon
      :message="applyState"
      style="margin-top: 8px;"
    />
    <template #footer>
      <a-button
        type="default"
        @click="closeModal"
      >
        {{ $t('actions.close') }}
      </a-button>
      <a-button
        v-if="!done"
        type="primary"
        :loading="loading"
        @click="saveChanges"
      >
        {{ $t('actions.save') }}
      </a-button>
    </template>
  </a-modal>
</template>

<script lang="ts">
import DatePick from '@/components/DateTime.vue'
import { push } from 'notivue'
import RandomUtil from '@/plugins/randomUtil'
import { Client, createClient, randomConfigs } from '@/types/clients'
import { i18n } from '@/locales'
import clientApi, { IdempotencyGuard, clientError } from '@/clients/api'
import { buildCreateClientPayload } from '@/clients/diff'
import { useRemoteOptions } from '@/clients/useRemoteOptions'

// A name or description is built from literal text and generator tokens picked
// out of `patterns`.
interface PatternToken {
  title: string
  value: string
}
type PatternPart = string | PatternToken

export default {
  components: { DatePick },
  props: {
    visible: { type: Boolean, required: true },
  },
  emits: ['close', 'refresh'],
  data() {
    return {
      count: 1,
      clients: <Client[]>[],
      bulkData: {
        name: <PatternPart[]>[],
        desc: <PatternPart[]>[],
        group: '',
        clientInbounds: <number[]>[],
        expiry: 0,
        Volume: 0,
        delayStart: false,
        autoReset: false,
        resetDays: 0,
      },
      patterns: [
        { title: i18n.global.t("bulk.random"), value: "random" },
        { title: i18n.global.t("bulk.order"), value: "order" },
      ],
      loading: false,
      errorMessage: '',
      applyState: '',
      done: false,
      inboundRemote: useRemoteOptions('inbound'),
      groupRemote: useRemoteOptions('group'),
      idemGuard: new IdempotencyGuard(),
      pendingFormKey: '',
      pendingRequest: null as null | { action: 'create', params: { items: Record<string, unknown>[] } },
    }
  },
  computed: {
    clientInbounds: {
      get(): number[] { return [...(this.bulkData.clientInbounds ?? [])] },
      set(v: number[]) {
        const next = (v ?? []).map(Number).filter(id => Number.isInteger(id) && id > 0)
        const current = this.bulkData.clientInbounds ?? []
        const nextSet = new Set(next)
        const kept = current.filter(id => nextSet.has(id))
        const added = next.filter(id => !current.includes(id))
        this.bulkData.clientInbounds = [...kept, ...added]
      },
    },
    inboundSelectOptions(): { title: string, value: number }[] {
      return this.inboundRemote.options.map((o: { value: number | string, label: string }) => ({ title: o.label, value: Number(o.value) }))
    },
    groupSelectOptions(): { value: string }[] {
      const list = this.groupRemote.options.map((o: { value: number | string }) => ({ value: String(o.value) }))
      if (this.bulkData.group && !list.some((o: { value: string }) => o.value === this.bulkData.group)) {
        list.unshift({ value: this.bulkData.group })
      }
      return list
    },
    namePattern: {
      get(): string[] {
        return this.bulkData.name.map(p => typeof p === 'object' ? p.value : p)
      },
      set(vals: string[]) {
        this.bulkData.name = vals.map(v => this.patterns.find(p => p.value === v) ?? v)
      },
    },
    descPattern: {
      get(): string[] {
        return this.bulkData.desc.map(p => typeof p === 'object' ? p.value : p)
      },
      set(vals: string[]) {
        this.bulkData.desc = vals.map(v => this.patterns.find(p => p.value === v) ?? v)
      },
    },
  },
  watch: {
    visible(newValue) {
      if (newValue) {
        this.resetData()
        void this.inboundRemote.searchNow('')
        void this.groupRemote.searchNow('')
      }
    },
  },
  methods: {
    resetData() {
      this.count = 1
      this.clients = []
      this.errorMessage = ''
      this.applyState = ''
      this.done = false
      this.loading = false
      this.idemGuard.reset()
      this.pendingFormKey = ''
      this.pendingRequest = null
      this.bulkData = {
        name: [this.patterns[1], "-", this.patterns[0]],
        desc: [],
        group: '',
        clientInbounds: [],
        expiry: 0,
        Volume: 0,
        delayStart: false,
        autoReset: false,
        resetDays: 0,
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
    closeModal() {
      this.$emit('close')
    },
    async saveChanges() {
      if (!this.$props.visible || this.loading || this.done) return
      if (this.bulkData.name.findIndex(n => typeof(n) == 'object') == -1) {
        push.error(i18n.global.t('error.dplData'))
        return
      }
      this.errorMessage = ''
      this.applyState = ''
      const formKey = JSON.stringify({ count: this.count, bulkData: this.bulkData })
      let request = this.pendingRequest
      if (!request || this.pendingFormKey !== formKey) {
        this.clients = []
        for(let i=0;i<this.count;i++){
          const name = this.genByPattern(this.bulkData.name, i)
          this.clients.push(createClient({
            enable: true,
            name: name,
            config: randomConfigs(name),
            inbounds: this.bulkData.clientInbounds.length > 0 ? [...this.bulkData.clientInbounds] : [],
            links: [],
            volume: this.bulkData.Volume*(1024 ** 3),
            expiry: (this.bulkData.delayStart && !this.bulkData.autoReset) ? 0 : this.bulkData.expiry,
            up: 0,
            down: 0,
            desc: this.genByPattern(this.bulkData.desc, i),
            group: this.bulkData.group,
            delayStart: this.bulkData.delayStart,
            autoReset: this.bulkData.autoReset,
            resetDays: this.bulkData.resetDays,
          }))
        }
        // Only the generated batch itself can be checked locally; existing
        // names are validated by the atomic server create.
        if (new Set(this.clients.map(c => c.name)).size !== this.clients.length) {
          push.error(i18n.global.t('error.dplData') + ": " + i18n.global.t('client.name'))
          return
        }
        const items = this.clients.map(c => buildCreateClientPayload(c))
        request = { action: 'create' as const, params: { items } }
        this.pendingFormKey = formKey
        this.pendingRequest = request
      }
      // Same form retry after a lost response reuses the generated payload and
      // key, so the server can deduplicate the atomic create.
      const key = this.idemGuard.keyFor(request)
      this.loading = true
      try {
        const msg = await clientApi.batch(request, key)
        if (!msg.success || !msg.obj) {
          const detail = clientError(msg, 'failed')
          this.errorMessage = detail.message
          push.error({ title: this.$t('failed'), message: detail.message })
          return
        }
        const apply = msg.obj.apply
        if (apply?.state === 'failed') {
          this.applyState = this.$t('client.applyFailed')
          this.done = true
          this.errorMessage = apply.error || this.$t('client.applyFailed')
          push.error({ title: this.$t('failed'), message: this.errorMessage })
        } else if (apply?.state === 'pending') {
          this.applyState = this.$t('client.applyPending')
          this.done = true
          push.success({ title: this.$t('success'), message: this.$t('client.applyPendingSaved') })
        } else {
          this.applyState = this.$t(apply?.state === 'applied' ? 'client.applyApplied' : 'client.applyNotRequired')
          this.done = true
          push.success({ title: this.$t('success'), message: this.$t('actions.addbulk') })
        }
        this.idemGuard.reset()
        this.pendingFormKey = ''
        this.pendingRequest = null
        this.$emit('refresh')
      } finally {
        this.loading = false
      }
    },
    genByPattern(pattern: PatternPart[], order :number){
      if (pattern.length == 0) return RandomUtil.randomSeq(8)
      let result = ''
      pattern.forEach(p => {
        switch(typeof p){
          case 'object':
            switch(p.value){
              case "random":
                result += RandomUtil.randomSeq(8)
                break
              case "order":
                result += order+1
            }
            break
          default:
            result += p
        }
      })
      return result
    },
    setDate(v:number){
      this.bulkData.expiry = v
    },
    async setAllInbounds() {
      try {
        const all = await this.inboundRemote.fetchAll()
        const unique = Array.from(new Set(
          all.map(option => Number(option.value)).filter(id => Number.isInteger(id) && id > 0),
        )).sort((a, b) => a - b)
        this.bulkData.clientInbounds = unique
        await this.inboundRemote.resolveIds(unique)
      } catch (error) {
        push.error({ title: i18n.global.t('failed'), message: error instanceof Error ? error.message : String(error) })
      }
    }
  },
  beforeUnmount() {
    this.inboundRemote.cancel()
    this.groupRemote.cancel()
  },
}

</script>
