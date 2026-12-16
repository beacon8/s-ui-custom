<template>
  <TlsVue
    :id="modal.id"
    v-model="modal.visible"
    :visible="modal.visible"
    :data="modal.data"
    :providers="providerTags"
    @close="closeModal"
    @save="saveModal"
  />
  <CertProviderVue
    v-if="providerReady"
    v-model="providerModal.visible"
    :visible="providerModal.visible"
    :index="providerModal.index"
    :data="providerModal.data"
    :tags="providerTags"
    @close="closeProviderModal"
    @save="saveProviderModal"
  />

  <div class="tls-page">
    <div class="tls-search">
      <a-input
        v-model:value="search"
        allow-clear
        :placeholder="$t('ui.searchPlaceholder')"
        style="width: 260px; max-width: 100%;"
      >
        <template #prefix>
          <AppIcon name="magnify" />
        </template>
      </a-input>
    </div>
    <section class="tls-section">
      <div class="tls-section-head">
        <h2 class="tls-section-title">
          {{ $t('tls.configs') }}
        </h2>
        <a-button
          type="primary"
          class="tls-section-action"
          @click="showModal(0)"
        >
          {{ $t('tls.addConfig') }}
        </a-button>
      </div>

      <a-row
        v-if="filteredTlsConfigs.length > 0"
        :gutter="[16, 16]"
      >
        <a-col
          v-for="item in filteredTlsConfigs"
          :key="item.id"
          :xs="24"
          :sm="12"
          :md="8"
          :lg="6"
          :xl="4"
        >
          <a-card
            size="small"
            hoverable
            :title="item.name"
          >
            <div style="margin-bottom: 8px; opacity: 0.65; font-size: 12px;">
              {{ item.server?.server_name?.length > 0 ? item.server.server_name : "-" }}
            </div>
            <a-row :gutter="[8, 6]">
              <a-col :span="12">
                {{ $t('pages.inbounds') }}
              </a-col>
              <a-col :span="12">
                <template v-if="tlsInbounds(item.id).length > 0">
                  <a-tooltip placement="bottom">
                    <template #title>
                      <div dir="ltr">
                        <span
                          v-for="i in tlsInbounds(item.id)"
                          :key="i"
                        >{{ i }}<br></span>
                      </div>
                    </template>
                    <span>{{ tlsInbounds(item.id).length }}</span>
                  </a-tooltip>
                </template>
                <template v-else>
                  -
                </template>
              </a-col>
              <a-col :span="12">
                {{ $t('tls.provider.title') }}
              </a-col>
              <a-col :span="12">
                {{ item.server?.certificate_provider ?? '-' }}
              </a-col>
              <a-col :span="12">
                ECH
              </a-col>
              <a-col :span="12">
                {{ $t(item.server?.ech == undefined ? 'no' : 'yes') }}
              </a-col>
              <a-col :span="12">
                Reality
              </a-col>
              <a-col :span="12">
                {{ $t(item.server?.reality == undefined ? 'no' : 'yes') }}
              </a-col>
            </a-row>
            <a-divider style="margin: 8px 0;" />
            <a-space size="small">
              <a-tooltip :title="$t('actions.edit')">
                <a-button
                  type="text"
                  shape="circle"
                  :aria-label="$t('actions.edit')"
                  @click="showModal(item.id)"
                >
                  <template #icon>
                    <AppIcon name="file-edit" />
                  </template>
                </a-button>
              </a-tooltip>
              <a-popconfirm
                v-if="tlsInbounds(item.id).length == 0"
                :title="$t('confirm')"
                :ok-text="$t('yes')"
                :cancel-text="$t('no')"
                ok-type="danger"
                @confirm="delTls(item.id)"
              >
                <a-tooltip :title="$t('actions.del')">
                  <a-button
                    type="text"
                    danger
                    shape="circle"
                    :aria-label="$t('actions.del')"
                  >
                    <template #icon>
                      <AppIcon name="file-remove" />
                    </template>
                  </a-button>
                </a-tooltip>
              </a-popconfirm>
              <a-tooltip :title="$t('actions.clone')">
                <a-button
                  type="text"
                  shape="circle"
                  :aria-label="$t('actions.clone')"
                  @click="clone(item)"
                >
                  <template #icon>
                    <AppIcon name="content-duplicate" />
                  </template>
                </a-button>
              </a-tooltip>
            </a-space>
          </a-card>
        </a-col>
      </a-row>
      <p
        v-else
        class="tls-empty"
      >
        {{ $t('tls.emptyConfigs') }}
      </p>
    </section>

    <a-divider class="tls-divider" />

    <section class="tls-section">
      <div class="tls-section-head">
        <h2 class="tls-section-title">
          {{ $t('tls.provider.title') }}
        </h2>
        <a-space
          v-if="providerReady"
          class="tls-section-action"
        >
          <a-button
            type="primary"
            :loading="providerLoading"
            :disabled="!providerDirty || providerLoading"
            @click="saveProviders"
          >
            {{ $t('actions.save') }}
          </a-button>
          <a-button
            type="default"
            :loading="providerLoading"
            @click="showProviderModal(-1)"
          >
            {{ $t('tls.addProvider') }}
          </a-button>
        </a-space>
        <a-button
          v-else
          type="primary"
          class="tls-section-action"
          :loading="providerLoading"
          @click="loadProviders"
        >
          {{ $t('ui.dbAdmin.refresh') }}
        </a-button>
      </div>
      <a-alert
        v-if="providerError"
        type="error"
        show-icon
        :message="providerError"
        style="margin-bottom: 12px;"
      />
      <a-alert
        v-if="providerNotice"
        :type="providerApplyAlertType"
        show-icon
        :message="providerNotice"
        style="margin-bottom: 12px;"
      />

      <a-row
        v-if="providerReady && filteredProviders.length > 0"
        :gutter="[16, 16]"
      >
        <a-col
          v-for="(item, index) in filteredProviders"
          :key="item.tag"
          :xs="24"
          :sm="12"
          :md="8"
          :lg="6"
          :xl="4"
        >
          <a-card
            size="small"
            hoverable
            :title="item.tag"
          >
            <div style="margin-bottom: 8px; opacity: 0.65; font-size: 12px;">
              {{ providerTypeName(item.type) }}
            </div>
            <a-row :gutter="[8, 6]">
              <a-col :span="12">
                {{ $t('rule.domain') }}
              </a-col>
              <a-col :span="12">
                <template v-if="item.domain?.length > 0">
                  <a-tooltip placement="bottom">
                    <template #title>
                      <div dir="ltr">
                        <span
                          v-for="d in item.domain"
                          :key="d"
                        >{{ d }}<br></span>
                      </div>
                    </template>
                    <span>{{ item.domain.length }}</span>
                  </a-tooltip>
                </template>
                <template v-else>
                  -
                </template>
              </a-col>
              <a-col :span="12">
                {{ $t('objects.tls') }}
              </a-col>
              <a-col :span="12">
                <template v-if="providerUsers(item.tag).length > 0">
                  <a-tooltip placement="bottom">
                    <template #title>
                      <div dir="ltr">
                        <span
                          v-for="t in providerUsers(item.tag)"
                          :key="t"
                        >{{ t }}<br></span>
                      </div>
                    </template>
                    <span>{{ providerUsers(item.tag).length }}</span>
                  </a-tooltip>
                </template>
                <template v-else>
                  -
                </template>
              </a-col>
            </a-row>
            <a-divider style="margin: 8px 0;" />
            <a-space size="small">
              <a-tooltip :title="$t('actions.edit')">
                <a-button
                  type="text"
                  shape="circle"
                  :aria-label="$t('actions.edit')"
                  @click="showProviderModal(index)"
                >
                  <template #icon>
                    <AppIcon name="file-edit" />
                  </template>
                </a-button>
              </a-tooltip>
              <!-- Deleting a provider a TLS config still references would leave a
                   dangling tag, which stops the core from starting. -->
              <a-popconfirm
                v-if="providerUsers(item.tag).length == 0"
                :title="$t('confirm')"
                :ok-text="$t('yes')"
                :cancel-text="$t('no')"
                ok-type="danger"
                @confirm="delProvider(index)"
              >
                <a-tooltip :title="$t('actions.del')">
                  <a-button
                    type="text"
                    danger
                    shape="circle"
                    :aria-label="$t('actions.del')"
                  >
                    <template #icon>
                      <AppIcon name="file-remove" />
                    </template>
                  </a-button>
                </a-tooltip>
              </a-popconfirm>
              <a-tooltip :title="$t('actions.clone')">
                <a-button
                  type="text"
                  shape="circle"
                  :aria-label="$t('actions.clone')"
                  @click="cloneProvider(index)"
                >
                  <template #icon>
                    <AppIcon name="content-duplicate" />
                  </template>
                </a-button>
              </a-tooltip>
            </a-space>
          </a-card>
        </a-col>
      </a-row>
      <p
        v-else-if="providerReady"
        class="tls-empty"
      >
        {{ $t('tls.emptyProviders') }}
      </p>
    </section>
  </div>
</template>

<script lang="ts" setup>
import TlsVue from '@/layouts/modals/Tls.vue'
import CertProviderVue from '@/layouts/modals/CertProvider.vue'
import Data from '@/store/modules/data'
import { computed, onBeforeMount, ref } from 'vue'
import { push } from 'notivue'
import { Inbound } from '@/types/inbounds'
import { tls, certProvider } from '@/types/tls'
import { i18n } from '@/locales'
import {
  configSectionApplyAlertType,
  configSectionApplyNotice,
  getConfigSection,
  saveConfigSection,
  type ConfigSectionApply,
} from '@/clients/configSections'
import { basicsJsonEqual, cloneJson, isPlainObject } from '@/clients/basicsSection'

const search = ref('')

const filteredTlsConfigs = computed(() => {
  const q = search.value.trim().toLowerCase()
  const list = tlsConfigs.value as any[]
  if (!q) return list
  return list.filter(t => JSON.stringify(t).toLowerCase().includes(q))
})

const filteredProviders = computed(() => {
  const q = search.value.trim().toLowerCase()
  const list = providers.value as any[]
  if (!q) return list
  return list.filter(p => JSON.stringify(p).toLowerCase().includes(q))
})

const tlsConfigs = computed((): tls[] => {
  return Data().tlsConfigs
})

const inbounds = computed((): Inbound[] => {
  return Data().inbounds
})

const tlsInbounds = (id: number): string[] => {
  return inbounds.value.filter(i => i.tls_id == id).map(i => i.tag)
}

const modal = ref({
  visible: false,
  id: 0,
  data: "",
})

const showModal = (id: number) => {
  modal.value.id = id
  modal.value.data = id == 0 ? '{}' : JSON.stringify(tlsConfigs.value.findLast(t => t.id == id))
  modal.value.visible = true
}
const clone = (obj: tls) => {
  const data = <tls>JSON.parse(JSON.stringify(obj))
  data.id = 0
  while (tlsConfigs.value.findIndex(t => t.name == data.name) != -1) {
    data.name += "-copy"
  }
  saveModal(data)
}
const closeModal = () => {
  modal.value.visible = false
}
const saveModal = async (data: tls) => {
  const success = await Data().save("tls", data.id > 0 ? "edit" : "new", data)
  if (success) modal.value.visible = false
}

const delTls = async (id: number) => {
  await Data().save("tls", "del", id)
}

// Certificate providers are their own top-level config array. The page keeps
// only that array in a local draft/version; TLS entity CRUD stays on the
// existing /api/save("tls") path and polling Data().config never overwrites it.
const providers = ref<certProvider[]>([])
const savedProviders = ref<certProvider[]>([])
const providersVersion = ref('')
const providerReady = computed(() => providersVersion.value !== '')
const providerLoading = ref(false)
const providerError = ref('')
const providerNotice = ref('')
const providerApply = ref<ConfigSectionApply | undefined>(undefined)
const providerApplyAlertType = computed(() => configSectionApplyAlertType(providerApply.value))
const providerDirty = computed(() => providerReady.value && !basicsJsonEqual(providers.value, savedProviders.value))
let providerLoadSeq = 0
let providerModalSeq = 0

const validProvidersPayload = (value: unknown): value is certProvider[] =>
  Array.isArray(value) && value.every(isPlainObject)

const loadProviders = async () => {
  if (providerLoading.value) return
  const seq = ++providerLoadSeq
  providerLoading.value = true
  providerError.value = ''
  try {
    const msg = await getConfigSection<unknown>('certificate_providers')
    if (seq !== providerLoadSeq) return
    const version = typeof msg.obj?.version === 'string' ? msg.obj.version.trim() : ''
    if (!msg.success || !msg.obj || !version || !validProvidersPayload(msg.obj.value)) {
      providerError.value = msg.msg || i18n.global.t('failed')
      push.error({ title: i18n.global.t('failed'), message: providerError.value })
      return
    }
    providers.value = cloneJson(msg.obj.value)
    savedProviders.value = cloneJson(msg.obj.value)
    providersVersion.value = version
    providerNotice.value = ''
    providerApply.value = undefined
  } finally {
    if (seq === providerLoadSeq) providerLoading.value = false
  }
}

onBeforeMount(() => {
  void loadProviders()
})

const providerTags = computed((): string[] => providers.value.map(p => p.tag))

const providerUsers = (tag: string): string[] =>
  tlsConfigs.value.filter(t => t.server?.certificate_provider == tag).map(t => t.name)

const providerTypeNames: Record<string, string> = {
  'acme': 'ACME',
  'tailscale': 'Tailscale',
  'cloudflare-origin-ca': 'Cloudflare Origin CA',
}
const providerTypeName = (type: string): string => providerTypeNames[type] ?? type

const providerModal = ref({ visible: false, index: -1, data: "" })

const showProviderModal = (index: number) => {
  if (!providerReady.value) return
  providerModalSeq++
  providerModal.value.index = index
  providerModal.value.data = index == -1 ? '' : JSON.stringify(providers.value[index])
  providerModal.value.visible = true
}
const closeProviderModal = () => {
  providerModalSeq++
  providerModal.value.visible = false
}

const saveProviderModal = async (data: certProvider) => {
  if (!providerReady.value || providerLoading.value) return
  const modalSeq = providerModalSeq
  const index = providerModal.value.index
  const next = cloneJson(providers.value)
  if (index == -1) {
    next.push(data)
    providerModal.value.index = next.length - 1
  } else {
    next[index] = data
  }
  providers.value = next
  const success = await saveProviders()
  if (success && !providerDirty.value && providerModalSeq === modalSeq) {
    providerModal.value.visible = false
  }
}

const cloneProvider = async (index: number) => {
  if (!providerReady.value || providerLoading.value) return
  const copy = <certProvider>JSON.parse(JSON.stringify(providers.value[index]))
  while (providerTags.value.includes(copy.tag)) copy.tag += "-copy"
  providers.value = [...providers.value, copy]
  await saveProviders()
}

const delProvider = async (index: number) => {
  if (!providerReady.value || providerLoading.value) return
  const next = cloneJson(providers.value)
  next.splice(index, 1)
  providers.value = next
  await saveProviders()
}

const saveProviders = async (): Promise<boolean> => {
  if (!providerReady.value || providerLoading.value) return false
  providerLoading.value = true
  providerError.value = ''
  providerNotice.value = ''
  providerApply.value = undefined
  const submitted = cloneJson(providers.value)
  try {
    const msg = await saveConfigSection('certificate_providers', submitted, providersVersion.value)
    const version = typeof msg.obj?.version === 'string' ? msg.obj.version.trim() : ''
    if (!msg.success || !msg.obj || !version || !validProvidersPayload(msg.obj.value)) {
      providerError.value = msg.msg || i18n.global.t('failed')
      push.error({ title: i18n.global.t('failed'), message: providerError.value })
      return false
    }
    savedProviders.value = cloneJson(msg.obj.value)
    providersVersion.value = version
    // Preserve edits made while the save request was in flight.
    if (basicsJsonEqual(providers.value, submitted)) {
      providers.value = cloneJson(msg.obj.value)
    }
    providerApply.value = msg.obj.apply
    providerNotice.value = configSectionApplyNotice(msg.obj.apply, (key: string) => i18n.global.t(key))
    push.success({ title: i18n.global.t('success'), message: providerNotice.value })
    return true
  } finally {
    providerLoading.value = false
  }
}
</script>

<style scoped>
.tls-search {
  margin-bottom: 12px;
}

.tls-page {
  display: flex;
  flex-direction: column;
  padding-bottom: 24px;
}

/* 两个分区共用同一套宽度、内边距和头部对齐 */
.tls-section {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.tls-section-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  min-height: 32px;
}

.tls-section-title {
  margin: 0;
  font-size: 15px;
  font-weight: 600;
  line-height: 32px;
}

.tls-section-action {
  margin-inline-start: auto;
}

.tls-divider {
  margin: 20px 0;
}

.tls-empty {
  margin: 0;
  padding: 2px 0 4px;
  font-size: 13px;
  line-height: 22px;
  opacity: 0.55;
}
</style>
