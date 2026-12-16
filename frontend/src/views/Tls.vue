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
    :http-clients="providerHttpClients"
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
          :loading="tlsSaving"
          @click="showModal(0)"
        >
          {{ $t('tls.addConfig') }}
        </a-button>
      </div>

      <a-alert v-if="tlsError" type="error" show-icon :message="tlsError" />
      <a-button v-if="tlsError" :loading="tlsLoading" @click="loadTlsPage">
        {{ $t('ui.dbAdmin.refresh') }}
      </a-button>
      <a-row
        v-if="tlsConfigs.length > 0"
        :gutter="[16, 16]"
      >
        <a-col
          v-for="item in tlsConfigs"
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
              {{ item.server?.server_name || '-' }}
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
        v-else-if="tlsReady"
        class="tls-empty"
      >
        {{ $t('tls.emptyConfigs') }}
      </p>
      <a-pagination
        v-if="tlsTotal > 20"
        v-model:current="tlsPage"
        :page-size="20"
        :total="tlsTotal"
        :show-size-changer="false"
      />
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
          v-for="item in filteredProviders"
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
                <template v-if="item.type !== 'tailscale' && item.domain?.length">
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
                <template v-if="providerUsers(item.tag).length > 0 && providerUsers(item.tag).length === providerUsage[item.tag]">
                  <a-tooltip placement="bottom">
                    <template #title>
                      <div dir="ltr">
                        <span
                          v-for="t in providerUsers(item.tag)"
                          :key="t"
                        >{{ t }}<br></span>
                      </div>
                    </template>
                    <span>{{ providerUsage[item.tag] }}</span>
                  </a-tooltip>
                </template>
                <template v-else>
                  {{ providerUsage[item.tag] || '-' }}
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
                  @click="showProviderModal(providers.indexOf(item))"
                >
                  <template #icon>
                    <AppIcon name="file-edit" />
                  </template>
                </a-button>
              </a-tooltip>
              <!-- Deleting a provider a TLS config still references would leave a
                   dangling tag, which stops the core from starting. -->
              <a-popconfirm
                v-if="providerUsage[item.tag] === 0"
                :title="$t('confirm')"
                :ok-text="$t('yes')"
                :cancel-text="$t('no')"
                ok-type="danger"
                @confirm="delProvider(providers.indexOf(item))"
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
                  @click="cloneProvider(providers.indexOf(item))"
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
import { computed, onBeforeMount, onBeforeUnmount, ref, watch } from 'vue'
import { push } from 'notivue'
import { readTlsName, readTlsPage, readTlsProviderUsage, saveTls, type TlsInboundRef, type TlsSaveAction } from '@/tls/api'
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

const filteredProviders = computed(() => {
  const q = search.value.trim().toLowerCase()
  return q ? providers.value.filter(p => JSON.stringify(p).toLowerCase().includes(q)) : providers.value
})

const tlsConfigs = ref<tls[]>([])
const tlsPage = ref(1)
const tlsTotal = ref(0)
const tlsReady = ref(false)
const tlsLoading = ref(false)
const tlsSaving = ref(false)
const tlsError = ref('')
const inboundRefs = ref<TlsInboundRef[]>([])
const inboundTagsByTls = computed(() => {
  const byTls = new Map<number, string[]>()
  for (const inbound of inboundRefs.value) {
    const tags = byTls.get(inbound.tls_id) ?? []
    tags.push(inbound.tag)
    byTls.set(inbound.tls_id, tags)
  }
  return byTls
})
const tlsInbounds = (id: number): string[] => inboundTagsByTls.value.get(id) ?? []

let tlsReadSeq = 0
let tlsModalSeq = 0
let alive = true
let searchTimer: ReturnType<typeof setTimeout> | undefined
let pollTimer: ReturnType<typeof setInterval> | undefined
const hidden = () => document.hidden || document.visibilityState === 'hidden'

const invalidateTlsRead = () => {
  tlsReadSeq++
  tlsLoading.value = false
}

const loadTlsPage = async () => {
  if (!alive || hidden()) return
  const seq = ++tlsReadSeq
  tlsLoading.value = true
  try {
    const msg = await readTlsPage(tlsPage.value, search.value.trim())
    if (!alive || seq !== tlsReadSeq || hidden()) return
    if (!msg.success || !Array.isArray(msg.obj?.items) || !Array.isArray(msg.obj?.inbounds) || !Number.isInteger(msg.obj?.total)) {
      tlsError.value = msg.msg || i18n.global.t('failed')
      return
    }
    tlsTotal.value = msg.obj.total
    const lastPage = Math.max(1, Math.ceil(tlsTotal.value / 20))
    if (tlsPage.value > lastPage) {
      tlsPage.value = lastPage
      return
    }
    tlsConfigs.value = msg.obj.items
    inboundRefs.value = msg.obj.inbounds
    tlsReady.value = true
    tlsError.value = ''
  } finally {
    if (seq === tlsReadSeq) tlsLoading.value = false
  }
}

watch(tlsPage, () => { void loadTlsPage() })
watch(search, () => {
  invalidateTlsRead()
  clearTimeout(searchTimer)
  searchTimer = setTimeout(() => {
    if (tlsPage.value === 1) void loadTlsPage()
    else tlsPage.value = 1
  }, 250)
})

const modal = ref({
  visible: false,
  id: 0,
  data: "",
})

const showModal = (id: number) => {
  const record = tlsConfigs.value.find(t => t.id === id)
  if (id !== 0 && !record) return
  tlsModalSeq++
  modal.value.id = id
  modal.value.data = record ? JSON.stringify(record) : '{}'
  modal.value.visible = true
}
const closeModal = () => {
  tlsModalSeq++
  modal.value.visible = false
}
const writeTls = async (action: TlsSaveAction, data: tls | number, copy = false) => {
  if (tlsSaving.value || !alive || hidden()) return
  const modalSeq = tlsModalSeq
  tlsSaving.value = true
  invalidateTlsRead()
  tlsError.value = ''
  try {
    if (copy && typeof data !== 'number') {
      data.name += '-copy'
      for (;;) {
        const lookup = await readTlsName(data.name)
        if (!alive || hidden()) return
        if (!lookup.success || !Number.isInteger(lookup.obj?.total)) {
          tlsError.value = lookup.msg || i18n.global.t('failed')
          return
        }
        if (lookup.obj.total === 0) break
        data.name += '-copy'
      }
    }
    const msg = await saveTls(action, data)
    if (!alive) return
    if (!msg.success || msg.obj?.saved !== true) {
      tlsError.value = msg.msg || i18n.global.t('failed')
      return
    }
    if (!copy && action !== 'del' && modalSeq === tlsModalSeq) closeModal()
    push.success({ title: i18n.global.t('success'), message: i18n.global.t('actions.save') })
    await loadTlsPage()
    void refreshProviderUsage()
  } finally {
    tlsSaving.value = false
  }
}
const clone = (item: tls) => writeTls('new', { ...cloneJson(item), id: 0 }, true)
const saveModal = (data: tls) => writeTls(data.id > 0 ? 'edit' : 'new', data)
const delTls = (id: number) => writeTls('del', id)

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
  if (providerLoading.value || !alive || hidden()) return
  const seq = ++providerLoadSeq
  providerLoading.value = true
  providerError.value = ''
  try {
    const msg = await getConfigSection<unknown>('certificate_providers')
    if (!alive || seq !== providerLoadSeq || hidden()) return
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

const providerTags = computed((): string[] => providers.value.map(p => p.tag))
const providerUsage = ref<Record<string, number>>(Object.create(null))
let providerUsageSeq = 0
let usageLoading = false

const getProviderUsage = async (tags: string[], current: () => boolean) => {
  const counts: Record<string, number> = Object.create(null)
  for (let offset = 0; offset < tags.length; offset += 100) {
    if (!current()) return
    const batch = tags.slice(offset, offset + 100)
    const msg = await readTlsProviderUsage(batch)
    if (!current() || !msg.success || !isPlainObject(msg.obj)) return
    for (const tag of batch) {
      const count = Object.hasOwn(msg.obj, tag) ? msg.obj[tag] : 0
      if (!Number.isSafeInteger(count) || count < 0) return
      counts[tag] = count
    }
  }
  return counts
}

const refreshProviderUsage = async () => {
  if (!alive || hidden()) return
  const seq = ++providerUsageSeq
  const current = () => alive && !hidden() && seq === providerUsageSeq
  usageLoading = true
  try {
    const counts = await getProviderUsage(providerTags.value, current)
    if (current()) providerUsage.value = counts ?? Object.create(null)
  } finally {
    if (seq === providerUsageSeq) usageLoading = false
  }
}

watch(providerTags, () => { void refreshProviderUsage() })

const onVisibilityChange = () => {
  if (hidden()) {
    invalidateTlsRead()
    providerUsageSeq++
    providerHttpSeq++
    usageLoading = false
    if (!providerReady.value) {
      providerLoadSeq++
      providerLoading.value = false
    }
    return
  }
  if (!tlsSaving.value) void loadTlsPage()
  if (!providerReady.value) void loadProviders()
  if (providerModal.value.visible) void loadProviderHttpClients(providerModalSeq)
  void refreshProviderUsage()
}

onBeforeMount(() => {
  document.addEventListener('visibilitychange', onVisibilityChange)
  onVisibilityChange()
  pollTimer = setInterval(() => {
    if (hidden()) return
    if (!tlsLoading.value && !tlsSaving.value) void loadTlsPage()
    if (!usageLoading && !tlsSaving.value) void refreshProviderUsage()
  }, 10000)
})

onBeforeUnmount(() => {
  alive = false
  clearTimeout(searchTimer)
  clearInterval(pollTimer)
  document.removeEventListener('visibilitychange', onVisibilityChange)
})

const providerUsers = (tag: string): string[] =>
  tlsConfigs.value.filter(t => t.server?.certificate_provider == tag).map(t => t.name)

const providerTypeNames: Record<string, string> = {
  'acme': 'ACME',
  'tailscale': 'Tailscale',
  'cloudflare-origin-ca': 'Cloudflare Origin CA',
}
const providerTypeName = (type: string): string => providerTypeNames[type] ?? type

const providerModal = ref({ visible: false, index: -1, data: "" })
const providerHttpClients = ref<string[]>([])
let providerHttpSeq = 0

const loadProviderHttpClients = async (modalSeq: number) => {
  const seq = ++providerHttpSeq
  const msg = await getConfigSection<unknown>('basics')
  if (!alive || hidden() || seq !== providerHttpSeq || modalSeq !== providerModalSeq || !msg.success || !isPlainObject(msg.obj?.value)) return
  const items = msg.obj.value.http_clients
  if (!Array.isArray(items)) return
  providerHttpClients.value = items.flatMap(item =>
    isPlainObject(item) && typeof item.tag === 'string' && item.tag ? [item.tag] : [],
  )
}

const showProviderModal = (index: number) => {
  if (!providerReady.value || !alive || hidden()) return
  providerModalSeq++
  providerHttpClients.value = []
  providerModal.value.index = index
  providerModal.value.data = index == -1 ? '' : JSON.stringify(providers.value[index])
  providerModal.value.visible = true
  void loadProviderHttpClients(providerModalSeq)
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
  if (!providerReady.value || providerLoading.value || !alive || hidden()) return false
  providerLoading.value = true
  providerError.value = ''
  providerNotice.value = ''
  providerApply.value = undefined
  const submitted = cloneJson(providers.value)
  try {
    const tags = new Set(submitted.map(p => p.tag))
    const removed = savedProviders.value.filter(p => !tags.has(p.tag)).map(p => p.tag)
    if (removed.length > 0) {
      const use = await getProviderUsage(removed, () => alive && !hidden())
      if (!alive || hidden()) return false
      if (!use || removed.some(tag => use[tag] > 0)) {
        providerError.value = i18n.global.t('failed')
        push.error({ title: providerError.value })
        return false
      }
    }
    const msg = await saveConfigSection('certificate_providers', submitted, providersVersion.value)
    if (!alive) return false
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
