<template>
  <a-modal
    :open="visible"
    :width="800"
    @cancel="closeModal"
  >
    <template #title>
      <a-flex
        justify="space-between"
        align="center"
        style="padding-right: 24px;"
      >
        <span>
          {{ $t('actions.' + title) + " " + $t('objects.inbound') }}
          <a-tag
            v-if="dirty"
            color="orange"
            style="margin-left: 8px;"
          >
            {{ $t('ui.unsaved') }}
          </a-tag>
        </span>
        <DocLink
          v-if="ready"
          section="inbound"
          :type="inbound.type"
        />
      </a-flex>
    </template>
    <a-skeleton
      v-if="loading"
      active
      :paragraph="{ rows: 6 }"
    />
    <a-alert v-if="loadError" type="error" show-icon :message="loadError">
      <template #action>
        <a-button size="small" @click="updateData(id)">{{ $t('ui.dbAdmin.refresh') }}</a-button>
      </template>
    </a-alert>
    <div
      v-if="ready"
      v-show="!loading"
      style="max-height: 70vh; overflow-y: auto; padding-right: 4px;"
    >
      <a-alert v-if="saveError" type="error" show-icon :message="saveError" style="margin-bottom: 12px;" />
      <a-form layout="vertical" :disabled="saving">
        <a-row :gutter="[12, 12]">
          <a-col
            :xs="24"
            :sm="12"
            :md="8"
          >
            <a-form-item
              :label="$t('type')"
              style="margin-bottom: 0;"
            >
              <a-select
                v-model:value="inbound.type"
                :options="inTypeOrder.map(key => ({ title: key, value: inTypes[key] }))"
                :field-names="{ label: 'title', value: 'value' }"
                style="width: 100%"
                @change="changeType"
              />
            </a-form-item>
          </a-col>
          <a-col
            :xs="24"
            :sm="12"
            :md="8"
          >
            <a-form-item
              :label="$t('objects.tag')"
              style="margin-bottom: 0;"
            >
              <a-input v-model:value="inbound.tag" />
            </a-form-item>
          </a-col>
        </a-row>
        <a-tabs
          v-if="HasInData.includes(inbound.type)"
          v-model:activeKey="side"
          centered
        >
          <a-tab-pane
            key="s"
            :tab="$t('in.sSide')"
          />
          <a-tab-pane
            key="c"
            :tab="$t('in.cSide')"
          />
        </a-tabs>
        <div
          v-show="side === 's'"
          style="margin-top: 10px;"
        >
          <Listen
            v-if="!NoListen.includes(inbound.type)"
            :key="'listen:' + inbound.type"
            :data="inbound"
            :in-tags="inTags"
            remote-options
            :options-active="visible && side === 's'"
          />
          <ProxyProtocolOptions
            v-if="ProxyProtocolTypes.includes(inbound.type)"
            :data="inbound"
          />
          <Direct
            v-if="inbound.type == inTypes.Direct"
            :data="inbound"
          />
          <Shadowsocks
            v-if="inbound.type == inTypes.Shadowsocks"
            direction="in"
            :data="inbound"
          />
          <Snell
            v-if="inbound.type == inTypes.Snell"
            direction="in"
            :data="inbound"
          />
          <Cloudflared
            v-if="inbound.type == inTypes.Cloudflared"
            :data="inbound"
          />
          <Hysteria
            v-if="inbound.type == inTypes.Hysteria"
            direction="in"
            :data="inbound"
          />
          <Hysteria2
            v-if="inbound.type == inTypes.Hysteria2"
            direction="in"
            :data="inbound"
          />
          <Naive
            v-if="inbound.type == inTypes.Naive"
            direction="in"
            :data="inbound"
          />
          <ShadowTls
            v-if="inbound.type == inTypes.ShadowTLS"
            direction="in"
            :data="inbound"
          />
          <Tuic
            v-if="inbound.type == inTypes.TUIC"
            direction="in"
            :data="inbound"
          />
          <Tun
            v-if="inbound.type == inTypes.Tun"
            :data="inbound"
          />
          <AnyTls
            v-if="inbound.type == inTypes.AnyTls"
            :data="inbound"
            direction="in"
          />
          <TProxy
            v-if="inbound.type == inTypes.TProxy"
            :inbound="inbound"
          />
          <Transport
            v-if="Object.hasOwn(inbound,'transport')"
            :data="inbound"
          />
          <InboundClientSelection
            v-if="hasUser"
            :key="inbound.type"
            v-model="clientScope"
            :active="visible && side === 's'"
          />
          <InTls
            v-if="HasTls.includes(inbound.type)"
            :key="'tls:' + inbound.type"
            :inbound="inbound"
            :tls-configs="tlsConfigs"
            remote-options
            :options-active="visible && side === 's'"
          />
          <Multiplex
            v-if="MuxAvailable.includes(inbound.type)"
            direction="in"
            :data="inbound"
          />
        </div>
        <div
          v-if="HasInData.includes(inbound.type)"
          v-show="side === 'c'"
          style="margin-top: 10px;"
        >
          <OutJsonVue
            :in-data="inbound"
            :type="inbound.type"
          />
          <!-- The guard tests the inbound for multiplex support but the form
               edits the client block, which only exists once out_json is
               initialised. -->
          <Multiplex
            v-if="Object.hasOwn(inbound,'multiplex') && inbound.out_json"
            direction="out"
            :data="inbound.out_json"
          />
          <Dial
            v-if="inbound.out_json"
            :key="inbound.type"
            :dial="inbound.out_json"
            mode="basics"
            :options-active="visible && side === 'c'"
          />
          <a-card
            size="small"
            :title="$t('in.exportTitle')"
            style="margin-top: 12px;"
          >
            <template #extra>
              <a-button
                type="primary"
                size="small"
                :aria-label="$t('in.addExportLine')"
                @click="add_addr"
              >
                <template #icon>
                  <AppIcon name="plus" />
                </template>
                {{ $t('in.addExportLine') }}
              </a-button>
            </template>
            <div class="export-hint">
              {{ $t('in.exportHint') }}
            </div>
            <div
              v-for="(addr, index) in inbound.addrs"
              :key="index"
              class="export-line"
            >
              <a-flex
                align="center"
                gap="small"
                style="margin-bottom: 8px;"
              >
                <span class="export-line-title">{{ $t('in.exportLine') }} #{{ index + 1 }}</span>
                <a-button
                  type="text"
                  size="small"
                  :disabled="index === 0"
                  :aria-label="$t('in.moveUp')"
                  @click="moveAddr(index, -1)"
                >↑</a-button>
                <a-button
                  type="text"
                  size="small"
                  :disabled="index === (inbound.addrs?.length ?? 1) - 1"
                  :aria-label="$t('in.moveDown')"
                  @click="moveAddr(index, 1)"
                >↓</a-button>
                <a-button
                  type="text"
                  danger
                  size="small"
                  :aria-label="$t('actions.del')"
                  @click="inbound.addrs?.splice(index, 1)"
                >
                  <template #icon>
                    <AppIcon
                      name="delete"
                      color="error"
                    />
                  </template>
                </a-button>
              </a-flex>
              <AddrVue
                :addr="addr"
                :has-tls="HasTls.includes(inbound.type)"
                :name-error="addrNameError(addr)"
                :server-error="addrServerError(addr)"
                :port-error="addrPortError(addr)"
              />
            </div>
            <a-divider style="margin: 14px 0 10px;" />
            <div class="export-preview">
              <div class="export-preview-title">
                {{ $t('in.exportPreview') }}
              </div>
              <a-alert
                v-if="!inbound.addrs?.length"
                type="info"
                show-icon
                :message="exportDefaultHint"
              />
              <template v-else>
                <a-alert
                  v-if="!addrsValid"
                  type="warning"
                  show-icon
                  :message="$t('in.exportInvalidHint')"
                  style="margin-bottom: 8px;"
                />
                <div
                  v-for="(row, index) in exportPreviewRows"
                  :key="index"
                  class="export-preview-row"
                  :class="{ 'is-invalid': row.error }"
                >
                  <span class="export-preview-index">{{ index + 1 }}.</span>
                  <span class="export-preview-value">{{ row.value }}</span>
                  <span
                    v-if="row.error"
                    class="export-preview-error"
                  >{{ row.error }}</span>
                </div>
              </template>
            </div>
            <a-divider style="margin: 14px 0 10px;" />
            <a-flex
              v-if="id > 0"
              justify="end"
              gap="small"
              wrap
            >
              <a-button
                :loading="relaySaving"
                :disabled="!addrsValid"
                @click="saveAsRelayPlan"
              >
                {{ $t('in.saveRelayPlan') }}
              </a-button>
              <a-button
                type="primary"
                :loading="relaySaving"
                :disabled="!addrsValid"
                @click="saveInboundRelayDefaults"
              >
                {{ $t('in.saveInboundRelay') }}
              </a-button>
            </a-flex>
          </a-card>
        </div>
      </a-form>
    </div>
    <template #footer>
      <a-button
        type="default"
        @click="closeModal"
      >
        {{ $t('actions.close') }}
      </a-button>
      <!-- validate has been a computed property all along with no caller, so
           an inbound with no tag or a port outside 1-65535 was saved and the
           failure only surfaced when sing-box refused to start. -->
      <a-button
        type="primary"
        :loading="loading || saving"
        :disabled="!ready || saving || !validate || (!dirty && id > 0)"
        @click="saveChanges"
      >
        {{ $t('actions.save') }}
      </a-button>
    </template>
  </a-modal>
</template>

<script lang="ts">
import { PropType } from 'vue'
import { InTypes, createInbound, type Addr, type Inbound, type ShadowTLS } from '@/types/inbounds'
import { newInboundProxyProtocol, proxyProtocolDefaults, proxyProtocolMode } from '@/utils/proxyProtocol'
import { tls } from '@/types/tls'
import DocLink from '@/components/DocLink.vue'
import RandomUtil from '@/plugins/randomUtil'
import Dial from '@/components/Dial.vue'
import Listen from '@/components/Listen.vue'
import Direct from '@/components/protocols/Direct.vue'
import InboundClientSelection from './InboundClientSelection.vue'
import type { InboundClientScope } from './inboundOptions'
import Shadowsocks from '@/components/protocols/Shadowsocks.vue'
import Snell from '@/components/protocols/Snell.vue'
import Cloudflared from '@/components/protocols/Cloudflared.vue'
import Hysteria from '@/components/protocols/Hysteria.vue'
import Hysteria2 from '@/components/protocols/Hysteria2.vue'
import Naive from '@/components/protocols/Naive.vue'
import ShadowTls from '@/components/protocols/ShadowTls.vue'
import Tuic from '@/components/protocols/Tuic.vue'
import Tun from '@/components/protocols/Tun.vue'
import AnyTls from '@/components/protocols/AnyTls.vue'
import InTls from '@/components/tls/InTLS.vue'
import TProxy from '@/components/protocols/TProxy.vue'
import Multiplex from '@/components/Multiplex.vue'
import Transport from '@/components/Transport.vue'
import ProxyProtocolOptions from '@/components/ProxyProtocol.vue'
import AddrVue from '@/components/Addr.vue'
import OutJsonVue from '@/components/OutJson.vue'
import { configSectionApplyAlertType, configSectionApplyNotice, type ConfigSectionApply } from '@/clients/configSections'
import HttpUtils from '@/plugins/httputil'
import { i18n } from '@/locales'
import { push } from 'notivue'
import { confirmDiscard } from '@/composables/useUnsavedGuard'

interface InboundSaved { saved: true; apply: ConfigSectionApply }

export default {
  components: {
    DocLink,
    Listen, InTls, Hysteria2, Naive, Direct, Shadowsocks,
    InboundClientSelection, Hysteria, ShadowTls, TProxy, Multiplex, Tuic, Tun,
    AnyTls, Transport, AddrVue, OutJsonVue, Dial, Snell, Cloudflared,
    ProxyProtocolOptions
  },
  props: {
    visible: { type: Boolean, required: true },
    id: { type: Number, required: true },
    inTags: { type: Array as PropType<string[]>, default: () => [] },
    tlsConfigs: { type: Array as PropType<tls[]>, default: () => [] },
  },
  emits: {
    close: () => true,
    saved: (_result: InboundSaved) => true,
  },
  data() {
    return {
      inbound: createInbound("direct",{ id:0, "tag": "" }),
      title: "add",
      loading: false,
      ready: false,
      loadError: '',
      saveError: '',
      saving: false,
      dialogEpoch: 0,
      relaySaving: false,
      initialSnapshot: '',
      side: "s",
      inTypes: InTypes,
      // Add-inbound dropdown order only; protocol handling still uses InTypes.
      inTypeOrder: [
        'VLESS',
        'AnyTls',
        'VMess',
        'Shadowsocks',
        'Mixed',
        'SOCKS',
        'HTTP',
        'Trojan',
        'Hysteria2',
        'TUIC',
        'Hysteria',
        'Naive',
        'ShadowTLS',
        'Snell',
        'Direct',
        'Tun',
        'Redirect',
        'TProxy',
        'Cloudflared',
      ] as (keyof typeof InTypes)[],
      inboundWithUsers: ['mixed', 'socks', 'http', 'shadowsocks', 'vmess', 'trojan', 'naive', 'hysteria', 'shadowtls', 'tuic', 'hysteria2', 'vless', 'anytls', 'snell'],
      clientScope: { mode: 'none' } as InboundClientScope,
      HasInData: [
        InTypes.SOCKS,
        InTypes.HTTP,
        InTypes.Mixed,
        InTypes.Shadowsocks,
        InTypes.VMess,
        InTypes.ShadowTLS,
        InTypes.Trojan,
        InTypes.Hysteria,
        InTypes.VLESS,
        InTypes.AnyTls,
        InTypes.TUIC,
        InTypes.Hysteria2,
        InTypes.Naive,
        InTypes.Snell,
      ],
      HasTls: [
        InTypes.HTTP,
        InTypes.VMess,
        InTypes.Trojan,
        InTypes.Naive,
        InTypes.Hysteria,
        InTypes.TUIC,
        InTypes.Hysteria2,
        InTypes.VLESS,
        InTypes.AnyTls,
      ],
      MuxAvailable: [
        InTypes.VLESS,
        InTypes.VMess,
        InTypes.Trojan,
        InTypes.Shadowsocks,
      ],
      OnlyTLS: [InTypes.Hysteria, InTypes.Hysteria2, InTypes.TUIC, InTypes.Naive, InTypes.AnyTls ],
      // tun brings its own interface options; cloudflared dials out to the
      // Cloudflare edge and sing-box rejects listen fields on it.
      NoListen: [InTypes.Tun, InTypes.Cloudflared],
      // PROXY protocol is read from the TCP listener, so only inbounds with a
      // TCP accept path can use it.
      ProxyProtocolTypes: [
        InTypes.Mixed,
        InTypes.SOCKS,
        InTypes.HTTP,
        InTypes.Shadowsocks,
        InTypes.Snell,
        InTypes.VMess,
        InTypes.Trojan,
        InTypes.Naive,
        InTypes.ShadowTLS,
        InTypes.VLESS,
        InTypes.AnyTls,
      ],
    }
  },
  computed: {
    dialogId(): number | null {
      return this.visible ? this.id : null
    },
    dirty(): boolean {
      return this.initialSnapshot !== '' && (this.initialSnapshot !== JSON.stringify(this.inbound) ||
        (this.hasUser && this.clientScope.mode !== 'none'))
    },
    validate() {
      if (this.inbound == undefined) return false
      if (this.inbound.tag == "") return false
      if (this.inbound.listen_port > 65535 || this.inbound.listen_port < 1) return false
      if (this.OnlyTLS.includes(this.inbound.type) && this.inbound.tls_id == 0) return false
      if (!this.addrsValid) return false
      const proxyProtocol = this.inbound.proxyProtocol
      if (proxyProtocolMode(proxyProtocol) !== 'off' && (proxyProtocol?.trustedCidrs?.length ?? 0) === 0) return false
      return true
    },
    addrsValid(): boolean {
      return (this.inbound?.addrs ?? []).every(addr => !this.addrNameError(addr) && !this.addrServerError(addr) && !this.addrPortError(addr))
    },
    exportDefaultHint(): string {
      return this.$t('in.exportDefaultHint', { port: this.inbound?.listen_port ?? '-' })
    },
    exportPreviewRows(): { value: string, error: string }[] {
      return (this.inbound?.addrs ?? []).map((addr) => {
        const serverError = this.addrServerError(addr)
        const portError = this.addrPortError(addr)
        const host = this.formatExportHost(addr.server)
        const port = Number(addr.server_port)
        const value = serverError || portError ? '—' : `${host}:${port}`
        return { value, error: serverError || portError }
      })
    },
    hasUser() {
      if (this.$props.id > 0) return false
      if (!this.inboundWithUsers.includes(this.inbound.type)) return false
      if (this.inbound.type == InTypes.ShadowTLS && (<ShadowTLS>this.inbound).version < 3 ) return false
      // `managed` is set by the backend on inbounds it owns; not part of the type.
      if ((this.inbound as { managed?: boolean }).managed) return false
      return true
    },
  },
  watch: {
    dialogId: {
      immediate: true,
      handler(id: number | null) { this.updateData(id) },
    },
  },
  beforeUnmount() {
    this.dialogEpoch++
  },
  methods: {
    currentDialog(epoch: number, id: number) {
      return this.visible && this.id === id && this.dialogEpoch === epoch
    },
    async loadData(id: number, epoch: number) {
      try {
        const msg = await HttpUtils.get<{ inbounds: Inbound[] }>('api/inbounds', { id: String(id) })
        if (!this.currentDialog(epoch, id)) return
        const inbound = msg.success && Array.isArray(msg.obj?.inbounds)
          ? msg.obj.inbounds.find(row => row.id === id) : undefined
        if (!inbound) {
          this.loadError = msg.msg || this.$t('failed')
          return
        }
        this.inbound = inbound
        this.inbound.addrs = (inbound.addrs ?? []).map((addr, index) => ({
          ...addr,
          remark: String(addr.remark ?? '').trim().replace(/^-/, '') || `${i18n.global.t('in.lineName')} ${index + 1}`,
        }))
        if (this.HasInData.includes(inbound.type) && inbound.out_json == null) inbound.out_json = {}
        if (inbound.proxyProtocol) inbound.proxyProtocol = proxyProtocolDefaults(inbound.proxyProtocol)
        this.initialSnapshot = JSON.stringify(inbound)
        this.ready = true
      } catch {
        if (this.currentDialog(epoch, id)) this.loadError = this.$t('failed')
      } finally {
        if (this.currentDialog(epoch, id)) this.loading = false
      }
    },
    updateData(id: number | null) {
      const epoch = ++this.dialogEpoch
      this.ready = false
      this.loading = false
      this.saving = false
      this.relaySaving = false
      this.loadError = ''
      this.saveError = ''
      this.initialSnapshot = ''
      this.side = 's'
      this.clientScope = { mode: 'none' }
      if (id !== 0) this.inbound = createInbound('direct', { id: 0, tag: '' })
      if (id === null) return
      this.title = id > 0 ? 'edit' : 'add'
      if (id > 0) {
        this.loading = true
        void this.loadData(id, epoch)
        return
      }
      const port = RandomUtil.randomIntRange(10000, 60000)
      this.inbound = createInbound('direct', { id: 0, tag: 'direct-' + port, listen: '::', listen_port: port })
      delete this.inbound.addrs
      delete this.inbound.out_json
      this.initialSnapshot = JSON.stringify(this.inbound)
      this.ready = true
    },
    changeType() {
      if (!this.inbound.listen_port) this.inbound.listen_port = RandomUtil.randomIntRange(10000, 60000)
      const noListen = this.NoListen.includes(this.inbound.type)
      const supportsProxy = this.ProxyProtocolTypes.includes(this.inbound.type)
      const previousProxy = this.inbound.proxyProtocol
      // Tag change only in add inbound
      const tag = this.$props.id > 0
        ? this.inbound.tag
        : this.inbound.type + "-" + (noListen ? RandomUtil.randomSeq(3) : this.inbound.listen_port)
      // Use previous data. Types that do not listen must not carry the listen
      // settings over, sing-box rejects them as unknown fields.
      const prevConfig = noListen
        ? { id: this.inbound.id, tag: tag }
        : { id: this.inbound.id, tag: tag, listen: this.inbound.listen?? "::", listen_port: this.inbound.listen_port }
      this.inbound = createInbound(this.inbound.type, prevConfig)
      if (this.HasInData.includes(this.inbound.type)){
        this.inbound.addrs = []
        this.inbound.out_json = {}
      } else {
        delete this.inbound.addrs
        delete this.inbound.out_json
      }
      if (supportsProxy) {
        // Only a new inbound starts from auto + 0.0.0.0/0. Editing keeps the
        // stored policy (or its absence) when the protocol changes.
        if (this.$props.id === 0) {
          this.inbound.proxyProtocol = newInboundProxyProtocol()
        } else if (previousProxy) {
          this.inbound.proxyProtocol = proxyProtocolDefaults(previousProxy)
        }
      }
      this.side = "s"
    },
    formatExportHost(server?: string): string {
      const host = String(server ?? '').trim()
      if (host.startsWith('[') && host.endsWith(']')) return host
      return host.includes(':') ? `[${host}]` : host
    },
    addrNameError(addr: Addr): string {
      return String(addr.remark ?? '').trim() ? '' : this.$t('in.lineNameRequired')
    },
    addrServerError(addr: Addr): string {
      const server = String(addr.server ?? '').trim()
      if (!server) return this.$t('in.exportAddrRequired')
      const bare = server.replace(/^\[|\]$/g, '')
      const ipv6 = bare.includes(':') && /^[0-9a-fA-F:.]+$/.test(bare) && (bare.match(/:/g)?.length ?? 0) >= 2
      if (ipv6) return ''
      if (bare === 'localhost') return ''
      const domain = /^(?=.{1,253}$)([a-zA-Z0-9_](?:[a-zA-Z0-9_-]{0,61}[a-zA-Z0-9_])?\.)*[a-zA-Z0-9_](?:[a-zA-Z0-9_-]{0,61}[a-zA-Z0-9_])?$/
      return domain.test(bare) ? '' : this.$t('in.exportAddrInvalid')
    },
    addrPortError(addr: Addr): string {
      const port = Number(addr.server_port)
      return Number.isInteger(port) && port >= 1 && port <= 65535 ? '' : this.$t('in.exportPortInvalid')
    },
    add_addr() {
      if (!this.inbound.addrs) this.inbound.addrs = []
      this.inbound.addrs.push(<Addr>{ server: location.hostname, server_port: this.inbound.listen_port, remark: `${i18n.global.t('in.lineName')} ${this.inbound.addrs.length + 1}` })
    },
    moveAddr(index: number, delta: number) {
      if (!this.inbound.addrs) return
      const target = index + delta
      if (target < 0 || target >= this.inbound.addrs.length) return
      const rows = this.inbound.addrs
      ;[rows[index], rows[target]] = [rows[target], rows[index]]
    },
    async saveInboundRelayDefaults() {
      if (!this.addrsValid || this.id <= 0 || this.relaySaving) return
      const id = this.id
      const epoch = this.dialogEpoch
      const addrs = JSON.stringify(this.inbound.addrs ?? [])
      this.relaySaving = true
      try {
        const msg = await HttpUtils.post('api/saveInboundRelay', { inboundId: id, addrs })
        if (this.currentDialog(epoch, id) && msg.success) {
          push.success({ title: i18n.global.t('success'), message: i18n.global.t('in.savedInboundRelay') })
          // Mark only the address table as saved; other unsaved fields keep the
          // dialog dirty instead of being silently treated as persisted.
          const saved = JSON.parse(this.initialSnapshot || '{}')
          saved.addrs = JSON.parse(addrs)
          this.initialSnapshot = JSON.stringify(saved)
        }
      } finally {
        if (this.currentDialog(epoch, id)) this.relaySaving = false
      }
    },
    async saveAsRelayPlan() {
      if (!this.addrsValid || this.relaySaving) return
      const suggested = i18n.global.t('in.relayPlanName')
      const name = window.prompt(i18n.global.t('in.relayPlanPrompt'), suggested)
      if (!name || !name.trim()) return
      const entries = (this.inbound.addrs ?? []).map((addr, index) => ({
        name: String(addr.remark ?? '').trim() || `${i18n.global.t('in.lineName')} ${index + 1}`,
        server: String(addr.server ?? '').trim(),
        server_port: Number(addr.server_port),
      }))
      const id = this.id
      const epoch = this.dialogEpoch
      this.relaySaving = true
      try {
        const msg = await HttpUtils.post('api/saveRelayPlan', {
          name: name.trim(),
          entries: JSON.stringify(entries),
        })
        if (this.currentDialog(epoch, id) && msg.success) {
          push.success({ title: i18n.global.t('success'), message: i18n.global.t('in.savedRelayPlan') })
        }
      } finally {
        if (this.currentDialog(epoch, id)) this.relaySaving = false
      }
    },
    closeModal() {
      const id = this.id
      const epoch = this.dialogEpoch
      if (!this.saving) confirmDiscard(this.dirty, () => {
        if (this.currentDialog(epoch, id) && !this.saving) this.forceClose()
      })
    },
    forceClose() {
      this.updateData(null)
      this.$emit('close')
    },
    async saveChanges() {
      if (!this.visible || !this.ready || this.saving || !this.validate || (!this.dirty && this.id > 0)) return
      const id = this.id
      const epoch = this.dialogEpoch
      const payload = {
        object: 'inbounds',
        action: id > 0 ? 'edit' : 'new',
        data: JSON.stringify(this.inbound, null, 2),
        response: 'inboundSaved',
        ...(id === 0 && this.hasUser && this.clientScope.mode !== 'none'
          ? { clientSelection: JSON.stringify(this.clientScope) } : {}),
      }
      this.saving = true
      this.saveError = ''
      try {
        const msg = await HttpUtils.post<InboundSaved>('api/save', payload, undefined, true)
        if (!this.currentDialog(epoch, id)) return
        if (!msg.success || msg.obj?.saved !== true) {
          this.saveError = msg.msg || this.$t('failed')
          return
        }
        const notify = configSectionApplyAlertType(msg.obj.apply)
        push[notify]({ message: configSectionApplyNotice(msg.obj.apply, key => this.$t(key)) })
        this.$emit('saved', msg.obj)
        this.forceClose()
      } catch {
        if (this.currentDialog(epoch, id)) this.saveError = this.$t('failed')
      } finally {
        if (this.currentDialog(epoch, id)) this.saving = false
      }
    },
  }
}
</script>

<style scoped>
.export-hint {
  margin: -4px 0 12px;
  color: rgba(0, 0, 0, 0.55);
  font-size: 12px;
  line-height: 1.5;
}
.export-line {
  padding: 10px;
  margin-bottom: 8px;
  border: 1px solid rgba(0, 0, 0, 0.08);
  border-radius: 8px;
}
.export-line-title {
  font-weight: 600;
  font-size: 13px;
}
.export-preview-title {
  margin-bottom: 8px;
  font-weight: 600;
}
.export-preview-row {
  display: flex;
  align-items: baseline;
  gap: 6px;
  min-height: 24px;
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 13px;
}
.export-preview-index {
  flex: none;
  color: rgba(0, 0, 0, 0.45);
}
.export-preview-value {
  word-break: break-all;
}
.export-preview-row.is-invalid .export-preview-value {
  color: #ff4d4f;
}
.export-preview-error {
  color: #ff4d4f;
  font-family: inherit;
  font-size: 12px;
}
</style>
