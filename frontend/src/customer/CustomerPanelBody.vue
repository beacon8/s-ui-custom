<template>
  <a-spin :spinning="loading">
    <div v-if="kind === 'group'" class="panel-single">
      <p class="panel-note">
        扫码导入整组订阅，包含组内全部可交付线路。
      </p>
      <img
        v-if="groupQr"
        class="qr-large"
        :src="groupQr"
        alt="整组订阅二维码"
      >
      <a-empty
        v-else
        description="暂无整组订阅二维码"
      />
      <CustomerCopyButton
        block
        :text="groupSubUrl"
        label="复制整组订阅"
      />
    </div>

    <template v-else>
      <div
        v-if="detail"
        class="member-meta"
      >
        <span>{{ detail.lineCount }} 条线路</span>
        <template v-if="createdAt > 0">
          <span class="meta-sep">·</span>
          <span>建于 {{ formatDate(createdAt) }}</span>
        </template>
      </div>
      <a-tabs
        v-model:activeKey="activeTab"
        class="panel-tabs"
      >
        <a-tab-pane
          key="lines"
          tab="线路二维码"
        >
          <template v-if="detail && detail.lines.length">
            <div class="line-grid">
              <a-card
                v-for="line in detail.lines"
                :key="line.url"
                size="small"
                class="line-card"
              >
                <div class="line-name">
                  {{ line.name }}
                </div>
                <a-space
                  wrap
                  :size="[4, 4]"
                  class="line-tags"
                >
                  <a-tag color="blue">
                    {{ line.protocol }}
                  </a-tag>
                  <a-tag v-if="line.transport">
                    {{ line.transport }}
                  </a-tag>
                  <a-tag v-if="line.security && line.security !== 'NONE'">
                    {{ line.security }}
                  </a-tag>
                </a-space>
                <div class="line-endpoint">
                  {{ formatEndpoint(line.host, line.port) }}
                </div>
                <img
                  v-if="line.qr"
                  class="qr-line"
                  :src="line.qr"
                  :alt="line.name + '二维码'"
                >
                <CustomerCopyButton
                  size="small"
                  block
                  :text="line.url"
                  label="复制本条链接"
                  :aria-label="'复制 ' + line.name + ' 的链接'"
                />
              </a-card>
            </div>
          </template>
          <a-empty
            v-else
            description="暂无可用线路"
          />
        </a-tab-pane>
        <a-tab-pane
          key="subscription"
          tab="个人订阅码"
        >
          <div class="panel-single">
            <p class="panel-note">
              扫一次即可导入该成员的全部线路。
            </p>
            <img
              v-if="detail && detail.subQr"
              class="qr-large"
              :src="detail.subQr"
              :alt="(detail.customerName || detail.clientName) + '个人订阅二维码'"
            >
            <a-empty
              v-else
              description="暂无个人订阅二维码"
            />
            <CustomerCopyButton
              block
              :text="detail ? detail.subUrl : ''"
              label="复制个人订阅"
              :aria-label="'复制 ' + (detail ? (detail.customerName || detail.clientName) : '') + ' 的个人订阅'"
              :disabled="!detail"
            />
          </div>
        </a-tab-pane>
      </a-tabs>
    </template>
  </a-spin>
</template>

<script lang="ts" setup>
import { ref } from 'vue'
import CustomerCopyButton from './CustomerCopyButton.vue'
import { formatDate } from './format'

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

defineProps<{
  kind: 'group' | 'member'
  loading: boolean
  groupSubUrl: string
  groupQr: string
  detail: CustomerDetail | null
  createdAt: number
}>()

const activeTab = ref('lines')

function formatEndpoint(host: string, port: number): string {
  const value = String(host || '').trim()
  const formatted = value.includes(':') && !value.startsWith('[') ? `[${value}]` : value
  return port > 0 ? `${formatted}:${port}` : formatted
}
</script>

<style scoped>
.panel-tabs :deep(.ant-tabs-nav) {
  margin-bottom: 14px;
}
.member-meta {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  color: rgba(0, 0, 0, 0.45);
  font-size: 13px;
  font-variant-numeric: tabular-nums;
}
.meta-sep {
  color: rgba(0, 0, 0, 0.25);
}
.line-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(230px, 1fr));
  gap: 12px;
}
.line-card {
  min-width: 0;
}
.line-name {
  margin-bottom: 6px;
  font-weight: 600;
  overflow-wrap: anywhere;
}
.line-tags {
  margin-bottom: 4px;
}
.line-endpoint {
  margin-bottom: 8px;
  color: rgba(0, 0, 0, 0.65);
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12px;
  overflow-wrap: anywhere;
}
.qr-line {
  display: block;
  width: min(100%, 200px);
  margin: 8px auto;
  image-rendering: pixelated;
}
.qr-large {
  display: block;
  width: min(100%, 240px);
  margin: 16px auto;
  image-rendering: pixelated;
}
.panel-single {
  max-width: 360px;
  margin: 0 auto;
}
.panel-note {
  margin-bottom: 4px;
  color: rgba(0, 0, 0, 0.45);
  font-size: 13px;
  text-align: center;
}
@media (max-width: 640px) {
  .line-grid {
    grid-template-columns: 1fr;
  }
  .qr-line {
    width: min(100%, 210px);
  }
}
</style>
