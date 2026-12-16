<template>
  <a-modal
    :open="visible"
    :width="800"
    :closable="!loading"
    :mask-closable="!loading"
    :keyboard="!loading"
    @cancel="closeModal"
  >
    <template #title>
      <a-flex
        justify="space-between"
        align="center"
        style="padding-right: 24px;"
      >
        <span>{{ $t('actions.' + title) + " " + $t('objects.endpoint') }}</span>
        <DocLink
          section="endpoint"
          :type="endpoint.type"
        />
      </a-flex>
    </template>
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
            :label="$t('type')"
            style="margin-bottom: 0;"
          >
            <a-select
              v-model:value="endpoint.type"
              :disabled="endpoint.id > 0 || loading"
              :options="Object.keys(epTypes).map((key, index) => ({ title: key, value: Object.values(epTypes)[index] }))"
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
            <a-input v-model:value="endpoint.tag" :disabled="loading" />
          </a-form-item>
        </a-col>
      </a-row>
      <Wireguard
        v-if="endpoint.type == epTypes.Wireguard && endpoint.ext"
        :data="endpoint"
        @get-wg-pub-key="getWgPubKey"
        @new-wg-key="newWgKey"
        @add-peer="addWgPeer"
        @del-peer="delWgPeer"
        @refresh-peer-key="refreshWgPeerKey"
      />
      <Warp
        v-if="endpoint.type == epTypes.Warp && endpoint.ext"
        :data="endpoint"
      />
      <TailscaleVue
        v-if="endpoint.type == epTypes.Tailscale"
        :data="endpoint"
      />
      <OpenConnect
        v-if="endpoint.type == epTypes.OpenConnect"
        :data="endpoint"
      />
      <OpenConnectTls
        v-if="endpoint.type == epTypes.OpenConnect"
        :data="endpoint"
      />
      <OpenVpn
        v-if="isOpenVpn"
        :data="endpoint"
      />
      <!-- static_key mode has no TLS session to configure. Switching between
           client and server replaces the endpoint object, but the v-if holds
           for both, so the key forces a remount: the form sets up its tls
           block and its server/client defaults only when it is created. -->
      <OpenVpnTls
        v-if="isOpenVpn && endpoint.mode == 'tls'"
        :key="endpoint.type"
        :data="endpoint"
      />
      <Dial
        v-if="visible && !NoDial.includes(endpoint.type)"
        :dial="endpoint"
        mode="basics"
      />
      <a-alert v-if="saveError" type="error" :message="$t('endpointPage.saveUnconfirmed')" show-icon />
    </a-form>
    <template #footer>
      <a-button
        type="default"
        :disabled="loading"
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
import { EpTypes, createEndpoint, type Endpoint } from '@/types/endpoints'
import DocLink from '@/components/DocLink.vue'
import RandomUtil from '@/plugins/randomUtil'
import Dial from '@/components/Dial.vue'
import Wireguard from '@/components/protocols/Wireguard.vue'
import Warp from '@/components/protocols/Warp.vue'
import TailscaleVue from '@/components/protocols/Tailscale.vue'
import OpenConnect from '@/components/protocols/OpenConnect.vue'
import OpenVpn from '@/components/protocols/OpenVpn.vue'
import OpenVpnTls from '@/components/tls/OpenVpnTls.vue'
import OpenConnectTls from '@/components/tls/OpenConnectTls.vue'
import HttpUtils from '@/plugins/httputil'
import { push } from 'notivue'
import { i18n } from '@/locales'
import { saveEndpoint } from '@/endpoints/api'
export default {
  components: { DocLink, Dial, Wireguard, Warp, TailscaleVue, OpenConnect, OpenConnectTls, OpenVpn, OpenVpnTls },
  props: {
    visible: { type: Boolean, required: true },
    // A JSON string of the endpoint being edited, empty when adding a new one.
    data: { type: String, default: '' },
    id: { type: Number, required: true },
  },
  emits: ['close', 'saved'],
  data() {
    return {
      endpoint: createEndpoint("wireguard",{ "tag": "" }),
      title: "add",
      tab: "t1",
      loading: false,
      saveError: false,
      epTypes: EpTypes,
      // openvpn-server listens rather than dials, so it takes no dialer options.
      NoDial: [EpTypes.OpenVPNServer],
    }
  },
  computed: {
    isOpenVpn(): boolean {
      return [EpTypes.OpenVPNClient, EpTypes.OpenVPNServer].includes(this.endpoint.type)
    },
  },
  watch: {
    visible(v) {
      if (v) {
        this.updateData(this.id)
      } else {
        this.endpoint = createEndpoint('wireguard', { tag: '' })
      }
    },
  },
  methods: {
    async updateData(id: number) {
      this.saveError = false
      if (id > 0) {
        const newData = JSON.parse(this.$props.data)
        this.endpoint = createEndpoint(newData.type, newData)
        this.title = "edit"
      } else {
        this.endpoint = createEndpoint('wireguard', { tag: '', listen_port: RandomUtil.randomIntRange(10000, 60000) })
        this.changeType()
        this.title = "add"
      }
      this.tab = "t1"
    },
    async changeType() {
      // Tag change only in add endpoint
      const type = this.endpoint.type
      const tag = type + '-' + RandomUtil.randomSeq(3)

      let prevConfig = {}
      switch (type) {
        case EpTypes.Wireguard: {
          const wgKeys = (await this.genWgKey())
          const randomIPoctet = RandomUtil.randomIntRange(1, 255)
          prevConfig = {
            tag: tag,
            listen_port: this.endpoint.listen_port ?? RandomUtil.randomIntRange(10000, 60000),
            address: ['10.0.0.'+ randomIPoctet.toString() +'/32','fe80::'+ randomIPoctet.toString(16) +'/128'],
            private_key: wgKeys.private_key,
            peers: [],
            ext: {
              public_key: wgKeys.public_key,
              keys: []
            }
          }
          break
        }
        case EpTypes.Warp:
          prevConfig = {
            tag: tag,
          }
          break
        case EpTypes.Tailscale:
          prevConfig = { tag: tag }
          break
        case EpTypes.OpenConnect:
        case EpTypes.OpenVPNClient:
          prevConfig = { tag: tag }
          break
        case EpTypes.OpenVPNServer:
          prevConfig = {
            tag: tag,
            listen: '::',
            listen_port: this.endpoint.listen_port ?? RandomUtil.randomIntRange(10000, 60000),
          }
          break
      }
      if (this.visible && this.endpoint.type === type) this.endpoint = createEndpoint(type, prevConfig)
    },
    closeModal() {
      if (!this.loading) this.$emit('close')
    },
    // Drops empty strings, empty lists and objects left empty by the above,
    // one nesting level down (control_wrap).
    pruneEmpty(target: Record<string, unknown>) {
      for (const [key, value] of Object.entries(target)) {
        if (value != null && typeof value === 'object' && !Array.isArray(value)) {
          this.pruneEmpty(value as Record<string, unknown>)
        }
        const isEmpty = value === '' || value == null ||
          (Array.isArray(value) && value.length == 0) ||
          (typeof value === 'object' && !Array.isArray(value) && Object.keys(value as object).length == 0)
        if (isEmpty) delete target[key]
      }
    },
    async saveChanges() {
      if (!this.visible || this.loading) return
      this.saveError = false
      // Prune the payload; keep the operator's draft intact on failure.
      const payload: Endpoint = JSON.parse(JSON.stringify(this.endpoint))
      if (payload.tls) {
        this.pruneEmpty(payload.tls)
        if (Object.keys(payload.tls).length === 0) delete payload.tls
      }
      this.loading = true
      try {
        if (await saveEndpoint(this.id === 0 ? 'new' : 'edit', payload)) {
          this.$emit('close')
          this.$emit('saved')
        } else {
          this.saveError = true
        }
      } finally {
        this.loading = false
      }
    },
    async genWgKey(){
      this.loading = true
      const msg = await HttpUtils.get<string[]>('api/keypairs', { k: "wireguard" })
      this.loading = false
      let result = { private_key: "", public_key: "" }
      if (msg.success) {
        msg.obj.forEach(line => {
          if (line.startsWith("PrivateKey")){
            result.private_key = line.substring(12)
          }
          if (line.startsWith("PublicKey")){
            result.public_key = line.substring(11)
          }
        })
      } else {
        push.error({
          message: i18n.global.t('error') + ": " + msg.obj
        })
      }
      return result
    },
    async newWgKey(){
      this.loading = true
      const newKeys = await this.genWgKey()
      this.endpoint.private_key = newKeys.private_key
      if (!this.endpoint.ext) this.endpoint.ext = {keys: []}
      this.endpoint.ext.public_key = newKeys.public_key
      this.loading = false
    },
    async getWgPubKey(private_key: string) {
      if (!this.endpoint.ext) this.endpoint.ext = {keys: []}
      this.loading = true
      const msg = await HttpUtils.get<string[]>('api/keypairs', { k: "wireguard", o: private_key })
      if (msg.success) {
        this.endpoint.ext.public_key = msg.obj[0]
      }
      this.loading = false
    },
    async addWgPeer(){
      if (this.endpoint.type != EpTypes.Wireguard) return
      this.loading = true
      const newKeys = await this.genWgKey()
      if (!this.endpoint.ext) this.endpoint.ext = {keys: []}
      this.endpoint.ext.keys.push(newKeys)
      this.endpoint.peers.push({
        public_key: newKeys.public_key,
        allowed_ips: [this.findFreeIP()]
      })
      this.loading = false
    },
    findFreeIP(): string{
      const peerAllowedIPs = this.endpoint.peers.map((peer: { allowed_ips?: string[] }) => peer.allowed_ips).flat()
      for (let i = 2; i < 255; i++) {
        const newIP = '10.0.1.'+ i.toString() +'/32'
        if (!peerAllowedIPs.includes(newIP)) return newIP
      }
      return '0.0.0.0/0'
    },
    delWgPeer(index: number){
      if (this.endpoint.type != EpTypes.Wireguard) return
      this.endpoint.ext.keys = this.endpoint.ext.keys.filter((key: { public_key: string }) => key.public_key != this.endpoint.peers[index].public_key)
      this.endpoint.peers.splice(index, 1)
    },
    async refreshWgPeerKey(index: number) {
      this.loading = true
      const newKeys = await this.genWgKey()
      if (!this.endpoint.ext) this.endpoint.ext = {keys: []}
      const indexKeys = this.endpoint.ext.keys.findIndex((key: { public_key: string }) => key.public_key == this.endpoint.peers[index].public_key)
      this.endpoint.ext.keys[indexKeys == -1 ? this.endpoint.ext.keys.length : indexKeys] = newKeys
      this.endpoint.peers[index].public_key = newKeys.public_key
      this.loading = false
    },
  }
}
</script>
