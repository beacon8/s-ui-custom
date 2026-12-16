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
        <span>{{ $t('actions.' + title) + " " + $t('objects.outbound') }}</span>
        <DocLink
          section="outbound"
          :type="outbound.type"
        />
      </a-flex>
    </template>
    <div style="max-height: 70vh; overflow-y: auto; padding-right: 4px;">
      <a-form layout="vertical">
        <a-tabs
          v-model:activeKey="tab"
          centered
        >
          <a-tab-pane
            key="t1"
            :tab="$t('client.basics')"
          >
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
                    v-model:value="outbound.type"
                    :options="Object.keys(outTypes).map((key, index) => ({ title: key, value: Object.values(outTypes)[index] }))"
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
                  <a-input v-model:value="outbound.tag" />
                </a-form-item>
              </a-col>
            </a-row>
            <a-row
              v-if="!NoServer.includes(outbound.type) && !viaRealm"
              :gutter="[12, 12]"
              style="margin-top: 12px;"
            >
              <a-col
                :xs="24"
                :sm="12"
                :md="8"
              >
                <a-form-item
                  :label="$t('out.addr')"
                  style="margin-bottom: 0;"
                >
                  <a-input v-model:value="outbound.server" />
                </a-form-item>
              </a-col>
              <a-col
                :xs="24"
                :sm="12"
                :md="8"
              >
                <a-form-item
                  :label="$t('out.port')"
                  style="margin-bottom: 0;"
                >
                  <a-input-number
                    v-model:value="outbound.server_port"
                    :min="0"
                    style="width: 100%"
                  />
                </a-form-item>
              </a-col>
            </a-row>
            <Socks
              v-if="outbound.type == outTypes.SOCKS"
              :data="outbound"
            />
            <Http
              v-if="outbound.type == outTypes.HTTP"
              :data="outbound"
            />
            <Shadowsocks
              v-if="outbound.type == outTypes.Shadowsocks"
              direction="out"
              :data="outbound"
            />
            <Snell
              v-if="outbound.type == outTypes.Snell"
              direction="out"
              :data="outbound"
            />
            <Bridge
              v-if="outbound.type == outTypes.Bridge"
              direction="out"
              :data="outbound"
            />
            <Vmess
              v-if="outbound.type == outTypes.VMess"
              :data="outbound"
            />
            <Trojan
              v-if="outbound.type == outTypes.Trojan"
              :data="outbound"
            />
            <Hysteria
              v-if="outbound.type == outTypes.Hysteria"
              direction="out"
              :data="outbound"
            />
            <Naive
              v-if="outbound.type == outTypes.Naive"
              direction="out"
              :data="outbound"
            />
            <ShadowTls
              v-if="outbound.type == outTypes.ShadowTLS"
              :data="outbound"
            />
            <Vless
              v-if="outbound.type == outTypes.VLESS"
              :data="outbound"
            />
            <Tuic
              v-if="outbound.type == outTypes.TUIC"
              direction="out"
              :data="outbound"
            />
            <Hysteria2
              v-if="outbound.type == outTypes.Hysteria2"
              direction="out"
              :data="outbound"
            />
            <AnyTls
              v-if="outbound.type == outTypes.AnyTls"
              :data="outbound"
              direction="out"
            />
            <Tor
              v-if="outbound.type == outTypes.Tor"
              :data="outbound"
            />
            <Ssh
              v-if="outbound.type == outTypes.SSH"
              :data="outbound"
            />
            <Selector
              v-if="outbound.type == outTypes.Selector"
              :data="outbound"
              :tags="tags"
              remote
            />
            <UrlTest
              v-if="outbound.type == outTypes.URLTest"
              :data="outbound"
              :tags="tags"
              remote
            />

            <Transport
              v-if="Object.hasOwn(outbound,'transport')"
              :data="outbound"
            />
            <OutTLS
              v-if="Object.hasOwn(outbound,'tls')"
              :outbound="outbound"
            />
            <Multiplex
              v-if="Object.hasOwn(outbound,'multiplex')"
              direction="out"
              :data="outbound"
            />
            <Dial
              v-if="!NoDial.includes(outbound.type)"
              :dial="outbound"
              mode="outbound"
            />
          </a-tab-pane>
          <a-tab-pane
            key="t2"
            :tab="$t('client.external')"
          >
            <a-row :gutter="[12, 12]">
              <a-col :span="24">
                <a-form-item
                  :label="$t('client.external')"
                  style="margin-bottom: 0;"
                >
                  <a-input v-model:value="link" />
                </a-form-item>
              </a-col>
              <a-col
                :span="24"
                style="text-align: center;"
              >
                <a-button
                  type="primary"
                  :loading="loading"
                  @click="linkConvert"
                >
                  {{ $t('submit') }}
                </a-button>
              </a-col>
            </a-row>
          </a-tab-pane>
        </a-tabs>
      </a-form>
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
        @click="saveChanges"
      >
        {{ $t('actions.save') }}
      </a-button>
    </template>
  </a-modal>
</template>

<script lang="ts">
import { PropType } from 'vue'
import { OutTypes, createOutbound, Outbound } from '@/types/outbounds'
import DocLink from '@/components/DocLink.vue'
import RandomUtil from '@/plugins/randomUtil'
import Dial from '@/components/Dial.vue'
import Multiplex from '@/components/Multiplex.vue'
import Transport from '@/components/Transport.vue'
import OutTLS from '@/components/tls/OutTLS.vue'
import Socks from '@/components/protocols/Socks.vue'
import Http from '@/components/protocols/Http.vue'
import Shadowsocks from '@/components/protocols/Shadowsocks.vue'
import Snell from '@/components/protocols/Snell.vue'
import Bridge from '@/components/protocols/Bridge.vue'
import Vmess from '@/components/protocols/Vmess.vue'
import Trojan from '@/components/protocols/Trojan.vue'
import Hysteria from '@/components/protocols/Hysteria.vue'
import Naive from '@/components/protocols/Naive.vue'
import ShadowTls from '@/components/protocols/OutShadowTls.vue'
import Vless from '@/components/protocols/Vless.vue'
import Tuic from '@/components/protocols/Tuic.vue'
import Hysteria2 from '@/components/protocols/Hysteria2.vue'
import Tor from '@/components/protocols/Tor.vue'
import Ssh from '@/components/protocols/Ssh.vue'
import Selector from '@/components/protocols/Selector.vue'
import UrlTest from '@/components/protocols/UrlTest.vue'
import HttpUtils from '@/plugins/httputil'
import AnyTls from '@/components/protocols/AnyTls.vue'
import Data from '@/store/modules/data'
export default {
  components: { DocLink, Dial, Multiplex, Transport, OutTLS,
    Socks, Http, Shadowsocks, Vmess, Trojan,
    Hysteria, Naive, ShadowTls, Vless, Tuic,
    Hysteria2, AnyTls, Tor, Ssh, Selector, UrlTest, Snell, Bridge },
  props: {
    visible: { type: Boolean, required: true },
    // A JSON string of the outbound being edited, empty when adding a new one.
    data: { type: String, default: '' },
    id: { type: Number, required: true },
    tags: { type: Array as PropType<string[]>, default: () => [] },
  },
  emits: ['close'],
  data() {
    return {
      outbound: createOutbound("direct",{ "tag": "" }),
      title: "add",
      tab: "t1",
      link: "",
      loading: false,
      outTypes: OutTypes,
      NoDial: [OutTypes.Selector, OutTypes.URLTest],
      NoServer: [OutTypes.Direct, OutTypes.Selector, OutTypes.URLTest, OutTypes.Tor],
    }
  },
  computed: {
    // A hysteria2 outbound on a realm finds the server there and names none.
    viaRealm(): boolean {
      return (this.outbound as { realm?: object }).realm != undefined
    },
  },
  watch: {
    visible(newValue) {
      if (newValue) {
        this.updateData(this.$props.id)
      }
    },
  },
  methods: {
    updateData(id: number) {
      if (id > 0) {
        const newData = JSON.parse(this.$props.data)
        this.outbound = createOutbound(newData.type, newData)
        this.title = "edit"
      }
      else {
        this.outbound = createOutbound("direct",{ tag: "direct-" + RandomUtil.randomSeq(3) })
        this.title = "add"
      }
      this.tab = "t1"
    },
    changeType() {
      // Tag change only in add outbound
      const tag = this.$props.id > 0 ? this.outbound.tag : this.outbound.type + "-" + RandomUtil.randomSeq(3)
      // Use previous data
      const prevConfig = { id: this.outbound.id, tag: tag, listen: this.outbound.listen, listen_port: this.outbound.listen_port }
      this.outbound = createOutbound(this.outbound.type, prevConfig)
    },
    closeModal() {
      this.updateData(0) // reset
      this.$emit('close')
    },
    async saveChanges() {
      if (!this.$props.visible) return
      // Duplicate tag / missing target checks are server-side; a partial
      // client store cannot be trusted to approve the save.
      this.loading = true
      try {
        const success = await Data().save("outbounds", this.$props.id == 0 ? "new" : "edit", this.outbound)
        if (success) this.closeModal()
      } finally {
        this.loading = false
      }
    },
    async linkConvert() {
      if (this.link.length>0){
        this.loading = true
        const msg = await HttpUtils.post<Outbound>('api/linkConvert', { link: this.link })
        this.loading = false
        if (msg.success) {
          this.outbound = msg.obj
          if (this.$props.id > 0) this.outbound.id = this.$props.id
          this.tab = "t1"
          this.link = ""
        }
      }
    }
  }
}
</script>