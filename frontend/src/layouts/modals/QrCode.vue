<template>
  <a-modal
    :open="visible"
    :width="modalWidth"
    :footer="null"
    :body-style="{ padding: '16px 20px 20px' }"
    wrap-class-name="qr-modal"
    @cancel="close"
  >
    <template #title>
      <div class="qr-title">
        <span class="qr-title-text">{{ $t('client.qrTitle') }}</span>
        <span
          v-if="client"
          class="qr-title-name"
          :title="client.name"
        >{{ client.name }}</span>
      </div>
    </template>

    <a-skeleton
      v-if="loading"
      active
      :paragraph="{ rows: 4 }"
    />
    <div
      v-else
      id="qrcode-modal"
      class="qr-body"
    >
      <a-tabs
        v-model:activeKey="tab"
        centered
        class="qr-tabs"
      >
        <a-tab-pane
          key="sub"
          :tab="$t('setting.sub')"
        >
          <div class="qr-panel">
            <div class="qr-controls">
              <a-segmented
                v-model:value="subFormat"
                :options="formatOptions"
                class="format-segmented"
              />
              <a-select
                v-model:value="subFormat"
                :options="formatOptions"
                class="format-select"
                :aria-label="$t('client.qrFormat')"
              />
            </div>

            <div class="qr-stage">
              <div
                class="qr-frame"
                :class="{ 'qr-frame-enlarged': enlarged }"
              >
                <QrcodeVue
                  v-if="qrValue"
                  :value="qrValue"
                  :size="qrSize"
                  :margin="4"
                  background="#ffffff"
                  foreground="#000000"
                  :style="{ cursor: copyable ? 'copy' : 'default' }"
                  :aria-label="$t('client.qrTitle')"
                  @click="onQrClick"
                />
              </div>
            </div>

            <div class="qr-actions">
              <a-button
                v-if="copyable"
                type="primary"
                @click="copyCurrent"
              >
                {{ $t('client.qrCopySub') }}
              </a-button>
              <span
                v-else
                class="qr-scan-only"
              >{{ $t('client.qrScanOnly') }}</span>
              <a-button
                type="text"
                @click="enlarged = !enlarged"
              >
                {{ enlarged ? $t('client.qrShrink') : $t('client.qrEnlarge') }}
              </a-button>
            </div>
          </div>
        </a-tab-pane>

        <a-tab-pane
          key="link"
          :tab="$t('client.links')"
        >
          <div class="qr-panel">
            <div
              v-if="clientLinks.length === 0"
              class="qr-empty"
            >
              {{ $t('client.qrNoLinks') }}
            </div>
            <template v-else>
              <div class="qr-controls">
                <a-select
                  v-if="clientLinks.length > 1"
                  v-model:value="linkIndex"
                  :options="linkOptions"
                  class="link-select"
                  :aria-label="$t('client.qrLink')"
                />
                <div
                  v-else
                  class="single-link-label"
                  :title="linkLabel(clientLinks[0], 0)"
                >
                  {{ linkLabel(clientLinks[0], 0) }}
                </div>
              </div>

              <div class="qr-stage">
                <div
                  class="qr-frame"
                  :class="{ 'qr-frame-enlarged': enlarged }"
                >
                  <QrcodeVue
                    :value="qrValue"
                    :size="qrSize"
                    :margin="4"
                    background="#ffffff"
                    foreground="#000000"
                    style="cursor: copy;"
                    :aria-label="$t('client.qrTitle')"
                    @click="copyCurrent"
                  />
                </div>
              </div>

              <div class="qr-actions">
                <a-button
                  type="primary"
                  @click="copyCurrent"
                >
                  {{ $t('client.qrCopyLink') }}
                </a-button>
                <a-button
                  type="text"
                  @click="enlarged = !enlarged"
                >
                  {{ enlarged ? $t('client.qrShrink') : $t('client.qrEnlarge') }}
                </a-button>
              </div>
            </template>
          </div>
        </a-tab-pane>
      </a-tabs>
    </div>
  </a-modal>
</template>

<script lang="ts">
import QrcodeVue from 'qrcode.vue'
import Data from '@/store/modules/data'
import Clipboard from 'clipboard'
import { i18n } from '@/locales'
import { push } from 'notivue'
import { Client, Link } from '@/types/clients'
import { linkMeta } from '@/utils/linkMeta'

type SubFormat = 'sub' | 'json' | 'clash' | 'singbox' | 'happ'

export default {
  components: { QrcodeVue },
  props: {
    id: { type: Number, required: true },
    visible: { type: Boolean, required: true },
  },
  emits: ['close'],
  data() {
    return {
      tab: 'sub' as 'sub' | 'link',
      subFormat: 'sub' as SubFormat,
      linkIndex: 0,
      enlarged: false,
      client: null as Client | null,
      loading: false,
      loadSeq: 0,
      viewportWidth: typeof window === 'undefined' ? 360 : window.innerWidth,
    }
  },
  computed: {
    modalWidth(): number {
      return Math.min(440, Math.max(280, this.viewportWidth - 24))
    },
    formatOptions(): { label: string, value: SubFormat }[] {
      return [
        { label: this.$t('client.qrFormatSub'), value: 'sub' },
        { label: 'JSON', value: 'json' },
        { label: 'Clash', value: 'clash' },
        { label: 'sing-box', value: 'singbox' },
        { label: 'Happ', value: 'happ' },
      ]
    },
    clientSub(): string {
      if (!this.client?.name) return ''
      return Data().subURI + this.client.name
    },
    clientLinks(): Link[] {
      return this.client?.links ?? []
    },
    linkOptions(): { label: string, value: number }[] {
      return this.clientLinks.map((link, index) => ({
        label: this.linkLabel(link, index),
        value: index,
      }))
    },
    selectedLink(): Link | null {
      return this.clientLinks[this.linkIndex] ?? null
    },
    formatValue(): string {
      const base = this.clientSub
      if (!base) return ''
      switch (this.subFormat) {
        case 'json': return base + '?format=json'
        case 'clash': return base + '?format=clash'
        case 'singbox': return this.singboxValue(base)
        case 'happ': return this.happValue(base)
        default: return base
      }
    },
    qrValue(): string {
      if (this.tab === 'link') return this.selectedLink?.uri ?? ''
      return this.formatValue
    },
    copyable(): boolean {
      if (this.tab === 'link') return this.qrValue !== ''
      return this.subFormat !== 'singbox' && this.subFormat !== 'happ' && this.qrValue !== ''
    },
    qrSize(): number {
      const cap = Math.max(160, this.viewportWidth - 128)
      return Math.min(this.enlarged ? 300 : 180, cap)
    },
  },
  watch: {
    visible(value: boolean) {
      if (value) this.load()
      else this.cancelLoad()
    },
    id() {
      if (this.visible) this.load()
    },
  },
  mounted() {
    window.addEventListener('resize', this.updateViewport)
  },
  beforeUnmount() {
    window.removeEventListener('resize', this.updateViewport)
  },
  methods: {
    close() {
      this.$emit('close')
    },
    updateViewport() {
      this.viewportWidth = window.innerWidth
    },
    cancelLoad() {
      this.loadSeq++
      this.loading = false
      this.client = null
    },
    async load() {
      const seq = ++this.loadSeq
      const id = this.$props.id
      this.loading = true
      // Never keep the previous client's QR visible while the next one loads.
      this.client = null
      this.tab = 'sub'
      this.subFormat = 'sub'
      this.linkIndex = 0
      this.enlarged = false
      try {
        const newData = await Data().loadClients(id)
        if (seq !== this.loadSeq || id !== this.$props.id) return
        this.client = newData
      } finally {
        if (seq === this.loadSeq) this.loading = false
      }
    },
    singboxValue(base: string): string {
      const url = base + '?format=json'
      return 'sing-box://import-remote-profile?url=' + encodeURIComponent(url) + '#' + (this.client?.name ?? '')
    },
    happValue(base: string): string {
      return 'happ://add/' + base + '?format=happ'
    },
    linkLabel(link: Link, index: number): string {
      const meta = linkMeta(link.uri)
      const typeLabel = link.type === 'local'
        ? this.$t('client.localLinks')
        : link.type === 'sub' ? this.$t('client.sub') : this.$t('client.external')
      const name = (link.remark ?? '').trim() || meta.remark
      const parts = [String(index + 1)]
      if (meta.protocol) parts.push(meta.protocol)
      if (name) parts.push(name)
      if (meta.endpoint) parts.push(meta.endpoint)
      return parts.length > 1 ? parts.join(' · ') : `${typeLabel} ${index + 1}`
    },
    onQrClick() {
      if (this.copyable) this.copyCurrent()
    },
    copyCurrent() {
      if (!this.copyable || !this.qrValue) return
      this.copyToClipboard(this.qrValue)
    },
    copyToClipboard(txt: string) {
      const hiddenButton = document.createElement('button')
      hiddenButton.className = 'clipboard-btn'
      document.body.appendChild(hiddenButton)

      const clipboard = new Clipboard('.clipboard-btn', {
        text: () => txt,
        container: document.getElementById('qrcode-modal') ?? undefined,
      })

      clipboard.on('success', () => {
        clipboard.destroy()
        push.success({
          message: i18n.global.t('success') + ': ' + i18n.global.t('copyToClipboard'),
          duration: 5000,
        })
      })

      clipboard.on('error', () => {
        clipboard.destroy()
        push.error({
          message: i18n.global.t('failed') + ': ' + i18n.global.t('copyToClipboard'),
          duration: 5000,
        })
      })

      hiddenButton.click()
      document.body.removeChild(hiddenButton)
    },
  },
}
</script>

<style scoped>
.qr-title {
  display: flex;
  align-items: baseline;
  gap: 8px;
  min-width: 0;
  padding-right: 24px;
}

.qr-title-text {
  flex: none;
}

.qr-title-name {
  min-width: 0;
  overflow: hidden;
  font-size: 13px;
  font-weight: 400;
  text-overflow: ellipsis;
  white-space: nowrap;
  opacity: 0.6;
}

.qr-body {
  overflow-x: hidden;
}

.qr-tabs :deep(.ant-tabs-nav) {
  margin-bottom: 8px;
}

.qr-panel {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 14px;
  max-height: calc(100vh - 230px);
  padding: 2px 0 4px;
  overflow-x: hidden;
  overflow-y: auto;
}

.qr-controls {
  display: flex;
  justify-content: center;
  width: 100%;
  min-width: 0;
}

.format-segmented {
  max-width: 100%;
}

.format-select {
  display: none;
  width: 100%;
  max-width: 280px;
}

.link-select {
  width: 100%;
  max-width: 340px;
}

.single-link-label {
  max-width: 100%;
  overflow: hidden;
  font-size: 13px;
  line-height: 20px;
  text-overflow: ellipsis;
  white-space: nowrap;
  opacity: 0.7;
}

.qr-stage {
  display: flex;
  justify-content: center;
  width: 100%;
}

.qr-frame {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  padding: 10px;
  line-height: 0;
  background: #fff;
  border-radius: 14px;
  box-shadow: 0 1px 4px rgba(0, 0, 0, 0.12);
}

.qr-frame :deep(canvas),
.qr-frame :deep(img) {
  display: block;
  max-width: 100%;
}

.qr-actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: center;
  gap: 8px;
}

.qr-scan-only,
.qr-empty {
  font-size: 13px;
  line-height: 20px;
  opacity: 0.6;
}

.qr-empty {
  padding: 24px 0;
}

@media (max-width: 576px) {
  .format-segmented {
    display: none;
  }

  .format-select {
    display: block;
  }

  .qr-panel {
    max-height: calc(100vh - 210px);
  }
}
</style>
