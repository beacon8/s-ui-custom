<template>
  <a-card size="small" :title="$t('objects.tls')">
    <a-form-item :label="$t('template')" style="margin-bottom: 0; max-width: 320px">
      <a-select
        v-model:value="selected"
        :options="options"
        :loading="loading"
        :not-found-content="error || undefined"
        show-search
        :filter-option="false"
        @dropdown-visible-change="dropdown"
        @search="search"
        @popup-scroll="scroll"
      />
    </a-form-item>
  </a-card>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, ref } from 'vue'
import { i18n } from '@/locales'
import { readTlsPage } from '@/tls/api'

const selected = defineModel<number>({ required: true })
const rows = ref<{ value: number; label: string }[]>([])
const known = new Map<number, string>()
const loading = ref(false)
const error = ref('')
const options = computed(() => {
  const pinned = selected.value > 0 && !rows.value.some(row => row.value === selected.value)
    ? [{ value: selected.value, label: known.get(selected.value) ?? `#${selected.value}` }]
    : []
  return [{ value: 0, label: i18n.global.t('none') }, ...pinned, ...rows.value]
})
let opened = false
let page = 0
let more = false
let term = ''
let seq = 0
let timer: ReturnType<typeof setTimeout> | undefined

function cancel() {
  clearTimeout(timer)
  ++seq
  loading.value = false
}

async function read(next: number) {
  if (!opened) return
  const token = ++seq
  loading.value = true
  error.value = ''
  try {
    const msg = await readTlsPage(next, term)
    if (token !== seq) return
    if (!msg.success || !Array.isArray(msg.obj?.items)) {
      error.value = msg.msg || i18n.global.t('servicePage.loadError')
      return
    }
    const batch = msg.obj.items.map(row => ({ value: row.id, label: row.name }))
    for (const row of batch) known.set(row.value, row.label)
    rows.value = next === 1 ? batch : [...rows.value, ...batch.filter(row => !rows.value.some(old => old.value === row.value))]
    page = next
    more = batch.length > 0 && next * 20 < msg.obj.total
  } finally {
    if (token === seq) loading.value = false
  }
}

function dropdown(open: boolean) {
  cancel()
  opened = open
  if (!open) return
  term = ''
  void read(1)
}

function search(q: string) {
  if (!opened) return
  cancel()
  term = q.trim()
  rows.value = []
  more = false
  loading.value = true
  timer = setTimeout(() => { void read(1) }, 250)
}

function scroll(event: Event) {
  const el = event.target as HTMLElement | null
  if (more && !loading.value && el && el.scrollTop + el.clientHeight >= el.scrollHeight - 24) void read(page + 1)
}
onBeforeUnmount(cancel)
</script>
