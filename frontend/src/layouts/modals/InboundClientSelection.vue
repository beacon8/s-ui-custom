<template>
  <a-card size="small" :title="$t('pages.clients')">
    <a-row :gutter="[12, 12]">
      <a-col :xs="24" :sm="12" :md="8">
        <a-select
          v-model:value="mode"
          :aria-label="$t('pages.clients')"
          :options="modes"
          style="width: 100%"
        />
      </a-col>
      <a-col v-if="mode === 'group' || mode === 'client'" :xs="24" :sm="16">
        <a-form-item :label="$t(mode === 'group' ? 'client.group' : 'pages.clients')" style="margin-bottom: 0;">
          <a-select
            :key="mode"
            v-model:value="selected"
            :aria-label="$t(mode === 'group' ? 'client.group' : 'pages.clients')"
            mode="multiple"
            v-bind="select"
            style="width: 100%"
          />
        </a-form-item>
      </a-col>
    </a-row>
  </a-card>
</template>

<script setup lang="ts">
import { computed, watch } from 'vue'
import clientApi from '@/clients/api'
import { i18n } from '@/locales'
import { useInboundOptions, type InboundClientScope } from './inboundOptions'

const scope = defineModel<InboundClientScope>({ required: true })
const { active } = defineProps<{ active: boolean }>()
const t = i18n.global.t
const modes = computed(() => [
  { label: t('none'), value: 'none' },
  { label: t('all'), value: 'all' },
  { label: t('client.group'), value: 'group' },
  { label: t('pages.clients'), value: 'client' },
])
const mode = computed({
  get: () => scope.value.mode,
  set: (value: InboundClientScope['mode']) => {
    scope.value = value === 'group' ? { mode: value, groups: [] }
      : value === 'client' ? { mode: value, ids: [] }
      : { mode: value }
  },
})
const selected = computed({
  get: () => scope.value.mode === 'group' ? scope.value.groups : scope.value.mode === 'client' ? scope.value.ids : [],
  set: (values: (number | string)[]) => {
    if (scope.value.mode === 'group') {
      scope.value = { mode: 'group', groups: [...new Set(values.filter((v): v is string => typeof v === 'string'))] }
    } else if (scope.value.mode === 'client') {
      scope.value = { mode: 'client', ids: [...new Set(values.filter((v): v is number => typeof v === 'number' && Number.isSafeInteger(v) && v > 0))] }
    }
  },
})
const groupLabel = (value: string) => value === '' ? t('none') : value
const { select, reset } = useInboundOptions<number | string>(async (q, cursor) => {
  if (mode.value === 'group') {
    const msg = await clientApi.options('group', q, [], cursor, 25)
    if (!msg.success || !Array.isArray(msg.obj?.items)) throw new Error(msg.msg || t('failed'))
    return {
      items: msg.obj.items.flatMap(row => typeof row.value === 'string' ? [{ value: row.value, label: groupLabel(row.value) }] : []),
      next: msg.obj.nextCursor || '',
    }
  }
  const msg = await clientApi.page({ q, cursor, limit: 25, sort: 'name' })
  if (!msg.success || !Array.isArray(msg.obj?.items)) throw new Error(msg.msg || t('failed'))
  return {
    items: msg.obj.items.filter(row => Number.isSafeInteger(row.id) && row.id > 0).map(row => ({
      value: row.id,
      label: row.enable === false ? `${row.name} (${t('ui.disabled')})` : row.name,
    })),
    next: msg.obj.nextCursor || '',
  }
}, () => selected.value, () => active && (mode.value === 'client' || mode.value === 'group'),
value => typeof value === 'string' ? groupLabel(value) : `#${value}`)

watch(mode, reset, { flush: 'sync' })
</script>
