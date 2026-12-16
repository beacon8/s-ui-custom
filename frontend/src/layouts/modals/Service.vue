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
        style="padding-inline-end: 24px;"
      >
        <span>{{ $t('actions.' + title) + " " + $t('objects.service') }}</span>
        <DocLink
          section="service"
          :type="srv.type"
        />
      </a-flex>
    </template>

    <div style="max-height: 70vh; overflow-y: auto; overflow-x: hidden;">
      <a-form layout="vertical" :disabled="loading">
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
                v-model:value="srv.type"
                :options="Object.keys(srvTypes).map((key, index) => ({ label: key, value: Object.values(srvTypes)[index] }))"
                style="width: 100%;"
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
              <a-input v-model:value="srv.tag" />
            </a-form-item>
          </a-col>
        </a-row>

        <ServiceListen v-if="!NoListen.includes(srv.type)" :data="srv" />
        <Derp v-if="srv.type == srvTypes.DERP" :data="srv" />
        <SSMapi v-if="srv.type == srvTypes.SSMAPI" :data="srv" />
        <Ocm
          v-if="srv.type == srvTypes.OCM"
          :data="srv"
        />
        <Ccm
          v-if="srv.type == srvTypes.CCM"
          :data="srv"
        />
        <Api
          v-if="srv.type == srvTypes.API"
          :data="srv"
        />
        <OomKiller
          v-if="srv.type == srvTypes.OOMKiller"
          :data="srv"
        />
        <HysteriaRealm
          v-if="srv.type == srvTypes.HysteriaRealm"
          :data="srv"
        />
        <ServiceTls v-if="HasTls.includes(srv.type)" v-model="srv.tls_id" />
      </a-form>
    </div>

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
import { SrvTypes, createSrv, Srv } from '@/types/services'
import DocLink from '@/components/DocLink.vue'
import RandomUtil from '@/plugins/randomUtil'
import ServiceListen from '@/components/services/ServiceListen.vue'
import Derp from '@/components/services/Derp.vue'
import Ocm from '@/components/services/Ocm.vue'
import Ccm from '@/components/services/Ccm.vue'
import Api from '@/components/services/Api.vue'
import OomKiller from '@/components/services/OomKiller.vue'
import HysteriaRealm from '@/components/services/HysteriaRealm.vue'
import ServiceTls from '@/components/services/ServiceTls.vue'
import SSMapi from '@/components/services/SSMAPI.vue'
import { saveService } from '@/components/services/api'
export default {
  components: { DocLink, ServiceListen, ServiceTls, Derp, Ocm, Ccm, SSMapi, Api, OomKiller, HysteriaRealm },
  props: {
    visible: { type: Boolean, required: true },
    // A JSON string of the service being edited, empty when adding a new one.
    data: { type: String, default: '' },
    id: { type: Number, required: true },
  },
  emits: ['close', 'saved'],
  data() {
    return {
      srv: createSrv("derp",{ "tag": "" }),
      title: "add",
      tab: "t1",
      loading: false,
      srvTypes: SrvTypes,
      HasTls: [SrvTypes.DERP, SrvTypes.SSMAPI, SrvTypes.OCM, SrvTypes.CCM, SrvTypes.API, SrvTypes.HysteriaRealm],
      // oom-killer has no listen options at all
      NoListen: [SrvTypes.OOMKiller],
    }
  },
  watch: {
    visible: {
      immediate: true,
      handler(visible: boolean) {
        if (visible) this.updateData(this.id)
      },
    },
  },
  methods: {
    async updateData(id: number) {
      if (id > 0) {
        const newData = JSON.parse(this.$props.data)
        this.srv = createSrv(newData.type, newData)
        this.title = "edit"
      }
      else {
        const port = RandomUtil.randomIntRange(10000, 60000)
        this.srv = createSrv("derp", {
          tag: "derp-" + RandomUtil.randomSeq(3),
          listen: '::',
          listen_port: port,
        })
        this.title = "add"
      }
      this.tab = "t1"
    },
    changeType() {
      // Tag change only in add service
      const tag = this.$props.id > 0 ? this.srv.tag : this.srv.type + "-" + RandomUtil.randomSeq(3)
      // Use previous data
      // Only carry the listen settings across to a type that actually listens;
      // sing-box rejects listen options on oom-killer.
      const prevConfig: Record<string, unknown> = { id: this.srv.id, tag: tag }
      if (!this.NoListen.includes(this.srv.type)) {
        prevConfig.listen = this.srv.listen
        prevConfig.listen_port = this.srv.listen_port
      }
      this.srv = createSrv(this.srv.type, prevConfig)
    },
    closeModal() {
      if (!this.loading) this.$emit('close')
    },
    async saveChanges() {
      if (!this.visible || this.loading) return
      const payload: Partial<Srv> = { ...this.srv }
      if (this.NoListen.includes(this.srv.type)) {
        delete payload.listen
        delete payload.listen_port
        delete payload.tls_id
      }
      this.loading = true
      try {
        if (await saveService(this.id === 0 ? 'new' : 'edit', payload)) this.$emit('saved')
      } finally {
        this.loading = false
      }
    },
  },
}
</script>
