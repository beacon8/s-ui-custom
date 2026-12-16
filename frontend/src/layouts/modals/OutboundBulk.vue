<template>
  <a-modal
    :open="visible"
    :width="800"
    :title="$t('actions.addbulk') + ' ' + $t('objects.outbound')"
    @cancel="closeModal"
  >
    <div style="max-height: 70vh; overflow-y: auto;">
      <div
        v-if="errorMessage"
        class="outbound-batch-error"
      >
        {{ errorMessage }}
      </div>
      <a-form
        v-if="outbounds.length == 0"
        layout="vertical"
      >
        <a-row :gutter="[12, 12]">
          <a-col :span="24">
            <a-form-item
              :label="$t('client.sub')"
              style="margin-bottom: 0;"
            >
              <a-input
                v-model:value="link"
                dir="ltr"
                placeholder="http[s]://<domain>[:]<port>/<path>"
              />
            </a-form-item>
          </a-col>
          <a-col :span="24">
            <a-checkbox v-model:checked="addUrlTest">
              {{ $t('out.addUrlTest') }}
            </a-checkbox>
          </a-col>
          <a-col
            :span="24"
            style="text-align: center;"
          >
            <a-button
              type="primary"
              :loading="loading"
              @click="linkCheck"
            >
              {{ $t('submit') }}
            </a-button>
          </a-col>
        </a-row>
      </a-form>
      <a-table
        v-if="outbounds.length > 0"
        :data-source="outbounds"
        :loading="loading"
        :pagination="false"
        size="small"
        :row-key="(_record: Outbound, index?: number) => index ?? 0"
        :columns="[
          { title: '', key: 'check', width: 48 },
          { title: $t('type'), key: 'type', dataIndex: 'type' },
          { title: $t('objects.tag'), key: 'tag', dataIndex: 'tag' },
          { title: $t('out.addr'), key: 'server', dataIndex: 'server' },
          { title: $t('objects.tls'), key: 'tls', dataIndex: 'tls' },
        ]"
      >
        <template #bodyCell="{ column, record, index }">
          <template v-if="column.key === 'check'">
            <AppIcon
              v-if="outChecks[index] == 1"
              color="success"
              name="check"
            />
            <AppIcon
              v-else-if="outChecks[index] == 2"
              color="error"
              name="close"
            />
            <a-spin
              v-else-if="outChecks[index] == 3"
              size="small"
            />
            <AppIcon
              v-else
              name="help"
            />
          </template>
          <template v-else-if="column.key === 'type'">
            {{ record.type }}
          </template>
          <template v-else-if="column.key === 'tag'">
            {{ record.tag }}
          </template>
          <template v-else-if="column.key === 'tls'">
            {{ Object.hasOwn(record, 'tls') ? $t(record.tls?.enabled ? 'enable' : 'disable') : '-' }}
          </template>
          <template v-else-if="column.key === 'server'">
            {{ record.server }}{{ record.server_port ? ':' + record.server_port : '' }}
          </template>
        </template>
      </a-table>
    </div>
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
        :disabled="outbounds.length == 0"
        @click="saveChanges"
      >
        {{ $t('actions.save') }}
      </a-button>
    </template>
  </a-modal>
</template>

<script lang="ts">
import HttpUtils from '@/plugins/httputil'
import RandomUtil from '@/plugins/randomUtil';
import { push } from 'notivue'
import { createOutbound, Outbound } from '@/types/outbounds'
import {
  OUTBOUND_BATCH_MAX,
  buildOutboundBatchRequest,
  createOutboundBatch,
  createOutboundBatchGuard,
  parseOutboundBatchError,
  type OutboundBatchErrorDetail,
} from '@/outbounds/batch'

export default {
  props: {
    visible: { type: Boolean, required: true },
  },
  emits: ['close'],
  data() {
    return {
      loading: false,
      link: "",
      outbounds: <Outbound[]>[],
      outChecks: <number[]>[],
      addUrlTest: false,
      errorMessage: '',
      applyState: '',
      batchEpoch: 0,
      batchGuard: createOutboundBatchGuard(),
    }
  },
  watch: {
    visible(v) {
      if (v) {
        this.resetData()
      }
    },
  },
  methods: {
    resetData() {
      // Invalidate any in-flight linkCheck/saveChanges so a late response and
      // its finally cannot touch the reopened modal. The idempotency key is
      // kept per request payload so retrying the same batch stays idempotent.
      this.batchEpoch += 1
      this.outbounds = []
      this.outChecks = []
      this.link = ""
      this.addUrlTest = false
      this.loading = false
      this.errorMessage = ''
      this.applyState = ''
    },
    closeModal() {
      this.resetData()
      this.$emit('close')
    },
    async linkCheck() {
      const epoch = ++this.batchEpoch
      this.loading = true
      this.outbounds = []
      this.outChecks = []
      this.errorMessage = ''
      this.applyState = ''
      try {
        const msg = await HttpUtils.post<Outbound[]>('api/subConvert', { link: this.link })
        if (epoch !== this.batchEpoch) return
        if (msg.success && msg.obj?.length > 0) {
          const incoming = msg.obj.map((o: Outbound) => createOutbound(o.type, o))
          const next = [...incoming]
          if (this.addUrlTest) {
            const urlTestTag = "urltest-" + RandomUtil.randomSeq(3)
            next.push(createOutbound("urltest", {
              tag: urlTestTag,
              outbounds: incoming.map((o: Outbound) => o.tag),
              interrupt_exist_connections: false,
              interval: "30s"
            }))
          }
          this.outbounds = next
          this.outChecks = next.map(() => 0)
          if (next.length > OUTBOUND_BATCH_MAX) {
            this.errorMessage = this.$t('outboundBatch.limitExceeded', { max: OUTBOUND_BATCH_MAX })
            push.error({ title: this.$t('failed'), message: this.errorMessage })
          }
        }
      } finally {
        if (epoch === this.batchEpoch) this.loading = false
      }
    },
    showBatchFailure(detail: OutboundBatchErrorDetail) {
      const count = this.outbounds.length
      if (detail.saved) {
        // The rows were committed; only the post-commit apply/status step failed.
        this.outChecks = this.outbounds.map(() => 1)
        this.applyState = this.$t('outboundBatch.applyFailed', { count })
        this.errorMessage = this.applyState
        push.error({ title: this.$t('failed'), message: this.applyState })
        return
      }
      const conflicts = new Set<number>()
      const lines: string[] = []
      for (const issue of detail.issues) {
        if (typeof issue.index === 'number' && issue.index >= 0 && issue.index < count) {
          conflicts.add(issue.index)
        }
        if (lines.length < 5) {
          const reason = issue.message || detail.code || this.$t('failed')
          lines.push(typeof issue.index === 'number'
            ? this.$t('outboundBatch.issueLine', { index: issue.index + 1, reason })
            : reason)
        }
      }
      this.outChecks = this.outbounds.map((_, index) => conflicts.has(index) ? 2 : 0)
      if (detail.code === 'COMMIT_UNCERTAIN') {
        this.errorMessage = this.$t('outboundBatch.uncertain')
      } else if (lines.length > 0) {
        this.errorMessage = lines.join('; ') + (detail.issueCount > lines.length ? ' ...' : '')
      } else {
        this.errorMessage = detail.message
      }
      push.error({ title: this.$t('failed'), message: this.errorMessage })
    },
    async saveChanges() {
      if (!this.$props.visible || this.loading) return
      if (this.outbounds.length === 0) return
      if (this.outbounds.length > OUTBOUND_BATCH_MAX) {
        this.errorMessage = this.$t('outboundBatch.limitExceeded', { max: OUTBOUND_BATCH_MAX })
        push.error({ title: this.$t('failed'), message: this.errorMessage })
        return
      }
      const epoch = ++this.batchEpoch
      this.errorMessage = ''
      this.applyState = ''
      this.loading = true
      const request = buildOutboundBatchRequest(this.outbounds)
      const key = this.batchGuard.keyFor(request)
      this.outChecks = this.outbounds.map(() => 3)
      try {
        const msg = await createOutboundBatch(request, key)
        if (epoch !== this.batchEpoch) return
        if (!msg.success || !msg.obj) {
          this.showBatchFailure(parseOutboundBatchError(msg))
          return
        }
        const result = msg.obj
        if (result.saved !== true) {
          this.outChecks = this.outbounds.map(() => 0)
          this.errorMessage = this.$t('outboundBatch.uncertain')
          push.error({ title: this.$t('failed'), message: this.errorMessage })
          return
        }
        this.outChecks = this.outbounds.map(() => 1)
        const count = Number(result.count) || this.outbounds.length
        if (result.applied === true || result.core?.status === 'applied') {
          push.success({ title: this.$t('success'), message: this.$t('outboundBatch.saved', { count }) })
        } else {
          this.applyState = this.$t('outboundBatch.savedPending', { count })
          push.success({ title: this.$t('success'), message: this.applyState })
        }
      } finally {
        if (epoch === this.batchEpoch) this.loading = false
      }
    }
  },
}
</script>

<style scoped>
.outbound-batch-error {
  margin-bottom: 8px;
  padding: 6px 10px;
  border-radius: 4px;
  background: #fff2f0;
  border: 1px solid #ffccc7;
  color: #cf1322;
  font-size: 12px;
  word-break: break-word;
}
</style>
