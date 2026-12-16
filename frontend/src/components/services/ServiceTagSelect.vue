<template>
  <a-select
    v-model:value="value"
    v-bind="bindings"
    :mode="multiple ? 'multiple' : undefined"
    :allow-clear="clearable"
    style="width: 100%"
  />
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { basicsHidden, useBasicsOptions } from '@/basics/useBasicsOptions'
import { i18n } from '@/locales'
import { readServiceTags } from './api'

const props = defineProps<{
  kind: 'inbound' | 'outbound' | 'tailscale' | 'ss'
  multiple?: boolean
  clearable?: boolean
}>()
const value = defineModel<string | string[]>()
const selected = () => (Array.isArray(value.value) ? value.value : [value.value])
const bindings = props.kind === 'inbound' || props.kind === 'outbound'
  ? useBasicsOptions(props.kind, selected)
  : useTagOptions(props.kind)

function useTagOptions(kind: 'tailscale' | 'ss') {
  const results = ref<string[]>([])
  const loading = ref(false)
  const error = ref('')
  let opened = false
  let epoch = 0
  let q = ''
  let cursor = ''
  let timer: ReturnType<typeof setTimeout> | undefined

  function cancel() {
    clearTimeout(timer)
    ++epoch
    loading.value = false
  }

  async function load(append: boolean) {
    if (!opened || basicsHidden()) return
    const token = ++epoch
    loading.value = true
    error.value = ''
    try {
      const known = [...new Set(selected().filter((tag): tag is string => !!tag))]
      const msg = await readServiceTags(kind, q, append ? cursor : '', known.slice(0, 50))
      if (token !== epoch || basicsHidden()) return
      if (!msg.success || !Array.isArray(msg.obj?.items)) {
        error.value = msg.msg || i18n.global.t('servicePage.loadError')
        return
      }
      results.value = [...new Set([...(append ? results.value : []), ...msg.obj.items.map(row => row.tag)])]
      cursor = msg.obj.nextCursor || ''
    } finally {
      if (token === epoch) loading.value = false
    }
  }

  const onVisibility = () => {
    if (basicsHidden()) cancel()
    else if (opened) void load(false)
  }
  onMounted(() => document.addEventListener('visibilitychange', onVisibility))
  onBeforeUnmount(() => {
    cancel()
    document.removeEventListener('visibilitychange', onVisibility)
  })

  return computed(() => ({
    showSearch: true,
    filterOption: false as const,
    options: [...new Set([...selected(), ...results.value])].filter(Boolean).map(tag => ({ label: tag, value: tag })),
    loading: loading.value,
    notFoundContent: error.value || undefined,
    onDropdownVisibleChange(open: boolean) {
      opened = open
      cancel()
      if (!open) return
      q = ''
      cursor = ''
      results.value = []
      void load(false)
    },
    onSearch(text: string) {
      if (!opened) return
      cancel()
      q = text.trim()
      cursor = ''
      results.value = []
      loading.value = true
      timer = setTimeout(() => { void load(false) }, 250)
    },
    onPopupScroll(event: Event) {
      const list = event.target as HTMLElement | null
      if (cursor && !loading.value && list && list.scrollTop + list.clientHeight >= list.scrollHeight - 24) void load(true)
    },
  }))
}
</script>
