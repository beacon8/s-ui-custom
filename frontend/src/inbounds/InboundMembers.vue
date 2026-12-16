<template>
  <a-modal
    :open="!!inbound"
    :title="inbound ? `${$t('pages.clients')} · ${inbound.tag}` : $t('pages.clients')"
    :footer="null"
    @cancel="emit('close')"
  >
    <a-alert v-if="error" type="error" show-icon :message="error">
      <template #action>
        <a-button size="small" @click="loadMembers">{{ $t('ui.dbAdmin.refresh') }}</a-button>
      </template>
    </a-alert>
    <a-spin :spinning="loading">
      <ul v-if="members.length" dir="ltr" class="inbound-member-list">
        <li v-for="member in members" :key="member.id">{{ member.name }}</li>
      </ul>
      <span v-else-if="!loading && !error && !userCapable">-</span>
      <a-empty v-else-if="!loading && !error" :description="$t('ui.noDataHint')" />
    </a-spin>
    <a-pagination
      v-if="total > limit"
      :current="page"
      :page-size="limit"
      :total="total"
      :show-size-changer="false"
      @change="changePage"
    />
  </a-modal>
</template>

<script setup lang="ts">
import { onBeforeUnmount, ref, watch } from 'vue'
import { i18n } from '@/locales'
import { readInboundMembers, type InboundMember, type InboundListRow } from './api'

const props = defineProps<{
  inbound: Pick<InboundListRow, 'id' | 'tag'> | null
  paused: boolean
  maintenance: boolean
}>()
const emit = defineEmits<{ close: [] }>()

const limit = 20
const page = ref(1)
const total = ref(0)
const members = ref<InboundMember[]>([])
const userCapable = ref(true)
const loading = ref(false)
const error = ref('')
let pending: AbortController | undefined

function abortRead() {
  pending?.abort()
  pending = undefined
  loading.value = false
}

async function loadMembers() {
  abortRead()
  if (!props.inbound || props.paused) return
  const inboundId = props.inbound.id
  const read = new AbortController()
  pending = read
  loading.value = true
  error.value = ''
  try {
    const msg = await readInboundMembers(inboundId, page.value, limit, read.signal)
    if (read.signal.aborted) return
    if (!msg.success || !Array.isArray(msg.obj?.items) || !Number.isSafeInteger(msg.obj.total)) {
      error.value = msg.msg || i18n.global.t('failed')
      return
    }
    total.value = msg.obj.total
    const lastPage = Math.max(1, Math.ceil(total.value / limit))
    if (page.value > lastPage) {
      changePage(lastPage)
      return
    }
    members.value = msg.obj.items
    userCapable.value = msg.obj.userCapable
  } finally {
    if (pending === read) {
      pending = undefined
      loading.value = false
    }
  }
}

function changePage(next: number) {
  if (next === page.value) return
  page.value = next
  members.value = []
  void loadMembers()
}

watch(() => props.inbound?.id, () => {
  page.value = 1
  total.value = 0
  members.value = []
  userCapable.value = true
  error.value = ''
  void loadMembers()
}, { immediate: true, flush: 'sync' })
watch(() => [props.paused, props.maintenance] as const, ([, maintenance], [, oldMaintenance]) => {
  if (maintenance !== oldMaintenance) members.value = []
  void loadMembers()
}, { flush: 'sync' })
onBeforeUnmount(abortRead)
</script>

<style scoped>
.inbound-member-list {
  padding-inline-start: 1.5rem;
}
</style>
