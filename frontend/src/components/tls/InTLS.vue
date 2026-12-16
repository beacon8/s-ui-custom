<template>
  <a-card
    size="small"
    :title="$t('objects.tls')"
  >
    <a-row :gutter="[12, 12]">
      <a-col
        :xs="24"
        :sm="12"
        :md="8"
      >
        <a-form-item
          :label="$t('template')"
          style="margin-bottom: 0;"
        >
          <a-select
            v-if="remoteOptions"
            v-model:value="inbound.tls_id"
            v-bind="remoteSelect"
            style="width: 100%"
          />
          <a-select
            v-else
            v-model:value="inbound.tls_id"
            :options="tlsItems"
            :field-names="{ label: 'title', value: 'value' }"
            style="width: 100%"
          />
        </a-form-item>
      </a-col>
    </a-row>
  </a-card>
</template>

<script setup lang="ts">
import { computed, watch } from 'vue'
import { i18n } from '@/locales'
import { Inbound } from '@/types/inbounds'
import { Srv } from '@/types/services'
import { readTlsPage } from '@/tls/api'
import { useInboundOptions } from '@/layouts/modals/inboundOptions'

// Inbounds and services both reference a TLS template by id, and that is the
// only field this form touches.
interface TlsTarget {
  tls_id: number
}

// A saved TLS template, as listed in the select.
interface TlsConfig {
  id: number
  name: string
}

// The parent owns the object and this component edits it in place, so it is a
// model rather than a plain prop.
const model = defineModel<Inbound | Srv>('inbound', { required: true })

// The parent holds a union the template checker cannot follow, so narrow once
// here. The computed returns the same object, so edits still reach the parent.
const inbound = computed(() => model.value as unknown as TlsTarget)

const props = defineProps<{
  tlsConfigs?: TlsConfig[]
  remoteOptions?: boolean
  optionsActive?: boolean
}>()

const active = () => props.remoteOptions === true && props.optionsActive !== false
const givenLabel = (id: number) => props.tlsConfigs?.find(tls => tls.id === id)?.name
const fallback = (id: number) => givenLabel(id) ?? `#${id}`
const { select, remember } = useInboundOptions<number>(async (query, cursor) => {
  const page = cursor ? Number(cursor) : 1
  const msg = await readTlsPage(page, query)
  if (!msg.success || !Array.isArray(msg.obj?.items)) throw new Error(msg.msg || i18n.global.t('failed'))
  return {
    items: msg.obj.items.map(row => ({ value: row.id, label: row.name })),
    next: page * 20 < msg.obj.total ? String(page + 1) : '',
  }
}, () => Number.isSafeInteger(inbound.value.tls_id) && inbound.value.tls_id > 0 ? [inbound.value.tls_id] : [], active, fallback)
const remoteSelect = computed(() => ({
  ...select.value,
  options: [{ value: 0, label: i18n.global.t('none') }, ...select.value.options],
}))

watch([active, () => inbound.value.tls_id], async ([enabled, id], _, onCleanup) => {
  if (!enabled || !Number.isSafeInteger(id) || id <= 0 || givenLabel(id)) return
  if (select.value.options.some(item => item.value === id && item.label !== fallback(id))) return
  let current = true
  onCleanup(() => { current = false })
  // The TLS page supports substring search by ID. Confirm exact identity;
  // preserve the original selected ID if the bounded response omits it.
  try {
    const msg = await readTlsPage(1, String(id))
    if (!current || !msg.success) return
    const match = msg.obj?.items?.find(item => item.id === id)
    if (match) remember([{ value: id, label: match.name }])
  } catch {
    // The saved ID remains visible and can be edited even if lookup failed.
  }
}, { immediate: true })

const tlsItems = computed((): { title: string, value: number }[] => {
  return [ { title: i18n.global.t('none'), value: 0 }, ...(props.tlsConfigs?.map((t) => { return { title: t.name, value: t.id } }) ?? [])]
})
</script>
